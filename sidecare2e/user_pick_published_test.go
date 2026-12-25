//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PICK-15: what the bench publishes, read by somebody who has the files and nothing else. The reader's shapes and its
// arithmetic are written out here from DESIGN-COMPUTE 40.5, 40.8 and 40.12 and take nothing from the picker's own code, so
// that the two agree only where the published files say enough.
package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

// Tokens by class, or each class's price in nano-USD a token.
type userPickReadClasses struct {
	Fresh      int64 `json:"fresh"`
	CacheWrite int64 `json:"cache_write"`
	CacheRead  int64 `json:"cache_read"`
	Output     int64 `json:"output"`
}

// The tokens of every class together.
func (self *userPickReadClasses) all() int64 {
	return self.Fresh + self.CacheWrite + self.CacheRead + self.Output
}

// What one call used, as the published numbers have it.
type userPickReadUsage struct {
	Tokens   userPickReadClasses `json:"tokens"`
	ActiveMs int64               `json:"active_ms"`
}

// One run's counts: what each member spent, what of it the answer kept, how long it took and whether it passed.
type userPickReadRun struct {
	Worker userPickReadUsage `json:"worker"`
	Mentor userPickReadUsage `json:"mentor"`
	Useful struct {
		Tokens   userPickReadClasses `json:"tokens"`
		Calls    int64               `json:"calls"`
		ToolMs   int64               `json:"tool_ms"`
		ActiveMs int64               `json:"active_ms"`
	} `json:"useful"`
	ElapsedMs int64 `json:"elapsed_ms"`
	Passed    bool  `json:"passed"`
}

// One model as a trial ran it, as the published numbers have it.
type userPickReadSetup struct {
	Provider     string `json:"provider"`
	Serving      string `json:"serving"`
	Quantization string `json:"quantization"`
	Parser       string `json:"parser"`
	Effort       string `json:"effort"`
	Strength     string `json:"strength"`
}

// The hash a task was committed to before its trials ran.
type userPickReadCommitment struct {
	Id     string             `json:"id"`
	Task   sidecar.PickerTask `json:"task"`
	Sha256 string             `json:"sha256"`
}

// The trials of one combination on one task, as the published numbers have them.
type userPickReadCell struct {
	Task        sidecar.PickerTask `json:"task"`
	Combination string             `json:"combination"`
	Bench       string             `json:"bench"`
	Date        string             `json:"date"`
	Worker      userPickReadSetup  `json:"worker"`
	Mentor      *userPickReadSetup `json:"mentor"`
	Trials      []*struct {
		TaskId        string          `json:"task_id"`
		Round         int64           `json:"round"`
		BudgetNanoUsd int64           `json:"budget_nano_usd"`
		Capped        bool            `json:"capped"`
		Counts        userPickReadRun `json:"counts"`
	} `json:"trials"`
}

// A results file.
type userPickReadResults struct {
	Bench       string                   `json:"bench"`
	Commitments []userPickReadCommitment `json:"commitments"`
	Previous    []*struct {
		Bench       string                   `json:"bench"`
		Commitments []userPickReadCommitment `json:"commitments"`
	} `json:"previous"`
	Cells []*userPickReadCell `json:"cells"`
}

// One model and its prices, as the published numbers have it.
type userPickReadModel struct {
	Id           string `json:"id"`
	Route        string `json:"route"`
	Provider     string `json:"provider"`
	Family       string `json:"family"`
	Serving      string `json:"serving"`
	Quantization string `json:"quantization"`
	Parser       string `json:"parser"`
	Open         bool   `json:"open"`
	Price        struct {
		NanoUsd userPickReadClasses `json:"nano_usd"`
		Watts   int64               `json:"watts"`
	} `json:"price"`
}

// How often a run is expected to succeed, and what it uses.
type userPickReadEstimate struct {
	SuccessPpm int64           `json:"success_ppm"`
	Counts     userPickReadRun `json:"counts"`
}

// What is expected of a combination no trial measured, with its low and its high end.
type userPickReadProjection struct {
	Task        sidecar.PickerTask   `json:"task"`
	Combination string               `json:"combination"`
	Source      string               `json:"source"`
	Low         userPickReadEstimate `json:"low"`
	Central     userPickReadEstimate `json:"central"`
	High        userPickReadEstimate `json:"high"`
}

