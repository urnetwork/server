//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SITE-7: ur.io/cli in a real browser, the number that its claim ledger holds, and the install box whose command sets a
// computer up.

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
	site7Page   = "/cli"
	site7Docs   = "/docs/cli"
	site7Script = "/app/install.sh"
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

// What waits behind each switch of the page's claim ledger, by words that it brings: with the switch on they are on the
// page, and with it off they are nowhere on it (mmm's cli-page.js, whose words the owner approved on 2026-12-29).
var site7Waits = map[string]string{
	"harnessPrompt":   `ur harness "`,
	"attachedWork":    "gives work to your other agents",
	"mcpScript":       "runs a script",
	"evsPaths":        `ur rg -ni "harbour blue" /evs`,
	"dnsCommand":      "ur dns",
	"goApps":          "ur go build",
	"mcpEnclave":      "ur mcp --enclave=",
	"installAgy":      "Antigravity",
	"guidesPublished": "Each ur command has its page",
}

// What testdata/site7/visit.mjs says a page showed.
type site7Link struct {
	Href string
	Text string
}

// One of the three parts of ur, one of its tools, or one of the agents that call it: its words, and the commands beside
// them as a reader would copy them.
type site7Part struct {
	Name, Text string
	Commands   []string
}

// A page as its reader has it. A page of the docs has its title, text and links alone.
type site7Read struct {
	Status                       int
	Path, Lang, Dir, Title, Text string
	Links                        []site7Link
	Arrows                       []string
	Parts, Tools, Agents         []site7Part
	Notice                       string
	Install                      *site7Shell
	Honesty                      string
}

// The install box: what it shows, and what its button put on the clipboard and said.
type site7Shell struct {
	Commands []string
	Copied   string
	Said     string
}

// One visitor's reading of the site: the page, the docs that it leads to, and the page in each locale.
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

// One of the nine points that the ledger holds for the page that takes them (mmm's cli-claims.js), with its number's note.
type site7Point struct {
	Key, Title, Text, Figure, Basis, Note string
}

