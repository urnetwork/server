// Project only complete member share names from live listener registrations.
package model

import (
	"context"
	"strings"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
)

// Only a complete member-derived host with at most one Team scope.
func isProgramShareHost(host string) bool {
	_, _, ok := sidecar.ParseProgramShareHost(host)
	return ok
}

// Whether a device serves a program page at host, as a registration names it, now: the sockets service let it, by the
// member's evidence, and ends the lease with that evidence (DESIGN-COMPUTE §29.11). It says no more than that a page
// stands there.
func ProgramSharePageStands(ctx context.Context, networkId server.Id, host string) (bool, error) {
	if !isProgramShareHost(host) {
		return false, nil
	}
	listeners, err := NewSocketStore(nil, nil).ListListeners(ctx, connect.Id(networkId), []byte(socketLiveTlsPrefix+"443/"+host))
	return 0 < len(listeners), err
}

// The socket store contains names only. No path, query, share id or
// member record is part of the mapping for live pages.
func isProgramShareLease(name string) bool {
	host, ok := strings.CutPrefix(name, "tls/443/")
	return ok && isProgramShareHost(host)
}

// Whether host is the address at which a person's computer serves outside assistants (sidecar's assistant_address.go), a
// system publish as a program page is.
func isAssistantHost(host string) bool {
	_, _, ok := sidecar.ParseAssistantHost(host)
	return ok
}

// Whether the live name takes no endpoint unit: a program page's, or an assistants' address.
func isSystemPageLease(name string) bool {
	host, ok := strings.CutPrefix(name, "tls/443/")
	return ok && (isProgramShareHost(host) || isAssistantHost(host))
}

// Narrow the live list to this pass's program pages and assistants'
// addresses, which no grant lists, without changing a source's cached listing. A noncanonical name or a path cannot qualify.
func programShareLeases(names []string) []string {
	kept := []string{}
	for _, name := range names {
		if isSystemPageLease(name) {
			kept = append(kept, name)
		}
	}
	return kept
}
