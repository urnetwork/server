// The legacy export's bounds, floors and texts without a database: what the
// settings refuse, what the statistics and the epochs say, when a step may
// start, and the statements made from a definition.
package server

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// Default settings of an export from a Monday.
func testLegacyExportSettings() *ContractLegacyExportSettings {
	settings := DefaultContractLegacyExportSettings()
	settings.FromWeek = time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	return settings
}

// The defaults are the owner's bounds, and a statement that queues behind the
// swap never waits as long as the application's lock timeout.
func TestContractLegacyExportDefaults(t *testing.T) {
	settings := testLegacyExportSettings()
	connect.AssertEqual(t, settings.Validate(), nil)
	connect.AssertEqual(t, settings.FloorBytes, 1000*gibibyte)
	connect.AssertEqual(t, settings.StatementTimeout, 60*time.Second)
	connect.AssertEqual(t, settings.XidAgeMax, int64(600_000_000))
	connect.AssertEqual(t, settings.MxidAgeMax, int64(200_000_000))
	connect.AssertEqual(t, settings.DbXidAgeMax, int64(1_000_000_000))
	connect.AssertEqual(t, settings.Horizon, 18*24*time.Hour)
	connect.AssertEqual(t, settings.DropWithinHorizon, false)
	connect.AssertEqual(t, settings.SnAmendedFromEpoch, int64(0))
	connect.AssertEqual(t, settings.CancelRoutine, false)
	if PgLockTimeout <= settings.SwapLockTimeout+settings.SwapWorkTimeout {
		t.Errorf("a statement queued behind the swap can wait %s, the application's bound is %s", settings.SwapLockTimeout+settings.SwapWorkTimeout, PgLockTimeout)
	}
	if time.Second < settings.LockTimeout {
		t.Errorf("an exclusive request outside the swap waits %s", settings.LockTimeout)
	}
}

// The swap leaves a leaf to its vacuum from 600M transaction ids (owner
// 2026-12-08, from 400M): a leaf just under it is swapped, one at it waits,
// and the multixact bound stays at 200M.
func TestContractLegacyExportLeavesOldLeavesToTheirVacuum(t *testing.T) {
	settings := testLegacyExportSettings()
	for _, test := range []struct {
		xidAge  int64
		mxidAge int64
		waits   bool
	}{
		{400_000_000, 0, false},
		{599_999_999, 0, false},
		{600_000_000, 0, true},
		{600_000_001, 0, true},
		{0, 199_999_999, false},
		{0, 200_000_000, true},
	} {
		if waits := settings.leftToVacuum(test.xidAge, test.mxidAge); waits != test.waits {
			t.Errorf("a leaf %d transaction ids and %d multixacts old: left to its vacuum %t, want %t", test.xidAge, test.mxidAge, waits, test.waits)
		}
	}
}

