//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The TOOL cases of INTEGRATION.md, each in its own file.

package sidecare2e

import (
	"testing"
)

// Dana, her terminal, a harness and an agent search the web, pay per search and
// are charged once for each payment that settles.
func TestE2eUserTool1(t *testing.T) {
	runUserTool1(t, readUserToolQualification(t, "TOOL-1"))
}

// Dana's agent reads a listed page and follows its links, asks before it opens
// an address of its own, and Dana reads a page with ur fetch.
func TestE2eUserTool2(t *testing.T) {
	runUserTool2(t, readUserToolQualification(t, "TOOL-2"))
}

// Sam has the unread mail summarized and its events added to a calendar, leaves
// one off on the phone, and has the same done on a calendar Google keeps.
func TestE2eUserTool3(t *testing.T) {
	runUserTool3(t, readUserToolQualification(t, "TOOL-3"))
}

// Dana connects each service once, her agents use it from every device of
// hers, a token rotates under two of them, and a lost tablet and a disconnected
// service leave nothing behind.
func TestE2eUserTool4(t *testing.T) {
	runUserTool4(t, readUserToolQualification(t, "TOOL-4"))
}
