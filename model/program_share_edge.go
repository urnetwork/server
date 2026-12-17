package model

import (
	"strings"

	"github.com/urnetwork/sidecar"
)

// Only a complete member-derived host with at most one Team scope.
func isProgramShareHost(host string) bool {
	_, _, ok := sidecar.ParseProgramShareHost(host)
	return ok
}

// The socket store contains names only. No path, query, share id or
// member record is part of the mapping for live pages.
func isProgramShareLease(name string) bool {
	host, ok := strings.CutPrefix(name, "tls/443/")
	return ok && isProgramShareHost(host)
}
