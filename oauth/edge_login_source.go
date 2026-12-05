package oauth

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
)

// An origin under a served root belongs only to the network holding its live label or
// alias. Its current verified ACL publishes the named HTTP endpoint to the visitors its
// grant's audience signs in.
type projectionEdgeLoginSource struct {
	gate ExchangeGate
}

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
	if errors.Is(err, sidecar.ErrNetworkLabelUnknown) || kind == sidecar.NetworkLabelKindRetiringAlias {
		return server.Id{}, "", true, ErrEdgeOriginRefused
	}
	if err != nil {
		return server.Id{}, "", true, err
	}
	return networkId, host, true, nil
}

// The grant the network's verified state publishes at host on port (AclEdgeEndpointGrant). A
// system publish's built-in audience (§13.9), which no grant names, is answered here ahead of
// the projection once one signs visitors in: the programs plan's share host (DESIGN-COMPUTE
// §29.11, PROG-M13-18; TLS-SIGNIN.md section 8's seam). mta-sts, today's one system publish, is
// public and signs no one in, which AclEdgeEndpointGrant already answers.
func (self *projectionEdgeLoginSource) EdgeEndpoint(ctx context.Context, networkId server.Id, host string, port int, now time.Time) (*EdgeEndpoint, error) {
	snapshot, err := verifiedGateSnapshot(self.gate, networkId)
	if err != nil {
		return nil, err
	}
	return AclEdgeEndpointGrant(snapshot.Acl, host, port, now), nil
}