// Every setting outside its bounds is refused by name, and the zero settings
// are refused by all of them.
func TestContractLegacyExportValidateRefuses(t *testing.T) {
	for name, test := range map[string]struct {
		change func(settings *ContractLegacyExportSettings)
		text   string
	}{
		"no first week":              {func(s *ContractLegacyExportSettings) { s.FromWeek = time.Time{} }, "is not a Monday"},
		"a first week on a Tuesday":  {func(s *ContractLegacyExportSettings) { s.FromWeek = s.FromWeek.Add(24 * time.Hour) }, "is not a Monday"},
		"a first week past midnight": {func(s *ContractLegacyExportSettings) { s.FromWeek = s.FromWeek.Add(time.Microsecond) }, "is not a Monday"},
		"no kept contract":           {func(s *ContractLegacyExportSettings) { s.MaxKeepContracts = 0 }, "the keep bound"},
		"a keep bound past 200,000":  {func(s *ContractLegacyExportSettings) { s.MaxKeepContracts = 200_001 }, "the keep bound"},
		"a horizon under the reaper's floor": {func(s *ContractLegacyExportSettings) {
			s.Horizon = ContractDayRetentionFloor - time.Microsecond
		}, "below the reaper's floor"},
		"a negative settle time":    {func(s *ContractLegacyExportSettings) { s.CloseSettleTime = -1 }, "close settle time"},
		"a close age under a week":  {func(s *ContractLegacyExportSettings) { s.MinCloseAge = 7*24*time.Hour - 1 }, "least close age"},
		"an SN margin under a day":  {func(s *ContractLegacyExportSettings) { s.SnMargin = 24*time.Hour - 1 }, "SN margin"},
		"a negative epoch":          {func(s *ContractLegacyExportSettings) { s.SnAmendedFromEpoch = -1 }, "amended epoch"},
		"a statement past 60 s":     {func(s *ContractLegacyExportSettings) { s.StatementTimeout = 60*time.Second + 1 }, "statement bound"},
		"no statement bound":        {func(s *ContractLegacyExportSettings) { s.StatementTimeout = 0 }, "statement bound"},
		"a lock wait past a second": {func(s *ContractLegacyExportSettings) { s.LockTimeout = time.Second + 1 }, "the lock wait"},
		"no lock wait":              {func(s *ContractLegacyExportSettings) { s.LockTimeout = 0 }, "the lock wait"},
		"a swap wait that reaches the application's": {func(s *ContractLegacyExportSettings) {
			s.SwapLockTimeout = PgLockTimeout - s.MaxLockedCheck
		}, "the swap's lock wait"},
		"no swap wait":                  {func(s *ContractLegacyExportSettings) { s.SwapLockTimeout = 0 }, "the swap's lock wait"},
		"work within its checks":        {func(s *ContractLegacyExportSettings) { s.SwapWorkTimeout = s.MaxLockedCheck }, "the swap's work bound"},
		"work past 5 s":                 {func(s *ContractLegacyExportSettings) { s.SwapWorkTimeout = 5*time.Second + 1 }, "the swap's work bound"},
		"no bound of the locked checks": {func(s *ContractLegacyExportSettings) { s.MaxLockedCheck = 0 }, "the checks under the locks"},
		"no bound of a round trip":      {func(s *ContractLegacyExportSettings) { s.MaxRoundTrip = 0 }, "a round trip"},
		"no batch":                      {func(s *ContractLegacyExportSettings) { s.MinBatchRows = 0 }, "the batch sizes"},
		"batches out of order":          {func(s *ContractLegacyExportSettings) { s.BatchRows = s.MinBatchRows - 1 }, "the batch sizes"},
		"no rate":                       {func(s *ContractLegacyExportSettings) { s.MaxRowsPerSecond = 0 }, "the rate"},
		"no window":                     {func(s *ContractLegacyExportSettings) { s.MinVerifyWindow = 0 }, "the verify windows"},
		"windows out of order":          {func(s *ContractLegacyExportSettings) { s.VerifyWindow = s.MinVerifyWindow - 1 }, "the verify windows"},
		"no admission":                  {func(s *ContractLegacyExportSettings) { s.LockSettings.MaxTransactionAge = 0 }, "the admission's"},
		"no attempt":                    {func(s *ContractLegacyExportSettings) { s.SwapAttempts = 0 }, "the admission's"},
		"no attempt at a step's lock":   {func(s *ContractLegacyExportSettings) { s.LockAttempts = 0 }, "the admission's"},
		"a floor under 500 GiB":         {func(s *ContractLegacyExportSettings) { s.FloorBytes = 500*gibibyte - 1 }, "free space floor"},
		"rows of no size":               {func(s *ContractLegacyExportSettings) { s.BytesPerRow = 0 }, "a size"},
		"no kept batch":                 {func(s *ContractLegacyExportSettings) { s.KeepBatchContracts = 0 }, "a size"},
		"no undo rows":                  {func(s *ContractLegacyExportSettings) { s.MaxKeepDiffRows = 0 }, "a size"},
	} {
		settings := testLegacyExportSettings()
		test.change(settings)
		err := settings.Validate()
		if err == nil || !strings.Contains(err.Error(), test.text) {
			t.Errorf("%s: %v, want a refusal of %q", name, err, test.text)
		} else if strings.Contains(err.Error(), "; ") {
			t.Errorf("%s is refused for more than itself: %v", name, err)
		}
	}
	if err := (&ContractLegacyExportSettings{}).Validate(); err == nil || strings.Count(err.Error(), "; ") < 10 {
		t.Errorf("empty settings: %v", err)
	}
}