// A release's projections file: its price table and what it projects.
type userPickReadRelease struct {
	Version       string            `json:"version"`
	Analysis      string            `json:"analysis"`
	Baseline      string            `json:"baseline"`
	BaselineName  string            `json:"baseline_name"`
	BaselineSetup userPickReadSetup `json:"baseline_setup"`
	PriceDate     string            `json:"price_date"`
	PriceSource   string            `json:"price_source"`
	Rates         struct {
		ReferenceNanoUsd int64 `json:"reference_nano_usd"`
		PrefillPerSecond int64 `json:"prefill_per_second"`
		DecodePerSecond  int64 `json:"decode_per_second"`
		CallMs           int64 `json:"call_ms"`
		KwhNanoUsd       int64 `json:"kwh_nano_usd"`
	} `json:"rates"`
	Models      []*userPickReadModel      `json:"models"`
	Projections []*userPickReadProjection `json:"projections"`
}

// Reads a published file into the shape the docs give it. A field nobody described fails the read, so nothing about a
// person can hide in one.
func readUserPickFile[T any](t testing.TB, what string, document []byte) *T {
	t.Helper()
	file := new(T)
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(file); err != nil {
		t.Fatalf("the published %s do not read: %v", what, err)
	}
	return file
}

// Somebody with a release's projections file and the bench's newest results file, or with the first alone.
type userPickReader struct {
	release *userPickReadRelease
	results *userPickReadResults
}

// Reads the published projections, and the results where there are some, as an outsider would.
func newUserPickReader(t testing.TB, projections, results []byte) *userPickReader {
	t.Helper()
	reader := &userPickReader{release: readUserPickFile[userPickReadRelease](t, "projections", projections), results: &userPickReadResults{}}
	if results != nil {
		reader.results = readUserPickFile[userPickReadResults](t, "results", results)
	}
	return reader
}

// The model of id, nil without one.
func (self *userPickReader) model(id string) *userPickReadModel {
	for _, model := range self.release.Models {
		if model.Id == id {
			return model
		}
	}
	return nil
}

// The result of a combination at a task, nil without one.
func (self *userPickReader) cell(task sidecar.PickerTask, combination string) *userPickReadCell {
	for _, cell := range self.results.Cells {
		if cell.Task == task && cell.Combination == combination {
			return cell
		}
	}
	return nil
}

// The projection for a combination at a task, nil without one.
func (self *userPickReader) projection(task sidecar.PickerTask, combination string) *userPickReadProjection {
	for _, projection := range self.release.Projections {
		if projection.Task == task && projection.Combination == combination {
			return projection
		}
	}
	return nil
}

// The members of a combination by its id: the worker, and its mentor or backup where it has one.
func userPickMembers(combination string) (worker string, mentor string) {
	worker, other, _ := strings.Cut(combination, "+")
	_, mentor, _ = strings.Cut(other, ":")
	return worker, mentor
}

// What a member's tokens cost: its price for each class, or for a model on the person's own device its electricity and
// never less than a hundredth of the reference price a token.
func (self *userPickReader) charge(id string, usage *userPickReadUsage) *big.Rat {
	price, tokens := self.model(id).Price, usage.Tokens
	if price.Watts == 0 {
		return big.NewRat(tokens.Fresh*price.NanoUsd.Fresh+tokens.CacheWrite*price.NanoUsd.CacheWrite+tokens.CacheRead*price.NanoUsd.CacheRead+
			tokens.Output*price.NanoUsd.Output, 1)
	}
	const wattMsPerKwh = 3_600_000_000
	electricity := new(big.Rat).SetFrac(new(big.Int).Mul(big.NewInt(price.Watts*usage.ActiveMs), big.NewInt(self.release.Rates.KwhNanoUsd)), big.NewInt(wattMsPerKwh))
	floor := big.NewRat(tokens.all()*self.release.Rates.ReferenceNanoUsd, 100)
	if electricity.Cmp(floor) < 0 {
		return floor
	}
	return electricity
}

// The finished work a combination gives for its money and time, over runs that each pass with successPpm where they pass,
// and the share of them that finish.
func (self *userPickReader) goodput(combination string, runs []*userPickReadRun, successPpm int64) (goodput *big.Rat, success *big.Rat) {
	worker, mentor := userPickMembers(combination)
	rates := self.release.Rates
	charge, useful, referenceMs, wallMs, passed := new(big.Rat), new(big.Rat), new(big.Rat), new(big.Rat), new(big.Rat)
	for _, run := range runs {
		charge.Add(charge, self.charge(worker, &run.Worker))
		if mentor != "" {
			charge.Add(charge, self.charge(mentor, &run.Mentor))
		}
		wallMs.Add(wallMs, big.NewRat(run.ElapsedMs, 1))
		if !run.Passed {
			continue
		}
		passed.Add(passed, big.NewRat(1, 1))
		kept := run.Useful
		useful.Add(useful, big.NewRat(kept.Tokens.all(), 1))
		// what the reference model needs for the same work: it reads, writes and starts each call
		referenceMs.Add(referenceMs, big.NewRat(1000*(kept.Tokens.all()-kept.Tokens.Output), rates.PrefillPerSecond))
		referenceMs.Add(referenceMs, big.NewRat(1000*kept.Tokens.Output, rates.DecodePerSecond))
		referenceMs.Add(referenceMs, big.NewRat(kept.Calls*rates.CallMs+kept.ToolMs, 1))
	}
	share := big.NewRat(successPpm, 1_000_000)
	success = new(big.Rat).Quo(new(big.Rat).Mul(passed, share), big.NewRat(int64(len(runs)), 1))
	speed := new(big.Rat).Quo(new(big.Rat).Mul(referenceMs, share), wallMs)
	if one := big.NewRat(1, 1); one.Cmp(speed) < 0 {
		speed = one
	}
	worth := new(big.Rat).Mul(new(big.Rat).Mul(useful, share), big.NewRat(rates.ReferenceNanoUsd, 1))
	return new(big.Rat).Mul(new(big.Rat).Quo(worth, charge), speed), success
}

