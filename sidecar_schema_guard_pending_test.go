//go:build sidecar_pending

package server

// The groups the schema guard reads the SQL of: every pending group, which this build links, but
// the last. services_inquiry holds what a visitor of ur.io's Services page writes to sales, like
// services_lead: no network, member or device stands in it, so §2.8's list of what the sidecar's
// servers see has no row for it.
func sidecarSchemaGuardMigrations() []any {
	pending := sidecarPendingMigrations()
	return pending[:len(pending)-len(servicesInquiryMigrations())]
}
