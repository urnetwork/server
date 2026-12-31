// The daily rebuild of the seven-day network reliability window is a long run
// by design; the duration history of UpdateNetworkReliabilities cannot show it.
package monitor

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/urnetwork/server/v2026/model"
)

const networkReliabilityTask = "UpdateNetworkReliabilities"

// How long before a run's due time the marker may lie and still be the run's
// own: a rebuilt window ends where the drain stands as the run begins, at most
// model.ReliabilityRollupStaleAfter back. The marker of an earlier run is
// older: a run is due half an hour after the one before it completes.
const networkReliabilityMarkerSlack = model.ReliabilityRollupStaleAfter + 5*model.ReliabilityBlockDuration

// Reads the seven-day network window's marker (model.networkWindowLookbackIndex).
// A missing marker, one of another classification version, or one the database
// guard revoked is untrusted: the next run rebuilds the window whatever its age.
// The age is counted as the server does it: a window ends after the current
// block, so a run that begins in this block compares the next one with the marker.
var networkReliabilityRebuildQuery = fmt.Sprintf(`
	/* monitor_network_reliability_rebuild */
	SELECT
		coalesce(floor(extract(epoch FROM now())/%d)::bigint + 1 - w.last_recompute_block, 0)::bigint,
		coalesce(
			w.degraded_classification_version = %d AND
			w.degraded_classification_write_token IS NOT NULL,
			false
		)::text
	FROM (VALUES (1000)) AS network_window(lookback_index)
	LEFT JOIN client_reliability_running_window w USING (lookback_index);
`, int64(model.ReliabilityBlockDuration/time.Second), model.ReliabilityDegradedClassificationVersion)

// One live run of UpdateNetworkReliabilities.
type networkReliabilityRun struct {
	// the run began with a rebuild due, so it reads the whole window, or has
	// read it and now computes the scores
	rebuildDue bool
	// how long a rebuild may take before it counts as stuck
	allowanceSeconds int
}

// activeSeconds is the run's length by its heartbeat, zero when unknown;
// overdueSeconds is the time since the run was due, never less than its length.
// A run stores the marker of a rebuilt window before it computes the scores.
// Until then the marker shows what the run found, and after that the run's own
// rebuild. A window that came of age while the run was under way does not
// explain the run's length; without a heartbeat that cannot be told apart, and
// a due rebuild counts.
func readNetworkReliabilityRun(ctx context.Context, env *probeEnv, activeSeconds int, overdueSeconds int, maxTimeSeconds int) (networkReliabilityRun, error) {
	rows, err := env.runner.pg(ctx, networkReliabilityRebuildQuery)
	if err != nil {
		return networkReliabilityRun{}, err
	}
	row, err := pgAggregateRow(rows, 2)
	if err != nil {
		return networkReliabilityRun{}, err
	}
	blocksSinceRebuild, err := strconv.ParseInt(row.str(0), 10, 64)
	if err != nil {
		return networkReliabilityRun{}, fmt.Errorf("invalid response for the network reliability marker: expected a block distance")
	}
	trusted, err := strconv.ParseBool(row.str(1))
	if err != nil {
		return networkReliabilityRun{}, fmt.Errorf("invalid response for the network reliability marker: expected a trust state")
	}
	run := networkReliabilityRun{
		rebuildDue: !trusted,
		// leaves a quarter of the task's own limit to report a stuck rebuild
		allowanceSeconds: maxTimeSeconds / 4 * 3,
	}
	markerAge := time.Duration(blocksSinceRebuild) * model.ReliabilityBlockDuration
	if markerAge-time.Duration(overdueSeconds)*time.Second < networkReliabilityMarkerSlack {
		// this run stored the marker
		run.rebuildDue = true
	}
	rebuildInterval := model.DefaultClientReliabilitySettings().NetworkReanchorInterval
	if 0 < rebuildInterval {
		// the run's start is known to within one block
		run.rebuildDue = run.rebuildDue || rebuildInterval-model.ReliabilityBlockDuration < markerAge-time.Duration(activeSeconds)*time.Second
	}
	return run, nil
}

// Whether a run of this length is the rebuild the server plans.
func (self networkReliabilityRun) expected(elapsedSeconds int) bool {
	return self.rebuildDue && elapsedSeconds <= self.allowanceSeconds
}

func (self networkReliabilityRun) describe(alert *finding) {
	alert.observed += fmt.Sprintf(" network_window_rebuild_due=%t rebuild_allowance_s=%d", self.rebuildDue, self.allowanceSeconds)
	if self.rebuildDue {
		alert.mechanism = "This run rebuilds the seven-day network reliability window, or has just rebuilt it and computes the scores, which is long by design, but it has passed three quarters of the task's own limit. At the limit the run is cancelled, and a rebuild that is not stored yet is lost and starts again with the retry."
		alert.action = "Find what slows the rebuild's reads: compare active statements, storage latency and maintenance work during this run. Do not cancel the run, start a second one, or raise the task's limit before the cause is known."
	} else {
		alert.mechanism = "The seven-day network reliability window was not due for its daily rebuild when this run began, so the run should only have added and removed the blocks since the previous one."
		alert.action = "Find what the run waits for: compare its heartbeat, active statements and locks, and the time since the previous completed run. Do not cancel the run or start a second one before the cause is known."
	}
	alert.context += " Only the networks' own reliability charts wait for this task; the provider list and client scores do not."
	alert.verify = "The run completes, the window's marker advances, and the next runs are short again."
}
