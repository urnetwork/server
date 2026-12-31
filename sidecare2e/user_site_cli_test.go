//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SITE-7: ur.io/cli in a real browser, and the install box whose command sets a computer up.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	site7Page    = "/cli"
	site7Install = "/docs/cli-install"
	site7Script  = "/app/install.sh"
	// What the install box shows and copies, a command a line.
	site7Commands = "curl -fsSL https://ur.io" + site7Script + " | sh\nur setup"
	// The pair 40.4 puts highest, and the words whoever approves a number for the page names its models by.
	site7Pair     = userPickGemma26b + userPickMentor + userPickLuna
	site7Names    = "Gemma 4 26B on a 48 GiB desktop with GPT-6 Luna on a ChatGPT plan as its mentor"
	site7Baseline = "Opus 5.5 working alone in sidecar"
	// What the page says until a release of ur is published (DESIGN-UI.md D-UI-105).
	site7Unreleased = "No release of ur is published yet. Until one is, the installer refuses and changes nothing."
	site7Measure    = ": how much finished work you get for what you spend and how long it takes, against " + site7Baseline + ", for " + site7Names + ", at prices of Dec 8. "
)

// What testdata/site7/visit.mjs says a page showed.
type site7Link struct {
	Href string
	Text string
}

// One of the page's nine points, with the note that describes it.
type site7Point struct {
	Key, Title, Text, Figure, Basis, Note string
}

// One name in a group of "Works with", with the note that describes it.
type site7Name struct {
	Text, Note string
}

// One group of "Works with".
type site7Group struct {
	Title, Text string
	Names       []site7Name
}

// One technical feature, by its name.
type site7Box struct {
	Label, Text string
	Links       []site7Link
}

// A page as its reader has it. A guide has its title and text alone.
type site7Read struct {
	Status                       int
	Path, Lang, Dir, Title, Text string
	Points                       []site7Point
	Works                        []site7Group
	Boxes                        []site7Box
	Topics                       []site7Link
	Notice                       string
	Install                      *site7Shell
	Honesty                      string
}

// The install box: what it shows, and what its button put on the clipboard and said.
type site7Shell struct {
	Text     string
	Commands []string
	Links    []site7Link
	Copied   string
	Said     string
}

// One visitor's reading of the site: the page, what each link of its boxes opened, and the page in each locale.
type site7Visit struct {
	Page     *site7Read
	Followed map[string]*site7Read
	Locales  map[string]*site7Read
}

