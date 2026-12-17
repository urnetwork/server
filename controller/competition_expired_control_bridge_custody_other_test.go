//go:build !linux

// Without linux user namespaces, an expired bridge record has root custody only
// in a run that is already root and supplies a protected TMPDIR, such as the
// full-package QA. Every other run reads its records without that custody.
package controller

import "testing"

// Never runs a child: the test always runs in process.
func competitionExpiredBridgeRootCustody(t *testing.T) bool {
	t.Helper()
	return false
}

// The test's own temporary directory, which only the run can place under root
// custody.
func competitionExpiredBridgeRecordDir(tb testing.TB) string {
	tb.Helper()
	return tb.TempDir()
}
