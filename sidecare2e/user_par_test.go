//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-11 to PAR-14 (INTEGRATION.md section 11): a slow store never stalls a
// turn, the person is never blocked, and every wait is seen, named, timed and in
// the register.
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

// PAR-13: Every wait is seen, named and timed. Dana's program of two agents
// waits on her twice, once with the other agent at work and once with nothing
// else to do, and meets every other cause this stack has: each wait starts and
// ends once in the feed, the dot and the card say what it holds and for how
// long, the meter counts it once by cause, and only a long one is in the result.
func TestE2eUserPar13(t *testing.T) {
	register := readUserParRegister(t)
	withUserParStack(t, "dana-par-13", func(t testing.TB, ctx context.Context, stack *userParStack) {
		qualification := userParQualificationFor(t, "PAR-13", []string{"default"}, userParBeforeDecision, userParAfterDecision, userParAfterStore)
		runs := &userParRunLog{}
		defer stack.harness.Subscribe(runs.take)()
		lead := stack.agent(ctx, t, "par-lead", sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait, sidecar.HarnessToolAskPerson,
			sidecar.HarnessToolEvsRead, sidecar.HarnessToolEvsWrite, sidecar.HarnessToolJobWait)
		leadRunId := lead.Run().Id()
		meter := func() *sidecar.HarnessParallelMeter {
			t.Helper()
			meter, err := stack.harness.ParallelMeter(lead.Id(), leadRunId)
			if err != nil || meter == nil {
				t.Fatalf("read the run's meter: %v", err)
			}
			return meter
		}

		person := stack.meetPerson(ctx, t, lead, func(wait *userParPersonWait) {
			// one agent waits on Dana and the other works
			program := stack.awaitDot(ctx, t, leadRunId, sidecar.AgentStateWorking, 1)
			line := stack.programLine(ctx, t, program)
			if !strings.Contains(line, "● Working") || !strings.Contains(line, "1 waiting on you") || strings.Contains(line, "Waiting") {
				t.Fatalf("the program's dot does not say it works while one thing waits on Dana: %q", line)
			}
			stack.awaitPhoneDot(ctx, t, program, leadRunId, sidecar.AgentStateWorking, 1)
			before := meter()
			stack.clock.Advance(time.Minute)
			after := meter()
			if work, wall := after.WorkMs-before.WorkMs, after.WallMs-before.WallMs; wall < time.Minute.Milliseconds() ||
				work < time.Minute.Milliseconds() || (time.Minute+userParSlack).Milliseconds() < work {
				t.Fatalf("a minute of one agent's answer counts %d ms of work in %d ms", work, wall)
			}
			stack.checkCard(t, lead, map[*sidecar.HarnessWaitRecord]time.Duration{wait.approval: time.Minute})
			if line := stack.programLine(ctx, t, program); !strings.Contains(line, "waiting on your approval of evs_write") || !strings.Contains(line, "· 1 min") {
				t.Fatalf("a minute in, the program does not name what it waits on: %q", line)
			}
		}, func(wait *userParPersonWait) {
			// both wait, and nothing works
			program := stack.awaitDot(ctx, t, leadRunId, sidecar.AgentStateWaiting, 2)
			line := stack.programLine(ctx, t, program)
			if !strings.Contains(line, "○ Waiting") || !strings.Contains(line, "needs you (2)") || strings.Contains(line, "Working") {
				t.Fatalf("the program's dot does not say it only waits: %q", line)
			}
			stack.awaitPhoneDot(ctx, t, program, leadRunId, sidecar.AgentStateWaiting, 2)
			before := meter()
			stack.clock.Advance(3 * time.Minute)
			after := meter()
			moved := (3 * time.Minute).Milliseconds()
			slack := userParSlack.Milliseconds()
			for what, grew := range map[string]int64{
				"wall time":     after.WallMs - before.WallMs,
				"approval time": after.Waits[sidecar.HarnessWaitApproval] - before.Waits[sidecar.HarnessWaitApproval],
				"question time": after.Waits[sidecar.HarnessWaitPerson] - before.Waits[sidecar.HarnessWaitPerson],
			} {
				// each cause counts its own three minutes, and the wall counts them once
				if grew < moved || moved+slack < grew {
					t.Errorf("three minutes of two waits add %d ms of %s", grew, what)
				}
			}
			if work := after.WorkMs - before.WorkMs; work != 0 {
				t.Errorf("%d ms of work was counted while the whole run waited on Dana", work)
			}
			stack.checkCard(t, lead, map[*sidecar.HarnessWaitRecord]time.Duration{wait.approval: 4 * time.Minute, wait.question: 3 * time.Minute})
			qualification.at(t, stack.world, userParBeforeDecision)
		})
		qualification.at(t, stack.world, userParAfterDecision)
		checkUserPar13Result(ctx, t, stack, runs, person)

		stack.meetProviderRefusals(ctx, t, lead)
		stack.meetKeys(ctx, t, lead)
		stack.meetStoreAndJob(ctx, t, lead)
		qualification.at(t, stack.world, userParAfterStore)
		stack.meetChild(ctx, t, lead)
		phone := stack.meetPhoneAway(ctx, t)

		checkUserPar13Meter(t, stack, runs, lead, meter)
		stack.closeAgents()
		stack.waits.check(t)
		phone.check(t)
		records := slices.Concat(stack.waits.all(), phone.all())
		register.checkRecords(t, records)
		for _, cause := range userParReachableCauses {
			if !slices.ContainsFunc(records, func(record *sidecar.HarnessWaitRecord) bool { return record.Cause == cause }) {
				t.Errorf("no wait event has the cause %s", cause)
			}
		}
		qualification.report(t)
	})
}

