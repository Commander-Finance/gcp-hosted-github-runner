// Observability for the autoscaler. The autoscaler had no metrics/alerting, so VM
// creation failures and the spot-vs-on-demand split were invisible. These
// log-based metrics turn the autoscaler's structured logs into metrics, plus an
// alert policy for VM creation failures.

resource "google_project_service" "monitoring_api" {
  service            = "monitoring.googleapis.com"
  disable_on_destroy = false
}

locals {
  autoscaler_log_filter = "resource.type=\"cloud_run_revision\" resource.labels.service_name=\"${google_cloud_run_v2_service.autoscaler.name}\""

  // Cloud Run stores a structured log line that carries only message and severity
  // as textPayload, and one with any extra field as jsonPayload. The autoscaler's
  // Warnf/Errorf lines have no extra fields, so a metric that matches only
  // jsonPayload.message never fires on them. format(local.msg_re, "<regex>")
  // matches the pattern against both fields.
  msg_re = "(jsonPayload.message=~\"%[1]s\" OR textPayload=~\"%[1]s\")"

  // The preemption breaker reads these two metrics by name. Cloud Run gets the
  // literals rather than the resources' names: the spot-created metric filters on
  // the Cloud Run service name, so referencing it would be a cycle, and both names
  // are kept here together.
  preempted_metric_name    = "github_runner/vm_preempted"
  spot_created_metric_name = "github_runner/spot_vm_created"
}

// Counts created runner VMs, labelled by provisioning model ("spot" / "standard").
// Use this to chart the proportion of SPOT vs on-demand usage and to watch for a
// spike in on-demand fallbacks (a capacity/cost signal). The label is extracted from
// the structured "Created instance ... as <model>" log emitted by the autoscaler.
resource "google_logging_metric" "runner_vm_created" {
  name   = "github_runner/vm_created"
  filter = "${local.autoscaler_log_filter} jsonPayload.provisioning_model=(\"spot\" OR \"standard\")"

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
    labels {
      key         = "provisioning_model"
      value_type  = "STRING"
      description = "spot or standard"
    }
  }

  label_extractors = {
    "provisioning_model" = "EXTRACT(jsonPayload.provisioning_model)"
  }
}

// Spot VMs created per zone: the denominator of the preemption breaker's per-zone
// rate. It is a separate metric, not a zone label on vm_created, so vm_created and
// the charts built on it stay unchanged. A create callback retried after the insert
// succeeded logs "Created instance" again and counts twice; that bias is the same in
// every zone, so the relative rates the breaker compares hold.
resource "google_logging_metric" "runner_spot_vm_created" {
  name   = local.spot_created_metric_name
  filter = "${local.autoscaler_log_filter} jsonPayload.provisioning_model=\"spot\""

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
    labels {
      key         = "zone"
      value_type  = "STRING"
      description = "Zone the Spot VM was created in"
    }
  }

  label_extractors = {
    "zone" = "EXTRACT(jsonPayload.zone)"
  }
}

// Spot preemptions of this fleet's runner VMs per zone: the numerator of the
// preemption breaker's per-zone rate. GCE writes compute.instances.preempted to the
// System Event audit log when a preempted VM's 30 s grace period ends. Matching the
// "/instances/<prefix>-" path keeps other workloads' VMs in the project out.
resource "google_logging_metric" "runner_vm_preempted" {
  name   = local.preempted_metric_name
  filter = "resource.type=\"gce_instance\" logName=\"projects/${local.projectId}/logs/cloudaudit.googleapis.com%2Fsystem_event\" protoPayload.methodName=\"compute.instances.preempted\" protoPayload.resourceName:\"/instances/${var.github_runner_prefix}-\""

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
    labels {
      key         = "zone"
      value_type  = "STRING"
      description = "Zone of the preempted VM"
    }
  }

  label_extractors = {
    "zone" = "EXTRACT(resource.labels.zone)"
  }
}

