//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What PAR-11 to PAR-14 (user_par_test.go) hold a run to: the store never holds a
// turn, a wait's time is counted once by its cause, and each wait is a row of the
// register.
package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/harnesswaits"
)

// Where a chaos run of PAR-13 and PAR-14 may lose EVS, beside the outage the
// store's own wait needs.
const (
	userParBeforeDecision = "while Dana's decision is awaited"
	userParAfterDecision  = "after Dana decided"
	userParAfterStore     = "after the store came back"
)

// How far a figure measured across a move of the clock may stray from the move:
// what the machine itself took meanwhile.
const userParSlack = 45 * time.Second

// userParRegister is the register as the tested build holds it: Appendix K's
// rows and the sources whose waits they list.
type userParRegister struct {
	design     []byte
	amendments []byte
	sources    map[string][]byte
	rows       []*harnesswaits.Row
	idRows     map[string]*harnesswaits.Row
	code       *harnesswaits.Code
}

func readUserParRegister(t testing.TB) *userParRegister {
	t.Helper()
	register := &userParRegister{sources: map[string][]byte{}, idRows: map[string]*harnesswaits.Row{}}
	held := sidecar.TestHookHarnessWaitSources()
	names, err := fs.Glob(held, "*")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		data, err := fs.ReadFile(held, name)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case name == "DESIGN-COMPUTE.md":
			register.design = data
		case name == "DESIGN-SECOND-PASS.md":
			register.amendments = data
		case strings.HasSuffix(name, ".go"):
			register.sources[name] = data
		}
	}
	if register.rows, err = harnesswaits.Rows(register.design, register.amendments); err != nil {
		t.Fatal(err)
	}
	for _, row := range register.rows {
		register.idRows[row.Id] = row
	}
	if register.code, err = harnesswaits.ReadCode(register.sources); err != nil {
		t.Fatal(err)
	}
	return register
}

// Every record names a row of the register, waits for its cause, holds no more
// than it may, and has its deadline and default; one with no time says why.
func (self *userParRegister) checkRecords(t testing.TB, records []*sidecar.HarnessWaitRecord) {
	t.Helper()
	for _, record := range records {
		row := self.idRows[record.Row]
		if row == nil || row.Cause == harnesswaits.CauseOutside {
			t.Errorf("a wait names %s, which is no row of a run's work: %+v", record.Row, record)
			continue
		}
		if string(record.Cause) != row.Cause || !row.Allows(string(record.Holds)) || record.Default != row.Default {
			t.Errorf("a wait of %s names cause %s, holds %s and default %q, and its row %s, %q and %q",
				record.Row, record.Cause, record.Holds, record.Default, row.Cause, row.Holds, row.Default)
		}
		if record.Deadline.IsZero() && !row.NoDeadline() && !row.EventDeadline() {
			t.Errorf("a wait of %s has no deadline, and its row says %q", record.Row, row.Deadline)
		}
	}
	if findings := harnesswaits.RowFindings(self.rows); len(findings) != 0 {
		t.Errorf("rows with no deadline and no reason: %v", findings)
	}
}

