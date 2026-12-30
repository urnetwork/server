// Package core is server's implementation of operator-core's host contract (owner decision 251; sidecar's
// DESIGN.md §4.5): an operator.Env built from a process's existing services, with the process's grants,
// and server's pgx Db and Tx helpers adapted to operator.Db (db.go).
//
// The Env wraps the sidecar.ServiceHost that server's host packages assemble (sidecarhost, evshost,
// dnshost, mxedgehost and quotahost), so the processes keep building ServiceHost as before and no
// engine's constructor changes; new code takes the Env. Each accessor answers the host's service, or an
// operator.NotGrantedError when the process's role does not allow the service or the host was given
// none. The clock, the gates and the abuse gate keep ServiceHost's own answers for a host that set none:
// real time, every gate closed, and no network loaded, each of which fails closed.
//
// Each service process sets its Env as operator's global Env at its start through SetProcessEnv
// (QD-1027), under the grants ProcessGrants names for it.
package core

import (
	"context"
	"fmt"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
)

// What a process's Env may hand out beyond what its ServiceHost holds.
type Grants struct {
	// Whether the process holds a Postgres pool its role lets an extension use, §19.4's state column.
	// evs and gkm never do: they keep durable state only in the file clusters (owner decisions 2, 19,
	// 21).
	Db bool
}

// The grants of each process the server repo launches as a service, by the service name of its block
// (§19.4) or, for a process §19.4's table does not list, the name of its main under server/cli. The db
// is §19.4's state column: a process that holds a Postgres pool is granted it, and one that holds none
// is not. A process this table does not name is refused, so a new block states its grants before it
// gets an Env.
//
//   - The platform's own services hold the platform's Postgres role: api, taskworker, connect, gossip,
//     mcp, monitor and proxy.
//   - all runs api, connect and taskworker, and gossip when asked, in one process: it sets one Env with
//     the widest of its services' grants, which is api's.
//   - Of sidecar's blocks, the dns API, mxedge's router and its platform listener (mxedge-platform, the
//     router's binary in its own role) and smtpedge hold a pool, the router's under its own restricted
//     role.
//   - compute, DESIGN-COMPUTE §14.2's broker and orchestrator, holds a pool for its ledger, providers and enclaves
//     (§14.4's MG-C1 to MG-C3; CSRV-M12-03), which its engine reaches through the Env (owner decision 594).
//   - searchsigner, §14.2's search signer, holds a pool on its own database alone, never the platform's: its block
//     mounts its own role, pg-searchsigner.yml, which server's pool reads in place of pg.yml (QD-992), for §14.4's
//     MG-S1 (CSRV-M13-01).
//   - evs and gkm keep durable state only in the file clusters (owner decisions 2, 19, 21), sockets
//     keeps soft state in Redis alone, and each edge host's dns signer, dnssigner, holds no Redis or
//     Postgres handle at all, only the ZSK (owner decision 809). The zone's edge role, dnsedge, has no
//     process of its own since owner decision 808: it runs in connect's, holding no handle of either
//     (I-12) while connect keeps its own grant.
//     tlsedge's pool is under a restricted role of its own (owner decision 495), for its engine's store
//     alone, the label map and the kill rows: its Env grants no extension a db.
//   - feedback, the support conversation's service (DESIGN-COMPUTE §14.2; QD-1690), whose main is feedbackhost, holds
//     the platform's role for its own store alone, MG-F1's tables and what it reads of a sender and of a legal hold,
//     which server/feedback reaches itself. No extension runs beside what customers write there, so its Env grants
//     none a db.
func ProcessGrants(process string) (*Grants, error) {
	switch process {
	case "api", "taskworker", "connect", "gossip", "mcp", "monitor", "proxy":
		return &Grants{Db: true}, nil
	case "all":
		return &Grants{Db: true}, nil
	case "dns", "mxedge", "mxedge-platform", "smtpedge":
		return &Grants{Db: true}, nil
	case "compute", "searchsigner":
		return &Grants{Db: true}, nil
	case "evs", "gkm", "sockets", "tlsedge", "dnssigner", "feedback":
		return &Grants{Db: false}, nil
	}
	return nil, fmt.Errorf("no grants for the process %q", process)
}

// One process's Env over its ServiceHost. Safe for concurrent use: it holds no state of its own beyond
// what construction set, and every service it hands out is safe for concurrent use.
type Env struct {
	host   *sidecar.ServiceHost
	grants Grants
	db     operator.Db
}

var _ operator.Env = (*Env)(nil)

// The Env of a process holding host, under grants. The db, when granted, is server's own pools through
// NewDb.
func NewEnv(host *sidecar.ServiceHost, grants *Grants) (*Env, error) {
	if host == nil {
		return nil, fmt.Errorf("an Env needs the process's ServiceHost")
	}
	if grants == nil {
		return nil, fmt.Errorf("an Env needs the process's grants")
	}
	self := &Env{
		host:   host,
		grants: *grants,
	}
	if grants.Db {
		self.db = NewDb()
	}
	return self, nil
}