// The steps that take an exclusive lock start outside the payout, the nightly
// deploy and the day leaves' midnight, to the minute.
func TestContractLegacyExportClosedWindows(t *testing.T) {
	for text, closed := range map[string]bool{
		// Saturday 2026-12-05 to Sunday
		"2026-12-05T17:59:59Z": false,
		"2026-12-05T18:00:00Z": true,
		"2026-12-05T19:29:59Z": true,
		"2026-12-05T19:30:00Z": false,
		"2026-12-05T21:59:59Z": false,
		"2026-12-05T22:00:00Z": true,
		"2026-12-06T00:00:00Z": true,
		"2026-12-06T15:59:59Z": true,
		"2026-12-06T16:00:00Z": false,
		"2026-12-06T18:00:00Z": true,
		// weekdays
		"2026-12-07T15:00:00Z": false,
		"2026-12-07T23:44:59Z": false,
		"2026-12-07T23:45:00Z": true,
		"2026-12-08T00:19:59Z": true,
		"2026-12-08T00:20:00Z": false,
		// another zone, the same instant as 18:10Z
		"2026-12-08T10:10:00-08:00": true,
	} {
		at, err := time.Parse(time.RFC3339, text)
		if err != nil {
			t.Fatal(err)
		}
		if window := contractLegacyExportClosedWindow(at); (window != "") != closed {
			t.Errorf("%s: %q, closed is %t", text, window, closed)
		}
	}
}

// What the host attests admits a step only whole and fresh: at each bound, and
// just past it.
func TestContractLegacyExportGates(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	settings := testLegacyExportSettings()
	settings.Hooks = &ContractLegacyExportHooks{Now: func() time.Time { return now }}
	gates := func(change func(gates *ContractLegacyExportGates)) *ContractLegacyExportGates {
		gates := &ContractLegacyExportGates{
			At: now, FreeBytes: settings.FloorBytes + 100*gibibyte, DeployLock: "agent=legacy-export", ValidatorIdle: settings.MinValidatorIdle,
		}
		change(gates)
		return gates
	}
	none := func(*ContractLegacyExportGates) {}
	for name, test := range map[string]struct {
		gates     *ContractLegacyExportGates
		exclusive bool
		newBytes  int64
		text      string
	}{
		"whole":                      {gates(none), true, 100 * gibibyte, ""},
		"none":                       {nil, false, 0, "not attested"},
		"no time":                    {gates(func(g *ContractLegacyExportGates) { g.At = time.Time{} }), false, 0, "not attested"},
		"as old as they may be":      {gates(func(g *ContractLegacyExportGates) { g.At = now.Add(-settings.GatesMaxAge) }), false, 0, ""},
		"too old":                    {gates(func(g *ContractLegacyExportGates) { g.At = now.Add(-settings.GatesMaxAge - 1) }), false, 0, "ago, past"},
		"a minute ahead":             {gates(func(g *ContractLegacyExportGates) { g.At = now.Add(time.Minute) }), false, 0, ""},
		"further ahead":              {gates(func(g *ContractLegacyExportGates) { g.At = now.Add(time.Minute + 1) }), false, 0, "ago, past"},
		"no deploy lock":             {gates(func(g *ContractLegacyExportGates) { g.DeployLock = "  " }), false, 0, "no deploy lock"},
		"unknown space":              {gates(func(g *ContractLegacyExportGates) { g.FreeBytes = 0 }), false, 0, "the free space is unknown"},
		"under the floor":            {gates(func(g *ContractLegacyExportGates) { g.FreeBytes = settings.FloorBytes - 1 }), false, 0, "floor"},
		"at the floor":               {gates(func(g *ContractLegacyExportGates) { g.FreeBytes = settings.FloorBytes }), false, 0, ""},
		"under the floor once run":   {gates(none), false, 100*gibibyte + 1, "floor"},
		"under the floor, frees":     {gates(func(g *ContractLegacyExportGates) { g.FreeBytes = settings.FloorBytes - 1 }), true, contractLegacyExportWritesNone, ""},
		"unknown space, frees":       {gates(func(g *ContractLegacyExportGates) { g.FreeBytes = 0 }), true, contractLegacyExportWritesNone, ""},
		"the validator busy soon":    {gates(func(g *ContractLegacyExportGates) { g.ValidatorIdle = settings.MinValidatorIdle - 1 }), true, 0, "validator"},
		"the same for a plain step":  {gates(func(g *ContractLegacyExportGates) { g.ValidatorIdle = 0 }), false, 0, ""},
		"without a word of the idle": {gates(func(g *ContractLegacyExportGates) { g.ValidatorIdle = 0 }), true, 0, "validator"},
	} {
		problems := strings.Join(settings.gateProblems(test.gates, test.exclusive, test.newBytes), "; ")
		if (test.text == "") != (problems == "") || !strings.Contains(problems, test.text) {
			t.Errorf("%s: %q, want %q", name, problems, test.text)
		}
	}
	// a closed window holds back an exclusive step alone
	now = time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC)
	fresh := gates(func(g *ContractLegacyExportGates) { g.At = now })
	if problems := settings.gateProblems(fresh, true, 0); len(problems) != 1 || !strings.Contains(problems[0], "nightly deploy") {
		t.Errorf("inside the nightly deploy: %v", problems)
	}
	connect.AssertEqual(t, len(settings.gateProblems(fresh, false, 0)), 0)
}