// What the picker must show for a combination on task, worked out from the files: what was measured where the baseline was
// measured too, else what the release projects, else nothing yet. The number is cut to two digits, never rounded up.
func (self *userPickReader) tag(task sidecar.PickerTask, combination string) string {
	runs := func(cell *userPickReadCell) []*userPickReadRun {
		runs := []*userPickReadRun{}
		for _, trial := range cell.Trials {
			runs = append(runs, &trial.Counts)
		}
		return runs
	}
	worker, mentor := userPickMembers(combination)
	if self.model(worker) == nil || mentor != "" && self.model(mentor) == nil {
		return userPickNoTag
	}
	const certain = 1_000_000
	var goodput, success, reference, baseline *big.Rat
	projected := ""
	if cell, base := self.cell(task, combination), self.cell(task, self.release.Baseline); cell != nil && base != nil {
		goodput, success = self.goodput(combination, runs(cell), certain)
		reference, baseline = self.goodput(self.release.Baseline, runs(base), certain)
	} else if projection, base := self.projection(task, combination), self.projection(task, self.release.Baseline); projection != nil && base != nil {
		goodput, success = self.goodput(combination, []*userPickReadRun{&projection.Central.Counts}, projection.Central.SuccessPpm)
		reference, baseline = self.goodput(self.release.Baseline, []*userPickReadRun{&base.Central.Counts}, base.Central.SuccessPpm)
		projected = userPickProjected
	} else {
		return userPickNoTag
	}
	switch {
	case success.Sign() == 0:
		return "Can't do " + strings.ToLower(task.Label())
	case new(big.Rat).Add(success, success).Cmp(baseline) < 0:
		return "Not recommended for " + strings.ToLower(task.Label())
	}
	ratio, _ := new(big.Rat).Quo(goodput, reference).Float64()
	return userPickShown(ratio) + projected
}

// What a row says of its tag: the number, or the words in its place.
func userPickTagText(tag *sidecar.PickerTag) string {
	return cmp.Or(tag.Display, tag.Status)
}

// Works out every row of a device's picker, on every type, from the published files alone, and holds the row to it.
func (self *userPickReader) checkPicker(t testing.TB, seat *userPickSeat) {
	t.Helper()
	for _, task := range sidecar.PickerTasks() {
		view := seat.picker(t, task, true)
		if len(view.Rows) == 0 {
			t.Errorf("%s lists nothing on %s", seat.name, task.Label())
		}
		for _, row := range view.Rows {
			if want, got := self.tag(task, row.Id), userPickTagText(&row.Tag); got != want {
				t.Errorf("%s shows %q for %s on %s, and the published files give %q", seat.name, got, row.Id, task.Label(), want)
			}
		}
	}
}

// One cell whose runs a stand-in gives as evidence, for a case about what the bench publishes of runs and not about a run:
// what each member spends on one, how long it takes and how many pass. PICK-8's bench has the Harness make each run.
type userPickCount struct {
	task        sidecar.PickerTask
	combination string
	date        string
	passes      int
	worker      sidecar.PickerClasses
	mentor      sidecar.PickerClasses
	takes       time.Duration
}