// PAR-13's run with no waits: nothing in it takes any time on the laptop's
// clock, and its meter shows how much ran at once and no waits.
func TestE2eUserPar13NoWaits(t *testing.T) {
	withUserParStack(t, "dana-par-13-no-waits", func(t testing.TB, ctx context.Context, stack *userParStack) {
		runs := &userParRunLog{}
		defer stack.harness.Subscribe(runs.take)()
		const first, second = "Say hello.", "Say it again."
		stack.model.onText(first, userParText("Hello."))
		stack.model.onText(second, userParText("Hello again."))
		agent := stack.agent(ctx, t, "par-quick", sidecar.HarnessToolEvsRead)
		resume := stack.clock.Hold()
		defer resume()
		stack.prompt(ctx, t, agent, first)
		userProgramIdle(ctx, t, agent)
		stack.prompt(ctx, t, agent, second)
		userProgramIdle(ctx, t, agent)
		_, usages := runs.of(agent)
		if len(usages) != 2 {
			t.Fatalf("two quick answers show %d meters", len(usages))
		}
		for _, usage := range usages {
			meter := usage.ParallelMeter()
			if meter == nil || len(meter.Waits) != 0 || meter.WorkMs != 0 || meter.Parallel != 0 {
				t.Fatalf("a run that waited for nothing shows %+v", meter)
			}
		}
		if line := userParMeterLine(stack.model); !strings.Contains(line, " | parallel 0.0") || strings.Contains(line, " | waits ") {
			t.Fatalf("a run that waited for nothing reads its meter as %q", line)
		}
		stack.closeAgents()
		stack.waits.check(t)
	})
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

// PAR-14: Every wait is in the register. The code's waits and Appendix K agree
// in both directions at the tested tip, a run through every wait this stack
// reaches names only its rows, and a wait outside the helper, a changed one, a
// dropped one and a row with no reason each fail by name.
func TestE2eUserPar14(t *testing.T) {
	register := readUserParRegister(t)
	for _, finding := range slices.Concat(harnesswaits.RowFindings(register.rows), harnesswaits.CallFindings(register.rows, register.code),
		harnesswaits.StaleFindings(register.rows, register.code, harnesswaits.RowsAwaitingCode), register.blocking(t, register.sources)) {
		t.Error(finding)
	}
	if len(register.code.Calls) == 0 || len(register.rows) < 100 {
		t.Fatalf("the tested build holds %d waits and %d rows", len(register.code.Calls), len(register.rows))
	}
	for operation, reason := range harnesswaits.Exceptions {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("%s is allowed outside Wait with no reason", operation)
		}
	}
	checkUserPar14Planted(t, register)
	checkUserPar14Mismatches(t, register)
	if t.Failed() {
		return
	}

	withUserParStack(t, "dana-par-14", func(t testing.TB, ctx context.Context, stack *userParStack) {
		qualification := userParQualificationFor(t, "PAR-14", []string{"default"}, userParBeforeDecision, userParAfterDecision, userParAfterStore)
		lead := stack.agent(ctx, t, "par-lead", sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait, sidecar.HarnessToolAskPerson,
			sidecar.HarnessToolEvsRead, sidecar.HarnessToolEvsWrite, sidecar.HarnessToolJobWait)
		stack.meetPerson(ctx, t, lead, func(*userParPersonWait) {}, func(*userParPersonWait) {
			qualification.at(t, stack.world, userParBeforeDecision)
		})
		qualification.at(t, stack.world, userParAfterDecision)
		stack.meetProviderRefusals(ctx, t, lead)
		stack.meetKeys(ctx, t, lead)
		stack.meetStoreAndJob(ctx, t, lead)
		qualification.at(t, stack.world, userParAfterStore)
		stack.meetChild(ctx, t, lead)
		phone := stack.meetPhoneAway(ctx, t)
		stack.closeAgents()

		records := slices.Concat(stack.waits.all(), phone.all())
		register.checkRecords(t, records)
		reached := map[string]bool{}
		causes := map[sidecar.HarnessWaitCause]bool{}
		for _, record := range records {
			reached[record.Row], causes[record.Cause] = true, true
			if len(register.code.RowPlaces[record.Row]) == 0 {
				t.Errorf("a run waited on %s, which no call of the code names", record.Row)
			}
		}
		for _, cause := range userParReachableCauses {
			if !causes[cause] {
				t.Errorf("the run never waited on a %s", cause)
			}
		}
		rows := slices.SortedFunc(maps.Keys(reached), userParCompareRows)
		t.Logf("PAR-14 ran %d wait events over the rows %v", len(records), rows)
		qualification.report(t)
	})
}

// The third holds of PAR-14 whole: every row of a run's work is named by a call.
// It stands apart so what the code does not wait on yet is told and not hidden.
func TestE2eUserPar14EveryRow(t *testing.T) {
	register := readUserParRegister(t)
	missing := []string{}
	for _, row := range register.rows {
		if row.Cause != harnesswaits.CauseOutside && len(register.code.RowPlaces[row.Id]) == 0 {
			missing = append(missing, row.Id)
			if harnesswaits.RowsAwaitingCode[row.Id] == "" {
				t.Errorf("no wait of the code names %s, and nothing says where it waits its own way (%s)", row.Id, row.Wait)
			}
		}
	}
	if t.Failed() || len(missing) == 0 {
		return
	}
	slices.SortFunc(missing, userParCompareRows)
	t.Skipf("%d of Appendix K's rows wait their own way and not through Harness.Wait yet: %s", len(missing), strings.Join(missing, ", "))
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
		sources := maps.Clone(register.sources)
		sources[path] = []byte(source[:open] + "\t" + planted + "\n" + source[open:])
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