// The findings over the sources with each named file changed.
func (self *userParRegister) changed(t testing.TB, change map[string]func(string) string) *harnesswaits.Code {
	t.Helper()
	sources := maps.Clone(self.sources)
	for name, edit := range change {
		before := string(sources[name])
		after := edit(before)
		if before == "" || after == before {
			t.Fatalf("%s no longer holds what the case changes", name)
		}
		sources[name] = []byte(after)
	}
	code, err := harnesswaits.ReadCode(sources)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// The vet analyzer's findings over the Harness's files.
func (self *userParRegister) blocking(t testing.TB, sources map[string][]byte) []string {
	t.Helper()
	findings := []string{}
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		if !harnesswaits.IsHarnessFile(name) {
			continue
		}
		files := token.NewFileSet()
		file, err := parser.ParseFile(files, name, sources[name], parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		findings = append(findings, harnesswaits.BlockingFindings(name, files, file)...)
	}
	return findings
}

// Where a chaos run of PAR-11 may lose EVS for every device, beside the laptop's
// own cut.
const (
	userPar11BeforeCut    = "before the laptop loses the store"
	userPar11AfterRestart = "after the killed laptop is up again"
	userPar11BeforeSlow   = "before the store slows down"
)

// PAR-11's task from its first notes to the last entry, wherever its store is.
func runUserPar11(ctx context.Context, t testing.TB, rig *userPar11Rig, closing *parWaitCase) {
	t.Helper()
	qualification := closing.qualification
	running := startUserPar11Laptop(ctx, t, rig.input)
	defer func() {
		// what the laptop tried again and why
		if t.Failed() {
			running.explain(t)
		}
	}()
	tools := []string{sidecar.AgentToolWorkPlan, "write"}
	agentId, runId := running.newAgent(t, "dana-field-guide", tools)
	if err := running.view.Prompt(agentId, userPar11FirstTask.prompt); err != nil {
		t.Fatal(err)
	}
	running.await(ctx, t, "the first notes", func() bool { return running.stalled })
	awaitPassiveVaultT3(t, ctx, "the first notes on the phone", func(ctx context.Context) (bool, error) {
		reading := readUserPar11Run(ctx, t, rig, runId)
		reading.checkPrefix(t, &userPar11FirstTask)
		return 0 < len(reading.callIds), nil
	})
	qualification.at(t, rig.world, userPar11BeforeCut)

	// the laptop alone loses the store, and the rest of the task goes on
	rig.link.set(true, 0)
	running.release(t)
	checkUserPar11Turns(t, &userPar11FirstTask, running.finished(ctx, t, agentId))
	running.pace(t, agentId)
	reading := readUserPar11Run(ctx, t, rig, runId)
	reading.checkPrefix(t, &userPar11FirstTask)
	// the plan and each turn before the one that stalled
	if len(reading.callIds) > userPar11FirstTask.stallAt {
		t.Fatalf("the phone shows %d calls of a laptop cut off after %d", len(reading.callIds), userPar11FirstTask.stallAt)
	}
	running.kill(t)
	rig.input.Away = true
	running = startUserPar11Laptop(ctx, t, rig.input)
	defer func() { running.close(t) }()
	if refused, _ := rig.link.set(true, 0); refused == 0 {
		t.Fatal("the cut-off laptop never tried the store, so nothing was shown to wait for it")
	}
	if again := readUserPar11Run(ctx, t, rig, runId); len(again.view.Nodes) != len(reading.view.Nodes) {
		t.Fatalf("the run grew from %d to %d entries on the phone with its laptop cut off", len(reading.view.Nodes), len(again.view.Nodes))
	}
	// back on the store, the journal the kill left holds every entry
	rig.link.set(false, 0)
	qualification.at(t, rig.world, userPar11AfterRestart)
	first := awaitUserPar11Run(ctx, t, rig, runId, &userPar11FirstTask)
	checkUserPar11Phone(ctx, t, rig.phone, runId, len(first.view.Nodes))
	qualification.at(t, rig.world, userPar11BeforeSlow)

	// opening a session claims it at the store and reads the person's settings there; its turns then need neither
	secondAgentId, secondRunId := running.newAgent(t, "dana-index", tools)
	rig.link.set(false, userPar11StoreDelay)
	if err := running.view.Prompt(secondAgentId, userPar11SecondTask.prompt); err != nil {
		t.Fatal(err)
	}
	checkUserPar11Turns(t, &userPar11SecondTask, running.finished(ctx, t, secondAgentId))
	if longest := running.pace(t, secondAgentId); userPar11StoreDelay/2 <= longest {
		t.Errorf("the task stood still for %v while each answer of the store took %v", longest, userPar11StoreDelay)
	}
	early := readUserPar11Run(ctx, t, rig, secondRunId)
	early.checkPrefix(t, &userPar11SecondTask)
	if _, slowed := rig.link.set(false, 0); slowed == 0 {
		t.Fatal("no answer of the store was slowed while the second task ran")
	}
	second := awaitUserPar11Run(ctx, t, rig, secondRunId, &userPar11SecondTask)
	if len(second.view.Nodes) <= 2*len(early.view.Nodes) {
		t.Errorf("%d of the second task's %d entries had landed when its turns ended", len(early.view.Nodes), len(second.view.Nodes))
	}
	checkUserPar11Phone(ctx, t, rig.phone, secondRunId, len(second.view.Nodes))
	// the first run's entries are as they were: nothing sent twice after the kill
	if again := readUserPar11Run(ctx, t, rig, runId); len(again.view.Nodes) != len(first.view.Nodes) {
		t.Errorf("the first run went from %d to %d entries", len(first.view.Nodes), len(again.view.Nodes))
	}
	private := []string{}
	for _, task := range []*userPar11Task{&userPar11FirstTask, &userPar11SecondTask} {
		private = append(private, task.prompt, task.answer(), task.card(1), task.card(task.turns))
	}
	rig.checkPrivate(t, private)
	closing.plant(private...)
	closing.showRuns(ctx, t, "phone", rig.record, rig.vaultId, private...)
	closing.parRunShown(t, "laptop", "its second run", running.of(secondAgentId), userPar11SecondTask.answer())
	closing.finish(ctx, t)
}

// The runs list of the phone's app shows the run, whole and written by the laptop.
func checkUserPar11Phone(ctx context.Context, t testing.TB, phone *userSdkPhone, runId sidecar.Id, nodeCount int) {
	t.Helper()
	view := userBot4PhoneView(t, phone.app)
	runs := userBot4Decode[sidecar.SessionSizes](t, func() (string, error) { return view.Runs(`{}`) })
	for _, run := range runs.Runs {
		if run.RunId == runId {
			if run.NodeCount != nodeCount || run.WithheldCount != 0 || run.DroppedCount != 0 {
				t.Errorf("the phone's list shows %d entries of the run, %d withheld and %d dropped, want %d whole",
					run.NodeCount, run.WithheldCount, run.DroppedCount, nodeCount)
			}
			return
		}
	}
	t.Errorf("the phone's list of %d runs does not show %s", len(runs.Runs), runId)
}

// Where a chaos run of PAR-12 may lose EVS.
const (
	userPar12BeforeHolds = "before Sam's first run is held"
	userPar12BetweenRuns = "between two states that hold a run"
	userPar12BeforePhone = "before Sam goes on from his phone"
)

// A run held by a tool stays in the foreground for as long as the case holds it,
// so the call is not the job state's.
func userPar12Settings(settings *sidecar.SidecarSettings) {
	harness := *settings.Harness
	harness.JobForegroundLimit = 10 * time.Minute
	settings.Harness = &harness
}

// userParRunLog is what a person reads of the runs as they go: each turn's meter
// and each run's result.
type userParRunLog struct {
	stateLock sync.Mutex
	usages    []*sidecar.HarnessEvent
	ends      []*sidecar.HarnessEvent
}

func (self *userParRunLog) take(event *sidecar.HarnessEvent) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch event.Type {
	case sidecar.HarnessEventUsage:
		self.usages = append(self.usages, event)
	case sidecar.HarnessEventAgentEnd:
		self.ends = append(self.ends, event)
	}
}