// The visitor opens the page, copies its install box and follows its links, in a browser or with none, as the variant says.
func visitSite7(t *testing.T, site string, variant string, address string) *site7Visit {
	t.Helper()
	recipe, err := filepath.Abs(filepath.Join("testdata", "site7", "visit.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	argv := []string{recipe, variant, address}
	if variant == "headless" {
		argv = append(argv, filepath.Join(site, "node_modules", "playwright", "index.mjs"), site1Input(t, "SIDECAR_CHROMIUM"))
	}
	asked, err := json.Marshal(map[string]any{"page": site7Page, "locales": inst20Locales})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, "node", argv...)
	command.Stdin = bytes.NewReader(asked)
	said := &bytes.Buffer{}
	command.Stderr = said
	output, err := command.Output()
	if err != nil {
		t.Fatalf("the visitor: %v\n%s", err, said)
	}
	visit := &site7Visit{}
	if err := json.Unmarshal(output, visit); err != nil {
		t.Fatalf("the visitor said %v: %.2000s", err, output)
	}
	if page := visit.Page; page == nil || page.Status != http.StatusOK || page.Path != site7Page || page.Install == nil {
		t.Fatalf("%s opened as %+v", site7Page, page)
	}
	return visit
}

// What the bench publishes before it has measured a pair with a mentor, and once it has measured one, on Files and data:
// 24 runs of Opus 5.5 alone and 24 of the pair, whose worker takes as long as a desktop's own model does.
func site7Publications(t *testing.T) (projected *harnessbench.TagPublication, measured *harnessbench.TagPublication) {
	t.Helper()
	runUserPickBench(t, "tags-2026-12", func(t testing.TB, ctx context.Context, bench *userPickBench) {
		projected = bench.publication(t)
		for _, count := range []*site7Count{
			{combination: userPickBaseline, passes: 22, worker: userPickBenchSpent(1), takes: 4 * time.Minute},
			{combination: site7Pair, passes: 18, worker: userPickBenchSpent(1), mentor: sidecar.PickerClasses{Fresh: 2_000, Output: 290}, takes: 800 * time.Second},
		} {
			count.measure(ctx, t, bench)
		}
		measured = bench.publication(t)
	})
	return projected, measured
}

// What the bench finds of one combination on Files and data: what each member spends on a run, how long it takes and how
// many of its runs pass.
type site7Count struct {
	combination    string
	passes         int
	worker, mentor sidecar.PickerClasses
	takes          time.Duration
}

// Measures the cell from the evidence of its runs, which a stand-in gives, since this case is about what the bench
// publishes of runs. A run's answer follows from its first call, its second is wasted, and a mentor reads what the worker
// did before the last, for a tenth of the run's time.
func (self *site7Count) measure(ctx context.Context, t testing.TB, bench *userPickBench) {
	t.Helper()
	worker, mentor, paired := strings.Cut(self.combination, userPickMentor)
	setup := func(id string) sidecar.PickerSetup {
		model := bench.model(id)
		return sidecar.PickerSetup{Provider: model.Provider, Serving: model.Serving, Quantization: "fixture", Effort: "high", Strength: "strong"}
	}
	charge := func(id string, tokens sidecar.PickerClasses) int64 {
		price := bench.model(id).Price.NanoUsd
		return tokens.Fresh*price.Fresh + tokens.Read*price.Read + tokens.Output*price.Output
	}
	cell := sidecar.PickerMeasurement{Task: sidecar.PickerFiles, Combination: self.combination, Bench: bench.tags.Results.Bench, Date: "2026-12-20", Worker: setup(worker)}
	advises, charged := time.Duration(0), charge(worker, self.worker)
	if paired {
		reviewer := setup(mentor)
		cell.Mentor = &reviewer
		advises = self.takes / 10
		charged += charge(mentor, self.mentor)
	}
	works, useful := (self.takes - advises).Milliseconds(), userPickBenchUseful
	calls := []harnessbench.RecordedCall{
		{Id: "source", Usage: sidecar.PickerUsage{Tokens: useful, ActiveMs: works / 4}},
		{Id: "waste", Usage: sidecar.PickerUsage{ActiveMs: works - 2*(works/4), Tokens: sidecar.PickerClasses{
			Fresh: self.worker.Fresh - 2*useful.Fresh, Read: self.worker.Read - 2*useful.Read, Output: self.worker.Output - 2*useful.Output}}},
	}
	if paired {
		calls = append(calls, harnessbench.RecordedCall{Id: "consult", Mentor: true, Consult: true,
			Usage: sidecar.PickerUsage{Tokens: self.mentor, ActiveMs: advises.Milliseconds()}})
	}
	calls = append(calls, harnessbench.RecordedCall{Id: "answer", Depends: []string{"source"}, Usage: sidecar.PickerUsage{Tokens: useful, ActiveMs: works / 4}})
	runs, misses := 0, userPickBenchRuns-self.passes
	if err := bench.tags.Measure(ctx, cell, bench.fixtures, nil, func(context.Context, harnessbench.TagFixture, sidecar.PickerMeasurement, int64, int64) (harnessbench.TagTrial, error) {
		trial := harnessbench.TagTrial{Id: harnessbench.RunId(sidecar.NewId()), Checker: harnessbench.CheckerPass, Record: harnessbench.RecordClean, ChargeNanoUsd: charged,
			CallRecord: harnessbench.RecordedRun{Calls: slices.Clone(calls), Kept: []string{"answer"}, ElapsedMs: self.takes.Milliseconds()}}
		// the misses fall evenly among the rounds
		if (runs+1)*misses/userPickBenchRuns != runs*misses/userPickBenchRuns {
			trial.Checker = harnessbench.CheckerFail
		}
		runs++
		return trial, nil
	}); err != nil {
		t.Fatalf("measure %s: %v", self.combination, err)
	}
}

// The rows of a published report, and the one of the pair on Files and data.
func site7Report(t *testing.T, publication *harnessbench.TagPublication) (*sidecar.PickerReport, *sidecar.PickerTag) {
	t.Helper()
	report := &sidecar.PickerReport{}
	if err := json.Unmarshal(publication.Report, report); err != nil {
		t.Fatal(err)
	}
	for index := range report.Rows {
		if tag := &report.Rows[index].Current; tag.Task == sidecar.PickerFiles && tag.Combination == site7Pair {
			return report, tag
		}
	}
	t.Fatalf("the published report has no %s", site7Pair)
	return nil, nil
}

// Puts a publication's number into a claim ledger with the site's own program, as a release does, and answers the ledger.
func writeSite7Ledger(t *testing.T, site string, ledger []byte, publication *harnessbench.TagPublication) []byte {
	t.Helper()
	folder := t.TempDir()
	name := filepath.Join(folder, "ledger.json")
	for file, data := range map[string][]byte{
		name: ledger, filepath.Join(folder, "projections.json"): publication.Projections,
		filepath.Join(folder, "results.json"): publication.Results, filepath.Join(folder, "report.json"): publication.Report,
	} {
		site1Write(t, file, data)
	}
	output, err := exec.CommandContext(t.Context(), "node", filepath.Join(site, "claims", "scripts", "cli-claim-evidence.mjs"), folder, "--ledger", name,
		"--approval", "SITE-7's fixture", "--name", userPickGemma26b+"=Gemma 4 26B on a 48 GiB desktop", "--name", userPickLuna+"=GPT-6 Luna on a ChatGPT plan").CombinedOutput()
	if err != nil {
		t.Fatalf("write the claim ledger: %v\n%s", err, output)
	}
	t.Logf("%s", output)
	return site1Read(t, name)
}

// The keys of the points that the page shows of a claim ledger, by the site's own claims.
func readSite7Points(t *testing.T, site string, ledger []byte) []string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "ledger.json")
	site1Write(t, name, ledger)
	const script = `import { readFileSync } from "node:fs"; import { pathToFileURL } from "node:url";
const { cliPagePoints } = await import(pathToFileURL(process.argv[1]).href);
console.log(JSON.stringify(cliPagePoints(JSON.parse(readFileSync(process.argv[2], "utf8"))).map(({ key }) => key)));`
	output, err := exec.CommandContext(t.Context(), "node", "--input-type=module", "-e", script, filepath.Join(site, "claims", "src", "config", "cli-claims.js"), name).CombinedOutput()
	points := []string{}
	if err != nil || json.Unmarshal(output, &points) != nil {
		t.Fatalf("read the page's points: %v\n%s", err, output)
	}
	return points
}

