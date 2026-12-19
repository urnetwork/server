// A claim's advisory lock lives exactly as long as the PostgreSQL session that
// took it; the claim's timestamp lease bounds recovery only once that session
// is gone. A worker cut off from the database gives its claim session up on its
// own deadlines, and a close that never reaches the server leaves the session,
// with its locks, to TCP keepalive. These read the keepalive PostgreSQL applies
// to the socket of the session that holds a real claim, and its place between
// the owner's own failure detection and the claim lease.
package task

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A lost owner's heartbeat fails within one beat and its bounded ping, then
// cancels the owner's executions; PostgreSQL's first probe of the owner's
// claim session comes after that.
func lostClaimOwnerDetection() time.Duration {
	return ReleaseTimeout/3 + DefaultTaskFinalizeTimeout
}

// The configured keepalive of a claim session sits between the two task
// bounds: its first probe after a lost owner's own heartbeat has failed and
// stopped its executions, and its end within half of TaskLeaseTimeout, the
// least a live owner's last heartbeat leaves on its lease. The lease, not the
// session, then decides when a lost owner's tasks are claimable.
func TestTaskClaimSessionKeepaliveSitsBetweenOwnerDetectionAndLease(t *testing.T) {
	if server.PgDirectKeepaliveIdle < lostClaimOwnerDetection() {
		t.Fatalf("PostgreSQL may probe a lost owner's claim session %s after its last packet, before the owner's heartbeat fails at %s", server.PgDirectKeepaliveIdle, lostClaimOwnerDetection())
	}
	if TaskLeaseTimeout/2 < server.PgDirectDeadClientBound {
		t.Fatalf("a lost owner's claim session may outlive its lease: %s bound, %s lease", server.PgDirectDeadClientBound, TaskLeaseTimeout)
	}
}

// PostgreSQL ends the session holding a real claim's advisory lock within half
// of the claim's timestamp lease of its client's last packet. A lost owner's
// lock is then gone before the lease its last heartbeat left, at least half a
// lease, runs out, so its tasks are claimable when the lease ends. With
// PostgreSQL's default the operating system's keepalive kept such sessions
// two hours (2026-11-29), and every claimer skipped their tasks that long.
func TestTaskClaimSessionEndsWithinLeaseOfItsClient(t *testing.T) {
	runOnceGenerationEnv(t, func(t testing.TB, ctx context.Context) {
		claimed, guard, worker := claimLeaseHeartbeatTask(t, ctx)
		defer worker.Close()
		defer guard.release()
		// pg_locks shows a bigint advisory key as its high and low 32 bits
		key := uint64(taskAdvisoryLockKey(claimed.TaskId))
		var held bool
		var idle, interval, count int64
		server.Raise(guard.conn.QueryRow(
			ctx,
			`
				SELECT
					EXISTS (
						SELECT 1 FROM pg_locks
						WHERE locktype = 'advisory' AND pid = pg_backend_pid() AND granted
							AND classid::bigint = $1 AND objid::bigint = $2 AND objsubid = 1
					),
					current_setting('tcp_keepalives_idle')::bigint,
					current_setting('tcp_keepalives_interval')::bigint,
					current_setting('tcp_keepalives_count')::bigint
			`,
			int64(key>>32),
			int64(key&0xffffffff),
		).Scan(&held, &idle, &interval, &count))
		if !held {
			t.Fatal("the claim session does not hold the claim's advisory lock")
		}
		lifetime := time.Duration(idle+interval*count) * time.Second
		if idle <= 0 || interval <= 0 || count <= 0 || TaskLeaseTimeout/2 < lifetime {
			t.Fatalf(
				"PostgreSQL keeps the claim session, and its advisory lock, %s after its client is gone (tcp_keepalives_idle=%d interval=%d count=%d), want at most half the %s lease",
				lifetime, idle, interval, count, TaskLeaseTimeout,
			)
		}
		if time.Duration(idle)*time.Second < lostClaimOwnerDetection() {
			t.Fatalf("PostgreSQL probes the claim session after %ds idle, before a lost owner's heartbeat fails at %s", idle, lostClaimOwnerDetection())
		}
	})
}