// The agent's results so far and its turns' meters, in order.
func (self *userParRunLog) of(agent sidecar.HarnessAgent) (ends, usages []*sidecar.HarnessEvent) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, event := range self.ends {
		if event.Agent == agent.Id().String() {
			ends = append(ends, event)
		}
	}
	for _, event := range self.usages {
		if event.Agent == agent.Id().String() {
			usages = append(usages, event)
		}
	}
	return ends, usages
}

// The newest meter line a model read.
func userParMeterLine(model *userParModel) string {
	line := ""
	for _, call := range model.answered() {
		if call.Request == nil {
			continue
		}
		for _, message := range call.Request.Messages {
			if message == nil {
				continue
			}
			for text := range strings.Lines(message.Text()) {
				if strings.Contains(text, "[sidecar] turn ") {
					line = strings.TrimSpace(text)
				}
			}
		}
	}
	return line
}

// The run's results name the two waits that lasted over two minutes, once each,
// by the call and the question they held, and no shorter one.
func checkUserPar13Result(ctx context.Context, t testing.TB, stack *userParStack, runs *userParRunLog, person *userParPersonWait) {
	t.Helper()
	ends, _ := runs.of(person.lead)
	if len(ends) == 0 {
		t.Fatal("the program's run ended with no result")
	}
	var out bytes.Buffer
	renderer := sidecar.NewHarnessTerminalRenderer(&sidecar.HarnessTerminalRendererArgs{Out: &out})
	for _, end := range ends {
		renderer.Render(ctx, end)
	}
	named := []string{}
	for line := range strings.Lines(out.String()) {
		if at := strings.Index(line, "Waited "); 0 <= at {
			named = append(named, strings.TrimSpace(line[at:]))
		}
	}
	slices.Sort(named)
	want := []string{}
	for _, end := range []*sidecar.HarnessWaitRecord{person.approvalEnd, person.questionEnd} {
		want = append(want, fmt.Sprintf("Waited %d min on %s", end.DurationMs/time.Minute.Milliseconds(), end.On))
	}
	slices.Sort(want)
	if !slices.Equal(named, want) {
		t.Fatalf("the result names the waits %q, want %q", named, want)
	}
	if took := time.Duration(person.approvalEnd.DurationMs) * time.Millisecond; took < 4*time.Minute || 5*time.Minute <= took ||
		!strings.Contains(person.approvalEnd.On, "your approval of evs_write") || person.approvalEnd.CallId != "save-checklist" {
		t.Fatalf("four minutes on Dana's approval read as %+v", person.approvalEnd)
	}
}