// A digest of one of the bench's files, as a record's source names it.
var site7Digest = regexp.MustCompile(`\b[0-9a-f]{64}\b`)

// A claim ledger as the site's build reads it.
type site7Ledger struct {
	Switches    map[string]bool   `json:"switches"`
	Definitions []map[string]any  `json:"definitions"`
	Evidence    []map[string]any  `json:"evidence"`
	Withdrawals []*site7Withdrawn `json:"withdrawals"`
	Page        []*site7Claim     `json:"page"`
}

// One claim of the page's words, where it is true, and the switch that holds it back until it is, if it has one.
type site7Claim struct {
	Id       string `json:"id"`
	Evidence string `json:"evidence"`
	Switch   string `json:"switch,omitempty"`
}

// A record the page no longer shows, and why.
type site7Withdrawn struct {
	EvidenceId string `json:"evidenceId"`
	Reason     string `json:"reason"`
}

// Reads the ledger, which may have no field that this type lacks.
func readSite7Ledger(t *testing.T, data []byte) *site7Ledger {
	t.Helper()
	ledger := &site7Ledger{}
	// a field this type lacks would go uncompared
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(ledger); err != nil {
		t.Fatalf("read a claim ledger: %v\n%s", err, data)
	}
	return ledger
}

// Everything a site is built from: the ledger with each record named by its place, and its source without the digest.
// A site shows neither, and both change with any byte of the bench's files.
func (self *site7Ledger) words() *site7Ledger {
	places := []string{}
	for index, record := range self.Evidence {
		id, source := fmt.Sprint(record["id"]), fmt.Sprint(record["source"])
		places = append(places, id, fmt.Sprintf("record %d", index))
		record["id"], record["source"] = fmt.Sprintf("record %d", index), site7Digest.ReplaceAllString(source, "")
	}
	names := strings.NewReplacer(places...)
	for _, withdrawn := range self.Withdrawals {
		withdrawn.EvidenceId, withdrawn.Reason = names.Replace(withdrawn.EvidenceId), names.Replace(withdrawn.Reason)
	}
	return self
}

