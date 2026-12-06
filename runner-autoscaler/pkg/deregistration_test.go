package pkg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// idleRunnerOfCompletedJob creates a runner VM for j, then makes j complete while
// its runner still reads idle: the moment GitHub can hand the runner another job.
func idleRunnerOfCompletedJob(t *testing.T) (*Autoscaler, *memoryStore, Source, Job, string) {
	s, m, src, j := lifecycleTestScaler()
	ctx := context.Background()
	require.NoError(t, s.observe(ctx, src, j, false))
	require.NoError(t, s.processJob(ctx, src, j))
	name := m.get(jobKey(j)).VMName
	s.jobStatusFn = func(context.Context, Job) (string, error) { return "completed", nil }
	s.instanceStateFn = func(context.Context, string) (bool, State, error) { return true, RUNNING, nil }
	s.runnerStateFn = func(context.Context, Source, string) (runnerRegistration, error) { return runnerIdle, nil }
	return s, m, src, j, name
}

func TestBusyRefusalKeepsRunnerVM(t *testing.T) {
	s, m, src, j, name := idleRunnerOfCompletedJob(t)
	ctx := context.Background()
	s.removeRunnerFn = func(context.Context, Source, string) error { return errRunnerBusy }
	deleted := 0
	s.deleteInZoneFn = func(context.Context, string, string) (bool, error) { deleted++; return true, nil }

	require.NoError(t, s.processJob(ctx, src, j))
	require.Zero(t, deleted, "a runner GitHub refuses to remove is running a job")
	require.Equal(t, 1, m.fleet.Runners)
	require.Empty(t, m.get(jobKey(j)).VMName, "the busy runner is handed to the ledger sweep")
	r, err := m.Runner(ctx, name)
	require.NoError(t, err)
	require.False(t, r.Available)

	// The ledger sweep reads the same stale idle registration.
	require.NoError(t, m.DeferRunner(ctx, name, time.Now().Add(-time.Minute), false))
	require.NoError(t, s.reconcileRunners(ctx))
	require.Zero(t, deleted, "the ledger sweep must also honor the refusal")
	require.Equal(t, 1, m.fleet.Runners)

	// Once the job ends GitHub accepts the removal and the VM goes.
	s.removeRunnerFn = func(context.Context, Source, string) error { return nil }
	require.NoError(t, m.DeferRunner(ctx, name, time.Now().Add(-time.Minute), false))
	require.NoError(t, s.reconcileRunners(ctx))
	require.Equal(t, 1, deleted)
	require.Zero(t, m.fleet.Runners)
}

func TestRegistrationRemovedBeforeVMDeleted(t *testing.T) {
	for _, tc := range []struct {
		registration runnerRegistration
		removes      bool
	}{
		{runnerIdle, true},
		{runnerOffline, true},
		// A consumed or inventory-verified absent registration has nothing to remove.
		{runnerGone, false},
	} {
		t.Run(fmt.Sprint(tc.registration), func(t *testing.T) {
			s, _, src, j, name := idleRunnerOfCompletedJob(t)
			s.runnerStateFn = func(context.Context, Source, string) (runnerRegistration, error) { return tc.registration, nil }
			var calls []string
			s.removeRunnerFn = func(_ context.Context, _ Source, n string) error {
				calls = append(calls, "remove "+n)
				return nil
			}
			s.deleteInZoneFn = func(_ context.Context, n, _ string) (bool, error) {
				calls = append(calls, "delete "+n)
				return true, nil
			}
			require.NoError(t, s.processJob(context.Background(), src, j))
			want := []string{"delete " + name}
			if tc.removes {
				want = []string{"remove " + name, "delete " + name}
			}
			require.Equal(t, want, calls)
		})
	}
}

