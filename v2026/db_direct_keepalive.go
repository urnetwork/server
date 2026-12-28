// Bounds how long PostgreSQL keeps a direct session after its client is gone.
//
// A direct session (the maintenance resource, pg_maintenance.yml) can hold
// session-scoped state across application work: the advisory lock of a task
// claim lives exactly as long as the session that took it (task's
// taskClaimGuard). When a client closes its session, or its process exits,
// its kernel tells the server, and PostgreSQL ends the backend at once. A
// close that never reaches the server leaves the backend idle, with its
// locks, until TCP keepalive finds the peer gone. That happens when a network
// stall outlasts the client's own timeouts and retransmissions: the client
// gives up on the session and forgets it, and nothing the server sent is left
// to retransmit. PostgreSQL's default, tcp_keepalives_idle = 0, takes the
// operating system's two hours before the first probe.
//
// On 2026-11-29 a LAN stall of about 90 seconds left the claim sessions of the
// taskworkers this way. Every task they held, UpdateClientLocations and 23
// other recurring functions among them, stayed unclaimable for two hours
// after the claims' five-minute timestamp leases had ended, until PostgreSQL's
// keepalive, two hours after their last packets, found their clients gone.
//
// So each direct session starts with its own server-side keepalive:
// PostgreSQL probes a session idle for PgDirectKeepaliveIdle, and ends it at
// the first probe the client's host answers with a reset (its socket is gone)
// or after PgDirectKeepaliveCount probes, PgDirectKeepaliveInterval apart,
// go unanswered. The kernel of a live client answers every probe however busy
// its process is, so a live session is never ended this way. Only a session
// whose client is gone, or unreachable for the whole PgDirectDeadClientBound,
// ends; a client cut off that long has already given up its own statements on
// their deadlines.
//
// The values sit between two task bounds (task's claim session tests). The
// first probe comes after a lost claim owner's own heartbeat has failed and
// canceled its executions (a 10 s beat and its 30 s bound), and the whole
// bound ends inside half of the five-minute claim lease, the least a live
// owner's last heartbeat leaves. The lease, not this bound, then decides when
// a lost owner's tasks can be claimed, as it was meant to.
//
// tcp_user_timeout stays the operating system's: it would also end a live
// session whose client reads a long result slowly. The main pool's sessions go
// through PgBouncer, which refuses these startup parameters and keeps its own
// server connections, so they are left as they are.
package server

import (
	"maps"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// How long a direct session may be idle before PostgreSQL probes its client.
const PgDirectKeepaliveIdle = 60 * time.Second

// The time between PostgreSQL's unanswered probes of a direct session's client.
const PgDirectKeepaliveInterval = 15 * time.Second

// The unanswered probes after which PostgreSQL ends a direct session.
const PgDirectKeepaliveCount = 4

// The longest PostgreSQL keeps a direct session, with every session-scoped
// lock it holds, after the last packet from a client that is gone: the idle
// time before the first probe and every unanswered probe. A client host whose
// socket is gone answers the first probe with a reset, which ends the session
// at PgDirectKeepaliveIdle.
const PgDirectDeadClientBound = PgDirectKeepaliveIdle + PgDirectKeepaliveCount*PgDirectKeepaliveInterval

// The keepalive startup parameters, in PostgreSQL's unit, seconds.
func pgDirectKeepaliveParams() map[string]string {
	return map[string]string{
		"tcp_keepalives_idle":     strconv.FormatInt(int64(PgDirectKeepaliveIdle/time.Second), 10),
		"tcp_keepalives_interval": strconv.FormatInt(int64(PgDirectKeepaliveInterval/time.Second), 10),
		"tcp_keepalives_count":    strconv.Itoa(PgDirectKeepaliveCount),
	}
}

// Starts every session of a pool that connects straight to PostgreSQL with the
// server-side keepalive. A pool that may reach PostgreSQL through PgBouncer is
// left as it is.
func configurePgPoolDirectKeepalive(config *pgxpool.Config, direct bool) {
	if !direct {
		return
	}
	maps.Copy(config.ConnConfig.RuntimeParams, pgDirectKeepaliveParams())
}
