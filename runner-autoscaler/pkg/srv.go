package pkg

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	cloudtasks "cloud.google.com/go/cloudtasks/apiv2"
	taskspb "cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	compute "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/gin-gonic/gin"
	"github.com/googleapis/gax-go/v2/apierror"
	log "github.com/sirupsen/logrus"
	ginlogrus "github.com/toorop/gin-logrus"
	"google.golang.org/api/idtoken"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const GITHUB_API_VERSION string = "2022-11-28"
const SHA_PREFIX string = "sha256="
const SHA_HEADER string = "x-hub-signature-256"
const EVENT_HEADER string = "x-github-event"

const WEBHOOK_PING_EVENT string = "ping"
const WEBHOOK_JOB_EVENT string = "workflow_job"

const RUNNER_REGISTRATION_TOKEN_ATTR string = "registration_token"
const RUNNER_JIT_CONFIG_ATTR string = "jit_config"

const RUNNER_SCRIPT_REGISTER_RUNNER_ATTR string = "startup_script_register_runner"         // has to match the global custom metadata in compute.tf
const RUNNER_SCRIPT_REGISTER_JIT_RUNNER_ATTR string = "startup_script_register_jit_runner" // has to match the global custom metadata in compute.tf

// RUNNER_SCRIPT_SHUTDOWN_ATTR is the project-metadata key for the shutdown script body (Terraform creates it).
const RUNNER_SCRIPT_SHUTDOWN_ATTR string = "shutdown_script_recreate_runner"

// RECREATE_CALLBACK_* are the instance-metadata keys written by createVmWithJitConfig and
// consumed by shutdown_script_wrapper when the VM shuts down without accepting a job.
const RECREATE_CALLBACK_URL_ATTR string = "recreate_callback_url"
const RECREATE_CALLBACK_PAYLOAD_ATTR string = "recreate_callback_payload"
const RECREATE_CALLBACK_SIG_ATTR string = "recreate_callback_sig"
const RECREATE_CALLBACK_JOB_PATTERN_ATTR string = "recreate_job_accepted_pattern"

// DefaultRunnerJobLogPattern matches the runner_job_log_pattern Terraform default. Both
// the startup script's phase-2 dispatch wait and the shutdown script's job-accepted
// check grep journald for it; createVmWithJitConfig falls back to it so the stored
// pattern is never empty (an empty grep pattern would match everything).
const DefaultRunnerJobLogPattern = "Running job:"

// Cloud Task callback kinds. The task name embeds the kind so the create-vm and
// delete-vm callbacks for the same job never collide on the same task name (a
// collision can make enqueueing the delete callback fail with AlreadyExists
// against the tombstoned create task, leaking the VM until machine_timeout).
const TaskKindCreate string = "create"
const TaskKindDelete string = "delete"

// How often the opportunistic orphan sweep is allowed to run. The sweep reclaims
// stopped/terminated runner VMs (e.g. a runner that shut itself down without ever
// picking up a job, which produces no completed-webhook). It piggybacks on the
// create-vm/delete-vm callbacks and is throttled to keep the hot path cheap.
const sweepInterval = 5 * time.Minute

// Maximum number of orphans deleted per sweep, to bound callback latency.
const maxSweepDeletes = 25

// Highest retry suffix a create/delete callback task name may carry (suffixes
// 0..maxTaskRetryCount). CreateCallbackTaskWithToken bumps the suffix on
// AlreadyExists; DeleteCallbackTask must cancel every candidate.
const maxTaskRetryCount = 2

// maxRecreatesPerJob caps how many replacement VMs one job id may get after its
// runners die before accepting a job (Job.RecreateCount is the durable counter).
// 2 recreates = 3 VMs total per job id, matching the budget the tombstone
// suffixes (0..maxTaskRetryCount) were intended to express before the counter
// existed. A job still dying after 3 VMs is not going to be saved by a 4th.
const maxRecreatesPerJob = 2

// recreateVmDelay is how long to wait before the re-create task fires after a
// VM dies without accepting a job. The delay lets the dying VM fully disappear
// before the replacement create runs; decideCreate handles any stopped leftover.
const recreateVmDelay = 45 * time.Second

const RUNNER_REGISTER_TOKEN_ORG_ENDPOINT string = "https://api.github.com/orgs/%s/actions/runners/registration-token"

const RUNNER_ENTERPRISE_JIT_CONFIG_ENDPOINT string = "https://api.github.com/enterprises/%s/actions/runners/generate-jitconfig"
const RUNNER_ORG_JIT_CONFIG_ENDPOINT string = "https://api.github.com/orgs/%s/actions/runners/generate-jitconfig"
const RUNNER_REPO_JIT_CONFIG_ENDPOINT string = "https://api.github.com/repos/%s/actions/runners/generate-jitconfig" // format USER/REPO

type SourceType string

const (
	TypeEnterprise   SourceType = "enterprise"
	TypeOrganization SourceType = "organization"
	TypeRepository   SourceType = "repository"
)

type Source struct {
	Name       string     `json:"name"`
	SourceType SourceType `json:"type"`
	Secret     string     `json:"secret"`
}

type Job struct {
	TaskToken          string   `json:"task_token,omitempty"`
	Id                 int64    `json:"id"`
	Name               string   `json:"name"`
	Status             string   `json:"status"`
	Labels             []string `json:"labels"`
	RunnerName         string   `json:"runner_name"`
	RunnerGroupName    string   `json:"runner_group_name"`
	RunnerGroupId      int64    `json:"runner_group_id"`
	RepositoryFullName string   `json:"repository_full_name,omitempty"`
	// RecreateCount is how many times this job's runner VM has been recreated after
	// dying before accepting a job (SPOT preemption, startup failure). It rides the
	// Job JSON through the create task and the VM's recreate_callback_payload
	// metadata, so the per-job recreate budget survives Cloud Tasks tombstone expiry
	// (a dedup window, not a counter, which preemptions >1h apart silently outlive).
	// omitempty keeps pre-counter payloads (and their HMAC signatures) unchanged;
	// absent unmarshals to 0.
	RecreateCount int `json:"recreate_count,omitempty"`
}

// Repository is the top-level "repository" object in a GitHub webhook payload.
type Repository struct {
	FullName string `json:"full_name"`
}

type Payload struct {
	Action     Action     `json:"action"`
	Job        Job        `json:"workflow_job"`
	Repository Repository `json:"repository"`
}

type VmSettings struct {
	Name        string  `json:"name"`
	MachineType *string `json:"machineType,omitempty"`
}

func (j Job) hasLabel(label string) bool {

	for _, l := range j.Labels {
		if strings.EqualFold(l, label) {
			return true
		}
	}
	return false
}

type MagicLabel string

const (
	MagicLabelMachine MagicLabel = "machine"
)

// matchMachineLabel matches GCE machine-type overrides like
// "gce-machine-c2d-standard-16" or "gce-machine-f1-micro". These characters
// are all valid GitHub runner labels, so the same string is both a parseable
// override for us AND a label we can register with GitHub — which is what
// lets the spawned runner match the job's `runs-on`. The 2+ segment shape
// accepts both 3-segment types (family-class-size, e.g. c2d-standard-16) and
// 2-segment shared-core types (family-variety, e.g. f1-micro, e2-medium)
// while still keeping arbitrary user labels like "gce-machine-foo" from being
// misclassified.
var matchMachineLabel = regexp.MustCompile(`^gce-machine-([a-z0-9]+(?:-[a-z0-9]+)+)$`)

// matchLegacyMagicLabel detects the historical "@<key>:" syntax, which
// GitHub's JIT API rejects because labels may not contain "@" or ":". Kept
// only so handleWebhook can emit a migration warning.
var matchLegacyMagicLabel = regexp.MustCompile(`^@` + string(MagicLabelMachine) + `:`)

func IsMagicLabel(label string) bool {
	return matchMachineLabel.MatchString(strings.ToLower(label))
}

func (j Job) GetMagicLabelValue(key MagicLabel) *string {

	if key != MagicLabelMachine {
		return nil
	}
	for _, l := range j.Labels {
		if matches := matchMachineLabel.FindStringSubmatch(strings.ToLower(l)); len(matches) >= 2 {
			ret := matches[1]
			return &ret
		}
	}
	return nil
}

func (j Job) HasLegacyMagicLabel() bool {

	for _, l := range j.Labels {
		if matchLegacyMagicLabel.MatchString(strings.ToLower(l)) {
			return true
		}
	}
	return false
}

// hasAllLabels returns the non-magic labels from `labels` not present on the job.
func (j Job) hasAllLabels(labels []string) []string {

	missingLabels := []string{}
	for _, label := range labels {
		if !IsMagicLabel(label) {
			if !j.hasLabel(label) {
				missingLabels = append(missingLabels, label)
			}
		}
	}
	return missingLabels
}

