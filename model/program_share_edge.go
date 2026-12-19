// Project only complete member share names from live listener registrations.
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

// Narrow the live list to this pass's program pages without changing a
// source's cached listing. A noncanonical name or a path cannot qualify.
func programShareLeases(names []string) []string {
	kept := []string{}
	for _, name := range names {
		if isProgramShareLease(name) {
			kept = append(kept, name)
		}
	}
	return kept
}
