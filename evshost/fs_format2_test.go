//go:build sidecar_localstack && sidecar_testhooks

// Format 2's schedules on T3 (EVS2-M10-31; §22.8's FS-64 to FS-66, FS-68, FS-91, FS-94 and FS-95): the versioning turns,
// rules, kinds and lock, the reuse copy racing a DROP, the shared inline record and the refused drops that
// sidecartest/fault registers and builds, on T3's Nets, where sidecart3 names this package's block as each world's
// instances, so every push, dry run, DROP and read goes through server/cli/evs's handler on the private Redis and the
// local stack's MinIO. The drop job, its dry runs and the evacuation run as the world runs them on T2, with the
// engine settings the tier gives taskworker's jobs; taskworker's own process is not hosted here.
//
// What T3 proves is the commit side. A drop job's start and a purge sweep's deletes wait on each cluster's settle flag
// (FileCluster.SettlePassed, FS-114), and the local stack's sidecar.yml names no settle_passed_build for its
// clusters, so here every schedule holds the job to that wait, with no drop moved and no segment deleted
// (fault's fsDropSettled), and the deletes, the job's refusals and what readers see after them run on T2 alone.
//
// The purge's cases, FS-64 to FS-66, are the exception (owner decision 1586): their Nets record the build the stack's
// MinIO reports, as an operator does once the settle suite passed (Settings.SettleRecorded), so the replaced content is
// deleted from a real store here, and what readers see after it is read from that store.
//
// The schedules hold instances at barriers, so this needs sidecar_testhooks; the stack must be up
// (sidecar/local/stack.sh), and these fail rather than skip without it.

package evshost_test

import (
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/fault"

	"github.com/urnetwork/server/sidecart3"
)

// The registered case of a row with real deletion on the stack's store.
func runRowDeletingOnT3(t *testing.T, rowId string) {
	fsCommitTestEnv().Run(t, func(tb testing.TB) {
		settings := sidecart3.DefaultSettings()
		settings.SettleRecorded = true
		if fault.DefaultCatalog().Case(rowId, "").StoreClock {
			settings.StoreClock = sidecart3.DefaultStoreClockSettings()
		}
		sidecart3.RunRow(tb, rowId, "", sidecart3.RuleSettings(tb, settings))
	})
}

func TestFs64OnT3(t *testing.T) {
	runRowDeletingOnT3(t, "FS-64")
}

func TestFs65OnT3(t *testing.T) {
	runRowDeletingOnT3(t, "FS-65")
}

func TestFs66OnT3(t *testing.T) {
	runRowDeletingOnT3(t, "FS-66")
}

func TestFs68OnT3(t *testing.T) {
	fsCommitTestEnv().Run(t, func(tb testing.TB) {
		sidecart3.RunRow(tb, "FS-68", "", nil)
	})
}

func TestFs68RulesOnT3(t *testing.T) {
	runClauseOnT3(t, "FS-68", "rules")
}

func TestFs68PlatformRuleOnT3(t *testing.T) {
	runClauseOnT3(t, "FS-68", "platform rule")
}

func TestFs68ConfigOnT3(t *testing.T) {
	runClauseOnT3(t, "FS-68", "config")
}

func TestFs68MailcfgOnT3(t *testing.T) {
	runClauseOnT3(t, "FS-68", "mailcfg")
}

func TestFs68LockOnT3(t *testing.T) {
	runClauseOnT3(t, "FS-68", "lock")
}

func TestFs91OnT3(t *testing.T) {
	fsCommitTestEnv().Run(t, func(tb testing.TB) {
		sidecart3.RunRow(tb, "FS-91", "", nil)
	})
}

// The copy released within §11.8's window after the DROP (QD-1105), with the store clock the row's case is flagged
// for.
func TestFs91WithinTheWindowOnT3(t *testing.T) {
	fsCommitTestEnv().Run(t, func(tb testing.TB) {
		settings := sidecart3.DefaultSettings()
		if fault.DefaultCatalog().Case("FS-91", "").StoreClock {
			settings.StoreClock = sidecart3.DefaultStoreClockSettings()
		}
		fault.RunClause(tb, "FS-91", "within the window", fault.Fs91ReleasedWithinTheWindow, sidecart3.RuleSettings(tb, settings))
	})
}

func TestFs94OnT3(t *testing.T) {
	fsCommitTestEnv().Run(t, func(tb testing.TB) {
		sidecart3.RunRow(tb, "FS-94", "", nil)
	})
}

func TestFs94RecordClassOnT3(t *testing.T) {
	runClauseOnT3(t, "FS-94", "record class")
}

func TestFs95OnT3(t *testing.T) {
	fsCommitTestEnv().Run(t, func(tb testing.TB) {
		sidecart3.RunRow(tb, "FS-95", "", nil)
	})
}

func TestFs95LockedOnT3(t *testing.T) {
	runClauseOnT3(t, "FS-95", "locked")
}

func TestFs95ConfigOnT3(t *testing.T) {
	runClauseOnT3(t, "FS-95", "config")
}

func TestFs95MailcfgOnT3(t *testing.T) {
	runClauseOnT3(t, "FS-95", "mailcfg")
}

func TestFs95OwnerBoundOnT3(t *testing.T) {
	runClauseOnT3(t, "FS-95", "owner-bound")
}

func TestFs95ListMissingAVersionOnT3(t *testing.T) {
	runClauseOnT3(t, "FS-95", "list missing a version")
}

func TestFs95ListAddingAVersionOnT3(t *testing.T) {
	runClauseOnT3(t, "FS-95", "list adding a version")
}