// splitTrimmed splits raw on sep, trims whitespace from each element, and drops the
// empties — the shared shape behind the comma/semicolon-separated env-list parsers.
func splitTrimmed(raw, sep string) []string {

	parts := []string{}
	for _, p := range strings.Split(raw, sep) {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return parts
}

// dedupePreserveOrder returns in with later duplicates removed, keeping the first
// occurrence of each value in its original position.
func dedupePreserveOrder(in []string) []string {

	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// ParseLabelGroups decodes the RUNNER_LABELS env value into the OR-of-ANDs
// shape: groups separated by ';', labels within a group by ','. Whitespace is
// trimmed per label; empty labels and empty groups are dropped.
func ParseLabelGroups(raw string) [][]string {

	groups := [][]string{}
	for _, rawGroup := range strings.Split(raw, ";") {
		if group := splitTrimmed(rawGroup, ","); len(group) > 0 {
			groups = append(groups, group)
		}
	}
	return groups
}

// ParseMachineTypeFallbacks decodes the RUNNER_MACHINE_TYPE_FALLBACKS env value (a
// comma-separated list of machine types) into an ordered slice. Whitespace is trimmed
// per entry and empties are dropped, so an empty/blank value yields an empty slice
// (legacy behavior: no family fallback).
func ParseMachineTypeFallbacks(raw string) []string {

	return splitTrimmed(raw, ",")
}

// FormatLabelGroups renders groups as `[a, b], [c, d]`, or `(none)` if empty.
func FormatLabelGroups(groups [][]string) string {

	if len(groups) == 0 {
		return "(none)"
	}
	rendered := make([]string, len(groups))
	for i, group := range groups {
		rendered[i] = "[" + strings.Join(group, ", ") + "]"
	}
	return strings.Join(rendered, ", ")
}

// gatingLabels returns the non-magic labels from group — the subset that
// actually participates in matching. Magic labels (e.g. gce-machine-*) are
// per-job overrides, not gating labels, so they're excluded from both the
// match check and the human-readable miss reason.
func gatingLabels(group []string) []string {

	filtered := make([]string, 0, len(group))
	for _, label := range group {
		if !IsMagicLabel(label) {
			filtered = append(filtered, label)
		}
	}
	return filtered
}

// HasAnyLabelGroup reports whether the job satisfies at least one label group
// (OR-of-ANDs). Magic labels in a group are ignored for matching, and groups
// containing only magic labels are filtered out entirely. On a miss, the
// second return is a human-readable reason suitable for log output.
func (j Job) HasAnyLabelGroup(groups [][]string) (bool, string) {

	if len(groups) == 0 {
		return false, "no label groups configured — rejecting all jobs"
	}
	matchable := make([][]string, 0, len(groups))
	for _, group := range groups {
		if gating := gatingLabels(group); len(gating) > 0 {
			matchable = append(matchable, gating)
		}
	}
	if len(matchable) == 0 {
		return false, "no label groups contain gating labels — gce-machine-* are per-job overrides, not gating labels"
	}
	if len(matchable) == 1 {
		missing := j.hasAllLabels(matchable[0])
		if len(missing) == 0 {
			return true, ""
		}
		return false, fmt.Sprintf("missing the label(s) %q", strings.Join(missing, ", "))
	}
	for _, group := range matchable {
		if len(j.hasAllLabels(group)) == 0 {
			return true, ""
		}
	}
	return false, "none of the label groups matched (required one of: " + FormatLabelGroups(matchable) + ")"
}

type Action string

const (
	QUEUED      Action = "queued"
	COMPLETED   Action = "completed"
	IN_PROGRESS Action = "in_progress"
	WAITING     Action = "waiting"
)

type State string

const (
	// running
	PROVISIONING State = "PROVISIONING" // resources are allocated for the VM. The VM is not running yet.
	STAGING      State = "STAGING"      // resources are acquired, and the VM is preparing for first boot.
	RUNNING      State = "RUNNING"      // the VM is booting up or running.
	// stopped
	STOPPING   State = "STOPPING"   // the VM is being stopped. You requested a stop, or a failure occurred. This is a temporary status after which the VM enters the TERMINATED status.
	SUSPENDING State = "SUSPENDING" // the VM is in the process of being suspended. You suspended the VM.
	SUSPENDED  State = "SUSPENDED"  // the VM is in a suspended state. You can resume the VM or delete it.
	TERMINATED State = "TERMINATED" // the VM is stopped. You stopped the VM, or the VM encountered a failure. You can restart or delete the VM.
	// should result in running state
	REPAIRING State = "REPAIRING" // the VM is being repaired. Repairing occurs when the VM encounters an internal error or the underlying machine is unavailable due to maintenance. During this time, the VM is unusable. You are not billed when a VM is in repair. VMs are not covered by the Service level agreement (SLA) while they are in repair. If repair succeeds, the VM returns to one of the above states.
	Unknown   State = "unknown"
)

// isStopped reports whether a VM in this state is stopped (and therefore safe for
// the orphan sweep to reclaim) - never a RUNNING/PROVISIONING VM that may be
// executing a job.
func (s State) isStopped() bool {

	return s == STOPPING || s == SUSPENDING || s == SUSPENDED || s == TERMINATED
}

type InstanceClient struct {
	*compute.InstancesClient
}

func createCallbackUrl(ctx *gin.Context, path string, srcQueryName string, srcQueryValue string) string {

	return "https://" + ctx.Request.Host + path + "?" + srcQueryName + "=" + url.QueryEscape(srcQueryValue)
}

func newComputeClient(ctx context.Context) *InstanceClient {

	if client, err := compute.NewInstancesRESTClient(ctx); err != nil {
		panic(err)
	} else {
		return &InstanceClient{client}
	}
}

func newTaskClient(ctx context.Context) *cloudtasks.Client {

	if client, err := cloudtasks.NewClient(ctx); err != nil {
		panic(err)
	} else {
		return client
	}
}

func newSecretAccessClient(ctx context.Context) *secretmanager.Client {

	if client, err := secretmanager.NewClient(ctx); err != nil {
		panic(err)
	} else {
		return client
	}
}

var letterRunes = []rune("abcdefghijklmnopqrstuvwxyz")

func RandStringRunes(n int) string {

	b := make([]rune, n)
	for i := range b {
		b[i] = letterRunes[rand.Intn(len(letterRunes))]
	}
	return string(b)
}

func CalcSigHex(secret []byte, data []byte) string {

	sig := hmac.New(sha256.New, secret)
	sig.Write(data)
	return hex.EncodeToString(sig.Sum(nil))
}

// PickRandomZone returns the deterministic hash-picked zone for the seed (the first
// zone OrderedZones would try). Panics if no zones are configured; all production
// paths use OrderedZones, which is empty-safe.
func (s *Autoscaler) PickRandomZone(seed string) string {

	return s.OrderedZones(seed)[0]
}

// OrderedZones returns every configured zone exactly once, rotated so the first
// element is the deterministic hash-picked zone for the seed. Used to try VM
// creation across zones (capacity fallback) and to locate a VM for deletion
// without assuming which zone it actually landed in.
func (s *Autoscaler) OrderedZones(seed string) []string {

	n := len(s.conf.Zones)
	if n == 0 {
		return []string{}
	}
	hash := sha256.Sum256([]byte(seed))
	start := int(binary.BigEndian.Uint64(hash[:8]) % uint64(n))
	ordered := make([]string, 0, n)
	for i := 0; i < n; i++ {
		ordered = append(ordered, s.conf.Zones[(start+i)%n])
	}
	return ordered
}

// InstanceName builds the deterministic runner/instance name for a job. Deriving
// it from the (globally unique) job id makes create-vm callback retries idempotent:
// a retry targets the same instance name, so a duplicate Insert is detected as
// AlreadyExists instead of spawning a second VM.
func InstanceName(prefix string, jobId int64) string {

	return fmt.Sprintf("%s-%d", prefix, jobId)
}

// IsOwnedRunnerName reports whether name has the "<prefix>-..." shape that
// InstanceName produces, i.e. it looks like a runner VM this autoscaler created.
// The delete-vm callback uses it to guard deletion of the webhook-supplied
// runner_name. A prefix match (rather than the exact per-job name) is required
// because GitHub dispatches by label, not job id, so a VM created for one job
// routinely runs another and reports a different job's id in its name; matching
// only the exact per-job name would skip the delete and leak those VMs. It is
// safe because single-use JIT runners have already exited by the completed
// webhook, so deleting by name cannot kill an active job. Empty (never-assigned)
// and foreign names are rejected.
func IsOwnedRunnerName(prefix string, name string) bool {

	return name != "" && strings.HasPrefix(name, prefix+"-")
}

// CallbackTaskName builds the Cloud Tasks task resource name for a callback,
// namespaced by kind so create and delete callbacks for the same job never collide.
func CallbackTaskName(queue string, kind string, jobId int64, retryCount int) string {

	return fmt.Sprintf("%s/tasks/%s-%d-%d", queue, kind, jobId, retryCount)
}

// IsCapacityError reports whether err is a (retryable) capacity/quota error, i.e.
// the request can be retried in another zone or with on-demand provisioning.
func IsCapacityError(err error) bool {

	if err == nil {
		return false
	}
	msg := strings.ToUpper(err.Error())
	for _, needle := range []string{
		// covers ZONE_RESOURCE_POOL_EXHAUSTED, RESOURCE_POOL_EXHAUSTED,
		// RESOURCE_EXHAUSTED and the gRPC "ResourceExhausted" form
		"EXHAUSTED",
		"QUOTA_EXCEEDED",
		"QUOTA EXCEEDED",
		"DOES NOT HAVE ENOUGH RESOURCES",
		"STOCKOUT",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// IsRateLimitError reports whether err is a per-minute API rate-limit (throttle), as
// opposed to a resource/capacity shortage. These must be handled differently: a
// capacity error means "this family/zone is out, try another" (family fallback), but a
// rate-limit means "we're issuing Compute writes too fast" — cycling more families just
// issues MORE writes and deepens the throttle. On a rate-limit the caller should stop
// and let Cloud Tasks back off and retry the single create. Matched narrowly so genuine
// resource quotas (e.g. "Quota 'N4_CPUS' exceeded") stay capacity errors that DO fall
// back across families. Checked before IsCapacityError because the rate-limit 403 text
// also contains "Quota exceeded".
func IsRateLimitError(err error) bool {

	if err == nil {
		return false
	}
	// errors.As (not a direct type assertion) so a wrapped *apierror.APIError is still
	// matched - otherwise a wrapped 429 would slip through to family cycling.
	var apiErr *apierror.APIError
	if errors.As(err, &apiErr) && apiErr.HTTPCode() == 429 {
		return true
	}
	msg := strings.ToUpper(err.Error())
	for _, needle := range []string{
		"PER MINUTE", // compute's "Write/Read requests per minute per region" rate quotas
		"RATE_LIMIT_EXCEEDED",
		"RATELIMITEXCEEDED",
		"RATE LIMIT EXCEEDED",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// IsAlreadyExists reports whether err indicates the resource already exists (HTTP
// 409 / gRPC AlreadyExists), which create-vm treats as idempotent success.
func IsAlreadyExists(err error) bool {

	if err == nil {
		return false
	}
	var apiErr *apierror.APIError
	if errors.As(err, &apiErr) && apiErr.HTTPCode() == 409 {
		return true
	}
	msg := strings.ToUpper(err.Error())
	return strings.Contains(msg, "ALREADYEXISTS") || strings.Contains(msg, "ALREADY EXISTS")
}

// IsNotFound reports whether err indicates the resource was not found (HTTP 404),
// which delete treats as already-gone.
func IsNotFound(err error) bool {

	if err == nil {
		return false
	}
	var apiErr *apierror.APIError
	if errors.As(err, &apiErr) && apiErr.HTTPCode() == 404 {
		return true
	}
	msg := strings.ToUpper(err.Error())
	return strings.Contains(msg, "NOTFOUND") || strings.Contains(msg, "NOT FOUND")
}

// opContext returns a context for long-running GCP operations (VM create/delete)
// that is decoupled from the inbound HTTP request context. This prevents a Cloud
// Run request-deadline or client cancellation from aborting an in-flight Insert
// (which previously caused a retry to spawn a duplicate VM).
func (s *Autoscaler) opContext() (context.Context, context.CancelFunc) {

	timeout := s.conf.TaskTimeout
	if timeout <= 0 {
		timeout = 180
	}
	return context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
}

// maxTaskRPCDeadline bounds how far in the future the gRPC request deadline sent to
// the Cloud Tasks API may be. Cloud Tasks rejects any request whose deadline is more
// than 30s in the future ("The deadline cannot be more than 30s in the future"), so a
// caller that passes a long-lived context - notably the recreate path, which enqueues
// on the 180s opContext - would otherwise have every CreateTask fail with
// InvalidArgument, silently dropping the only recreate signal for a job whose VM died
// before accepting it. 25s stays clear of the 30s cap while leaving room for the
// in-call AlreadyExists/GetTask retries to complete.
const maxTaskRPCDeadline = 25 * time.Second

// boundTaskRPCContext caps ctx so the deadline propagated to Cloud Tasks RPCs is never
// more than maxTaskRPCDeadline in the future. A parent with an earlier deadline keeps
// it (we only ever shorten); a deadline-less parent gains the cap.
func boundTaskRPCContext(ctx context.Context) (context.Context, context.CancelFunc) {

	return context.WithTimeout(ctx, maxTaskRPCDeadline)
}

// returns http body, "src" query, error
func (s *Autoscaler) verifySignature(ctx *gin.Context) ([]byte, Source, error) {
	signature := ctx.GetHeader(SHA_HEADER)
	source, ok := s.conf.RegisteredSources[ctx.Query(s.conf.SourceQueryParam)]
	if !ok || !strings.HasPrefix(signature, SHA_PREFIX) || len(signature) != 71 {
		return nil, Source{}, ctx.AbortWithError(http.StatusUnauthorized, fmt.Errorf("unauthorized"))
	}
	if _, err := hex.DecodeString(signature[7:]); err != nil {
		return nil, Source{}, ctx.AbortWithError(http.StatusUnauthorized, fmt.Errorf("unauthorized"))
	}
	data, err := s.readBody(ctx)
	if err != nil {
		return nil, Source{}, err
	}
	expected := CalcSigHex([]byte(source.Secret), data)
	if !hmac.Equal([]byte(expected), []byte(signature[7:])) {
		return nil, Source{}, ctx.AbortWithError(http.StatusUnauthorized, fmt.Errorf("unauthorized"))
	}
	return data, source, nil
}

/*
func (s *Autoscaler) GetInstanceState(ctx context.Context, instanceName string) (State, error) {

	client, closeClient := s.compute(ctx)
	defer closeClient()
	if res, err := client.Get(ctx, &computepb.GetInstanceRequest{
		Project:  s.conf.ProjectId,
		Zone:     s.conf.Zone,
		Instance: instanceName,
	}); err != nil {
		log.Errorf("Could not get status for instance: %s - %s", instanceName, err.Error())
		return Unknown, err
	} else if res.Status == nil {
		log.Errorf("Could not read status for instance: %s", instanceName)
		return Unknown, fmt.Errorf("instance status is unknown")
	} else {
		return (State)(*res.Status), nil
	}
}

// blocking until instance started or failed to start
func (s *Autoscaler) StartInstance(ctx context.Context, instanceName string) error {

	if s.conf.Simulate {
		log.Infof("(SIMULATE) About to start instance: %s", instanceName)
		time.Sleep(1 * time.Minute)
		log.Infof("(SIMULATE) Started instance: %s", instanceName)
	} else {
		log.Infof("About to start instance: %s", instanceName)
		client, closeClient := s.compute(ctx)
		defer closeClient()
		if res, err := client.Start(ctx, &computepb.StartInstanceRequest{
			Project:  s.conf.ProjectId,
			Zone:     s.conf.Zone,
			Instance: instanceName,
		}); err != nil {
			log.Errorf("Could not start instance: %s - %s", instanceName, err.Error())
			return err
		} else {
			if err := res.Wait(ctx); err != nil {
				log.Errorf("Failed to wait for instance to start: %s", err.Error())
				return err
			} else {
				log.Infof("Started instance: %s", instanceName)
			}
		}
	}
	return nil
}

// blocking until instance stopped or failed to stop
func (s *Autoscaler) StopInstance(ctx context.Context, instanceName string) error {

	log.Debugf("About to stop instance: %s", instanceName)
	client, closeClient := s.compute(ctx)
	defer closeClient()
	if res, err := client.Stop(ctx, &computepb.StopInstanceRequest{
		Project:  s.conf.ProjectId,
		Zone:     s.conf.Zone,
		Instance: instanceName,
	}); err != nil {
		log.Errorf("Could not stop instance: %s - %s", instanceName, err.Error())
		return err
	} else {
		if err := res.Wait(ctx); err != nil {
			log.Errorf("Failed to wait for instance to stop: %s", err.Error())
			return err
		} else {
			log.Infof("Stopped instance: %s", instanceName)
		}
	}
	return nil
}
*/

// realDeleteInZone deletes the instance in one specific zone using the given
// client. It returns whether the instance was found in this zone (the delete was
// accepted) and any error. A 404 means "not in this zone" (found=false, err=nil);
// a delete that is accepted but whose wait fails returns found=true with the error,
// so callers know the instance WAS here and must not fall through to a false
// success (which would leak the VM).
func (s *Autoscaler) realDeleteInZone(ctx context.Context, client *InstanceClient, instanceName string, zone string) (bool, error) {

	res, err := client.Delete(ctx, &computepb.DeleteInstanceRequest{
		Project:  s.conf.ProjectId,
		Zone:     zone,
		Instance: instanceName,
	})
	if err != nil {
		if IsNotFound(err) {
			return false, nil // not in this zone
		}
		return false, err // unknown - let the caller try other zones
	}
	if err := awaitDeletion(ctx, func(ctx context.Context) error { return res.Wait(ctx) }); err != nil {
		return true, err // was here, but deletion/confirmation failed
	}
	return true, nil
}

// awaitDeletion waits for a delete operation. A not-found result means the
// instance finished removing itself first, which is the outcome the caller
// wanted, so it counts as success instead of failing the sweep.
func awaitDeletion(ctx context.Context, wait func(context.Context) error) error {
	err := wait(ctx)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// blocking until the instance is deleted or the deletion fails.
//
// The instance may live in any configured zone (VM creation falls back across
// zones on capacity errors), so we don't assume the hash-picked zone. We try the
// zones in order, treating a 404 as "not in this zone" and moving on; a successful
// delete in any zone wins. If the instance is found in no zone we treat it as
// already gone (idempotent).
func (s *Autoscaler) DeleteInstance(ctx context.Context, instanceName string) error {

	if s.conf.Simulate {
		log.Debugf("(SIMULATE) About to delete instance %s", instanceName)
		time.Sleep(30 * time.Second)
		log.Infof("(SIMULATE) Deleted instance %s", instanceName)
		return nil
	}

	deleteInZone := s.deleteInZoneFn
	if deleteInZone == nil {
		client, closeClient := s.compute(ctx)
		defer closeClient()
		deleteInZone = func(ctx context.Context, name string, zone string) (bool, error) {
			return s.realDeleteInZone(ctx, client, name, zone)
		}
	}

	var lastErr error
	for _, zone := range s.OrderedZones(instanceName) {
		log.Debugf("About to delete instance %s (%s)", instanceName, zone)
		found, err := deleteInZone(ctx, instanceName, zone)
		if err != nil {
			log.Errorf("Could not delete instance %s (%s): %s", instanceName, zone, err.Error())
			if found {
				// The instance was in this zone but deletion failed - authoritative,
				// surface the error instead of acking the task and leaking the VM.
				return err
			}
			lastErr = err
			continue
		}
		if found {
			log.Infof("Deleted instance %s (%s)", instanceName, zone)
			return nil
		}
		// not in this zone - try the next one
	}

	if lastErr != nil {
		return lastErr
	}
	// We ignore the "not found in any zone" case because the instance may no longer
	// exist, as it may have been terminated prematurely.
	log.Infof("Instance %s already gone (not found in any configured zone)", instanceName)
	return nil
}

// instanceState returns whether an instance with the given name exists in any
// configured zone and, if so, its current state. Used by create-vm to decide
// whether an existing same-named VM is a live runner (idempotent skip) or a
// stopped leftover that must be replaced (see decideCreate).
func (s *Autoscaler) instanceState(ctx context.Context, instanceName string) (bool, State, error) {

	if s.conf.Simulate {
		return false, Unknown, nil
	}
	client, closeClient := s.compute(ctx)
	defer closeClient()
	for _, zone := range s.OrderedZones(instanceName) {
		if inst, err := client.Get(ctx, &computepb.GetInstanceRequest{
			Project:  s.conf.ProjectId,
			Zone:     zone,
			Instance: instanceName,
		}); err == nil {
			return true, State(inst.GetStatus()), nil
		} else if !IsNotFound(err) {
			return false, Unknown, err
		}
	}
	return false, Unknown, nil
}

type createDecision int

const (
	createProceed createDecision = iota // no existing VM - create it
	createSkip                          // a live VM already exists - idempotent success
	createReplace                       // a stopped leftover exists - delete it, then create
)

// decideCreate decides what create-vm should do given whether a same-named instance
// exists and its state. A stopped/terminated leftover (e.g. a runner that shut
// itself down without ever taking a job) must be replaced rather than treated as
// success, otherwise the queued job is stranded. A live VM (running or coming up)
// is left alone so we never duplicate or disturb a runner that may take the job.
func decideCreate(found bool, state State) createDecision {

	if !found {
		return createProceed
	}
	if state.isStopped() {
		return createReplace
	}
	return createSkip
}

// creationAttempt is a single (template, zone, provisioning model, machine type) tuple
// to try. machineType is "" when the template's own machine_type should be used.
type creationAttempt struct {
	template          string
	zone              string
	provisioningModel string // "spot" or "standard"
	machineType       string // "" => the template's default machine_type
}

// standardFallbackFamilies bounds how many configured machine types are retried on the
// on-demand (STANDARD) template after the SPOT family sweep. Keeping it small keeps the
// worst-case attempt count inside the Cloud Tasks dispatch deadline (see the deadline
// budget in TestCreationPlanFamilyFallbackBoundsAttemptCount / autoscaler_timeout).
const standardFallbackFamilies = 2

// creationPlan returns the ordered list of creation attempts.
//
//   - With a magic-label machine type (override != nil) OR no MachineTypeFallbacks
//     configured, it returns the legacy shape: the primary template across EVERY zone,
//     then (when the primary is SPOT) the on-demand template across every zone. A magic
//     label stamps that exact type on every attempt; otherwise machineType stays "".
//   - With a fallback list and no magic label, it returns the family-fallback shape (see
//     familyFallbackPlan): one attempt per machine type on the SPOT template (rotating
//     zones), then the top few on-demand.
//
// benched zones (from the connectivity breaker) are rotated to the end of the zone
// order so every plan shape tries a healthy zone first. spotBenched zones (from the
// preemption breaker) are rotated to the end for SPOT attempts only, ahead of the
// connectivity-benched zones: a preempted zone loses some jobs, a disconnected one
// loses all of them, and on-demand VMs are never preempted. nil means none.
//
// Pure (no I/O) so the ordering is testable.
func (s *Autoscaler) creationPlan(instanceName string, override *string, benched map[string]bool, spotBenched map[string]bool) []creationAttempt {

	standardZones := s.orderedZonesByTier(instanceName, benched)
	if len(standardZones) == 0 {
		return []creationAttempt{}
	}
	spotZones := s.orderedZonesByTier(instanceName, spotBenched, benched)

	primaryModel := "standard"
	primaryZones := standardZones
	if s.conf.FallbackInstanceTemplate != "" {
		// A fallback template only exists when the primary is preemptible/SPOT.
		primaryModel = "spot"
		primaryZones = spotZones
	}

	// Family fallback applies only to the default pool (no magic-label override) and
	// only when a fallback list is configured. Its walk assigns zones round-robin by
	// attempt index, so with more families than healthy zones a benched-last order
	// would still land a family on a benched zone mid-incident; the walk therefore
	// rotates over the best zones only (all zones when none or all are benched).
	if override == nil && len(s.conf.MachineTypeFallbacks) > 0 {
		primaryBest := preferredZones(standardZones, benched)
		if primaryModel == "spot" {
			primaryBest = preferredZones(spotZones, spotBenched, benched)
		}
		return s.familyFallbackPlan(primaryBest, preferredZones(standardZones, benched), primaryModel)
	}

	machineType := ""
	if override != nil {
		machineType = *override
	}
	return s.legacyPlan(primaryZones, standardZones, primaryModel, machineType)
}

// legacyPlan is the original template×zone sweep: the primary template across every
// zone, then (when the primary is SPOT) the on-demand template across every zone. Every
// attempt carries the given machineType ("" = template default).
func (s *Autoscaler) legacyPlan(primaryZones []string, fallbackZones []string, primaryModel string, machineType string) []creationAttempt {

	type tmpl struct {
		template, model string
		zones           []string
	}
	templates := []tmpl{{s.conf.InstanceTemplate, primaryModel, primaryZones}}
	if s.conf.FallbackInstanceTemplate != "" {
		templates = append(templates, tmpl{s.conf.FallbackInstanceTemplate, "standard", fallbackZones})
	}

	plan := make([]creationAttempt, 0, len(templates)*len(primaryZones))
	for _, t := range templates {
		for _, zone := range t.zones {
			plan = append(plan, creationAttempt{template: t.template, zone: zone, provisioningModel: t.model, machineType: machineType})
		}
	}
	return plan
}

// familyFallbackPlan tries each configured machine type once on the primary template,
// rotating zones for incidental zone diversity, then (when the primary is SPOT) retries
// the first standardFallbackFamilies types on the on-demand template as a last-resort
// backstop. One attempt per family — rather than family×zone — is deliberate: capacity
// for a family tends to be correlated across a region's zones but uncorrelated across
// families, so rotating families is far more valuable than rotating zones, and it bounds
// the attempt count to fit the create deadline.
func (s *Autoscaler) familyFallbackPlan(primaryZones []string, fallbackZones []string, primaryModel string) []creationAttempt {

	// De-duplicate (preserving order) so a repeated family can't waste a creation
	// attempt or let the capped STANDARD pass spend both slots on the same type and
	// skip a later distinct fallback - the plan is genuinely one-attempt-per-family.
	fams := dedupePreserveOrder(s.conf.MachineTypeFallbacks)
	plan := make([]creationAttempt, 0, len(fams)+standardFallbackFamilies)

	for i, fam := range fams {
		plan = append(plan, creationAttempt{
			template:          s.conf.InstanceTemplate,
			zone:              primaryZones[i%len(primaryZones)],
			provisioningModel: primaryModel,
			machineType:       fam,
		})
	}

	if s.conf.FallbackInstanceTemplate != "" {
		n := standardFallbackFamilies
		if n > len(fams) {
			n = len(fams)
		}
		for i := 0; i < n; i++ {
			plan = append(plan, creationAttempt{
				template:          s.conf.FallbackInstanceTemplate,
				zone:              fallbackZones[i%len(fallbackZones)],
				provisioningModel: "standard",
				machineType:       fams[i],
			})
		}
	}
	return plan
}

// tryInsertInstance attempts a single Insert+Wait for one creation attempt. The machine
// type comes from the attempt ("" => the source template's default machine_type).
func (s *Autoscaler) tryInsertInstance(ctx context.Context, client *InstanceClient, attempt creationAttempt, instanceName string, metadata []*computepb.Items) error {

	var machine *string
	if attempt.machineType != "" {
		machine = proto.String(fmt.Sprintf("zones/%s/machineTypes/%s", attempt.zone, attempt.machineType))
	}
	res, err := client.Insert(ctx, &computepb.InsertInstanceRequest{
		Project: s.conf.ProjectId,
		Zone:    attempt.zone,
		InstanceResource: &computepb.Instance{
			Name:        proto.String(instanceName),
			MachineType: machine,
			Metadata: &computepb.Metadata{
				Items: metadata,
			},
		},
		SourceInstanceTemplate: proto.String(attempt.template),
		RequestId:              proto.String(insertRequestID(instanceName, attempt)),
	})
	if err != nil {
		return err
	}
	return res.Wait(ctx)
}

// blocking until instance started or failed to start.
//
// Creation is hardened against capacity stockouts: we try every configured zone
// (capacity errors fall through to the next zone) and, if the primary template is
// SPOT and every zone is exhausted, we retry the whole sweep with the on-demand
// (STANDARD) template (see creationPlan for the ordering guarantee). A duplicate
// Insert (same deterministic name) is treated as idempotent success. The
// provisioning model that actually succeeded is logged so a log-based metric can
// track the spot-vs-standard split.
func (s *Autoscaler) CreateInstanceFromTemplate(ctx context.Context, instanceName string, machineType *string, metadata ...*computepb.Items) error {

	if s.conf.Simulate {
		log.Debugf("(SIMULATE) About to create instance %s from template", instanceName)
		time.Sleep(1 * time.Minute)
		log.Infof("(SIMULATE) Created instance from template: %s", instanceName)
		return nil
	}

	// The breaker query is bounded and fails open, so it can sit on the create path
	// (the service scales to zero; there is no other place for it to run).
	plan := s.creationPlan(instanceName, machineType, s.benchedZonesCached(ctx), s.preemptionBenchedCached(ctx))
	if len(plan) == 0 {
		// No attempt would run (no zones configured) - surface it instead of
		// silently reporting success.
		return fmt.Errorf("no zones configured - could not create instance %s", instanceName)
	}

	// tryInsert is a seam: tests inject a fake; in production we build one compute
	// client and reuse it across every attempt. The machine type now travels on each
	// attempt, so the closure no longer needs a separate parameter.
	tryInsert := s.tryInsertFn
	if tryInsert == nil {
		client, closeClient := s.compute(ctx)
		defer closeClient()
		tryInsert = func(ctx context.Context, attempt creationAttempt, name string, md []*computepb.Items) error {
			return s.tryInsertInstance(ctx, client, attempt, name, md)
		}
	}

	var lastErr error
	for _, attempt := range plan {
		log.Debugf("About to create instance %s (%s, %s) from %s template", instanceName, attempt.zone, attempt.machineType, attempt.provisioningModel)
		err := tryInsert(ctx, attempt, instanceName, metadata)
		if err == nil {
			log.WithFields(log.Fields{
				"instance":           instanceName,
				"zone":               attempt.zone,
				"provisioning_model": attempt.provisioningModel,
				"machine_type":       attempt.machineType,
			}).Infof("Created instance %s (%s) as %s", instanceName, attempt.zone, attempt.provisioningModel)
			return nil
		}
		if IsAlreadyExists(err) {
			// A previous (possibly cancelled) attempt already created this VM.
			log.Infof("Instance %s already exists - treating create as idempotent success", instanceName)
			return nil
		}
		if IsRateLimitError(err) {
			// A per-minute Compute write-rate throttle: cycling more families would
			// only issue more Insert writes and deepen the throttle. Stop and return so
			// Cloud Tasks backs off and retries this single create when the rate budget
			// refreshes (rather than turning a transient throttle into a hung job).
			log.Warnf("Rate limited creating instance %s (%s, %s, %s): %s - returning for Cloud Tasks backoff (not cycling families)", instanceName, attempt.zone, attempt.machineType, attempt.provisioningModel, err.Error())
			return err
		}
		if IsCapacityError(err) {
			log.Warnf("Capacity error creating instance %s (%s, %s, %s): %s - trying next zone/model", instanceName, attempt.zone, attempt.machineType, attempt.provisioningModel, err.Error())
			lastErr = err
			continue
		}
		// Non-retryable error (bad template, permission, invalid machine type, ...).
		log.Errorf("Could not create instance %s (%s, %s) from %s template: %s", instanceName, attempt.zone, attempt.machineType, attempt.provisioningModel, err.Error())
		return err
	}

	log.Errorf("Exhausted all zones/provisioning models creating instance %s: %v", instanceName, lastErr)
	return lastErr
}

// sweepOrphans deletes runner VMs that are stopped/terminated (e.g. a runner that
// shut itself down without ever picking up a job, which produces no completed
// webhook and would otherwise linger). Best-effort: errors are logged, not returned.
func (s *Autoscaler) sweepOrphans(ctx context.Context) error {

	if s.conf.Simulate {
		return nil
	}
	client, closeClient := s.compute(ctx)
	defer closeClient()

	deleted := 0
	var failures []error
	for _, zone := range s.conf.Zones {
		it := client.List(ctx, &computepb.ListInstancesRequest{
			Project: s.conf.ProjectId,
			Zone:    zone,
			Filter:  proto.String(fmt.Sprintf("name eq ^%s-.*", s.conf.RunnerPrefix)),
		})
		for {
			if deleted >= maxSweepDeletes {
				return errors.Join(failures...)
			}
			instance, err := it.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				failures = append(failures, err)
				log.Warnf("Orphan sweep: could not list instances in %s: %s", zone, err.Error())
				break
			}
			status := instance.GetStatus()
			// Only reclaim instances that are stopped - never a RUNNING/PROVISIONING
			// VM that may be executing (or about to execute) a job. max_run_duration
			// remains the backstop for runaway RUNNING VMs.
			if State(status).isStopped() {
				name := instance.GetName()
				log.Infof("Orphan sweep: reclaiming stopped runner VM %s (%s, status %s)", name, zone, status)
				// Delete in the zone we just listed it from, reusing this client.
				if _, err := s.realDeleteInZone(ctx, client, name, zone); err != nil {
					failures = append(failures, err)
					log.Warnf("Orphan sweep: failed to delete %s: %s", name, err.Error())
				} else {
					deleted++
					if s.store != nil {
						if err := s.store.ReleaseRunner(ctx, name); err != nil {
							failures = append(failures, err)
						}
					}
				}
			}
		}
	}
	return errors.Join(failures...)
}

// maybeSweepOrphans runs sweepOrphans at most once per sweepInterval. It is called
// opportunistically from the create/delete callbacks so cleanup happens without any
// always-on scheduler, while keeping the hot path cheap.
func (s *Autoscaler) maybeSweepOrphans() {

	s.sweepMu.Lock()
	if !s.lastSweep.IsZero() && time.Since(s.lastSweep) < sweepInterval {
		s.sweepMu.Unlock()
		return
	}
	s.lastSweep = time.Now()
	s.sweepMu.Unlock()

	ctx, cancel := s.opContext()
	defer cancel()
	s.sweepOrphans(ctx)
}

func (s *Autoscaler) readPat(ctx context.Context) (string, error) {

	log.Debugf("About to read PAT from secret version: %s", s.conf.SecretVersion)
	secretAccessClient, closeClient := s.secrets(ctx)
	defer closeClient()
	if secretResult, err := secretAccessClient.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{
		Name: s.conf.SecretVersion,
	}); err != nil {
		log.Errorf("Could not access GitHub PAT secret version %s: %s", s.conf.SecretVersion, err.Error())
		return "", fmt.Errorf("missing GitHub PAT")
	} else {
		if pat := string(secretResult.Payload.Data); len(pat) == 0 {
			log.Errorf("The GitHub PAT secret is empty")
			return "", fmt.Errorf("empty GitHub PAT")
		} else {
			return pat, nil
		}
	}
}

// ErrRunnerNameConflict is returned by GenerateRunnerJitConfig when GitHub rejects the
// registration with 409 because a runner with the same (deterministic) name already
// exists. The create path recovers by deleting the stale registration and retrying.
var ErrRunnerNameConflict = errors.New("runner name already registered with GitHub")

// githubAuthHeaders sets the standard GitHub REST headers used by the runner API calls.
func githubAuthHeaders(req *http.Request, pat string) {

	req.Header.Add("Accept", "application/vnd.github+json")
	req.Header.Add("Authorization", "Bearer "+pat)
	req.Header.Add("X-GitHub-Api-Version", GITHUB_API_VERSION)
	req.Header.Add("User-Agent", "github-runner-autoscaler")
}

// runnersBaseFromJitURL turns a ".../actions/runners/generate-jitconfig" endpoint into the
// ".../actions/runners" collection URL used to list and delete runner registrations.
func runnersBaseFromJitURL(jitURL string) string {

	return strings.TrimSuffix(jitURL, "/generate-jitconfig")
}

// runnerIsDeletable reports whether a GitHub runner registration is safe to delete during
// 409 recovery: only an explicitly OFFLINE, not-busy runner (a stale phantom whose VM never
// came up). Fail closed - an online, busy, or unknown/empty status is NOT deletable, since
// it may be a live runner mid-job or a fresh registration from a concurrent create whose VM
// isn't visible yet, and deleting it could strand a live runner.
func runnerIsDeletable(status string, busy bool) bool {

	return status == "offline" && !busy
}

// deleteRunnerByName removes a self-hosted runner registration by name (the deterministic
// runner-<jobId>). It is used to clear a stale/orphan registration - one whose VM never
// materialized - so a retried create can re-register the name. It only deletes an offline,
// not-busy registration (see runnerIsDeletable) and refuses to touch an active one.
// Best-effort and idempotent: a runner that is already gone is treated as success.
func (s *Autoscaler) deleteRunnerByName(ctx context.Context, jitURL string, name string) error {

	pat, err := s.readPat(ctx)
	if err != nil {
		return err
	}
	base := runnersBaseFromJitURL(jitURL)

	// Find the runner id by name.
	listReq, err := http.NewRequestWithContext(ctx, "GET", base+"?name="+url.QueryEscape(name), nil)
	if err != nil {
		return fmt.Errorf("could not build list-runners request: %w", err)
	}
	githubAuthHeaders(listReq, pat)
	listResp, err := s.http().Do(listReq)
	if err != nil {
		return fmt.Errorf("list runners request failed: %w", err)
	}
	defer listResp.Body.Close()
	if listResp.StatusCode != 200 {
		return fmt.Errorf("list runners unexpected status: %s", listResp.Status)
	}
	body, err := io.ReadAll(listResp.Body)
	if err != nil {
		return fmt.Errorf("could not read runners list: %w", err)
	}
	var payload struct {
		Runners []struct {
			Id     int64  `json:"id"`
			Name   string `json:"name"`
			Status string `json:"status"`
			Busy   bool   `json:"busy"`
		} `json:"runners"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("could not parse runners list: %w", err)
	}
	var id int64
	for _, r := range payload.Runners {
		if r.Name == name {
			// Never delete an active registration - it may be a live runner mid-job or a
			// fresh registration from a concurrent create whose VM isn't visible yet.
			// Refuse so the caller backs off (Cloud Tasks retries) rather than stranding it.
			if !runnerIsDeletable(r.Status, r.Busy) {
				return fmt.Errorf("runner %s is active (status=%q busy=%v) - refusing to delete", name, r.Status, r.Busy)
			}
			id = r.Id
			break
		}
	}
	if id == 0 {
		// Already gone (or never existed) - nothing to delete.
		return nil
	}

	// Delete it.
	delReq, err := http.NewRequestWithContext(ctx, "DELETE", fmt.Sprintf("%s/%d", base, id), nil)
	if err != nil {
		return fmt.Errorf("could not build delete-runner request: %w", err)
	}
	githubAuthHeaders(delReq, pat)
	delResp, err := s.http().Do(delReq)
	if err != nil {
		return fmt.Errorf("delete runner request failed: %w", err)
	}
	defer delResp.Body.Close()
	if delResp.StatusCode != 204 && delResp.StatusCode != 404 {
		return fmt.Errorf("delete runner unexpected status: %s", delResp.Status)
	}
	log.Infof("Deleted stale GitHub runner registration %s (id %d)", name, id)
	return nil
}

// A jit-config needs: RunnerName, RunnerGroupId, Labels, WorkFolder
func (s *Autoscaler) GenerateRunnerJitConfig(ctx context.Context, url string, runnerName string, runnerGroupId int64, labels []string) (string, error) {

	log.Debugf("About to request GitHub runner %s jit config from %s (runner group %d) using PAT from secret version: %s", runnerName, url, runnerGroupId, s.conf.SecretVersion)
	if pat, err := s.readPat(ctx); err != nil {
		return "", err
	} else {
		reqPayload := map[string]any{}
		reqPayload["name"] = runnerName
		reqPayload["runner_group_id"] = runnerGroupId
		reqPayload["labels"] = labels
		reqPayload["work_folder"] = "_work"
		data, _ := json.Marshal(reqPayload)
		if req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(data)); err != nil {
			log.Errorf("Could not create GitHub runner jit-config request")
			return "", fmt.Errorf("failed jit-config request")
		} else {
			req.Header.Add("Accept", "application/vnd.github+json")
			req.Header.Add("Authorization", fmt.Sprintf("Bearer %s", pat))
			req.Header.Add("X-GitHub-Api-Version", GITHUB_API_VERSION)
			req.Header.Add("User-Agent", "github-runner-autoscaler")
			if resp, err := s.http().Do(req); err != nil {
				log.Errorf("GitHub runner jit-config request failed: %s", err.Error())
				return "", fmt.Errorf("failed jit-config response")
			} else if resp.StatusCode == 409 {
				// A runner with this (deterministic) name is already registered - a stale
				// registration from a prior create whose VM never materialized. Surface a
				// typed error so the caller can delete the orphan and retry, rather than
				// stranding the job behind a phantom runner.
				log.Warnf("GitHub runner jit-config conflict (409) for %s: runner name already registered", runnerName)
				defer resp.Body.Close()
				return "", ErrRunnerNameConflict
			} else if resp.StatusCode != 201 {
				log.Errorf("GitHub runner jit-config request unsuccessful: %s", resp.Status)
				defer resp.Body.Close()
				return "", s.githubFailure(ctx, url, resp)
			} else {
				defer resp.Body.Close()
				body, _ := io.ReadAll(resp.Body)
				payload := map[string]any{}
				if err := json.Unmarshal(body, &payload); err != nil {
					log.Errorf("GitHub runner jit-config response missing: %s", err.Error())
					return "", fmt.Errorf("failed jit-config response")
				} else if jitConfig, ok := payload["encoded_jit_config"].(string); ok && len(jitConfig) > 0 {
					if s.store != nil {
						if runner, ok := payload["runner"].(map[string]any); ok {
							if id, ok := runner["id"].(float64); ok && id > 0 {
								if err := s.store.RememberRunnerID(ctx, runnerName, int64(id)); err != nil {
									return "", err
								}
							}
						}
					}
					return jitConfig, nil
				} else {
					log.Errorf("GitHub runner jit-config is empty")
					return "", fmt.Errorf("failed jit-config response")
				}
			}
		}
	}
}

func (s *Autoscaler) CreateCallbackTaskWithToken(ctx context.Context, kind string, url string, secret string, job Job, delay time.Duration) error {

	data, _ := json.Marshal(job)
	now := timestamppb.Now()
	now.Seconds += int64(delay.Seconds())
	req := &taskspb.CreateTaskRequest{
		Parent: s.conf.TaskQueue,
		Task: &taskspb.Task{
			// the timeout of the cloud task callback - must be greater the time it takes to start/delete the VM
			DispatchDeadline: &durationpb.Duration{
				Seconds: s.conf.TaskTimeout + 5, // short buffer so cloud run timeout ends before cloud task timeout
				Nanos:   0,
			},
			ScheduleTime: now,
			MessageType: &taskspb.Task_HttpRequest{
				HttpRequest: &taskspb.HttpRequest{
					HttpMethod: taskspb.HttpMethod_POST,
					Url:        url,
					Headers: map[string]string{
						SHA_HEADER: SHA_PREFIX + CalcSigHex([]byte(secret), []byte(data)),
					},
				},
			},
		},
	}
	req.Task.GetHttpRequest().Body = []byte(data)

	// Cloud Tasks rejects any request whose gRPC deadline is >30s in the future, and
	// callers may hand us a long-lived context (the recreate path uses the 180s
	// opContext). Cap the deadline used for the CreateTask/GetTask RPCs so the enqueue
	// is accepted instead of failing with InvalidArgument and dropping the callback.
	ctx, cancel := boundTaskRPCContext(ctx)
	defer cancel()

	client, closeClient := s.tasks(ctx)
	defer closeClient()

	var sendAndRetry func(int) error
	sendAndRetry = func(retryCount int) error {
		name := CallbackTaskName(s.conf.TaskQueue, kind, job.Id, retryCount)
		req.Task.Name = name
		if _, err := client.CreateTask(ctx, req); err != nil {
			if IsAlreadyExists(err) {
				// Cloud Tasks returns ALREADY_EXISTS both for a still-active task and
				// for a recently deleted/executed (tombstoned) name. Only bump to a
				// fresh suffix for the tombstone case: if the task is still active the
				// callback is already queued, and minting another would duplicate the
				// VM. GetTask distinguishes the two (active -> found, tombstoned -> 404).
				if _, getErr := client.GetTask(ctx, &taskspb.GetTaskRequest{Name: name}); getErr == nil {
					log.Infof("Cloud task callback for job Id %d already queued (%s) - not duplicating", job.Id, name)
					return nil
				} else if IsNotFound(getErr) {
					if retryCount < maxTaskRetryCount {
						return sendAndRetry(retryCount + 1)
					}
					// Every suffix (0..maxTaskRetryCount) is tombstoned: this job id has
					// consumed its whole callback budget (e.g. repeated SPOT-preemption
					// recreates). The drop is the intended loop cap, but it must be loud -
					// from the job's perspective the runner silently stops coming back.
					// The "callback budget exhausted" prefix feeds a log-based metric.
					log.Errorf("Callback budget exhausted for %s job Id %d - dropping enqueue after %d tombstoned suffixes", kind, job.Id, maxTaskRetryCount+1)
					return fmt.Errorf("callback budget exhausted for %s job Id %d: %w", kind, job.Id, err)
				}
			}
			return fmt.Errorf("cloudtasks.CreateTask failed for job Id %d: %w", job.Id, err)
		} else {
			log.Infof("Created callback for job %d", job.Id)
			return nil
		}
	}

	return sendAndRetry(0)
}

// DeleteCallbackTask cancels the pending create-vm callback for a job (used when a
// job transitions to 'waiting' or is cancelled before the VM is created). The live
// create task may carry any retry suffix (0..maxTaskRetryCount) because
// CreateCallbackTaskWithToken bumps the suffix on AlreadyExists, so we attempt to
// delete every candidate. Best-effort: a not-found candidate is not an error.
func (s *Autoscaler) DeleteCallbackTask(ctx context.Context, job Job) error {

	// Same Cloud Tasks 30s-deadline cap as CreateCallbackTaskWithToken: today this is
	// only reached with the short-lived gin request context, but bound it anyway so a
	// future long-context caller can't make every DeleteTask fail with InvalidArgument.
	ctx, cancel := boundTaskRPCContext(ctx)
	defer cancel()

	client, closeClient := s.tasks(ctx)
	defer closeClient()

	var lastErr error
	deletedAny := false
	for retryCount := 0; retryCount <= maxTaskRetryCount; retryCount++ {
		err := client.DeleteTask(ctx, &taskspb.DeleteTaskRequest{
			Name: CallbackTaskName(s.conf.TaskQueue, TaskKindCreate, job.Id, retryCount),
		})
		if err == nil {
			deletedAny = true
		} else if !IsNotFound(err) {
			lastErr = err
		}
	}
	if deletedAny {
		log.Infof("Deleted cloud task callback for workflow job Id %d", job.Id)
	}
	if lastErr != nil {
		return fmt.Errorf("cloudtasks.DeleteTask failed for job Id %d: %v", job.Id, lastErr)
	}
	return nil
}

const runner_script_wrapper = `
#!/bin/bash
val=$(curl "http://metadata.google.internal/computeMetadata/v1/instance/attributes/%s" -H "Metadata-Flavor: Google")
curl "http://metadata.google.internal/computeMetadata/v1/project/attributes/%s" -H "Metadata-Flavor: Google" > runner_startup.sh
sed -i 's/\r$//' ./runner_startup.sh
chmod +x ./runner_startup.sh
./runner_startup.sh $val
rm runner_startup.sh
`

// shutdown_script_wrapper runs on GCE shutdown (preemption, `shutdown now`, instance delete).
// All five metadata fetches run in parallel via temp files (a `VAR=$(...) &` background
// assignment would be lost in its subshell), bounding the fetch phase at ~3s of the ~30s
// preemption budget instead of 15s sequentially. Every step is fail-open - missing files
// yield empty args, which the shutdown script treats as "skip the callback" - so a
// metadata hiccup never blocks shutdown.
// Five %s placeholders: RECREATE_CALLBACK_URL_ATTR, RECREATE_CALLBACK_PAYLOAD_ATTR,
// RECREATE_CALLBACK_SIG_ATTR, RECREATE_CALLBACK_JOB_PATTERN_ATTR, RUNNER_SCRIPT_SHUTDOWN_ATTR.
const shutdown_script_wrapper = `#!/bin/bash
md() { curl -sf --max-time 3 "http://metadata.google.internal/computeMetadata/v1/$1" -H "Metadata-Flavor: Google" -o "$2"; }
md "instance/attributes/%s" /tmp/recreate_cb_url &
md "instance/attributes/%s" /tmp/recreate_cb_payload &
md "instance/attributes/%s" /tmp/recreate_cb_sig &
md "instance/attributes/%s" /tmp/recreate_cb_pattern &
md "project/attributes/%s" /tmp/runner_shutdown.sh &
wait
[ -s /tmp/runner_shutdown.sh ] || exit 0
sed -i 's/\r$//' /tmp/runner_shutdown.sh
chmod +x /tmp/runner_shutdown.sh
/tmp/runner_shutdown.sh "$(cat /tmp/recreate_cb_url 2>/dev/null)" "$(cat /tmp/recreate_cb_payload 2>/dev/null)" "$(cat /tmp/recreate_cb_sig 2>/dev/null)" "$(cat /tmp/recreate_cb_pattern 2>/dev/null)"
rm -f /tmp/runner_shutdown.sh /tmp/recreate_cb_url /tmp/recreate_cb_payload /tmp/recreate_cb_sig /tmp/recreate_cb_pattern
`

// shutdownScriptValue is constant across all VM creations - render it once.
var shutdownScriptValue = fmt.Sprintf(shutdown_script_wrapper,
	RECREATE_CALLBACK_URL_ATTR,
	RECREATE_CALLBACK_PAYLOAD_ATTR,
	RECREATE_CALLBACK_SIG_ATTR,
	RECREATE_CALLBACK_JOB_PATTERN_ATTR,
	RUNNER_SCRIPT_SHUTDOWN_ATTR,
)

// createVmWithJitConfig generates a JIT runner config and creates the VM. ginCtx is
// used only to write the HTTP response; all GCP operations run on opCtx, which is
// decoupled from the request so a Cloud Run request-deadline cancellation can't
// abort an in-flight create (and cause a duplicate VM on retry).
func (s *Autoscaler) createVmWithJitConfig(ginCtx *gin.Context, opCtx context.Context, url string, runnerGroupId int64, settings VmSettings, labels []string, job Job, src Source) {

	// Idempotency: inspect any existing VM with this job's deterministic name. A live
	// runner means this callback already did its job (don't regenerate a JIT config /
	// duplicate it); a stopped leftover (e.g. a runner that shut down without taking
	// the job) must be deleted and recreated so the queued job isn't stranded.
	instanceState := s.instanceStateFn
	if instanceState == nil {
		instanceState = s.instanceState
	}
	found, state, err := instanceState(opCtx, settings.Name)
	if err != nil {
		ginCtx.AbortWithError(http.StatusInternalServerError, err)
		return
	}
	switch decideCreate(found, state) {
	case createSkip:
		log.Infof("Instance %s already exists and is %s - create-vm callback is idempotent, nothing to do", settings.Name, state)
		ginCtx.Status(http.StatusOK)
		return
	case createReplace:
		log.Infof("Instance %s exists but is stopped (%s) - deleting and recreating so the job isn't stranded", settings.Name, state)
		if err := s.DeleteInstance(opCtx, settings.Name); err != nil {
			ginCtx.AbortWithError(http.StatusInternalServerError, err)
			return
		}
	}

	generateJitConfig := s.jitConfigFn
	if generateJitConfig == nil {
		generateJitConfig = s.GenerateRunnerJitConfig
	}
	deleteRunner := s.deleteRunnerFn
	if deleteRunner == nil {
		deleteRunner = s.deleteRunnerByName
	}

	jitConfig, err := generateJitConfig(opCtx, url, settings.Name, runnerGroupId, labels)
	if errors.Is(err, ErrRunnerNameConflict) {
		// A runner with this name is registered with GitHub but - per the instanceState
		// check above - no live VM backs it (a prior create registered the runner then
		// failed to materialize its VM). Delete the orphan registration and retry once so
		// the queued job isn't stranded behind a phantom runner.
		log.Warnf("Runner %s already registered with GitHub but has no live VM - deleting the stale registration and retrying", settings.Name)
		if delErr := deleteRunner(opCtx, url, settings.Name); delErr != nil {
			log.Errorf("Could not delete stale runner registration %s: %s", settings.Name, delErr.Error())
			ginCtx.AbortWithError(http.StatusInternalServerError, delErr)
			return
		}
		jitConfig, err = generateJitConfig(opCtx, url, settings.Name, runnerGroupId, labels)
	}
	if err != nil {
		ginCtx.AbortWithError(http.StatusInternalServerError, err)
	} else {
		jit_config_attr := fmt.Sprintf("%s_%s", RUNNER_JIT_CONFIG_ATTR, RandStringRunes(16))
		metadata := []*computepb.Items{
			{
				Key:   proto.String(jit_config_attr),
				Value: proto.String(jitConfig),
			},
			{
				Key:   proto.String("startup-script"),
				Value: proto.String(fmt.Sprintf(runner_script_wrapper, jit_config_attr, RUNNER_SCRIPT_REGISTER_JIT_RUNNER_ATTR)),
			},
		}
		if s.conf.RouteRecreateVm != "" {
			metadata = append(metadata, s.recreateMetadata(ginCtx, job, src)...)
		} else {
			// Without a recreate route the shutdown callback can't exist: a VM that
			// dies before accepting a job will not be replaced. Loud on purpose -
			// this is almost always a misconfiguration, not a choice.
			log.Warnf("RouteRecreateVm is not configured - creating %s without the recreate shutdown callback", settings.Name)
		}
		if err := s.CreateInstanceFromTemplate(opCtx, settings.Name, settings.MachineType, metadata...); err != nil {
			ginCtx.AbortWithError(http.StatusInternalServerError, err)
		} else {
			ginCtx.Status(http.StatusOK)
		}
	}
}

// recreateMetadata builds the shutdown-script wrapper and the per-instance attributes
// it consumes, so a VM that shuts down without ever accepting a job can post a signed
// recreate callback. jobJSON is both the stored payload and the signed data so the
// recreate handler can verify origin with the regular webhook signature check.
func (s *Autoscaler) recreateMetadata(ginCtx *gin.Context, job Job, src Source) []*computepb.Items {

	jobJSON, _ := json.Marshal(job)
	recreateUrl := createCallbackUrl(ginCtx, s.conf.RouteRecreateVm, s.conf.SourceQueryParam, src.Name)
	recreateSig := CalcSigHex([]byte(src.Secret), jobJSON)
	// An empty grep pattern would match everything, so never store empty.
	// Coupled to the Terraform variable runner_job_log_pattern.
	jobPattern := s.conf.RunnerJobLogPattern
	if jobPattern == "" {
		jobPattern = DefaultRunnerJobLogPattern
	}
	return []*computepb.Items{
		{
			Key:   proto.String("shutdown-script"),
			Value: proto.String(shutdownScriptValue),
		},
		{
			Key:   proto.String(RECREATE_CALLBACK_URL_ATTR),
			Value: proto.String(recreateUrl),
		},
		{
			Key:   proto.String(RECREATE_CALLBACK_PAYLOAD_ATTR),
			Value: proto.String(string(jobJSON)),
		},
		{
			Key:   proto.String(RECREATE_CALLBACK_SIG_ATTR),
			Value: proto.String(recreateSig),
		},
		{
			Key:   proto.String(RECREATE_CALLBACK_JOB_PATTERN_ATTR),
			Value: proto.String(jobPattern),
		},
	}
}

func (s *Autoscaler) handleCreateVm(ctx *gin.Context) {

	log.Info("Received create-vm cloud task callback")
	if data, src, err := s.verifySignature(ctx); err == nil {
		job := Job{}
		if err := json.Unmarshal(data, &job); err != nil || job.Id == 0 {
			// Corrupt or missing payload: retrying can't help, so ack with 200.
			log.Warnf("Create-vm callback has invalid or zero-id job payload - skipping")
			ctx.Status(http.StatusOK)
			return
		}
		opCtx, cancel := s.opContext()
		defer cancel()
		// Deterministic name derived from the job id makes create-vm retries idempotent.
		settings := VmSettings{
			Name:        InstanceName(s.conf.RunnerPrefix, job.Id),
			MachineType: job.GetMagicLabelValue(MagicLabelMachine),
		}
		switch src.SourceType {
		case TypeEnterprise:
			log.Infof("Using jit config for runner registration for enterprise: %s", src.Name)
			s.createVmWithJitConfig(ctx, opCtx, fmt.Sprintf(RUNNER_ENTERPRISE_JIT_CONFIG_ENDPOINT, src.Name), s.conf.RunnerGroupId, settings, job.Labels, job, src)
		case TypeOrganization:
			log.Infof("Using jit config for runner registration for organization: %s", src.Name)
			s.createVmWithJitConfig(ctx, opCtx, fmt.Sprintf(RUNNER_ORG_JIT_CONFIG_ENDPOINT, src.Name), s.conf.RunnerGroupId, settings, job.Labels, job, src)
		case TypeRepository:
			log.Infof("Using jit config for runner registration for repository: %s", src.Name)
			// for repositories there is an implicit runner group with id 1
			s.createVmWithJitConfig(ctx, opCtx, fmt.Sprintf(RUNNER_REPO_JIT_CONFIG_ENDPOINT, src.Name), 1, settings, job.Labels, job, src)
		default:
			log.Errorf("Missing source type for %s", src.Name)
			ctx.Status(http.StatusBadRequest)
		}
		// The orphan sweep runs from the delete-vm callback instead (completed jobs
		// are the common case), to keep this create hot path free of extra latency.
	}
}

func (s *Autoscaler) handleDeleteVm(ctx *gin.Context) {

	log.Info("Received delete-vm cloud task callback")
	if data, _, err := s.verifySignature(ctx); err == nil {
		job := Job{}
		if err := json.Unmarshal(data, &job); err != nil || job.Id == 0 {
			// Corrupt or missing payload: retrying can't help, so ack with 200.
			log.Warnf("Delete-vm callback has invalid or zero-id job payload - skipping")
			ctx.Status(http.StatusOK)
			return
		}
		if !IsOwnedRunnerName(s.conf.RunnerPrefix, job.RunnerName) {
			// Either empty (the job was never picked up, e.g. cancelled while queued)
			// or a name that isn't one of our runners. Don't issue a delete for an
			// empty/foreign name (which could target an unrelated instance);
			// acknowledge so the task isn't retried, and let the sweep handle cleanup.
			log.Infof("Delete-vm callback runner name %q is empty or not one of our runners (job %d) - skipping delete", job.RunnerName, job.Id)
			ctx.Status(http.StatusOK)
			// Cleanup is performed by the scheduled /sweep request.
			return
		}
		opCtx, cancel := s.opContext()
		defer cancel()
		if err := s.DeleteInstance(opCtx, job.RunnerName); err != nil {
			ctx.AbortWithError(http.StatusInternalServerError, err)
		} else {
			ctx.Status(http.StatusOK)
		}
		// Run the orphan sweep detached so it can't hold the callback open past the
		// Cloud Tasks dispatch deadline (which would trigger a retry). It uses its own
		// background context and is throttled + mutex-guarded.
		// Cleanup is performed by the scheduled /sweep request.
	}
}

func (s *Autoscaler) handleRecreateVm(ctx *gin.Context) {

	log.Info("Received recreate-vm callback from a shutting-down runner VM")
	if data, src, err := s.verifySignature(ctx); err == nil {
		job := Job{}
		if err := json.Unmarshal(data, &job); err != nil || job.Id == 0 {
			// Corrupt or missing payload: retrying can't help, so ack with 200.
			log.Warnf("Recreate-vm callback has invalid or zero-id job payload - skipping")
			ctx.Status(http.StatusOK)
			return
		}
		// The durable per-job recreate budget. The count travels in the job payload
		// itself, so it caps total recreates regardless of how far apart the VM
		// deaths are - unlike the task-name tombstone suffix (a ~1h dedup window
		// that slow preemption cycles silently outlive). Ack the drop with 200: it
		// is deliberate, so neither the dying VM's curl nor Cloud Tasks should
		// retry it. The "Callback budget exhausted" prefix feeds the same
		// log-based metric/alert as the enqueue-side suffix cap.
		if job.RecreateCount >= maxRecreatesPerJob {
			log.Errorf("Callback budget exhausted for job Id %d - dropping recreate signal after %d recreates (max %d per job)", job.Id, job.RecreateCount, maxRecreatesPerJob)
			ctx.Status(http.StatusOK)
			return
		}
		job.RecreateCount++
		log.Infof("Recreate-vm callback for job %d - VM died before accepting a job, re-enqueueing create task (recreate %d of %d)", job.Id, job.RecreateCount, maxRecreatesPerJob)
		createUrl := createCallbackUrl(ctx, s.conf.RouteCreateVm, s.conf.SourceQueryParam, src.Name)

		createTask := s.createTaskFn
		if createTask == nil {
			createTask = s.CreateCallbackTaskWithToken
		}
		// The enqueue runs on opCtx, not the request context: the dying VM's curl has
		// a short timeout and never retries, so a request-deadline cancellation
		// mid-enqueue would silently lose the only recreate signal for this job.
		opCtx, cancel := s.opContext()
		defer cancel()
		// Tombstone suffix bumping in CreateCallbackTaskWithToken still dedups the
		// enqueue; the RecreateCount gate above is the actual loop cap.
		if err := createTask(opCtx, TaskKindCreate, createUrl, src.Secret, job, recreateVmDelay); err != nil {
			log.Errorf("Can not enqueue create-vm cloud task callback for recreate: %s", err.Error())
			ctx.AbortWithError(http.StatusInternalServerError, err)
			return
		}
		ctx.Status(http.StatusOK)
	}
}

func (s *Autoscaler) handleWebhook(ctx *gin.Context) {

	log.Info("Received webhook")
	if data, src, err := s.verifySignature(ctx); err == nil {
		event := ctx.GetHeader(EVENT_HEADER)
		log.WithField("event", event).Debug("Verified webhook")
		if event == WEBHOOK_PING_EVENT {
			log.Info("Webhook ping acknowledged")
			ctx.Status(http.StatusOK)
		} else if event == WEBHOOK_JOB_EVENT {
			payload := Payload{}
			if err := json.Unmarshal(data, &payload); err != nil {
				log.Errorf("Can not unmarshal payload - is the webhook content type set to \"application/json\"? %s", err.Error())
				ctx.AbortWithError(http.StatusBadRequest, err)
			} else {
				// Copy the top-level repository into the job so it survives the Cloud
				// Tasks round-trip (the task body is the marshaled Job). Used for
				// diagnostics and future job-status lookup.
				payload.Job.RepositoryFullName = payload.Repository.FullName
				if payload.Action == QUEUED {
					if payload.Job.HasLegacyMagicLabel() {
						// Skip the create-vm callback: a runner we spawn for this job can
						// never match its `runs-on` (see matchLegacyMagicLabel).
						log.Warnf("Job %d uses deprecated magic-label syntax (@machine:<type>). Use \"gce-machine-<type>\" (e.g. \"gce-machine-c2d-standard-16\") instead. See README \u2192 Magic Labels. Skipping VM creation; the job will time out.", payload.Job.Id)
					} else if ok, reason := payload.Job.HasAnyLabelGroup(s.conf.RunnerLabelGroups); ok {
						createUrl := createCallbackUrl(ctx, s.conf.RouteCreateVm, s.conf.SourceQueryParam, src.Name)
						// delay the create vm callback so we have a chance to delete it if the workflow job is changing its state to 'waiting'
						if err := s.CreateCallbackTaskWithToken(ctx, TaskKindCreate, createUrl, src.Secret, payload.Job, time.Duration(s.conf.CreateVmDelay)*time.Second); err != nil {
							log.Errorf("Can not enqueue create-vm cloud task callback: %s", err.Error())
							ctx.AbortWithError(http.StatusInternalServerError, err)
							return
						}
					} else {
						// Routine for an org/enterprise-wide webhook subscription: the autoscaler
						// receives every workflow_job event and most don't target our runner labels.
						// Debug (not Warn) so these high-volume "not ours" lines don't bury genuine
						// warnings. A real label misconfig surfaces as zero VMs + the startup label log.
						log.Debugf("Webhook requested to start a runner: %s - ignoring", reason)
					}
				} else if payload.Action == WAITING {
					// the waiting action happens if a deployment environment is configured in the workflow that requires a review. We have to cancel the cloud task callback
					if ok, reason := payload.Job.HasAnyLabelGroup(s.conf.RunnerLabelGroups); ok {
						if err := s.DeleteCallbackTask(ctx, payload.Job); err != nil {
							// best effort - this is not considered an error
							log.Warnf("Can not delete create-vm cloud task callback: %s", err.Error())
						}
					} else {
						log.Debugf("Webhook signals 'wait': %s - ignoring", reason) // not ours (see queued)
					}
				} else if payload.Action == COMPLETED {
					runnerGroupId := s.conf.RunnerGroupId
					if src.SourceType == TypeRepository {
						runnerGroupId = 1
					}
					if payload.Job.RunnerGroupId == runnerGroupId {
						if ok, reason := payload.Job.HasAnyLabelGroup(s.conf.RunnerLabelGroups); ok {

							// if the user immediately cancels a workflow we have the chance to delete the callback if not older than 10 seconds - best effort, ignore all errors
							if err := s.DeleteCallbackTask(ctx, payload.Job); err != nil {
								log.Warnf("Can not delete create-vm cloud task callback: %s", err.Error())
							}

							deleteUrl := createCallbackUrl(ctx, s.conf.RouteDeleteVm, s.conf.SourceQueryParam, src.Name)
							if err := s.CreateCallbackTaskWithToken(ctx, TaskKindDelete, deleteUrl, src.Secret, payload.Job, 1*time.Second); err != nil {
								log.Errorf("Can not enqueue delete-vm cloud task callback: %s", err.Error())
								ctx.AbortWithError(http.StatusInternalServerError, err)
								return
							}
						} else {
							log.Debugf("Webhook signaled to delete a runner: %s - ignoring", reason) // not ours (see queued)
						}
					} else {
						// Highest-volume of the "not ours" lines: a completed job that ran on a
						// different runner group (e.g. GitHub-hosted = group 0, or another pool).
						// Expected for an org-wide subscription - Debug, not Warn.
						log.Debugf("Webhook signaled to delete a runner that does not belong to the expected runner group (expected \"%d\" got \"%d\") - ignoring", runnerGroupId, payload.Job.RunnerGroupId)
					}
				}
				ctx.Status(http.StatusOK)
			}
		} else {
			log.Infof("Unknown GitHub webhook event \"%s\" received - ignoring", event)
			ctx.Status(http.StatusOK)
		}
	}
}

type Pair struct {
	Name   string
	Secret string
}

func (p Pair) IsIValid() bool {
	return len(p.Name) > 0 && len(p.Secret) > 0
}

type AutoscalerConfig struct {
	StateDatabase          string
	CallbackBaseURL        string
	CallbackServiceAccount string
	DeleteTaskQueue        string
	MaintenanceTaskQueue   string
	MaxRunners             int
	MaxOnDemandRunners     int
	AllowOnDemand          bool
	AllowedMachineTypes    []string
	MachineTimeout         int64
	RunnerRegisterTimeout  int64
	DiscoveryRepositories  []string
	MaxRequestBytes        int64
	RouteWebhook           string
	RouteCreateVm          string
	RouteDeleteVm          string
	RouteRecreateVm        string
	ProjectId              string
	Zones                  []string
	TaskQueue              string
	TaskTimeout            int64
	// TaskRetry* mirror the create/delete queue retry_config in tasks.tf so the
	// dispatch marker in enqueueJob covers one complete Cloud Tasks retry chain.
	TaskRetryAttempts    int64
	TaskRetryMaxBackoff  int64
	TaskRetryMaxDuration int64
	InstanceTemplate     string
	// FallbackInstanceTemplate is the on-demand (STANDARD) template tried when the
	// primary (SPOT) template is capacity-exhausted in every zone. Empty when the
	// primary is already on-demand (no fallback needed).
	FallbackInstanceTemplate string
	// MachineTypeFallbacks is the ordered list of x86-64 machine types the autoscaler
	// tries (in region) when a job has NO gce-machine-* magic label and capacity is
	// exhausted for the current type. Empty => legacy behavior (the template's default
	// machine_type, no family fallback). A magic label always overrides this list.
	// Every entry must be compatible with the instance template's disk type.
	MachineTypeFallbacks []string
	SecretVersion        string
	RunnerPrefix         string
	RunnerGroupId        int64
	RunnerLabelGroups    [][]string
	RegisteredSources    map[string]Source
	SourceQueryParam     string
	CreateVmDelay        int64
	RunnerJobLogPattern  string
	Simulate             bool

	// Zone circuit breaker (see zonehealth.go). A zone is tried last when at least
	// ZoneBenchMinVMs of its runner VMs logged an outbound dial timeout in the last
	// ZoneHealthWindow seconds and they are at least ZoneBenchMinRatio of the VMs
	// created there in that window. ZoneBenchMinVMs <= 0 disables the breaker.
	ZoneBenchMinVMs   int64
	ZoneBenchMinRatio float64
	ZoneHealthWindow  int64

	// Preemption breaker (see preemptionhealth.go). A zone is tried last for Spot
	// when it had at least PreemptionBenchMin Spot preemptions in the last
	// PreemptionWindowDays days at PreemptionBenchFactor times the rest of the
	// fleet's rate, on any of the last PreemptionHoldDays+1 days. The counts come
	// from the log-based metrics PreemptedMetric and SpotCreatedMetric.
	// PreemptionBenchMin <= 0 disables the breaker.
	PreemptionBenchMin    int64
	PreemptionBenchFactor float64
	PreemptionWindowDays  int64
	PreemptionHoldDays    int64
	PreemptedMetric       string
	SpotCreatedMetric     string
}

// Validate checks startup invariants that, if violated, would leave the
// autoscaler running in a silently broken state. Call it during config load and
// fail fast on error.
func (c AutoscalerConfig) Validate() error {

	// A non-empty prefix is load-bearing: InstanceName builds "<prefix>-<jobId>"
	// (an empty prefix yields "-<jobId>", an invalid GCE instance name that the
	// create API rejects) and IsOwnedRunnerName uses it to recognise the VMs we
	// own. An empty prefix breaks both create and delete, so refuse to start.
	if c.RunnerPrefix == "" {
		return fmt.Errorf("RunnerPrefix must not be empty")
	}
	if c.StateDatabase != "" {
		u, err := url.Parse(c.CallbackBaseURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Path != "" {
			return fmt.Errorf("CallbackBaseURL must be an HTTPS origin")
		}
		if c.FallbackInstanceTemplate == "" && (!c.AllowOnDemand || c.MaxOnDemandRunners == 0) {
			return fmt.Errorf("a STANDARD-only fleet requires on-demand provisioning and a positive on-demand limit")
		}
		if c.MaxRunners < 1 || c.MaxOnDemandRunners < 0 || c.MaxOnDemandRunners > c.MaxRunners {
			return fmt.Errorf("invalid fleet limits")
		}
		if c.CallbackServiceAccount == "" || c.DeleteTaskQueue == "" || c.MaintenanceTaskQueue == "" {
			return fmt.Errorf("worker identity and queues are required")
		}
		if len(c.RunnerPrefix) > 20 || !regexp.MustCompile(`^[a-z][a-z0-9-]*$`).MatchString(c.RunnerPrefix) {
			return fmt.Errorf("runner prefix must be a GCE-safe prefix of at most 20 characters")
		}
		if c.TaskTimeout < 30 || c.TaskTimeout > 1700 || c.MachineTimeout < 60 || c.MaxRequestBytes < 1 {
			return fmt.Errorf("invalid deadlines or body limit")
		}
		if c.TaskRetryAttempts < 1 || c.TaskRetryMaxBackoff < 0 || c.TaskRetryMaxDuration < 0 {
			return fmt.Errorf("invalid task retry policy")
		}
	}
	// The bench ratio is compared against failing/created, which lies in (0, 1]
	// because the denominator floors at the failing count. A ratio <= 0 benches on
	// the VM count alone and a ratio > 1 can never be met; both silently change
	// what the breaker does, so refuse to start while the breaker is enabled.
	if c.ZoneBenchMinVMs > 0 && (c.ZoneBenchMinRatio <= 0 || c.ZoneBenchMinRatio > 1) {
		return fmt.Errorf("ZoneBenchMinRatio must be in (0, 1] when ZoneBenchMinVMs > 0, got %v", c.ZoneBenchMinRatio)
	}
	// A factor of 1 or less benches zones that are no worse than the rest of the
	// fleet, and a missing metric name reads nothing and silently benches nothing.
	if c.PreemptionBenchMin > 0 {
		if c.PreemptionBenchFactor <= 1 {
			return fmt.Errorf("PreemptionBenchFactor must be greater than 1 when PreemptionBenchMin > 0, got %v", c.PreemptionBenchFactor)
		}
		if c.PreemptionWindowDays < 1 || c.PreemptionHoldDays < 0 {
			return fmt.Errorf("PreemptionWindowDays must be at least 1 and PreemptionHoldDays at least 0, got %d and %d", c.PreemptionWindowDays, c.PreemptionHoldDays)
		}
		if c.PreemptedMetric == "" || c.SpotCreatedMetric == "" {
			return fmt.Errorf("PreemptedMetric and SpotCreatedMetric are required when PreemptionBenchMin > 0")
		}
	}
	return nil
}

type Autoscaler struct {
	operationsClient *compute.ZoneOperationsClient
	engine           *gin.Engine
	conf             AutoscalerConfig
	store            lifecycleStore
	computeClient    *compute.InstancesClient
	taskClient       *cloudtasks.Client
	secretClient     *secretmanager.Client
	httpClient       *http.Client
	tokenValidator   *idtoken.Validator
	jobStatusFn      func(context.Context, Job) (string, error)
	runnerStateFn    func(context.Context, Source, string) (runnerRegistration, error)
	queueFn          func(context.Context, string, string, interface{}, time.Duration) error

	sweepMu   sync.Mutex
	lastSweep time.Time

	// tryInsertFn / deleteInZoneFn are test seams for intercepting individual
	// VM-creation / per-zone-delete attempts. nil in production, where the real
	// compute-client-backed implementations are used.
	tryInsertFn    func(ctx context.Context, attempt creationAttempt, instanceName string, metadata []*computepb.Items) error
	deleteInZoneFn func(ctx context.Context, instanceName string, zone string) (bool, error)

	// createTaskFn / jitConfigFn / instanceStateFn are test seams for Cloud Tasks
	// enqueue, JIT-config generation, and instance-state lookup. nil in production.
	createTaskFn    func(ctx context.Context, kind string, url string, secret string, job Job, delay time.Duration) error
	jitConfigFn     func(ctx context.Context, url string, runnerName string, runnerGroupId int64, labels []string) (string, error)
	deleteRunnerFn  func(ctx context.Context, jitURL string, name string) error
	instanceStateFn func(ctx context.Context, instanceName string) (bool, State, error)
	// removeRunnerFn is the test seam for removing a runner's GitHub registration
	// before its VM is deleted. nil in production.
	removeRunnerFn func(ctx context.Context, src Source, name string) error
	// operationLookupFn is a test seam for the zone-operation lookup behind
	// resolveAttempt; it returns nil when no matching operation exists.
	operationLookupFn func(ctx context.Context, r lifecycleRecord) (*computepb.Operation, error)
	// listInstancesFn is a test seam for the per-zone GCE instance listing behind
	// auditFleet. nil in production, where the real compute-client-backed listing
	// is used.
	listInstancesFn func(ctx context.Context, zone string) ([]*computepb.Instance, error)

	// Zone circuit breaker state (see zonehealth.go). zoneReportFn is the test seam
	// for the Cloud Logging sensor; nil in production. The cache fields are guarded
	// by zoneMu and are deliberately process-local: the service scales to zero, so
	// Cloud Logging holds the durable state and this is only a rate limiter.
	zoneReportFn  func(ctx context.Context, since time.Time) (zoneReport, error)
	zoneMu        sync.Mutex
	zoneBenched   map[string]bool
	zoneCheckedAt time.Time

	// Preemption breaker state (see preemptionhealth.go), cached the same way.
	// preemptionReportFn is the test seam for the Monitoring read and
	// monitoringOpts redirects the real client in tests; both nil in production.
	preemptionReportFn func(ctx context.Context, end time.Time) (preemptionReport, error)
	monitoringOpts     []option.ClientOption
	preemptMu          sync.Mutex
	preemptBenched     map[string]bool
	preemptCheckedAt   time.Time
}

func NewAutoscaler(config AutoscalerConfig) *Autoscaler {

	engine := gin.New()

	scaler := Autoscaler{
		engine: engine,
		conf:   config,
	}
	engine.Use(gin.Recovery(), ginlogrus.Logger(log.WithFields(log.Fields{})))
	if config.StateDatabase != "" {
		engine.POST(config.RouteWebhook, scaler.durableWebhook)
		engine.POST(config.RouteCreateVm, scaler.durableCreate)
		engine.POST(config.RouteDeleteVm, scaler.durableDelete)
		engine.POST(config.RouteRecreateVm, scaler.durableRecreate)
		engine.POST("/reconcile", scaler.reconcile)
		engine.POST("/sweep", scaler.durableSweep)
		engine.POST("/discover", scaler.discover)
		engine.POST("/audit", scaler.auditFleet)
		engine.GET("/healthcheck", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
		return &scaler
	}
	engine.POST(config.RouteCreateVm, scaler.handleCreateVm)
	engine.POST(config.RouteDeleteVm, scaler.handleDeleteVm)
	engine.POST(config.RouteWebhook, scaler.handleWebhook)
	// Register the recreate-vm route only when configured, for backward
	// compatibility with callers that don't set RouteRecreateVm.
	if config.RouteRecreateVm != "" {
		engine.POST(config.RouteRecreateVm, scaler.handleRecreateVm)
	}
	engine.GET("/healthcheck", func(ctx *gin.Context) { ctx.Status(http.StatusOK) })
	return &scaler
}

func (s *Autoscaler) Srv(port int) {

	server := &http.Server{Addr: fmt.Sprintf("0.0.0.0:%d", port), Handler: s.engine,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: time.Duration(s.conf.TaskTimeout+10) * time.Second, IdleTimeout: 60 * time.Second}
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
