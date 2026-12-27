package server

// MG-F1, the feedback service's tables in server's Postgres (QD-1690; DESIGN-SECOND-PASS entry 28 item 16): a group
// of its own after the sidecar's pending groups and their follow-ups, waiting under the sidecar_pending tag
// (db_migrations_feedback_pending.go) for the Gn-out that registers the service. Only server/feedback reads or writes
// its tables, from server/feedbackhost, whose readiness requires the group, so a binary without it serves nothing.
// The marker travels with the group, as every sidecar group's does (db_migrations_sidecar.go).

// The code migration that ends MG-F1 and marks it linked.
const sidecarMgF1MigrationId = "sidecar_mg_f1"

var sidecarMgF1Linked = sidecarGroupLinked(sidecarMgF1MigrationId)

// Whether this binary links MG-F1, the feedback service's feedback_entry, feedback_event, feedback_thread,
// feedback_attachment, feedback_coalesced_ref, feedback_blob_cleanup and feedback_entry_id_seq. Nothing may read or write them while it is false.
func SidecarMgF1Linked() bool {
	return sidecarMgF1Linked()
}

// The triage follow-up adds attribution, the duty's list and sender pauses to MG-F1. The host
// must link both before it accepts submissions or starts a retention sweep.
const sidecarFeedbackTriageMigrationId = "sidecar_feedback_triage"

var sidecarFeedbackTriageLinked = sidecarGroupLinked(sidecarFeedbackTriageMigrationId)

// Submissions and network deletion consult pause state only on this schema.
func SidecarFeedbackTriageLinked() bool {
	return SidecarMgF1Linked() && sidecarFeedbackTriageLinked()
}