// Counts VM creation failures (a zone/quota sweep that exhausted all options, or a
// non-retryable create error).
resource "google_logging_metric" "runner_vm_create_failed" {
  name   = "github_runner/vm_create_failed"
  filter = "${local.autoscaler_log_filter} severity=ERROR (${format(local.msg_re, "^Could not create instance")} OR ${format(local.msg_re, "^Exhausted all zones")} OR ${format(local.msg_re, "^Lifecycle create failed")})"

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "runner_vm_create_failed" {
  display_name = "GitHub runner: VM creation failures"
  combiner     = "OR"
  depends_on   = [google_project_service.monitoring_api]

  conditions {
    display_name = "create-vm failures in the last 5 min"
    condition_threshold {
      filter          = "metric.type=\"logging.googleapis.com/user/${google_logging_metric.runner_vm_create_failed.name}\" resource.type=\"cloud_run_revision\""
      comparison      = "COMPARISON_GT"
      threshold_value = 0
      duration        = "0s"
      trigger {
        count = 1
      }
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_SUM"
      }
    }
  }

  notification_channels = var.alert_notification_channels
}

// Counts JIT runner-registration failures (GitHub generate-jitconfig errors: 409
// name conflicts, non-201 responses, network/parse failures). These abort the
// create BEFORE the Insert, so they are NOT covered by vm_create_failed - and they
// strand the job with no runner ("stuck pending"). A spike here is the exact signal
// that went unnoticed during the 2026-06 incident, where a flood of 409 conflicts
// silently left jobs pending until a human spotted it.
resource "google_logging_metric" "runner_jit_config_failed" {
  name   = "github_runner/jit_config_failed"
  filter = "${local.autoscaler_log_filter} severity>=WARNING ${format(local.msg_re, "jit-config")}"

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "runner_jit_config_failed" {
  display_name = "GitHub runner: JIT runner-registration failures (jobs stuck pending)"
  combiner     = "OR"
  depends_on   = [google_project_service.monitoring_api]

  conditions {
    display_name = "jit-config failures in the last 5 min"
    condition_threshold {
      filter     = "metric.type=\"logging.googleapis.com/user/${google_logging_metric.runner_jit_config_failed.name}\" resource.type=\"cloud_run_revision\""
      comparison = "COMPARISON_GT"
      // Baseline is ~0 (a few transient failures over weeks); a real incident is dozens
      // in minutes. >5 / 5min distinguishes a registration-failure spike from noise.
      threshold_value = 5
      duration        = "0s"
      trigger {
        count = 1
      }
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_SUM"
        // Sum across Cloud Run revisions: failures split between an old and new
        // revision (e.g. mid-deploy) must still total against the threshold, or a
        // real spike spread thin per-revision would never cross >5.
        cross_series_reducer = "REDUCE_SUM"
        group_by_fields      = []
      }
    }
  }

  notification_channels = var.alert_notification_channels
}

// Counts Compute write-rate throttles where the autoscaler backed off instead of
// cycling families (the "returning for Cloud Tasks backoff" log). A sustained rate
// here means the Compute "Write requests per minute per region" quota is under
// pressure - the precursor to the create-amplification spiral that hangs jobs.
resource "google_logging_metric" "runner_rate_limited" {
  name   = "github_runner/rate_limited"
  filter = "${local.autoscaler_log_filter} severity>=WARNING ${format(local.msg_re, "returning for Cloud Tasks backoff")}"

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "runner_rate_limited" {
  display_name = "GitHub runner: Compute write-rate throttling"
  combiner     = "OR"
  depends_on   = [google_project_service.monitoring_api]

  conditions {
    display_name = "rate-limit backoffs in the last 5 min"
    condition_threshold {
      filter     = "metric.type=\"logging.googleapis.com/user/${google_logging_metric.runner_rate_limited.name}\" resource.type=\"cloud_run_revision\""
      comparison = "COMPARISON_GT"
      // Occasional backoffs are handled gracefully; a sustained burst (>10 / 5min)
      // signals the write-rate quota is too low for current load - act before it hurts.
      threshold_value = 10
      duration        = "0s"
      trigger {
        count = 1
      }
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_SUM"
        // Sum across Cloud Run revisions so backoffs split between revisions still
        // total against the >10 threshold (see jit_config_failed for rationale).
        cross_series_reducer = "REDUCE_SUM"
        group_by_fields      = []
      }
    }
  }

  notification_channels = var.alert_notification_channels
}