func testLegacyExportHistogram(start time.Time, bounds int, step time.Duration, rows int64) *ContractLegacyExportInputs {
	inputs := &ContractLegacyExportInputs{Tables: []ContractLegacyExportTable{{Table: ContractPartitionTables[0], LiveRows: rows}}}
	for i := range bounds {
		inputs.Statistics.bounds = append(inputs.Statistics.bounds, start.Add(time.Duration(i)*step))
	}
	return inputs
}

// The share of a mint range by the histogram: none before it and after it,
// whole over it, linear within a bucket. The rows follow the larger of the
// counters and the last ANALYZE.
func TestContractLegacyExportMintShare(t *testing.T) {
	const day = 24 * time.Hour
	start := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)
	inputs := testLegacyExportHistogram(start, 11, day, 1_000)
	for name, test := range map[string]struct {
		lower time.Duration
		upper time.Duration
		share float64
		rows  int64
	}{
		"whole":           {-day, 20 * day, 1, 1_000},
		"exactly whole":   {0, 10 * day, 1, 1_000},
		"before":          {-5 * day, 0, 0, 0},
		"after":           {10 * day, 20 * day, 0, 0},
		"a bucket":        {3 * day, 4 * day, 0.1, 100},
		"half a bucket":   {3 * day, 3*day + 12*time.Hour, 0.05, 50},
		"across a bound":  {3*day + 12*time.Hour, 4*day + 12*time.Hour, 0.1, 100},
		"rounded":         {0, 5 * time.Minute, 1.0 / 2880, 0},
		"rounded up":      {0, 15 * time.Minute, 1.0 / 960, 1},
		"an empty range":  {4 * day, 4 * day, 0, 0},
		"a range reverse": {5 * day, 4 * day, 0, 0},
	} {
		share := inputs.mintShare(start.Add(test.lower), start.Add(test.upper))
		if 1e-9 < max(share-test.share, test.share-share) {
			t.Errorf("%s: the share is %v, want %v", name, share, test.share)
		}
		connect.AssertEqual(t, inputs.mintRows(start.Add(test.lower), start.Add(test.upper)), test.rows)
	}
	// two equal bounds hold the rows of one instant
	inputs.Statistics.bounds[4] = inputs.Statistics.bounds[3]
	connect.AssertEqual(t, inputs.mintRows(start, start.Add(10*day)), int64(1_000))
	connect.AssertEqual(t, inputs.mintRows(start.Add(3*day), start.Add(5*day)), int64(200))
	// by the last ANALYZE when the counters were reset
	inputs.Tables[0].LiveRows, inputs.Tables[0].Reltuples = 0, 2_000
	connect.AssertEqual(t, inputs.mintRows(start, start.Add(10*day)), int64(2_000))
	connect.AssertEqual(t, inputs.statisticsProblem(), "")
	for name, unknown := range map[string]*ContractLegacyExportInputs{
		"no histogram":   testLegacyExportHistogram(start, 0, day, 1_000),
		"one bound":      testLegacyExportHistogram(start, 1, day, 1_000),
		"no rows":        testLegacyExportHistogram(start, 11, day, 0),
		"never analyzed": testLegacyExportHistogram(start, 11, day, -1),
		"no table":       {Statistics: inputs.Statistics},
	} {
		if !strings.Contains(unknown.statisticsProblem(), "ANALYZE transfer_contract_legacy") {
			t.Errorf("%s: %q", name, unknown.statisticsProblem())
		}
	}
	if rows := testLegacyExportHistogram(start, 1, day, 1_000).mintRows(start, start.Add(day)); rows != -1 {
		t.Errorf("one bound says %d rows", rows)
	}
}

