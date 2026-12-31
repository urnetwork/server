// Whole-database freezes (SIGNALS.md §2.2b), read from the continuous
// watcher's write heartbeat (pg_freeze_heartbeat.go). A heartbeat write that
// took a second or more waited on the database itself, so the freeze is
// measured directly, by its length; it is not inferred from a release cluster
// in a log that terse logging no longer writes.
package monitor

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// §2.2b's WARN1 policy at its 15-minute cadence.
func NewPgFreezeSignal() Signal {
	return &signalAdapter{number: "2.2b", key: "pg-freeze", name: "PostgreSQL whole-database freezes (write heartbeat)", probe: pgFreezeProbe{}}
}

// Reads the heartbeat the run loop bound it to. Outside the continuous watcher
// (a one-shot run) it has none, and it says so.
type pgFreezeProbe struct {
	heartbeat *pgFreezeHeartbeat
}

func (pgFreezeProbe) id() string   { return "pg/freeze" }
func (pgFreezeProbe) tier() string { return tierWarn }

// The cadence is the window, so that consecutive checks read consecutive
// windows.
func (self pgFreezeProbe) cadence() time.Duration { return self.settings().Window }

func (self pgFreezeProbe) settings() PgFreezeHeartbeatSettings {
	if self.heartbeat != nil {
		return self.heartbeat.settings
	}
	return DefaultPgFreezeHeartbeatSettings()
}

// An incomplete window holds recovery without discarding the freezes the
// heartbeat did observe in it.
func (self pgFreezeProbe) check(ctx context.Context, env *probeEnv) ([]finding, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	primaries := env.cfg.hostsWithRole("pg-primary")
	if len(primaries) != 1 {
		return []finding{pgFreezeUnknown("primary", "primary-inventory-unavailable-or-ambiguous")}, nil
	}
	target := primaries[0].name
	if self.heartbeat == nil {
		return []finding{pgFreezeUnknown(target, "heartbeat-runs-only-in-the-continuous-watcher")}, nil
	}
	settings := self.heartbeat.settings
	observation := observePgFreezeHeartbeat(self.heartbeat.snapshot(), env.now(), settings)
	findings := []finding{}
	if len(observation.reasons) != 0 {
		findings = append(findings, pgFreezeUnknown(target, strings.Join(observation.reasons, ",")))
	} else {
		findings = append(findings, healthyFinding(self.id(), tierWarn, "pg-freeze-unobservable", target))
	}
	if !observation.warns(settings) {
		if len(observation.reasons) == 0 {
			findings = append(findings, healthyFinding(self.id(), tierWarn, "pg-freeze-clusters", target))
		}
		return findings, nil
	}
	findings = append(findings, finding{
		probeId: self.id(), tier: tierWarn, class: "pg-freeze-clusters", target: target, sustain: 1,
		symptom:   "PostgreSQL froze: the monitor's heartbeat write waited past the freeze policy",
		mechanism: "The continuous watcher rewrites one row of monitor_heartbeat on its own direct session to the primary, never through PgBouncer. The row has no other writer, so a write that takes a second or more waited on what every writer shares: its commit, the WAL or the storage under them.",
		baseline:  fmt.Sprintf("§2.2b policy: WARN after one %s window with a freeze of at least %s, or %d of at least %s; no independent PAGE policy.", settings.Window, settings.AlertLength, settings.RepeatCount, settings.RepeatLength),
		observed: fmt.Sprintf("window_s=%d freeze_threshold_s=%.3f freezes=%d repeat_length_s=%.3f repeated=%d unfinished=%d max_length_s=%.6f",
			int64(settings.Window/time.Second), settings.FreezeThreshold.Seconds(), observation.freezes, settings.RepeatLength.Seconds(), observation.repeated, observation.unfinished, observation.maxLength.Seconds()),
		evidence: "Each freeze is one heartbeat write, dated by its end: an answered write is timed by the server from the start of its transaction to the end of its commit; an unfinished one (canceled by the server at the write timeout, or abandoned at the response timeout) by the monitor, as a lower bound. No SQL, row content or session identity is retained.",
		context:  "False-positive qualifiers: a lock on monitor_heartbeat itself (DDL, VACUUM FULL, a second watcher's stuck write) or a stalled primary CPU looks the same; a single freeze does not name its cause. False-negative qualifiers: a freeze shorter than the write interval can fall between writes, and one that is still holding a write when the window ends counts in the window where it ends.",
		action:   "Follow §5.12. Corroborate waits, the WAL and storage path and the PgBouncer pool signal before attributing the freeze. If pools collapse, restore them under the existing owner and authorization first; do not restart PostgreSQL or tune storage from this finding alone.",
		verify:   "A complete heartbeat window no longer meets the policy, while the affected database and pool paths recover.",
		playbook: "SIGNALS.md §2.2b and §5.12",
	})
	return findings, nil
}

// An incomplete window cannot clear a prior freeze incident. Only fixed
// reasons are public.
func pgFreezeUnknown(target, reason string) finding {
	return finding{
		probeId: "pg/freeze", tier: tierWarn, class: "pg-freeze-unobservable", target: target, sustain: 2,
		symptom:   "The PostgreSQL write heartbeat cannot establish a complete window",
		mechanism: "The heartbeat's run of answered writes does not cover the whole window: it began inside it, broke (no session, or a failed, canceled or lost write, or a paused sampler), or a write is still waiting past the freeze threshold. A gap cannot prove that no freeze happened.",
		baseline:  "The continuous watcher's heartbeat answered every write since before the window began, and no write is waiting past the threshold.",
		observed:  "reason=" + reason,
		evidence:  "Only fixed reasons are public; no error text, SQL or session identity is retained.",
		context:   "Freezes in the covered part of the window can still warn beside this finding. A one-shot run has no heartbeat: it runs only in the continuous watcher. Two windows in a row are required, so a watcher's first window, which its startup leaves partly uncovered, does not raise this alone.",
		action:    "Read the watcher's stderr for the heartbeat's reason and a failed write's SQLSTATE. Check the monitor's ssh path to the pg-primary and its forward to PostgreSQL there, and that the monitor_heartbeat migration is applied. Preserve prior incidents until a complete window is available.",
		verify:    "A later window is covered by answered writes from before its start, with no break and no write waiting past the threshold.",
		playbook:  "SIGNALS.md §2.2b",
	}
}