// NewEnv under ProcessGrants(process).
func NewProcessEnv(process string, host *sidecar.ServiceHost) (*Env, error) {
	grants, err := ProcessGrants(process)
	if err != nil {
		return nil, err
	}
	return NewEnv(host, grants)
}

// Builds process's Env through NewProcessEnv and sets it as operator's global Env (QD-1027), which
// sidecar/work and sidecar/handler read. Every main that runs as a deployed service, under server/cli or feedbackhost's,
// calls it once at its start, before it serves, with the ServiceHost its block built or, where it builds
// none, the smallest one its existing services fill, so every service the process lacks refuses. A
// process ProcessGrants does not name, or a nil host, sets nothing and leaves the global Env as it
// stood, which at a process's start refuses every service.
//
// It is the mains' alone: no host package calls it, so a test that runs several blocks in one process
// (e2e-hosts-in-process) sets no Env by starting them. The hosts whose Run builds the engine's
// ServiceHost (socketshost, tlsedgehost, smtpedgehost) hand it to their main through
// RunOptions.ProcessEnv, which a test leaves nil; a test that needs a global Env sets one itself
// (operator-core's coretest.SetGlobalEnv).
func SetProcessEnv(process string, host *sidecar.ServiceHost) (*Env, error) {
	env, err := NewProcessEnv(process, host)
	if err != nil {
		return nil, err
	}
	operator.SetGlobalEnv(env)
	return env, nil
}

// The refusal for a service the host was given none of.
func notGiven(service string) error {
	return &operator.NotGrantedError{Service: service, Reason: "the host was given none"}
}

// server's Postgres, where the process's grants allow it.
func (self *Env) Db() (operator.Db, error) {
	if !self.grants.Db {
		return nil, &operator.NotGrantedError{Service: "Db", Reason: "this process's role holds no Postgres"}
	}
	return self.db, nil
}

// The host's Redis.
func (self *Env) Redis() (operator.Redis, error) {
	if self.host.Redis == nil {
		return nil, notGiven("Redis")
	}
	return self.host.Redis, nil
}

// The host's file clusters.
func (self *Env) Blobs() (operator.BlobStore, error) {
	if self.host.Blobs == nil {
		return nil, notGiven("Blobs")
	}
	return self.host.Blobs, nil
}

// The host's Authenticator behind ServiceHost.Authenticate, so a Principal that Validate refuses, or one
// for another audience, never reaches an extension whatever the host's Authenticator answers.
func (self *Env) Authenticator() (operator.Authenticator, error) {
	if self.host.Authenticator == nil {
		return nil, notGiven("Authenticator")
	}
	return &hostAuthenticator{host: self.host}, nil
}

// The host's quota.
func (self *Env) Quota() (operator.Quota, error) {
	if self.host.Quota == nil {
		return nil, notGiven("Quota")
	}
	return self.host.Quota, nil
}

// The host's metrics.
func (self *Env) Metrics() (operator.Metrics, error) {
	if self.host.Metrics == nil {
		return nil, notGiven("Metrics")
	}
	return self.host.Metrics, nil
}

// The host's tasks, which only a process holding Postgres is given.
func (self *Env) Tasks() (operator.Tasks, error) {
	if self.host.Tasks == nil {
		return nil, notGiven("Tasks")
	}
	return self.host.Tasks, nil
}

// The host's push.
func (self *Env) Push() (operator.Push, error) {
	if self.host.Push == nil {
		return nil, notGiven("Push")
	}
	return self.host.Push, nil
}

// The host's source of platform client credentials.
func (self *Env) ServiceClient() (operator.ServiceClientSource, error) {
	if self.host.ServiceClient == nil {
		return nil, notGiven("ServiceClient")
	}
	return self.host.ServiceClient, nil
}

// The host's clock, or real time when it set none.
func (self *Env) Clock() (operator.Clock, error) {
	return self.host.ClockOrReal(), nil
}

// The host's clock check.
func (self *Env) ClockCheck() (operator.ClockCheck, error) {
	if self.host.ClockCheck == nil {
		return nil, notGiven("ClockCheck")
	}
	return self.host.ClockCheck, nil
}

// The host's gates, or every gate closed when it set none.
func (self *Env) Gates() (operator.ServiceGates, error) {
	return self.host.GatesOrClosed(), nil
}

// The host's write budget.
func (self *Env) Budget() (operator.WriteBudget, error) {
	if self.host.Budget == nil {
		return nil, notGiven("Budget")
	}
	return self.host.Budget, nil
}

// The host's abuse gate, or one that has loaded no network when it set none.
func (self *Env) Abuse() (operator.AbuseGate, error) {
	return self.host.AbuseOrUnloaded(), nil
}

// ServiceHost.Authenticate as an operator.Authenticator.
type hostAuthenticator struct {
	host *sidecar.ServiceHost
}

// ServiceHost.Authenticate, Validate and the audience match included.
func (self *hostAuthenticator) Authenticate(ctx context.Context, audience string, jwt string) (*operator.Principal, error) {
	return self.host.Authenticate(ctx, audience, jwt)
}