// What the staged leaves take counts every captured row, and a week's leaf by
// no less than its own bytes.
func TestContractLegacyExportStageBytes(t *testing.T) {
	const day = 24 * time.Hour
	settings := testLegacyExportSettings()
	inputs := testLegacyExportHistogram(time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC), 13, day, 1_200)
	inputs.cutoverTime = time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	inputs.cutover = ContractIdFloor(inputs.cutoverTime)
	for i, week := range []time.Time{settings.FromWeek, settings.FromWeek.Add(7 * day)} {
		inputs.Archive.Leaves = append(inputs.Archive.Leaves, ContractLegacyExportLeaf{
			Leaf: "w", week: week, lower: ContractIdFloor(week), upper: ContractIdFloor(week.Add(7 * day)),
			LiveRows: []int64{10, 1_000}[i], HeapBytes: 1 << 20, IndexBytes: 1 << 10,
		})
	}
	plan := &contractLegacyExportPlan{settings: settings, inputs: inputs}
	plan.leaves, _ = inputs.weeks(settings.FromWeek)
	connect.AssertEqual(t, len(plan.leaves), 2)
	capture, merge, bytes := plan.stageSize()
	// 9 days from 11-16 to the cutover, at 100 a day
	connect.AssertEqual(t, capture, int64(900))
	connect.AssertEqual(t, merge, int64(1_010))
	// the first leaf's bytes pass its 10 rows, as the second's do its 1,000
	connect.AssertEqual(t, bytes, 900*settings.BytesPerRow+2*(1<<20+1<<10))
	inputs.Archive.Leaves[1].LiveRows = 1_000_000
	_, _, bytes = plan.stageSize()
	connect.AssertEqual(t, bytes, 900*settings.BytesPerRow+(1<<20+1<<10)+1_000_000*settings.BytesPerRow)
}

