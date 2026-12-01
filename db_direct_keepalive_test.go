// A direct PostgreSQL session keeps session-scoped state, such as the advisory
// lock of a task claim, for as long as PostgreSQL keeps the session. A client
// that is gone without its close reaching the server leaves only TCP keepalive
// to end it, and PostgreSQL's default leaves that to the operating system's
// two hours (db_direct_keepalive.go). These open the production pools from
// synthetic resources; no connection is made.
package server

import (
	"strconv"
	"testing"
	"time"
)

var pgKeepaliveStartupParams = []string{"tcp_keepalives_idle", "tcp_keepalives_interval", "tcp_keepalives_count"}

// Synthetic production-shaped resources: the main pool's authority is the
// PgBouncer single port, the maintenance pool's is PostgreSQL itself, and the
// pools hold no connection open.
func pushPgKeepaliveResources(t *testing.T) {
	t.Helper()
	t.Cleanup(Vault.PushSimpleResource(DefaultPgVaultResourceName, []byte("authority: 192.0.2.10:6432\nuser: synthetic\npassword: synthetic\ndb: synthetic\n")))
	t.Cleanup(Vault.PushSimpleResource(MaintenancePgVaultResourceName, []byte("authority: 192.0.2.10:5432\nuser: synthetic\npassword: synthetic\ndb: synthetic\n")))
	sizing := []byte("min_connections: 0\nmax_connections: 1\n")
	t.Cleanup(Config.PushSimpleResource(DefaultPgConfigResourceName, sizing))
	t.Cleanup(Config.PushSimpleResource(MaintenancePgConfigResourceName, sizing))
	// runs first, while the synthetic resources are still pushed
	t.Cleanup(PgReset)
	PgReset()
}

// How long PostgreSQL keeps a session of the pool after the last packet from a
// client whose host stops answering: the idle time before the first probe and
// every unanswered probe, from the startup parameters the pool's sessions
// carry. The operating system's default applies to a missing parameter.
func pgPoolDeadClientLifetime(t *testing.T, pool *safePgPool) time.Duration {
	t.Helper()
	params := pool.open().Config().ConnConfig.RuntimeParams
	// Linux: tcp_keepalive_time, tcp_keepalive_intvl, tcp_keepalive_probes
	defaults := map[string]int{"tcp_keepalives_idle": 7200, "tcp_keepalives_interval": 75, "tcp_keepalives_count": 9}
	values := map[string]int{}
	for _, name := range pgKeepaliveStartupParams {
		value, ok := params[name]
		if !ok {
			values[name] = defaults[name]
			continue
		}
		n, err := strconv.Atoi(value)
		if err != nil || n <= 0 {
			t.Fatalf("%s = %q is not a positive PostgreSQL keepalive setting", name, value)
		}
		values[name] = n
	}
	return time.Duration(values["tcp_keepalives_idle"]+values["tcp_keepalives_interval"]*values["tcp_keepalives_count"]) * time.Second
}

// Half of a task claim's five-minute timestamp lease, the least a live owner's
// last heartbeat leaves on it (task.TaskLeaseTimeout; this package cannot
// import task).
const pgClaimLeaseHalf = 150 * time.Second

// The maintenance pool's sessions connect straight to PostgreSQL, and a task
// claim's advisory lock lives on one of them. After its client is gone,
// PostgreSQL must end that session, and release the lock, inside half of the
// claim's lease, instead of after the operating system's 2h11m. Every session
// of the main pool goes through PgBouncer, which refuses the startup
// parameters, so none carries them.
func TestPgDirectSessionEndsWithinHalfAClaimLeaseOfItsClient(t *testing.T) {
	pushPgKeepaliveResources(t)
	if lifetime := pgPoolDeadClientLifetime(t, safeMaintenancePool); pgClaimLeaseHalf < lifetime {
		t.Fatalf("PostgreSQL keeps a direct session, and its advisory locks, %s after its client is gone, want at most %s", lifetime, pgClaimLeaseHalf)
	}
	params := safePool.open().Config().ConnConfig.RuntimeParams
	for _, name := range pgKeepaliveStartupParams {
		if value, ok := params[name]; ok {
			t.Fatalf("a session through PgBouncer carries the startup parameter %s = %s, which PgBouncer refuses", name, value)
		}
	}
}

// A read-only process's main pool connects straight to PostgreSQL too, with
// the maintenance resource, so its sessions carry the same bound.
func TestPgReadOnlyDirectSessionEndsWithinHalfAClaimLeaseOfItsClient(t *testing.T) {
	pushPgKeepaliveResources(t)
	RequirePgReadOnly()
	t.Cleanup(Testing_ReleasePgReadOnly)
	if lifetime := pgPoolDeadClientLifetime(t, safePool); pgClaimLeaseHalf < lifetime {
		t.Fatalf("PostgreSQL keeps a read-only process's direct session %s after its client is gone, want at most %s", lifetime, pgClaimLeaseHalf)
	}
}