// Holds the ledger written from publication to name the bench's files by their digests, and the staged site to be the
// one those files make: it was built with testdata/site7/name (testdata/site7/stage.sh), which says the same.
func requireSite7Ledger(t *testing.T, name string, written []byte, publication *harnessbench.TagPublication) {
	t.Helper()
	digest := func(data []byte) string {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	}
	now := readSite7Ledger(t, written)
	if len(now.Evidence) == 0 {
		t.Fatalf("the bench's files gave the page no number:\n%s", written)
	}
	last := now.Evidence[len(now.Evidence)-1]
	from := publication.Results
	if last["basis"] == "projected" {
		from = publication.Projections
	}
	if last["id"] != fmt.Sprintf("value-%s-%s", last["basis"], digest(publication.Report)[:12]) ||
		!strings.HasSuffix(fmt.Sprint(last["source"]), ", SHA-256 "+digest(from)) {
		t.Errorf("the record does not name the bench's files: %v from %v", last["id"], last["source"])
	}
	built := readSite7Ledger(t, site1Read(t, filepath.Join("testdata", "site7", name)))
	if !reflect.DeepEqual(built.words(), now.words()) {
		t.Fatalf("the site was built with testdata/site7/%s, and the bench's files give another one now. Write it, and stage the site again:\n%s", name, written)
	}
}

// The words that make a number a promise of no one. "Set up together" is none.
var site7UpTo = regexp.MustCompile(`(?i)\bup to\b`)

// A figure of value, speed or share: "36×", "10x", "72%", "4 times".
var site7Figure = regexp.MustCompile(`\d[\d.,]*\s*(?:×|%|[xX]\b|times\b)`)

// The points after the first, in the owner's order: those that the page shows today, and the three that wait, each behind
// a switch of its own, until they are proven (DESIGN-UI.md D-UI-105).
var (
	site7Titles = []string{"Fewer deviations", "Zero lock-in", "Zero extra charge for privacy", "Instant results", "Full audit trail"}
	site7Held   = []string{"Zero waits", "No work left behind", "Secrets stay secret"}
)

// Holds ur.io's page of today, built with the ledger that the site ships: a point whose switch is off is not on it, by its
// title or by its words, and neither is a link to a guide. Its number is the one the owner approved, marked as projected.
func checkSite7Today(t *testing.T, page *site7Read, full *site7Read) {
	t.Helper()
	shown := []string{}
	for _, point := range page.Points {
		shown = append(shown, point.Title)
	}
	if want := slices.Concat([]string{"36× value on file work, projected"}, site7Titles); !slices.Equal(shown, want) {
		t.Fatalf("today: the points are %q, want %q", shown, want)
	}
	held := 0
	for _, point := range full.Points {
		if !slices.Contains(site7Held, point.Title) {
			continue
		}
		held++
		if point.Text == "" || strings.Contains(page.Text, point.Title) || strings.Contains(page.Text, point.Text) {
			t.Errorf("today: the page says %q or %q, which waits until it is proven", point.Title, point.Text)
		}
	}
	if held != len(site7Held) {
		t.Errorf("today: %d of the points that wait were looked for", held)
	}
	value := page.Points[0]
	if value.Figure != "36" || value.Basis != "projected" || !strings.HasPrefix(value.Note, "Projected, not yet measured: ") {
		t.Errorf("today: the mentor point is %+v", value)
	}
	for _, word := range []string{"Gemma 4 26B", "GPT-6 Luna", "Opus 5.5 working alone", "prices of December 8, 2026", "local and free"} {
		if !strings.Contains(value.Note, word) {
			t.Errorf("today: the number's note does not say %q: %q", word, value.Note)
		}
	}
	links := slices.Concat(page.Topics, page.Install.Links)
	for _, box := range page.Boxes {
		links = append(links, box.Links...)
	}
	if !slices.Equal(links, []site7Link{{Href: "/docs", Text: "Read the docs"}}) {
		t.Errorf("today: the page links %+v, and no guide is published", links)
	}
	if page.Notice != site7Unreleased {
		t.Errorf("today: the page says of a release %q", page.Notice)
	}
}