func TestFailedRemovalKeepsRunnerVM(t *testing.T) {
	s, m, src, j, name := idleRunnerOfCompletedJob(t)
	failure := errors.New("transient GitHub response: 502")
	s.removeRunnerFn = func(context.Context, Source, string) error { return failure }
	deleted := 0
	s.deleteInZoneFn = func(context.Context, string, string) (bool, error) { deleted++; return true, nil }

	require.ErrorIs(t, s.processJob(context.Background(), src, j), failure)
	require.Zero(t, deleted)
	require.Equal(t, 1, m.fleet.Runners)
	require.Equal(t, name, m.get(jobKey(j)).VMName)
}

func TestRemoveRunnerResponses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		check  func(*testing.T, error)
	}{
		{"removed", http.StatusNoContent, "", func(t *testing.T, err error) { require.NoError(t, err) }},
		{"busy", http.StatusUnprocessableEntity,
			`{"message":"Bad request - Runner runner-10 is currently running a job and cannot be deleted.","status":"422"}`,
			func(t *testing.T, err error) { require.ErrorIs(t, err, errRunnerBusy) }},
		// GitHub masks a missing permission as 404, so it never means the runner is gone.
		{"not found", http.StatusNotFound, `{"message":"Not Found"}`, func(t *testing.T, err error) {
			require.Error(t, err)
			require.NotErrorIs(t, err, errRunnerBusy)
		}},
		{"server error", http.StatusBadGateway, "", func(t *testing.T, err error) {
			require.Error(t, err)
			require.NotErrorIs(t, err, errRunnerBusy)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, src, j := lifecycleTestScaler()
			ctx := context.Background()
			require.NoError(t, s.observe(ctx, src, j, false))
			require.NoError(t, s.processJob(ctx, src, j))
			name := m.get(jobKey(j)).VMName
			require.NoError(t, m.RememberRunnerID(ctx, name, 42))
			var requests []string
			s.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req.Method+" "+req.URL.String())
				return &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			tc.check(t, s.removeRunnerWithPAT(ctx, src, name, "test"))
			require.Equal(t, []string{"DELETE https://api.github.com/orgs/acme/actions/runners/42"}, requests)
		})
	}
}

