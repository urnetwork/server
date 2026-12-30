package api

import "testing"

const bashMissingCommandsRouteKey = "POST /bash/missing-commands"

// The report of `ur bash`'s missing commands says nothing of who sends it, so a token sent with one is never read, and
// every token and none reach the handler alike (sidecar DESIGN-COMPUTE §61.4, SHL-11).
func TestBashMissingCommandsRouteReadsNoCredential(t *testing.T) {
	requireRoutesReadNoCredential(t, []string{bashMissingCommandsRouteKey})
}