// Holds the page to the one number the picker shows for tag, and to everything it says beside it.
func checkSite7Page(t *testing.T, what string, page *site7Read, tag *sidecar.PickerTag, title string, note string) {
	t.Helper()
	if page.Title != "Get more from your AI" || page.Lang != "en" || page.Dir != "ltr" {
		t.Errorf("%s: the headline is %q, in %s, %s", what, page.Title, page.Lang, page.Dir)
	}
	titles := slices.Concat([]string{title}, site7Titles, site7Held)
	points := map[string]site7Point{}
	shown := []string{}
	for _, point := range page.Points {
		shown, points[point.Key] = append(shown, point.Title), point
		if point.Key != "value" && (point.Figure != "" || point.Basis != "" || point.Note != "" || site7Figure.MatchString(point.Title+" "+point.Text)) {
			t.Errorf("%s: %q carries a number: %+v", what, point.Title, point)
		}
	}
	if !slices.Equal(shown, titles) {
		t.Errorf("%s: the points are %q, want %q", what, shown, titles)
	}
	// the number is the picker's own, with what the picker says it is made of
	basis := "measured"
	if tag.Projected {
		basis = "projected"
	}
	number, _, _ := strings.Cut(tag.Display, "×")
	if value := points["value"]; value.Figure != number || value.Basis != basis || value.Note != note+site7Measure+tag.Detail || value.Text != "Pair smaller models with a larger mentor." {
		t.Errorf("%s: the mentor point is %+v, want %s %s with the note %q", what, value, number, basis, note+site7Measure+tag.Detail)
	}
	if !strings.Contains(tag.Detail, "the worker local and free") {
		t.Errorf("%s: the picker does not call the pair's worker local and free: %q", what, tag.Detail)
	}
	for key, words := range map[string][]string{
		"deviations": {"goal-focused harness"},
		"lock-in":    {"private inference in verified hardware"},
		"privacy":    {"file storage", "email", "private models"},
	} {
		for _, word := range words {
			if !strings.Contains(points[key].Text, word) {
				t.Errorf("%s: the point %q does not say %q: %q", what, points[key].Title, word, points[key].Text)
			}
		}
	}

	// no other number, no "up to", and no claim that sidecar was audited
	rest := strings.Replace(strings.Replace(page.Text, points["value"].Note, "", 1), title, "", 1)
	if found := site7Figure.FindAllString(rest, -1); len(found) != 0 {
		t.Errorf("%s: the page has other numbers: %q", what, found)
	}
	if site7UpTo.MatchString(page.Text) {
		t.Errorf("%s: the page says \"up to\": %q", what, page.Text)
	}
	if !tag.Projected && strings.Contains(strings.ToLower(page.Text), "projected") {
		t.Errorf("%s: the page still says projected: %q", what, page.Text)
	}
	if !strings.Contains(page.Honesty, "haven’t been audited yet") {
		t.Errorf("%s: the page does not say what was not audited: %q", what, page.Honesty)
	}
	if said := strings.ToLower(strings.Replace(page.Text, page.Honesty, "", 1)); strings.Contains(said, "audited") {
		t.Errorf("%s: the page says audited: %q", what, said)
	}

	// what each name in "Works with" is
	works := []site7Group{
		{Title: "Models", Names: []site7Name{{Text: "OpenAI"}, {Text: "Grok"}, {Text: "Antigravity", Note: "* API plans only"}, {Text: "Claude", Note: "* API plans only"}}},
		{Title: "Enclaves", Names: []site7Name{{Text: "AWS"}, {Text: "GCP"}}},
		{Title: "Private decentralized infrastructure", Names: []site7Name{
			{Text: "Cathedral · enclaves", Note: "Cathedral: URnetwork and Cathedral can run commands inside."},
			{Text: "engy · decentralized inference", Note: "engy: planned after provider approval. The initial offering runs without a TEE."}}},
	}
	if len(page.Works) != len(works) {
		t.Errorf("%s: Works with has the groups %+v, want %+v", what, page.Works, works)
		return
	}
	for index, want := range works {
		if got := page.Works[index]; got.Title != want.Title || !slices.Equal(got.Names, want.Names) {
			t.Errorf("%s: Works with has %+v, want %+v", what, got, want)
		}
	}
	if !strings.Contains(page.Works[1].Text, "Confidential machines in your own cloud account.") {
		t.Errorf("%s: the page does not say what AWS and GCP are: %q", what, page.Works[1].Text)
	}
}

