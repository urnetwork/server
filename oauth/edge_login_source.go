package oauth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// An origin under a served root belongs only to the network holding its live label or
// alias. Its current verified ACL publishes the named HTTP endpoint to the visitors its
// grant's audience signs in.
//
// A network whose log is in a local store, Community's (model.NetworkLogLocal; owner
// decision 816), has no ACL here: api holds none of its policy, so its names alone
// answer its endpoints (CommunityEdgeEndpoint; D-TLS-16, D-TEAM-38). That holds through a
// downgrade's grace too, while api's frozen log stands, since only evs's and gkm's gates
// judge that state (question storage-plan-gates-in-grace, QD-1546), and for a paid network
// whose log stays local until its adoption. The rule is read fresh, ahead of the
// projection, and a read that fails answers an error, so no endpoint is guessed.
type projectionEdgeLoginSource struct {
	gate ExchangeGate
}

// Whether the network's log is in a local store, a downgrade's grace included. A test
// replaces it.
var edgeLoginNetworkLogLocal = model.NetworkLogLocal

func NewProjectionEdgeLoginSource(gate ExchangeGate) EdgeLoginSource {
	return &projectionEdgeLoginSource{gate: gate}
}

func edgeLoginRoot(ctx context.Context, host string) (root string, err error) {
	if !server.SidecarMg5Linked() {
		return "", nil
	}
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			// DNS serves canonical roots with a final dot. The browser writes an undotted origin.
			rows, err := conn.Query(ctx, `
				SELECT name
				FROM (SELECT trim(trailing '.' FROM root) AS name FROM dns_root) roots
				WHERE $1 = name OR right($1, length(name)+1) = '.' || name
				ORDER BY length(name) DESC LIMIT 1
			`, host)
			server.WithPgResult(rows, err, func() {
				if rows.Next() {
					server.Raise(rows.Scan(&root))
				}
				server.Raise(rows.Err())
			})
		})
	}, func(cause error) { err = cause })
	return
}

func (self *projectionEdgeLoginSource) ResolveOrigin(ctx context.Context, originHost string) (server.Id, string, bool, error) {
	root, err := edgeLoginRoot(ctx, originHost)
	if err != nil || root == "" {
		return server.Id{}, "", false, err
	}
	labels, under := strings.CutSuffix(originHost, "."+root)
	if !under || labels == "" {
		return server.Id{}, "", true, ErrEdgeOriginRefused
	}
	host, label := "@", labels
	if i := strings.LastIndexByte(labels, '.'); i >= 0 {
		host, label = labels[:i], labels[i+1:]
	}
	networkId, kind, err := model.ResolveNetworkLabel(ctx, root, label, false)
	if errors.Is(err, sidecar.ErrNetworkLabelUnknown) {
		return server.Id{}, "", true, ErrEdgeOriginRefused
	}
	if err != nil {
		return server.Id{}, "", true, err
	}
	if kind == sidecar.NetworkLabelKindRetiringAlias {
		return networkId, host, true, ErrEdgeOriginRefused
	}
	return networkId, host, true, nil
}

// The grant the network's verified state publishes at host on port (AclEdgeEndpointGrant), or a
// local network's names alone (CommunityEdgeEndpoint; see the type). A system publish's
// built-in audience (§13.9), which no grant names, is answered here ahead of both once one signs
// visitors in: the programs plan's share host (DESIGN-COMPUTE §29.11, PROG-M13-18; TLS-SIGNIN.md
// section 8's seam; programShareStandingEndpoint where the log can't tell the host's member). mta-sts, today's one system publish, is public and signs no one in, which
// AclEdgeEndpointGrant and CommunityEdgeEndpoint already answer.
func (self *projectionEdgeLoginSource) EdgeEndpoint(ctx context.Context, networkId server.Id, host string, port int, now time.Time) (*EdgeEndpoint, error) {
	local, _, err := edgeLoginNetworkLogLocal(ctx, networkId)
	if err != nil {
		return nil, fmt.Errorf("whether the network's log is local: %w", err)
	}
	programHost := sidecar.ProgramShareLabelReserved(host)
	if local {
		if programHost {
			// anyone is what a network with no setting shares with, and the front's request narrows it
			return programShareStandingEndpoint(ctx, networkId, host, port, protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_ANYONE, true)
		}
		return CommunityEdgeEndpoint(host, port), nil
	}
	snapshot, err := verifiedGateSnapshot(self.gate, networkId)
	if err != nil {
		return nil, err
	}
	if programHost {
		if endpoint := programShareEndpoint(snapshot, networkId, host, port, now); endpoint != nil || snapshot.Acl == nil {
			return endpoint, nil
		}
		return programShareStandingEndpoint(ctx, networkId, host, port, sidecar.ProgramsShareOfRows(snapshot.Acl.ComputeRows()), false)
	}
	return AclEdgeEndpointGrant(snapshot.Acl, host, port, now), nil
}