// The SN epochs' close time floor: the earliest window an amended epoch that is
// not recorded opens, less the margin. The epochs after the latest are placed
// whole epochs after it. What cannot be placed is refused.
func TestContractLegacyExportSnFloor(t *testing.T) {
	const week = 7 * 24 * time.Hour
	open := time.Date(2026, 11, 27, 18, 33, 41, 0, time.UTC)
	epoch := func(deployment int64, number int64, recorded bool, latest bool) ContractLegacyExportEpoch {
		return ContractLegacyExportEpoch{
			Deployment: deployment, Epoch: number, StartBlock: 1_000_000 + number*50_400, Recorded: recorded, Latest: latest,
			windowStart: open.Add(time.Duration(number-8) * week),
		}
	}
	main := func(change ...func(inputs *ContractLegacyExportInputs)) *ContractLegacyExportInputs {
		inputs := &ContractLegacyExportInputs{Epochs: []ContractLegacyExportEpoch{
			epoch(1, 8, false, true), epoch(1, 5, true, false), epoch(1, 6, true, false), epoch(1, 7, false, false),
		}}
		for _, change := range change {
			change(inputs)
		}
		return inputs
	}
	const margin = 48 * time.Hour
	for name, test := range map[string]struct {
		inputs  *ContractLegacyExportInputs
		amended int64
		floor   time.Time
		problem string
	}{
		"nothing signed off":             {main(), 0, open.Add(-week), ""},
		"amended from a recorded epoch":  {main(), 6, open.Add(-week), ""},
		"amended from an open epoch":     {main(), 7, open.Add(-week), ""},
		"amended from the latest":        {main(), 8, open, ""},
		"amended from the next":          {main(), 9, open.Add(week), ""},
		"amended from a later one":       {main(), 11, open.Add(3 * week), ""},
		"the latest counts, recorded":    {main(func(i *ContractLegacyExportInputs) { i.Epochs[0].Recorded = true; i.Epochs[3].Recorded = true }), 0, open, ""},
		"an old epoch is not recorded":   {main(func(i *ContractLegacyExportInputs) { i.Epochs[1].Recorded = false }), 0, open.Add(-3 * week), ""},
		"the same, amended after it":     {main(func(i *ContractLegacyExportInputs) { i.Epochs[1].Recorded = false }), 8, open, ""},
		"no epoch":                       {&ContractLegacyExportInputs{}, 9, time.Time{}, "missing"},
		"a v2 epoch that is not known":   {main(func(i *ContractLegacyExportInputs) { i.UnknownEpochs = 1 }), 9, time.Time{}, "cannot be placed"},
		"a window that is not placed":    {main(func(i *ContractLegacyExportInputs) { i.Epochs[0].windowStart = time.Time{} }), 9, time.Time{}, "no placed window"},
		"one epoch, amended from it":     {&ContractLegacyExportInputs{Epochs: []ContractLegacyExportEpoch{epoch(1, 8, false, true)}}, 8, open, ""},
		"one epoch, amended from a next": {&ContractLegacyExportInputs{Epochs: []ContractLegacyExportEpoch{epoch(1, 8, false, true)}}, 9, time.Time{}, "cannot be placed from one epoch"},
		"epochs of no length":            {main(func(i *ContractLegacyExportInputs) { i.Epochs[0].StartBlock = i.Epochs[3].StartBlock }), 9, time.Time{}, "the epoch length"},
		"the earliest of two deployments": {main(func(i *ContractLegacyExportInputs) {
			other := epoch(2, 9, false, true)
			other.windowStart = open.Add(-4 * week)
			i.Epochs = append(i.Epochs, other)
		}), 8, open.Add(-4 * week), ""},
	} {
		floor, _, problem := test.inputs.snAmendedFloor(test.amended, margin)
		if (test.problem == "") != (problem == "") || !strings.Contains(problem, test.problem) {
			t.Errorf("%s: %q, want %q", name, problem, test.problem)
			continue
		}
		if test.problem == "" && !floor.Equal(test.floor.Add(-margin)) {
			t.Errorf("%s: the floor is %s, want %s", name, floor, test.floor.Add(-margin))
		}
	}
	_, earliest, _ := main().snAmendedFloor(9, margin)
	connect.AssertEqual(t, earliest, open.Add(-week))

	// the earliest of the least close age, the SN floor and the horizon
	settings := testLegacyExportSettings()
	settings.SnMargin = margin
	inputs := main()
	inputs.now = open.Add(8 * 24 * time.Hour)
	settings.SnAmendedFromEpoch = 9
	closeTime, mintId, problem := inputs.keepFloors(settings)
	connect.AssertEqual(t, problem, "")
	// without F4 the 18-day horizon is the earliest
	connect.AssertEqual(t, closeTime, inputs.now.Add(-18*24*time.Hour))
	connect.AssertEqual(t, mintId, ContractIdFloor(inputs.now.Add(-18*24*time.Hour-2*time.Hour)))
	settings.DropWithinHorizon = true
	closeTime, mintId, _ = inputs.keepFloors(settings)
	connect.AssertEqual(t, closeTime, inputs.now.Add(-8*24*time.Hour))
	connect.AssertEqual(t, mintId, Id{})
	settings.SnAmendedFromEpoch = 7
	closeTime, _, _ = inputs.keepFloors(settings)
	connect.AssertEqual(t, closeTime, open.Add(-week).Add(-margin))
}