// Holds every box, topic and the install box to a link that opened its docs page.
func checkSite7Links(t *testing.T, what string, visit *site7Visit) {
	t.Helper()
	opened := func(from string, link site7Link, title string) {
		t.Helper()
		guide := visit.Followed[link.Href]
		if guide == nil || guide.Status != http.StatusOK || guide.Path != link.Href || guide.Title != title {
			t.Errorf("%s: %s links %q, which opened %+v, want %q", what, from, link.Href, guide, title)
		}
	}
	guides := map[string]string{
		"Storage": "Storage and sharing", "IP": "Addresses and subnets", "Port forwarding": "Port forwarding", "TLS edge": "TLS edge", "Email": "Email",
		"Model router": "Model router", "Console": "The console", "Amplifiers": "Mentor and reviewer",
	}
	boxes := []string{}
	for _, box := range visit.Page.Boxes {
		boxes = append(boxes, box.Label)
		if len(box.Links) != 1 || box.Text == "" {
			t.Errorf("%s: the box %q has %q and the links %+v", what, box.Label, box.Text, box.Links)
			continue
		}
		opened("the box "+box.Label, box.Links[0], guides[box.Label])
		// the ledger's switch for it is off: ur can't prove yet that such mail is the network's own (owner decision 1214)
		if box.Label == "Email" && !strings.Contains(box.Text, "It can’t send to addresses outside URnetwork yet.") {
			t.Errorf("%s: the box %q does not say where ur sends no mail: %q", what, box.Label, box.Text)
		}
	}
	if want := slices.Sorted(maps.Keys(guides)); !slices.Equal(slices.Sorted(slices.Values(boxes)), want) {
		t.Errorf("%s: the boxes are %q, want %q", what, boxes, want)
	}
	// a link for each part of the CLI, the commands among them
	topics := []string{}
	for _, topic := range visit.Page.Topics {
		guide := visit.Followed[topic.Href]
		if guide == nil || guide.Status != http.StatusOK || guide.Title == "" || topic.Text == "" {
			t.Errorf("%s: the topic %+v opened %+v", what, topic, guide)
			continue
		}
		topics = append(topics, guide.Title)
	}
	for _, guide := range append(slices.Collect(maps.Values(guides)), "Getting started", "Install the CLI", "CLI docs") {
		if !slices.Contains(topics, guide) {
			t.Errorf("%s: the page's links to the docs have no %q: %q", what, guide, topics)
		}
	}
	box := visit.Page.Install
	if !slices.Equal(box.Commands, []string{site7Commands}) || box.Copied != site7Commands {
		t.Errorf("%s: the install box shows %q and copied %q", what, box.Commands, box.Copied)
	}
	guide := slices.IndexFunc(box.Links, func(link site7Link) bool { return link.Href == site7Install })
	if guide < 0 {
		t.Errorf("%s: the install box links %+v, and not the install guide", what, box.Links)
		return
	}
	opened("the install box", box.Links[guide], "Install the CLI")
}

