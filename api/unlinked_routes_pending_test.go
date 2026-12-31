//go:build sidecar_pending

package api

// A binary with every one of the sidecar's table groups serves all its routes: none answers 503 for a group that is not
// there. unlinked_routes_release_test.go names those of a binary without them.
var unlinkedRoutes = map[string]bool{}