// The last meter's waits are the run's wait events by cause, its parallel is
// work over wall time, and the line the model reads says the same.
func checkUserPar13Meter(t testing.TB, stack *userParStack, runs *userParRunLog, lead sidecar.HarnessAgent, read func() *sidecar.HarnessParallelMeter) {
	t.Helper()
	runIds := []sidecar.Id{}
	for _, agent := range stack.harness.Agents() {
		runIds = append(runIds, agent.Run().Id())
	}
	waited, counts := stack.waits.byCause(runIds...)
	meter := read()
	for _, cause := range slices.Sorted(maps.Keys(waited)) {
		// an event floors its own time to a millisecond, and the meter only their sum
		if short := meter.Waits[cause] - waited[cause]; short < 0 || counts[cause] < short {
			t.Errorf("the meter counts %d ms waiting on a %s, and the run's %d wait events %d ms", meter.Waits[cause], cause, counts[cause], waited[cause])
		}
	}
	for cause := range meter.Waits {
		if counts[cause] == 0 {
			t.Errorf("the meter counts time waiting on a %s and no wait event does", cause)
		}
	}
	_, usages := runs.of(lead)
	var previous *sidecar.HarnessParallelMeter
	for i, usage := range usages {
		meter := usage.ParallelMeter()
		if meter == nil {
			t.Fatalf("turn %d's meter does not read", i+1)
		}
		if 0 < meter.WallMs && meter.Parallel != float64(meter.WorkMs)/float64(meter.WallMs) {
			t.Errorf("turn %d's parallel is %v for %d ms of work in %d ms", i+1, meter.Parallel, meter.WorkMs, meter.WallMs)
		}
		if previous != nil && (meter.WallMs < previous.WallMs || meter.WorkMs < previous.WorkMs) {
			t.Errorf("turn %d's meter goes back: %+v after %+v", i+1, meter, previous)
		}
		previous = meter
	}
	if line := userParMeterLine(stack.model); !strings.Contains(line, " | waits ") || !strings.Contains(line, "approval 4 min") ||
		!strings.Contains(line, "person 3 min") || !strings.Contains(line, " | parallel ") {
		t.Errorf("the meter the agent reads is %q", line)
	}
}