// A clone's indexes take the names of those they were cloned from, matched by
// definition; what cannot be told apart, or was not cloned, is refused.
func TestContractLegacyExportIndexRenames(t *testing.T) {
	index := func(schema string, table string, name string, columns string, primary bool) ContractLegacyExportIndex {
		kind := "INDEX"
		if primary {
			kind = "UNIQUE INDEX"
		}
		return ContractLegacyExportIndex{
			Name: name, Primary: primary, Valid: true,
			Definition: fmt.Sprintf("CREATE %s %s ON %s.%s USING btree (%s)", kind, name, schema, table, columns),
		}
	}
	source := []ContractLegacyExportIndex{
		index("public", "leaf", "leaf_pkey", "contract_id", true),
		index("public", "leaf", "leaf_close_l", "close_time", false),
		index("public", "leaf", "leaf_partial_l", "contract_id) WHERE (outcome IS NULL", false),
	}
	clone := []ContractLegacyExportIndex{
		index("work", "leaf", "leaf_close_time_idx", "close_time", false),
		index("work", "leaf", "leaf_contract_id_idx", "contract_id) WHERE (outcome IS NULL", false),
		index("work", "leaf", "leaf_pkey", "contract_id", true),
	}
	statements, err := contractLegacyExportIndexRenameSql("work", source, clone)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, statements, []string{
		`ALTER INDEX "work"."leaf_close_time_idx" RENAME TO "leaf_close_l"`,
		`ALTER INDEX "work"."leaf_contract_id_idx" RENAME TO "leaf_partial_l"`,
	})
	for name, test := range map[string]struct {
		source []ContractLegacyExportIndex
		clone  []ContractLegacyExportIndex
		text   string
	}{
		"two of one definition":    {append(slices.Clone(source), index("public", "leaf", "leaf_close_again_l", "close_time", false)), clone, "have the same definition"},
		"a clone of none":          {source, append(slices.Clone(clone), index("work", "leaf", "leaf_dispute_idx", "dispute", false)), "has no counterpart"},
		"an index without one":     {source, clone[:2], "was not cloned"},
		"one cloned twice":         {source, append(slices.Clone(clone), index("work", "leaf", "leaf_close_time_idx1", "close_time", false)), "was cloned twice"},
		"a primary key as a plain": {source, []ContractLegacyExportIndex{clone[0], clone[1], index("work", "leaf", "leaf_contract_id_key", "contract_id", false)}, "has no counterpart"},
	} {
		if _, err := contractLegacyExportIndexRenameSql("work", test.source, test.clone); err == nil || !strings.Contains(err.Error(), test.text) {
			t.Errorf("%s: %v, want %q", name, err, test.text)
		}
	}
}