// Counts zone circuit-breaker trips (the "Benched zone" log, emitted once per
// transition, not per minute). One trip is GCP zonal network degradation that the
// breaker is already routing around; the alert exists so the event is visible and
// so a zone that trips repeatedly can be reviewed for removal from machine_zones.
resource "google_logging_metric" "runner_zone_benched" {
  name   = "github_runner/zone_benched"
  filter = "${local.autoscaler_log_filter} severity>=WARNING ${format(local.msg_re, "^Benched zone")}"

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "runner_zone_benched" {
  display_name = "GitHub runner: zone benched for outbound connectivity loss"
  combiner     = "OR"
  depends_on   = [google_project_service.monitoring_api]

  conditions {
    display_name = "a zone was benched in the last 5 min"
    condition_threshold {
      filter          = "metric.type=\"logging.googleapis.com/user/${google_logging_metric.runner_zone_benched.name}\" resource.type=\"cloud_run_revision\""
      comparison      = "COMPARISON_GT"
      threshold_value = 0
      duration        = "0s"
      trigger {
        count = 1
      }
      aggregations {
        alignment_period     = "300s"
        per_series_aligner   = "ALIGN_SUM"
        cross_series_reducer = "REDUCE_SUM"
        group_by_fields      = []
      }
    }
  }

  notification_channels = var.alert_notification_channels
}

// These signals include durable callback failures and prolonged pending demand.
resource "google_logging_metric" "lifecycle_attention" {
  name   = "github_runner/lifecycle_attention"
  filter = "${local.autoscaler_log_filter} (((${format(local.msg_re, "^Lifecycle (delete|sweep|discovery|invariant|reconciliation).*failed")} OR ${format(local.msg_re, "^Initialize autoscaler")}) severity>=ERROR) OR (jsonPayload.message=\"Reconcile pending job\" jsonPayload.age_seconds>900))"
  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}
resource "google_monitoring_alert_policy" "lifecycle_attention" {
  display_name          = "GitHub runner: lifecycle failure or pending job over 15 minutes"
  combiner              = "OR"
  depends_on            = [google_project_service.monitoring_api]
  notification_channels = var.alert_notification_channels
  conditions {
    display_name = "Lifecycle attention required"
    condition_threshold {
      filter          = "metric.type=\"logging.googleapis.com/user/${google_logging_metric.lifecycle_attention.name}\" resource.type=\"cloud_run_revision\""
      comparison      = "COMPARISON_GT"
      threshold_value = 0
      duration        = "0s"
      aggregations {
        alignment_period     = "300s"
        per_series_aligner   = "ALIGN_SUM"
        cross_series_reducer = "REDUCE_SUM"
      }
    }
  }
}

// Counts dropped callback enqueues: every Cloud Tasks retry suffix for a job id is
// tombstoned, so the autoscaler refuses to mint another create/delete callback (the
// per-job loop cap, typically hit by repeated SPOT-preemption recreates). Each count
// is a job whose runner silently stops coming back - previously this drop was
// indistinguishable from a generic CreateTask failure.
resource "google_logging_metric" "runner_callback_budget_exhausted" {
  name   = "github_runner/callback_budget_exhausted"
  filter = "${local.autoscaler_log_filter} severity=ERROR ${format(local.msg_re, "^Callback budget exhausted")}"

  metric_descriptor {
    metric_kind = "DELTA"
    value_type  = "INT64"
    unit        = "1"
  }
}

resource "google_monitoring_alert_policy" "runner_callback_budget_exhausted" {
  display_name = "GitHub runner: callback budget exhausted (job dropped)"
  combiner     = "OR"
  depends_on   = [google_project_service.monitoring_api]

  conditions {
    display_name = "dropped callback enqueues in the last 5 min"
    condition_threshold {
      filter     = "metric.type=\"logging.googleapis.com/user/${google_logging_metric.runner_callback_budget_exhausted.name}\" resource.type=\"cloud_run_revision\""
      comparison = "COMPARISON_GT"
      // Any occurrence means a specific job was abandoned by the recreate loop cap;
      // there is no benign baseline, so alert on the first one.
      threshold_value = 0
      duration        = "0s"
      trigger {
        count = 1
      }
      aggregations {
        alignment_period   = "300s"
        per_series_aligner = "ALIGN_SUM"
        // Sum across Cloud Run revisions (see jit_config_failed for rationale).
        cross_series_reducer = "REDUCE_SUM"
        group_by_fields      = []
      }
    }
  }

  notification_channels = var.alert_notification_channels
}