// The evidence of a counted cell's runs. The answer follows from the first call, the second is wasted, and a mentor reads
// what the worker did before the last. onRun, where given, meets each run before it starts.
func (self *userPickBench) counted(count *userPickCount, onRun func(run int)) harnessbench.TagRunner {
	worker, mentor := userPickMembers(count.combination)
	runs := 0
	return func(_ context.Context, _ harnessbench.TagFixture, _ sidecar.PickerMeasurement, _ int64, _ int64) (harnessbench.TagTrial, error) {
		if onRun != nil {
			onRun(runs)
		}
		misses := userPickBenchRuns - count.passes
		wrong := (runs+1)*misses/userPickBenchRuns != runs*misses/userPickBenchRuns
		runs++
		// the mentor's advice is a tenth of the run's time, where there is a mentor
		advises := time.Duration(0)
		if mentor != "" {
			advises = count.takes / 10
		}
		works, spent, useful := (count.takes - advises).Milliseconds(), count.worker, userPickBenchUseful
		usage := func(tokens sidecar.PickerClasses, activeMs int64) sidecar.PickerUsage {
			return sidecar.PickerUsage{Tokens: tokens, ActiveMs: activeMs}
		}
		calls := []harnessbench.RecordedCall{
			{Id: "source", Usage: usage(useful, works/4)},
			{Id: "waste", Usage: usage(sidecar.PickerClasses{Fresh: spent.Fresh - 2*useful.Fresh, Read: spent.Read - 2*useful.Read, Output: spent.Output - 2*useful.Output}, works-2*(works/4))},
		}
		if mentor != "" {
			calls = append(calls, harnessbench.RecordedCall{Id: "consult", Mentor: true, Consult: true, Usage: usage(count.mentor, advises.Milliseconds())})
		}
		calls = append(calls, harnessbench.RecordedCall{Id: "answer", Depends: []string{"source"}, Usage: usage(useful, works/4)})
		trial := harnessbench.TagTrial{Id: harnessbench.RunId(sidecar.NewId()), Checker: harnessbench.CheckerPass, Record: harnessbench.RecordClean,
			CallRecord: harnessbench.RecordedRun{Calls: calls, Kept: []string{"answer"}, ElapsedMs: count.takes.Milliseconds()}}
		if wrong {
			trial.Checker = harnessbench.CheckerFail
		}
		for _, part := range []struct {
			id     string
			tokens sidecar.PickerClasses
		}{{worker, count.worker}, {mentor, count.mentor}} {
			if part.id == "" {
				continue
			}
			price := self.model(part.id).Price.NanoUsd
			trial.ChargeNanoUsd += part.tokens.Fresh*price.Fresh + part.tokens.Read*price.Read + part.tokens.Output*price.Output
		}
		return trial, nil
	}
}

// Asks the bench for the cell with those runs.
func (self *userPickBench) attempt(ctx context.Context, count *userPickCount, run harnessbench.TagRunner) error {
	worker, mentor := userPickMembers(count.combination)
	setup := func(id string) sidecar.PickerSetup {
		model := self.model(id)
		return sidecar.PickerSetup{Provider: model.Provider, Serving: model.Serving, Quantization: "fixture", Effort: "high", Strength: "strong"}
	}
	cell := sidecar.PickerMeasurement{Task: count.task, Combination: count.combination, Bench: self.tags.Results.Bench, Date: count.date, Worker: setup(worker)}
	if mentor != "" {
		reviewer := setup(mentor)
		cell.Mentor = &reviewer
	}
	return self.tags.Measure(ctx, cell, self.fixtures, nil, run)
}

// Measures each cell from its evidence.
func (self *userPickBench) count(t testing.TB, ctx context.Context, counts ...*userPickCount) {
	t.Helper()
	for _, count := range counts {
		if err := self.attempt(ctx, count, self.counted(count, nil)); err != nil {
			t.Fatalf("count %s on %s: %v", count.combination, count.task, err)
		}
	}
}