// The points of a claim ledger as the site's own claims give them.
func readSite7Points(t *testing.T, site string, ledger []byte) []site7Point {
	t.Helper()
	name := filepath.Join(t.TempDir(), "ledger.json")
	site1Write(t, name, ledger)
	const script = `import { readFileSync } from "node:fs"; import { pathToFileURL } from "node:url";
const { cliPagePoints } = await import(pathToFileURL(process.argv[1]).href);
console.log(JSON.stringify(cliPagePoints(JSON.parse(readFileSync(process.argv[2], "utf8"))).map(({ key, title, description, claim }) =>
  ({ key, title, text: description, figure: claim?.figureText ?? "", basis: claim?.basis ?? "", note: claim?.footnote ?? "" }))));`
	output, err := exec.CommandContext(t.Context(), "node", "--input-type=module", "-e", script, filepath.Join(site, "claims", "src", "config", "cli-claims.js"), name).CombinedOutput()
	points := []site7Point{}
	if err != nil || json.Unmarshal(output, &points) != nil {
		t.Fatalf("read the ledger's points: %v\n%s", err, output)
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

// One claim of the page's words: where it is true, and the switch that holds it back until then, if it waits.
type site7Claim struct {
	Id       string `json:"id"`
	Evidence string `json:"evidence"`
	Switch   string `json:"switch"`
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

// Holds the ledger written from publication to name the bench's files by their digests, and to have kept everything of the
// one before it but the number: its switches, and each claim of the page's words with its evidence.
func requireSite7Ledger(t *testing.T, before []byte, written []byte, publication *harnessbench.TagPublication) {
	t.Helper()
	digest := func(data []byte) string {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	}
	was, now := readSite7Ledger(t, before), readSite7Ledger(t, written)
	if len(now.Evidence) != len(was.Evidence)+1 {
		t.Fatalf("the bench's files gave the ledger no number:\n%s", written)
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
	if !maps.Equal(was.Switches, now.Switches) || !reflect.DeepEqual(was.Page, now.Page) || !reflect.DeepEqual(was.Evidence, now.Evidence[:len(was.Evidence)]) {
		t.Errorf("the number changed more of the ledger than its own records:\n%s", written)
	}
}

// The words that make a number a promise of no one. "Set up together" is none.
var site7UpTo = regexp.MustCompile(`(?i)\bup to\b`)

// A figure of value, speed or share: "36×", "10x", "72%", "4 times".
var site7Figure = regexp.MustCompile(`\d[\d.,]*\s*(?:×|%|[xX]\b|times\b)`)

// The points after the first, in the owner's order: those that need no switch, and the three that wait, each behind a
// switch of its own, until they are proven (DESIGN-UI.md D-UI-105).
var (
	site7Titles = []string{"Fewer deviations", "Zero lock-in", "Zero extra charge for privacy", "Instant results", "Full audit trail"}
	site7Held   = []string{"Zero waits", "No work left behind", "Secrets stay secret"}
)

// Holds the ledger's points to titles, in their order, and all but the first to carry no number. It answers the first.
func checkSite7Points(t *testing.T, what string, points []site7Point, titles []string) site7Point {
	t.Helper()
	shown := []string{}
	for _, point := range points {
		shown = append(shown, point.Title)
		if point.Key != "value" && (point.Figure != "" || point.Basis != "" || point.Note != "" || site7Figure.MatchString(point.Title+" "+point.Text)) {
			t.Errorf("%s: %q carries a number: %+v", what, point.Title, point)
		}
		if site7UpTo.MatchString(point.Title + " " + point.Text + " " + point.Note) {
			t.Errorf("%s: %q says \"up to\": %+v", what, point.Title, point)
		}
	}
	if !slices.Equal(shown, titles) {
		t.Fatalf("%s: the points are %q, want %q", what, shown, titles)
	}
	return points[0]
}

// Holds the ledger's number to the picker's own for tag, with everything that the picker says it is made of.
func checkSite7Number(t *testing.T, what string, value site7Point, tag *sidecar.PickerTag, note string) {
	t.Helper()
	basis := "measured"
	if tag.Projected {
		basis = "projected"
	}
	number, _, _ := strings.Cut(tag.Display, "×")
	if value.Figure != number || value.Basis != basis || value.Note != note+site7Measure+tag.Detail || value.Text != "Pair smaller models with a larger mentor." {
		t.Errorf("%s: the mentor point is %+v, want %s %s with the note %q", what, value, number, basis, note+site7Measure+tag.Detail)
	}
	if !strings.Contains(tag.Detail, "the worker local and free") {
		t.Errorf("%s: the picker does not call the pair's worker local and free: %q", what, tag.Detail)
	}
}

// Holds the page to the owner's words of 2026-12-29 under one ledger: what ur is and how it is installed, none of what a
// switch still holds back, and no number of what it is worth.
func checkSite7Page(t *testing.T, what string, page *site7Read, ledger *site7Ledger) {
	t.Helper()
	if page.Title != "Get more from your AI" || page.Lang != "en" || page.Dir != "ltr" {
		t.Errorf("%s: the headline is %q, in %s, %s", what, page.Title, page.Lang, page.Dir)
	}
	names := func(parts []site7Part) []string {
		names := []string{}
		for _, part := range parts {
			names = append(names, part.Name)
			if part.Text == "" || len(part.Commands) == 0 || slices.Contains(part.Commands, "") {
				t.Errorf("%s: %q has no words or no command: %+v", what, part.Name, part)
			}
		}
		return names
	}
	if parts := names(page.Parts); !slices.Equal(parts, []string{"harness", "bash", "mcp"}) || len(page.Arrows) < 3 {
		t.Errorf("%s: the parts are %q, joined by %q", what, parts, page.Arrows)
	}
	if tools := names(page.Tools); len(tools) < 9 {
		t.Errorf("%s: the tools are %q", what, tools)
	}
	// each agent that the first lines name has its card
	agents := names(page.Agents)
	for _, agent := range []string{"Codex", "Claude Code", "Grok"} {
		if !slices.Contains(agents, agent) {
			t.Errorf("%s: %s has no card: %q", what, agent, agents)
		}
	}

	// what waits for something is said with its switch on, and nowhere with it off
	for _, claim := range ledger.Page {
		if claim.Switch == "" {
			continue
		}
		words, known := site7Waits[claim.Switch]
		if !known {
			t.Errorf("%s: the test knows no words of the switch %s, which holds %s", what, claim.Switch, claim.Id)
			continue
		}
		if on := ledger.Switches[claim.Switch]; strings.Contains(page.Text, words) != on {
			t.Errorf("%s: the switch %s is on: %t, and the page says %q: %t", what, claim.Switch, on, words, !on)
		}
	}

	// no number, no "up to", and no claim that sidecar was audited
	if found := site7Figure.FindAllString(page.Text, -1); len(found) != 0 || strings.Contains(strings.ToLower(page.Text), "projected") {
		t.Errorf("%s: the page has numbers of what ur is worth: %q", what, found)
	}
	if site7UpTo.MatchString(page.Text) {
		t.Errorf("%s: the page says \"up to\": %q", what, page.Text)
	}
	if !strings.Contains(page.Honesty, "haven’t been audited yet") {
		t.Errorf("%s: the page does not say what was not audited: %q", what, page.Honesty)
	}
	if said := strings.ToLower(strings.Replace(page.Text, page.Honesty, "", 1)); strings.Contains(said, "audited") {
		t.Errorf("%s: the page says audited: %q", what, said)
	}

	if box := page.Install; !slices.Equal(box.Commands, []string{site7Commands}) || box.Copied != site7Commands {
		t.Errorf("%s: the install box shows %q and copied %q", what, box.Commands, box.Copied)
	}
	if page.Notice != site7Unreleased {
		t.Errorf("%s: the page says of a release %q", what, page.Notice)
	}
}

// The first word after ur of a command on the page.
var site7Command = regexp.MustCompile(`(?m)^ur ([a-z][a-z-]*)`)

// Holds the page's link to the docs to one that opened them, and the docs to a page for each command that a page names.
func checkSite7Docs(t *testing.T, visit *site7Visit, pages ...*site7Read) {
	t.Helper()
	if docs := visit.Followed[site7Docs]; docs == nil || docs.Status != http.StatusOK || docs.Path != site7Docs || docs.Title != "CLI docs" ||
		!slices.Contains(visit.Page.Links, site7Link{Href: site7Docs, Text: "Read the docs"}) {
		t.Fatalf("the page links %+v, and its docs opened as %+v", visit.Page.Links, visit.Followed[site7Docs])
	}
	named := map[string]bool{}
	for _, page := range pages {
		for _, part := range slices.Concat(page.Parts, page.Tools, page.Agents) {
			for _, command := range site7Command.FindAllStringSubmatch(strings.Join(part.Commands, "\n"), -1) {
				named[command[1]] = true
			}
		}
	}
	if len(named) < 10 {
		t.Errorf("the page names the commands %q alone", slices.Sorted(maps.Keys(named)))
	}
	for command := range named {
		if page := visit.Followed[site7Docs+"/"+command]; page == nil || page.Status != http.StatusOK || page.Title != "ur "+command {
			t.Errorf("the page names ur %s, whose own page opened as %+v", command, page)
		}
	}
}

// SITE-7 (INTEGRATION.md 11): ur.io/cli says how sidecar gets more from a developer's AI, in the words that the owner
// approved on 2026-12-29, and nothing that a switch still holds back. The number that its ledger holds for it is the
// picker's own for a pair with a mentor, projected until the bench has measured one. What its install box copies sets a
// computer up.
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

	// The ledger's number, for the page that takes it: the one the owner approved as shipped, then the bench's.
	shipped := site1Read(t, filepath.Join(site, "claims", "src", "config", "cli-claim-ledger.json"))
	value := checkSite7Points(t, "as shipped", readSite7Points(t, site, shipped), slices.Concat([]string{"36× value on file work, projected"}, site7Titles))
	if value.Figure != "36" || value.Basis != "projected" || !strings.HasPrefix(value.Note, "Projected, not yet measured: ") {
		t.Errorf("as shipped: the mentor point is %+v", value)
	}
	for _, word := range []string{"Gemma 4 26B", "GPT-6 Luna", "Opus 5.5 working alone", "prices of December 8, 2026", "local and free"} {
		if !strings.Contains(value.Note, word) {
			t.Errorf("as shipped: the number's note does not say %q: %q", word, value.Note)
		}
	}
	// each of the three switches brings its own point
	proven := shipped
	for index, name := range []string{"zeroWaits", "noWorkLeftBehind", "secretsStaySecret"} {
		off := fmt.Appendf(nil, "%q: false", name)
		if bytes.Count(proven, off) != 1 {
			t.Fatalf("the shipped ledger does not hold %s back:\n%s", name, shipped)
		}
		proven = bytes.Replace(proven, off, fmt.Appendf(nil, "%q: true", name), 1)
		checkSite7Points(t, name, readSite7Points(t, site, proven), slices.Concat([]string{"36× value on file work, projected"}, site7Titles, site7Held[:index+1]))
	}
	before := writeSite7Ledger(t, site, proven, projections)
	requireSite7Ledger(t, proven, before, projections)
	checkSite7Number(t, "before the bench", checkSite7Points(t, "before the bench", readSite7Points(t, site, before),
		slices.Concat([]string{"36× value on file work, projected"}, site7Titles, site7Held)), projected, "Projected, not yet measured")
	after := writeSite7Ledger(t, site, before, results)
	requireSite7Ledger(t, before, after, results)
	checkSite7Number(t, "after the bench", checkSite7Points(t, "after the bench", readSite7Points(t, site, after),
		slices.Concat([]string{"17× value on file work"}, site7Titles, site7Held)), measured, "Measured Dec 20 on 8 private tasks, 3 rounds each, every result checked")

	runSite7(t, run, closing, func(ctx context.Context, tb testing.TB, world *userOffWorld, variant string) {
		copied, complete := "", (*site7Visit)(nil)
		for index, state := range []struct{ what, folder, ledger string }{
			// everything that the page waits for is here
			{"complete", site, filepath.Join("claims", "complete.json")},
			// ur.io as it is today
			{"today", filepath.Join(site, "today"), filepath.Join("claims", "src", "config", "cli-claim-ledger.json")},
		} {
			address := net.JoinHostPort(world.kit.Address, fmt.Sprint(8080+index))
			serveInst20Site(t, state.folder, address, nil)
			visit := visitSite7(t, site, variant, address)
			checkSite7Page(t, state.what, visit.Page, readSite7Ledger(t, site1Read(t, filepath.Join(site, state.ledger))))
			if variant == "headless" && visit.Page.Install.Said != "Copied" {
				t.Errorf("%s: the copy button says %q", state.what, visit.Page.Install.Said)
			}
			copied = visit.Page.Install.Copied
			if complete == nil {
				complete = visit
			} else {
				// what today's page names has its page in the docs, once they are published
				checkSite7Docs(t, complete, visit.Page)
			}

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