// SITE-7 (INTEGRATION.md 11): ur.io/cli says how sidecar gets more from a developer's AI, its one number the picker's own
// for a pair with a mentor, projected until the bench has measured one, and its boxes lead to the docs. What its install
// box copies sets a computer up.
func TestE2eUserSite7(t *testing.T) {
	run := newUserVariantRun(t, "SITE-7", "node", "headless")
	site := site1Input(t, "UR_SITE7_SITE")
	requireLoopbackOnly(t, "SITE-7")
	closing := newCaseClose(t, "SITE-7", nil)
	projections, results := site7Publications(t)
	_, projected := site7Report(t, projections)
	report, measured := site7Report(t, results)
	if projected.Display != "36×"+userPickProjected || measured.Display != "17×" || measured.Projected {
		t.Fatalf("the bench publishes %q and then %q", projected.Display, measured.Display)
	}
	if !slices.ContainsFunc(report.Rows, func(row sidecar.PickerComparison) bool {
		return strings.Contains(row.Current.Combination, userPickMentor) && row.Current.Projected && row.Current.Recommended && measured.Ratio < row.Current.Ratio
	}) {
		t.Fatal("no other pair projects more than the measured one")
	}
	// Two sites are what the bench's files make of the ledger the checkout ships, once its guides are published and what
	// its three points wait for is proven, each with its switch on.
	shipped := site1Read(t, filepath.Join(site, "claims", "src", "config", "cli-claim-ledger.json"))
	released := shipped
	for _, name := range []string{"guidesPublished", "zeroWaits", "noWorkLeftBehind", "secretsStaySecret"} {
		off := fmt.Appendf(nil, "%q: false", name)
		if bytes.Count(released, off) != 1 {
			t.Fatalf("the shipped ledger does not hold %s back:\n%s", name, shipped)
		}
		released = bytes.Replace(released, off, fmt.Appendf(nil, "%q: true", name), 1)
	}
	// each of the three switches brings its own point
	held := []string{"zero-waits", "no-work-left-behind", "secrets-stay-secret"}
	if points, all := readSite7Points(t, site, shipped), readSite7Points(t, site, released); len(points) != 6 || !slices.Equal(all, slices.Concat(points, held)) {
		t.Errorf("the shipped ledger shows the points %q, and with its switches on %q", points, all)
	}
	before := writeSite7Ledger(t, site, released, projections)
	requireSite7Ledger(t, "ledger-projected.json", before, projections)
	requireSite7Ledger(t, "ledger-measured.json", writeSite7Ledger(t, site, before, results), results)

	runSite7(t, run, closing, func(ctx context.Context, tb testing.TB, world *userOffWorld, variant string) {
		copied, full := "", (*site7Read)(nil)
		for index, state := range []struct {
			what, folder, title, note string
			tag                       *sidecar.PickerTag
		}{
			{"before the bench", site, "36× value on file work, projected", "Projected, not yet measured", projected},
			{"after the bench", filepath.Join(site, "measured"), "17× value on file work", "Measured Dec 20 on 8 private tasks, 3 rounds each, every result checked", measured},
		} {
			address := net.JoinHostPort(world.kit.Address, fmt.Sprint(8080+index))
			serveInst20Site(t, state.folder, address, nil)
			visit := visitSite7(t, site, variant, address)
			checkSite7Page(t, state.what, visit.Page, state.tag, state.title, state.note)
			checkSite7Links(t, state.what, visit)
			if variant == "headless" && visit.Page.Install.Said != "Copied" {
				t.Errorf("%s: the copy button says %q", state.what, visit.Page.Install.Said)
			}
			copied = visit.Page.Install.Copied
			full = visit.Page

			// Also: a visitor of any locale gets the same page.
			if len(visit.Locales) != len(inst20Locales) {
				t.Errorf("%s: the page opened in %d of %d locales", state.what, len(visit.Locales), len(inst20Locales))
			}
			want := *visit.Page
			want.Install = nil
			for _, locale := range inst20Locales {
				got := visit.Locales[locale]
				if got == nil || got.Install == nil || !slices.Equal(got.Install.Commands, visit.Page.Install.Commands) {
					t.Errorf("%s: in %s the page shows %+v", state.what, locale, got)
					continue
				}
				got.Install = nil
				if !reflect.DeepEqual(*got, want) {
					t.Errorf("%s: in %s the page shows %+v, want %+v", state.what, locale, *got, want)
				}
			}
		}
		// ur.io as it is today holds back what is not proven and what is not released.
		address := net.JoinHostPort(world.kit.Address, "8082")
		serveInst20Site(t, filepath.Join(site, "today"), address, nil)
		checkSite7Today(t, visitSite7(t, site, variant, address).Page, full)
		if t.Failed() {
			return
		}

		// What the box copied, pasted into a shell on a computer with no ur, installs it, signs it in and sets it up.
		laptop := world.layOutInst8Computer(tb, "laptop")
		terminal := laptop.OpenAtScreen(ctx, tb, "sh", "-c", copied)
		laptop.Expect(ctx, tb, terminal, inst8Intro+inst8StepOne)
		// one call of the new device to the vault host is refused, or its answer lost, while ur sets the computer up
		disturbed := run.DisturbDevice(tb, world.userVariantWorld, 0, 1, userVariantFault{Device: laptop.Name, Service: "evs"})
		laptop.browserSignIn(ctx, tb, terminal)
		laptop.Expect(ctx, tb, terminal, inst8StepTwo)
		if _, _, rest := laptop.approveChecklist(ctx, tb, terminal); !strings.Contains(rest, "claude set up, sealed ") {
			tb.Errorf("what the box copies does not end with Claude Code set up:\n%s", rest)
		}
		laptop.AwaitStorage(ctx, tb, sidecar.StorageModeHosted)
		disturbed()

		// what the page said, and the one computer it set up
		screens := closing.Screens()
		screens.Showed("the visitor's browser", "ur.io/cli", copied)
		screens.Says("the visitor's browser", "ur.io/cli", site7Commands)
		record := holdSiteNetwork(closing, world.Network, world.Owner.Follower().Client(), map[sidecar.Id]string{
			world.Owner.Sidecar().Identity().SidecarId: "first device", world.Phone.app.Core().Identity().SidecarId: "phone", laptop.Binding.SidecarId: laptop.Name,
		})
		record.Holds("sidecar_admit", "by first device")
		record.Holds("sidecar_admit", "by phone")
		holdSiteLedger(closing, world.Network)
	})
}