// The digest the bench must have published for a task: its size, fixture, key and checker, each after its length.
func userPickTaskSha256(fixture *harnessbench.TagFixture) string {
	digest := sha256.New()
	for _, part := range [][]byte{[]byte(fixture.Size), fixture.Fixture, fixture.Key, fixture.Checker} {
		digest.Write(binary.BigEndian.AppendUint64(nil, uint64(len(part))))
		digest.Write(part)
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// Holds the published commitments to the private tasks as they are now: eight of each type, each named once with its own
// digest.
func checkUserPickCommitments(t testing.TB, commitments []userPickReadCommitment, fixtures []harnessbench.TagFixture) {
	t.Helper()
	const taskCount = 56
	counts, digests := map[sidecar.PickerTask]int{}, map[string]string{}
	for _, commitment := range commitments {
		if _, twice := digests[commitment.Id]; twice {
			t.Errorf("the task %s is committed twice", commitment.Id)
		}
		counts[commitment.Task]++
		digests[commitment.Id] = commitment.Sha256
	}
	if len(commitments) != taskCount {
		t.Errorf("the bench committed to %d tasks, want %d", len(commitments), taskCount)
	}
	for _, task := range sidecar.PickerTasks() {
		if counts[task] != 8 {
			t.Errorf("the bench committed to %d tasks of %s", counts[task], task)
		}
	}
	for _, fixture := range fixtures {
		if want := userPickTaskSha256(&fixture); digests[fixture.Id] != want {
			t.Errorf("the task %s is committed as %q, want %q", fixture.Id, digests[fixture.Id], want)
		}
	}
}

// Holds the results file's runs of one cell to what the bench did: who served it and how, each run's task and round once,
// each member's tokens by class, its minutes, whether it passed, and of a pass what the answer kept.
func (self *userPickReader) checkRuns(t testing.TB, count *userPickCount, quantization string) {
	t.Helper()
	cell := self.cell(count.task, count.combination)
	if cell == nil {
		t.Fatalf("the results file has no %s on %s", count.combination, count.task)
	}
	worker, mentor := userPickMembers(count.combination)
	setup := func(member string, got *userPickReadSetup) {
		t.Helper()
		model := self.model(member)
		if got == nil || got.Provider != model.Provider || got.Serving != model.Serving || got.Quantization != quantization || got.Effort != "high" || got.Strength != "strong" {
			t.Errorf("%s ran as %+v", member, got)
		}
	}
	setup(worker, &cell.Worker)
	if (cell.Mentor != nil) != (mentor != "") {
		t.Errorf("%s has the mentor %+v", count.combination, cell.Mentor)
	} else if mentor != "" {
		setup(mentor, cell.Mentor)
	}
	classes := func(tokens sidecar.PickerClasses, times int64) userPickReadClasses {
		return userPickReadClasses{Fresh: times * tokens.Fresh, CacheRead: times * tokens.Read, Output: times * tokens.Output}
	}
	runs, passed := map[string]bool{}, 0
	for _, trial := range cell.Trials {
		runs[fmt.Sprintf("%s %d", trial.TaskId, trial.Round)] = true
		counts := trial.Counts
		useful := userPickReadClasses{}
		if counts.Passed {
			passed++
			useful = classes(userPickBenchUseful, 2)
		}
		if counts.Worker.Tokens != classes(count.worker, 1) || counts.Mentor.Tokens != classes(count.mentor, 1) || counts.ElapsedMs != count.takes.Milliseconds() ||
			counts.Useful.Tokens != useful || (0 < counts.Useful.ActiveMs) != counts.Passed || trial.BudgetNanoUsd <= 0 || trial.Capped {
			t.Errorf("the run %s %d of %s is published as %+v", trial.TaskId, trial.Round, count.combination, trial)
		}
	}
	if len(cell.Trials) != userPickBenchRuns || len(runs) != userPickBenchRuns || passed != count.passes || cell.Date != count.date {
		t.Errorf("%s on %s is published with %d runs, %d of them its own, %d passed, measured %s", count.combination, count.task, len(cell.Trials), len(runs), passed, cell.Date)
	}
	for _, commitment := range self.results.Commitments {
		if commitment.Task == count.task && !runs[commitment.Id+" 3"] {
			t.Errorf("%s on %s lacks the committed task %s", count.combination, count.task, commitment.Id)
		}
	}
}

// Puts a published file and its signature into the folder the docs' readers take them from, and reads them back as one of
// them who pins the release key alone.
func (self *userPickWorld) publishFile(t testing.TB, folder, name string, document []byte) (published []byte, signature []byte) {
	t.Helper()
	signature, err := self.fakePolicy.SignBytes(document, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, name)
	if err := errors.Join(os.WriteFile(path, document, 0o644), os.WriteFile(path+".sig", signature, 0o644)); err != nil {
		t.Fatal(err)
	}
	published, documentErr := os.ReadFile(path)
	signature, signatureErr := os.ReadFile(path + ".sig")
	if err := errors.Join(documentErr, signatureErr); err != nil {
		t.Fatal(err)
	}
	return published, signature
}

// The bench commits to its private tasks before it runs any, and publishes what each run came to. Somebody with the files
// alone works out every tag there is, to the digit Dana's picker shows. A task swapped after it was committed is never
// measured, and its type keeps its projections until the bench commits and runs again.
func TestE2eUserPick15(t *testing.T) {
	const (
		bench, next  = "tags-2026-12", "tags-2026-12b"
		day, nextDay = "2026-12-20", "2026-12-21"
		pair         = userPickQwen + userPickMentor + userPickQwenBig
	)
	qualification := readUserPlanQualification(t, "PICK-15", 2, "default")
	mentorSpent := sidecar.PickerClasses{Fresh: 2_000, Output: 290}
	baseline := &userPickCount{task: sidecar.PickerFiles, combination: userPickBaseline, date: day, passes: 22, worker: userPickBenchSpent(1), takes: 4 * time.Minute}
	alone := &userPickCount{task: sidecar.PickerFiles, combination: userPickQwen, date: day, passes: 20, worker: userPickBenchSpent(1), takes: 435_900 * time.Millisecond}
	paired := &userPickCount{task: sidecar.PickerFiles, combination: pair, date: day, passes: 21, worker: userPickBenchSpent(1), mentor: mentorSpent, takes: 400 * time.Second}
	opsBaseline := &userPickCount{task: sidecar.PickerOps, combination: userPickBaseline, date: nextDay, passes: 20, worker: userPickBenchSpent(1), takes: 4 * time.Minute}
	ops := &userPickCount{task: sidecar.PickerOps, combination: userPickQwen, date: nextDay, passes: 17, worker: userPickBenchSpent(2), takes: 5 * time.Minute}
	var committed, measured, recommitted, remeasured *harnessbench.TagPublication
	var before, after []harnessbench.TagFixture
	runUserPickBench(t, bench, func(t testing.TB, ctx context.Context, bench *userPickBench) {
		// Step 1: what the bench publishes before its first run.
		before = slices.Clone(bench.fixtures)
		committed = bench.publication(t)
		if len(bench.tags.Runs) != 0 {
			t.Fatal("the bench ran a task before it committed to its set")
		}
		// Step 2: the Harness makes the runs of the first two cells. A pair's evidence is counted.
		for _, count := range []*userPickCount{baseline, alone} {
			bench.measure(ctx, userPickArm{task: count.task, combination: count.combination, date: count.date, passes: count.passes, spent: count.worker, takes: count.takes})
		}
		bench.count(t, ctx, paired)

		// Step 4: somebody edits a task of Operations after its digest was published. No run of the type starts, nor does one
		// go on where the task changes under it, and what the bench publishes has nothing of the type.
		swapped := slices.IndexFunc(bench.fixtures, func(fixture harnessbench.TagFixture) bool { return fixture.Task == sidecar.PickerOps })
		held := bench.fixtures[swapped].Fixture
		ran, spent := 0, bench.tags.SpentNanoUsd
		bench.fixtures[swapped].Fixture = bytes.Replace(held, []byte("cellar holds"), []byte("cellar has"), 1)
		refused := bench.attempt(ctx, opsBaseline, bench.counted(opsBaseline, func(int) { ran++ }))
		if refused == nil || !strings.Contains(refused.Error(), "differs from its published digest") || ran != 0 || bench.tags.SpentNanoUsd != spent {
			t.Errorf("the bench answered a swapped task with %v after %d runs", refused, ran)
		}
		bench.fixtures[swapped].Fixture = bytes.Clone(held)
		refused = bench.attempt(ctx, opsBaseline, bench.counted(opsBaseline, func(run int) {
			if ran++; run == 10 {
				copy(bench.fixtures[swapped].Fixture, bytes.ToUpper(held))
			}
		}))
		if refused == nil || userPickBenchRuns <= ran {
			t.Errorf("the bench answered a task that changed while it ran with %v after %d runs", refused, ran)
		}
		if slices.ContainsFunc(bench.tags.Results.Cells, func(cell sidecar.PickerMeasurement) bool { return cell.Task == sidecar.PickerOps }) {
			t.Error("the bench kept runs of a task that was not the one it committed to")
		}
		measured = bench.publication(t)

		// The changed task needs a new release of the bench, which commits to it before it runs.
		if _, err := harnessbench.ResumeTagBench(bench.tags.Results.Bench, bench.commitments(t), bench.tags.Results); err == nil {
			t.Error("the bench took another digest under the release that had published the first")
		}
		tags, err := harnessbench.ResumeTagBench(next, bench.commitments(t), bench.tags.Results)
		if err != nil {
			t.Fatal(err)
		}
		bench.tags, after = tags, slices.Clone(bench.fixtures)
		recommitted = bench.publication(t)
		bench.count(t, ctx, opsBaseline, ops)
		remeasured = bench.publication(t)
	})

	closing := newCaseClose(t, "PICK-15", nil)
	closing.leaveOut(userPickUnspent, sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	runUserPick(t, closing, func(ctx context.Context, t testing.TB, world *userPickWorld) {
		dana := world.enrollAlone(t, ctx, "dana-published", 2, nil)
		desktop := world.seat(t, ctx, closing, "dana's desktop", dana.devices[0], userPickDesktop)
		phone := world.seat(t, ctx, closing, "dana's phone", dana.devices[1], userPickPhone)
		seats := []*userPickSeat{desktop, phone}
		unspent := world.watchBalance(t, ctx, desktop.device)
		for _, seat := range seats {
			seat.awaitRows(t, ctx, userPickQwen, userPickQwenBig)
		}
		qualification.at(t, ctx, world.userPlanWorld, 0, desktop.device)

		// The reader has the files, their signatures and the release key every build pins.
		stranger, err := world.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{})
		if err != nil {
			t.Fatal(err)
		}
		folder, now := t.TempDir(), world.fakePolicy.Clock().Now()
		read := func(name string, publication *harnessbench.TagPublication) *userPickReader {
			t.Helper()
			projections, projectionsSignature := world.publishFile(t, folder, "projections-"+userPickRelease().Version+".json", publication.Projections)
			results, resultsSignature := world.publishFile(t, folder, name+".json", publication.Results)
			if _, err := stranger.Verifier.VerifyProjections(projections, projectionsSignature, now); err != nil {
				t.Errorf("the projections do not verify under the policy key: %v", err)
			}
			if _, err := stranger.Verifier.VerifyTagResults(results, resultsSignature, now); err != nil {
				t.Errorf("%s does not verify under the policy key: %v", name, err)
			}
			// one run's outcome turned round, and the same bytes under a key the release key never certified
			turned := bytes.Replace(results, []byte(`"passed":false`), []byte(`"passed":true`), 1)
			if !bytes.Equal(turned, results) {
				if _, err := stranger.Verifier.VerifyTagResults(turned, resultsSignature, now); err == nil {
					t.Errorf("%s verifies with one run's outcome changed", name)
				}
			}
			forged, err := world.fakePolicy.SignBytes(results, computetest.FakePolicySignerUncertified)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := stranger.Verifier.VerifyTagResults(results, forged, now); err == nil {
				t.Errorf("%s verifies under a key nobody certified", name)
			}
			digest := sha256.Sum256(projections)
			if hex.EncodeToString(digest[:]) != publication.ProjectionsSha256 {
				t.Error("the release pins other projections than the bench publishes")
			}
			// Holds: nothing calls the results audited
			for what, document := range map[string][]byte{"projections": projections, "results": results, "report": publication.Report} {
				if strings.Contains(strings.ToLower(string(document)), "audit") {
					t.Errorf("the published %s speak of an audit", what)
				}
			}
			reader := newUserPickReader(t, projections, results)
			// Step 3: every tag of the published report, projected and as it now stands
			report := &sidecar.PickerReport{}
			if err := json.Unmarshal(publication.Report, report); err != nil {
				t.Fatal(err)
			}
			unmeasured := newUserPickReader(t, projections, nil)
			for _, row := range report.Rows {
				for _, tag := range []struct {
					reader *userPickReader
					tag    *sidecar.PickerTag
				}{{unmeasured, &row.Projection}, {reader, &row.Current}} {
					if want, got := tag.reader.tag(tag.tag.Task, tag.tag.Combination), userPickTagText(tag.tag); got != want {
						t.Errorf("%s publishes %q for %s on %s, and its files give %q", name, got, tag.tag.Combination, tag.tag.Task, want)
					}
				}
			}
			if len(report.Rows) < len(sidecar.PickerTasks())*len(reader.release.Models) {
				t.Errorf("%s reports %d rows", name, len(report.Rows))
			}
			return reader
		}

		// Step 1: the commitments, alone, before any run.
		first := read(bench+"-commitments", committed)
		checkUserPickCommitments(t, first.results.Commitments, before)
		if len(first.results.Cells) != 0 {
			t.Errorf("the commitments were published with %d measured cells", len(first.results.Cells))
		}

		// Step 2: the runs. The set they ran on is the one committed to.
		reader := read(bench, measured)
		if !slices.Equal(reader.results.Commitments, first.results.Commitments) || reader.results.Bench != bench {
			t.Errorf("%s was measured on another set than it had committed to", reader.results.Bench)
		}
		for _, count := range []*userPickCount{baseline, alone, paired} {
			reader.checkRuns(t, count, "fixture")
		}

		// Also: the projections file names the model that projected, its prices and their source, and where each success rate
		// comes from.
		release := reader.release
		if release.Version == "" || release.Analysis != userPickAnalysis || release.PriceSource == "" || release.PriceDate != userPickPriceDate || len(release.Models) == 0 {
			t.Errorf("the projections file says of itself %q, %q, prices of %q from %q", release.Version, release.Analysis, release.PriceDate, release.PriceSource)
		}
		for _, model := range release.Models {
			if (model.Route == "local") != (0 < model.Price.Watts) || (model.Route != "local") != (0 < model.Price.NanoUsd.Fresh && 0 < model.Price.NanoUsd.Output) {
				t.Errorf("the price table has %+v", model)
			}
		}
		for _, projection := range release.Projections {
			if projection.Source == "" || projection.Central.SuccessPpm < 0 || projection.Low.SuccessPpm > projection.Central.SuccessPpm || projection.High.SuccessPpm < projection.Central.SuccessPpm {
				t.Errorf("the projection of %s on %s has the source %q and the band %d, %d, %d", projection.Combination, projection.Task, projection.Source,
					projection.Low.SuccessPpm, projection.Central.SuccessPpm, projection.High.SuccessPpm)
			}
		}

		// Step 3: to the digit Dana's devices show, before the measurements reach them and after.
		for _, seat := range seats {
			newUserPickReader(t, measured.Projections, nil).checkPicker(t, seat)
		}
		world.publishTags(t, ctx, measured.Results, desktop.device, phone.device)
		for _, seat := range seats {
			seat.awaitTag(t, ctx, sidecar.PickerFiles, userPickQwen, "17×")
			reader.checkPicker(t, seat)
			// Step 4: Operations keeps its projections
			seat.checkProjected(t, sidecar.PickerOps)
		}
		cli := desktop.terminal(t, ctx)
		for _, id := range []string{userPickQwen, pair} {
			output := cli.planRun(t, ctx, "models", "show", id, "--task="+string(sidecar.PickerFiles), "--json")
			row := &sidecar.InferPickerRow{}
			if err := json.Unmarshal([]byte(output), row); err != nil || row.Id != id || row.Tag.Source != bench || row.Tag.Display != reader.tag(sidecar.PickerFiles, id) ||
				row.Tag.PriceDate != userPickPriceDate || row.Tag.Measured != day {
				t.Errorf("ur models show %s --json: %v\n%s", id, err, output)
			}
			shown := cli.planRun(t, ctx, "models", "show", id, "--task="+string(sidecar.PickerFiles))
			if strings.Contains(strings.ToLower(shown+output), "audit") {
				t.Errorf("ur models show %s speaks of an audit:\n%s", id, shown)
			}
			closing.Screens().Showed(desktop.name, "ur models show "+id, shown)
			closing.Screens().Says(desktop.name, "ur models show "+id, "Measured Dec 20 · 8 tasks, 3 rounds each", "Prices of Dec 8 · Source "+bench)
		}

		// Step 4: once the changed task is committed again, in a set of its own beside the first, and rerun, its type has what
		// was measured.
		again := read(next+"-commitments", recommitted)
		checkUserPickCommitments(t, again.results.Commitments, after)
		if len(again.results.Previous) != 1 || again.results.Previous[0].Bench != bench || !slices.Equal(again.results.Previous[0].Commitments, first.results.Commitments) {
			t.Errorf("%s does not keep the set %s had committed to", next, bench)
		}
		if again.cell(sidecar.PickerOps, userPickQwen) != nil {
			t.Error("the bench published runs of Operations with its new commitments")
		}
		last := read(next, remeasured)
		for _, count := range []*userPickCount{opsBaseline, ops} {
			last.checkRuns(t, count, "fixture")
		}
		world.publishTags(t, ctx, remeasured.Results, desktop.device, phone.device)
		for _, seat := range seats {
			if tag := seat.awaitTag(t, ctx, sidecar.PickerOps, userPickQwen, last.tag(sidecar.PickerOps, userPickQwen)).Tag; tag.Projected || tag.Measured != nextDay || tag.Source != next {
				t.Errorf("%s shows Operations as %+v once it was run again", seat.name, tag)
			}
			last.checkPicker(t, seat)
		}

		// The measured row is one Dana can run.
		if err := phone.pick(sidecar.PickerFiles, phone.picker(t, sidecar.PickerFiles, false).Entry(userPickQwen)); err != nil {
			t.Fatalf("pick the measured model: %v", err)
		}
		world.answer(t, userPickQwen, "Forty-two boxes.")
		phone.exchange(t, ctx, phone.agent(t, ctx, "phone-files", sidecar.PickerFiles, ""), userPickQuestion, "How many boxes does the cellar note name?", "Forty-two boxes.")
		qualification.at(t, ctx, world.userPlanWorld, 1, desktop.device)

		// Holds: no published file has anything of Dana's in it. publication() reads them for the tasks' texts and keys.
		mine := []string{"dana", dana.vault.String(), desktop.device.Sidecar().Identity().NetworkId.String()}
		for _, device := range dana.devices {
			mine = append(mine, device.Sidecar().Identity().SidecarId.String())
		}
		files, err := os.ReadDir(folder)
		if err != nil || len(files) == 0 {
			t.Fatalf("read the published folder: %d files, %v", len(files), err)
		}
		for _, file := range files {
			document, err := os.ReadFile(filepath.Join(folder, file.Name()))
			if err != nil {
				t.Fatal(err)
			}
			for _, private := range mine {
				if strings.Contains(string(document), private) {
					t.Errorf("%s holds %q", file.Name(), private)
				}
			}
		}
		world.checkCalls(t, ctx, closing, desktop.device, dana.vault, userPickQwen+" tee")
		unspent()
		world.checkNoPlans(t)
		closing.finish(ctx, t)
		qualification.complete()
	})
}