// A TRUNCATE guard and a statistics object are made again on a replacement, by
// their definitions; one that names anything else is refused.
func TestContractLegacyExportCarriedDefinitions(t *testing.T) {
	guard := ContractLegacyExportTrigger{
		Name: "leaf_truncate_guard", Truncate: true, Enabled: "O",
		Definition: "CREATE TRIGGER leaf_truncate_guard BEFORE TRUNCATE ON public.leaf FOR EACH STATEMENT EXECUTE FUNCTION guard()",
	}
	statement, ok := guard.onTable("leaf", "work", "leaf")
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, statement, `CREATE TRIGGER leaf_truncate_guard BEFORE TRUNCATE ON "work"."leaf" FOR EACH STATEMENT EXECUTE FUNCTION guard()`)
	if _, ok := guard.onTable("other", "work", "leaf"); ok {
		t.Error("another table's guard was carried")
	}
	row := ContractLegacyExportTrigger{Name: "leaf_row", Row: true, Enabled: "O"}
	disabled := guard
	disabled.Enabled = "D"
	cloned := ContractLegacyExportTrigger{Name: "parent_row", Row: true, Cloned: true, Enabled: "O"}
	log := ContractLegacyExportTrigger{Name: contractLegacyExportLogTrigger, Row: true, Enabled: "A"}
	connect.AssertEqual(t, len(contractLegacyExportTriggerProblems("leaf", []ContractLegacyExportTrigger{guard, cloned, log})), 0)
	for name, trigger := range map[string]ContractLegacyExportTrigger{"its own row trigger": row, "a disabled guard": disabled} {
		if problems := contractLegacyExportTriggerProblems("leaf", []ContractLegacyExportTrigger{trigger}); len(problems) != 1 {
			t.Errorf("%s: %v", name, problems)
		}
	}

	object := ContractLegacyExportStatisticsObject{
		Schema: "public", Name: "leaf_open",
		Definition: "CREATE STATISTICS public.leaf_open ON (CASE WHEN (outcome IS NULL) THEN 1 ELSE 0 END) FROM leaf",
	}
	statement, ok = object.onTable("leaf", "work", "leaf")
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, statement, `CREATE STATISTICS "work"."leaf_open" ON (CASE WHEN (outcome IS NULL) THEN 1 ELSE 0 END) FROM "work"."leaf"`)
	if _, ok := object.onTable("other", "work", "leaf"); ok {
		t.Error("another table's statistics object was carried")
	}
	object.Schema, object.Definition = "other", strings.Replace(object.Definition, "public.", "other.", 1)
	if _, ok := object.onTable("leaf", "work", "leaf"); ok {
		t.Error("a statistics object of another schema was carried")
	}
}

// The one statement a dry run on a live database runs: a single SELECT over the
// catalog, the statistics and small tables. It names no contract row, takes no
// lock but the catalog's, and changes nothing.
func TestContractLegacyExportInputsIsOneSelect(t *testing.T) {
	sql := ContractLegacyExportInputsSql()
	if !strings.HasPrefix(sql, "SELECT json_build_object(") || strings.Contains(sql, ";") || strings.Contains(sql, "--") || strings.Contains(sql, "\n") {
		t.Fatalf("not one SELECT line: %.120s", sql)
	}
	upper := strings.ToUpper(sql)
	for _, word := range []string{"INSERT ", "UPDATE ", "DELETE ", "LOCK TABLE", "ALTER ", "CREATE TABLE", "DROP ", "TRUNCATE ", "FOR UPDATE", "FOR SHARE", "SET ", "PG_CANCEL", "PG_TERMINATE", "ADVISORY", "NEXTVAL", "TABLESAMPLE"} {
		if strings.Contains(upper, word) {
			t.Errorf("it holds %q", word)
		}
	}
	// a live relation appears as a name to look up, never as one to read
	for _, table := range append(slices.Clone(ContractPartitionTables), "st_provider_usage_archive") {
		for _, relation := range []string{table, ContractLegacyPartitionName(table)} {
			for _, from := range []string{" FROM " + relation + " ", " FROM public." + relation + " ", " JOIN " + relation + " ", " FROM ONLY "} {
				if strings.Contains(sql, from) {
					t.Errorf("it reads %q", from)
				}
			}
		}
	}
}

// A refused settings document refuses a step before a database is asked for
// anything: no plan comes of it.
func TestContractLegacyExportPlanRefusesByShape(t *testing.T) {
	settings := testLegacyExportSettings()
	inputs := &ContractLegacyExportInputs{now: time.Now().UTC()}
	_, err := newContractLegacyExportPlan("prepare", settings, inputs)
	if err == nil || !strings.Contains(err.Error(), "no legacy partition") || !strings.Contains(err.Error(), "the SN floor") {
		t.Errorf("an empty database: %v", err)
	}
	settings.FromWeek = settings.FromWeek.Add(time.Hour)
	if _, err = newContractLegacyExportPlan("prepare", settings, inputs); err == nil || !strings.Contains(err.Error(), "Monday") {
		t.Errorf("a first week that is no Monday: %v", err)
	}
	// the plan's text says so, and shows no statement it cannot make
	lines := strings.Join(ContractLegacyExportPlanText(testLegacyExportSettings(), inputs), "\n")
	if !strings.Contains(lines, "REFUSES") || strings.Contains(lines, "DETACH PARTITION") {
		t.Errorf("the plan of an empty database:\n%s", lines)
	}
}
