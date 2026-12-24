// The daily rebuild of the seven-day network reliability window is a long run
// by design; the duration history of UpdateNetworkReliabilities cannot show it.
package monitor

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/urnetwork/server/model"
)

const networkReliabilityTask = "UpdateNetworkReliabilities"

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
	// the run began with a rebuild due, so it reads the whole window
	rebuildDue bool
	// how long a rebuild may take before it counts as stuck
	allowanceSeconds int
}

// activeSeconds is the run's length by its heartbeat, zero when unknown. The
// marker changes only when a run completes, so it still shows what this run
// found. A window that came of age while the run was under way does not explain
// the run's length; without a heartbeat that cannot be told apart, and a due
// rebuild counts.
func readNetworkReliabilityRun(ctx context.Context, env *probeEnv, activeSeconds int, maxTimeSeconds int) (networkReliabilityRun, error) {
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
	rebuildInterval := model.DefaultClientReliabilitySettings().NetworkReanchorInterval
	if 0 < rebuildInterval {
		age := time.Duration(blocksSinceRebuild)*model.ReliabilityBlockDuration - time.Duration(activeSeconds)*time.Second
		// the run's start is known to within one block
		run.rebuildDue = run.rebuildDue || rebuildInterval-model.ReliabilityBlockDuration < age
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
		alert.mechanism = "This run rebuilds the seven-day network reliability window, which is long by design, but it has passed three quarters of the task's own limit. At the limit the run is cancelled, its reads are lost, and the retry starts the rebuild again."
		alert.action = "Find what slows the rebuild's reads: compare active statements, storage latency and maintenance work during this run. Do not cancel the run, start a second one, or raise the task's limit before the cause is known."
	} else {
		alert.mechanism = "The seven-day network reliability window was not due for its daily rebuild when this run began, so the run should only have added and removed the blocks since the previous one."
		alert.action = "Find what the run waits for: compare its heartbeat, active statements and locks, and the time since the previous completed run. Do not cancel the run or start a second one before the cause is known."
	}
	alert.context += " Only the networks' own reliability charts wait for this task; the provider list and client scores do not."
	alert.verify = "The run completes, the window's marker advances, and the next runs are short again."
}