func TestRemoveRunnerAbsentFromInventory(t *testing.T) {
	s, m, src, j := lifecycleTestScaler()
	ctx := context.Background()
	require.NoError(t, s.observe(ctx, src, j, false))
	require.NoError(t, s.processJob(ctx, src, j))
	name := m.get(jobKey(j)).VMName
	var methods []string
	s.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		methods = append(methods, req.Method)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"runners":[]}`))}, nil
	})}
	require.NoError(t, s.removeRunnerWithPAT(ctx, src, name, "test"))
	require.Equal(t, []string{"GET"}, methods, "a runner with no registration cannot take a job, so there is nothing to remove")
}

func TestBusyRefusalDetachesQueuedRunner(t *testing.T) {
	s, m, src, j := lifecycleTestScaler()
	s.conf.RunnerRegisterTimeout = 300
	ctx := context.Background()
	require.NoError(t, s.observe(ctx, src, j, false))
	require.NoError(t, s.processJob(ctx, src, j))
	key := jobKey(j)
	name := m.get(key).VMName
	require.NoError(t, m.UpdateJob(ctx, key, func(r *lifecycleRecord, _ *fleetState) error {
		r.CreatedAt = time.Now().Add(-301 * time.Second)
		return nil
	}))
	// The registration reads offline past its grace, but the runner has just
	// connected and taken a job, so GitHub refuses to remove it.
	s.instanceStateFn = func(context.Context, string) (bool, State, error) { return true, RUNNING, nil }
	s.runnerStateFn = func(context.Context, Source, string) (runnerRegistration, error) { return runnerOffline, nil }
	s.removeRunnerFn = func(context.Context, Source, string) error { return errRunnerBusy }
	deleted := 0
	s.deleteInZoneFn = func(context.Context, string, string) (bool, error) { deleted++; return true, nil }

	require.NoError(t, s.processJob(ctx, src, j))
	require.Zero(t, deleted)
	require.Equal(t, 1, m.fleet.Runners)
	require.Empty(t, m.get(key).VMName, "the queued job gives up a runner that is serving another job")
	r, err := m.Runner(ctx, name)
	require.NoError(t, err)
	require.False(t, r.Available)
}

func TestLedgerBusyRefusalChecksBackLikeABusyRunner(t *testing.T) {
	s, m, src, j := lifecycleTestScaler()
	s.conf.RunnerRegisterTimeout = 300
	ctx := context.Background()
	require.NoError(t, s.observe(ctx, src, j, false))
	require.NoError(t, s.processJob(ctx, src, j))
	key := jobKey(j)
	name := m.get(key).VMName
	_, err := s.claim(ctx, key, "detach")
	require.NoError(t, err)
	require.NoError(t, m.Detach(ctx, key, "detach", true, time.Now()))
	m.mu.Lock()
	r := m.runners[name]
	r.Record.CreatedAt = time.Now().Add(-301 * time.Second)
	r.NextActionAt = time.Now()
	m.runners[name] = r
	m.mu.Unlock()
	s.instanceStateFn = func(context.Context, string) (bool, State, error) { return true, RUNNING, nil }
	s.runnerStateFn = func(context.Context, Source, string) (runnerRegistration, error) { return runnerOffline, nil }
	s.removeRunnerFn = func(context.Context, Source, string) error { return errRunnerBusy }
	deleted := 0
	s.deleteInZoneFn = func(context.Context, string, string) (bool, error) { deleted++; return true, nil }

	require.NoError(t, s.reconcileRunners(ctx))
	require.Zero(t, deleted)
	r, err = m.Runner(ctx, name)
	require.NoError(t, err)
	require.False(t, r.Available)
	// An offline runner is rechecked after 2 minutes; one serving a job after 10.
	require.Greater(t, time.Until(r.NextActionAt), 5*time.Minute)
}

func TestRemoveRunnerHonorsDurableBackoff(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  func(runnerURL string) string
	}{
		{"fleet-wide", func(string) string { return "github" }},
		{"this runner", githubEndpointKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, src, j := lifecycleTestScaler()
			ctx := context.Background()
			require.NoError(t, s.observe(ctx, src, j, false))
			require.NoError(t, s.processJob(ctx, src, j))
			name := m.get(jobKey(j)).VMName
			require.NoError(t, m.RememberRunnerID(ctx, name, 42))
			_, err := m.Backoff(ctx, tc.key("https://api.github.com/orgs/acme/actions/runners/42"), time.Now().Add(time.Hour))
			require.NoError(t, err)
			s.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				t.Errorf("request sent during backoff: %s %s", req.Method, req.URL)
				return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			})}
			require.ErrorAs(t, s.removeRunnerWithPAT(ctx, src, name, "test"), new(retryAtError))
		})
	}
}

func TestRemoveRunnerFoundThroughInventory(t *testing.T) {
	for _, tc := range []struct {
		name          string
		listStatus    int
		wantRequests  func(name string) []string
		wantRemoveErr bool
	}{
		{"listed", http.StatusOK, func(string) []string {
			return []string{
				"GET https://api.github.com/orgs/acme/actions/runners?per_page=100&page=1",
				"DELETE https://api.github.com/orgs/acme/actions/runners/77",
			}
		}, false},
		{"inventory unavailable", http.StatusBadGateway, func(string) []string {
			return []string{"GET https://api.github.com/orgs/acme/actions/runners?per_page=100&page=1"}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, src, j := lifecycleTestScaler()
			ctx := context.Background()
			require.NoError(t, s.observe(ctx, src, j, false))
			require.NoError(t, s.processJob(ctx, src, j))
			name := m.get(jobKey(j)).VMName
			var requests []string
			s.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req.Method+" "+req.URL.String())
				if req.Method == "DELETE" {
					return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
				}
				body := fmt.Sprintf(`{"runners":[{"id":77,"name":%q,"status":"online","busy":false}]}`, name)
				return &http.Response{StatusCode: tc.listStatus, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			err := s.removeRunnerWithPAT(ctx, src, name, "test")
			if tc.wantRemoveErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantRequests(name), requests)
		})
	}
}