// Stands the hosted world up with Dana signed up on her phone, a release on ur.io, and every host of the table in reach.
// The variant is the visitor's browser.
func runSite7(t *testing.T, run *userVariantRun, closing *caseClose, visit func(ctx context.Context, t testing.TB, world *userOffWorld, variant string)) {
	t.Helper()
	kit := newReleaseKit(t, 151)
	release := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	e2eTestEnv().Run(t, func(outer testing.TB) {
		// the world closes before the stores go, since the close reads the ledger then
		tb := &inst1Scope{TB: outer}
		defer tb.close()
		privacy := newUserVariantPrivacy(tb)
		world := newUserOffWorld(t, tb, kit, release, DefaultUserVariantSettings(userVariantHosted))
		list, err := sidecar.SidecarHostListV1()
		if err != nil {
			tb.Fatal(err)
		}
		for _, entry := range list.Hosts {
			world.Ingress.Reach(true, entry.Host)
		}
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, tb)
		world.OpenDevices(ctx, tb)
		privacy.Capture.AddSecret("the keychains' pass", []byte(world.Settings.Pass))
		visit(ctx, tb, world, run.Variant)
		if tb.Failed() {
			tb.FailNow()
		}
		privacy.Check(ctx, tb)
		closing.finish(ctx, tb)
	})
	run.Complete()
}