// A test build with one blocking operation planted in a tool fails the vet
// analyzer at its file and line, whichever way it blocks, and the same
// operation with a name in the exceptions does not.
func checkUserPar14Planted(t testing.TB, register *userParRegister) {
	t.Helper()
	const path, function = "harness_tool_evs.go", "func harnessEvsReadCall("
	source := string(register.sources[path])
	start := strings.Index(source, function)
	if start < 0 {
		t.Fatalf("%s no longer holds %s", path, function)
	}
	open := start + strings.Index(source[start:], "{\n") + len("{\n")
	line := 1 + strings.Count(source[:open], "\n")
	for _, planted := range []string{"<-ctx.Done()", "time.Sleep(time.Second)", "sync.NewCond(&sync.Mutex{}).Wait()"} {
		sources := map[string][]byte{path: []byte(source[:open] + "\t" + planted + "\n" + source[open:])}
		want := fmt.Sprintf("%s:%d: %s in harnessEvsReadCall must use Harness.Wait", path, line, planted)
		if findings := register.blocking(t, sources); !slices.Equal(findings, []string{want}) {
			t.Errorf("a planted %s is found as %q, want %q", planted, findings, want)
		}
	}
	// the same receive where its reason names it: an MCP caller's own poll
	if findings := register.blocking(t, map[string][]byte{"harness_subagent.go": []byte(
		"package sidecar\nfunc (self *poll) Wait() { <-changed }\nfunc (self *poll) Other() { <-changed }\n")}); len(findings) != 1 ||
		!strings.HasPrefix(findings[0], "harness_subagent.go:3: ") {
		t.Errorf("an exception allows more than the operation it names: %q", findings)
	}
}

// A wait whose cause, holds, deadline or default differs from its row's fails
// naming both, a row whose wait is gone is stale, one no row holds is told, and
// a row with no deadline must say why.
func checkUserPar14Mismatches(t testing.TB, register *userParRegister) {
	t.Helper()
	const path = "harness_tool_jobs.go"
	const literal = `&HarnessWait{Row: "K-24", Cause: HarnessWaitJob, Holds: HarnessWaitHoldsAgent,`
	at := ""
	for _, call := range register.code.Calls {
		if call.Row == "K-24" {
			at = call.At
		}
	}
	if !strings.HasPrefix(at, path+":") {
		t.Fatalf("job_wait's wait stands at %q", at)
	}
	replace := func(before, after string) map[string]func(string) string {
		return map[string]func(string) string{path: func(source string) string { return strings.Replace(source, before, after, 1) }}
	}
	for _, mismatch := range []struct {
		change map[string]func(string) string
		want   string
	}{
		{change: replace(literal, strings.Replace(literal, "HarnessWaitJob", "HarnessWaitStore", 1)), want: at + ": K-24 has cause store, want job"},
		{change: replace(literal, strings.Replace(literal, "HoldsAgent", "HoldsSession", 1)), want: at + ": K-24 cannot hold session"},
		{change: replace("Deadline: deadline}, changed", "}, changed"), want: at + ": K-24 needs a deadline"},
		{change: replace(literal, literal+` Default: "waits on",`), want: at + `: K-24 has default "waits on"`},
		{change: replace(`Row: "K-24"`, `Row: "K-9999"`), want: "K-9999 is no row of a run's work in Appendix K"},
	} {
		findings := harnesswaits.CallFindings(register.rows, register.changed(t, mismatch.change))
		if len(findings) != 1 || !strings.Contains(findings[0], mismatch.want) {
			t.Errorf("a changed wait is found as %q, want %q", findings, mismatch.want)
		}
	}

	gone := register.changed(t, replace(`Row: "K-24"`, `Row: ""`))
	if findings := harnesswaits.StaleFindings(register.rows, gone, harnesswaits.RowsAwaitingCode); len(findings) != 1 ||
		!strings.HasPrefix(findings[0], "Appendix K's K-24 is stale") {
		t.Errorf("a row whose wait the code no longer makes is found as %q", findings)
	}
	row := register.idRows["K-35"]
	if row == nil || !row.NoDeadline() || bytes.Count(register.design, []byte("| "+row.Deadline+" |")) != 1 {
		t.Fatalf("Appendix K's K-35 no longer says why it has no deadline: %+v", row)
	}
	silent := bytes.Replace(register.design, []byte("| "+row.Deadline+" |"), []byte("| none |"), 1)
	rows, err := harnesswaits.Rows(silent, register.amendments)
	if err != nil {
		t.Fatal(err)
	}
	if findings := harnesswaits.RowFindings(rows); len(findings) != 1 || !strings.Contains(findings[0], "K-35 has no deadline and does not say why") {
		t.Errorf("a row with no deadline and no reason is found as %q", findings)
	}
}
