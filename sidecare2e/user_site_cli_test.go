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
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

const (
	site7Page   = "/cli"
	site7Script = "/app/install.sh"
	// The version of the page that agents read, and where the CLI's docs stand once they are published.
	site7Agents  = "/cli.md"
	site7Docs    = "/docs/cli"
	site7Sitemap = "/sitemap-0.xml"
	// What the install box shows and copies, a command a line.
	site7Commands = "curl -fsSL https://ur.io" + site7Script + " | sh\nur setup"
	// The pair 40.4 puts highest.
	site7Pair = userPickGemma26b + userPickMentor + userPickLuna
	// What the page says until a release of ur is published (DESIGN-UI.md D-UI-105).
	site7Unreleased = "No release of ur is published yet. Until one is, the installer refuses and changes nothing."
)

// What testdata/site7/visit.mjs says a page showed.
type site7Link struct {
	Href string
	Text string
}

// A page as its reader has it. A guide has its title and text alone, and the version for agents its text and commands.
type site7Read struct {
	Status                       int
	Path, Lang, Dir, Title, Text string
	Commands                     []string
	Links                        []site7Link
	Robots, Notice, Honesty      string
	Install                      *site7Shell
}

// The install box: what it shows, and what its button put on the clipboard and said.
type site7Shell struct {
	Commands []string
	Copied   string
	Said     string
}

// One visitor's reading of the site: the page, what each of its links opened, the guides and commands' pages that the
// docs' index links, the version for agents, the sitemap, and the page in each locale.
type site7Visit struct {
	Page     *site7Read
	Followed map[string]*site7Read
	Guides   map[string]*site7Read
	Agents   *site7Read
	Sitemap  string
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
	asked, err := json.Marshal(map[string]any{"page": site7Page, "docs": site7Docs, "agents": site7Agents, "sitemap": site7Sitemap, "locales": inst20Locales})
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

// What the site's own words and claims let the page say with a claim ledger (testdata/site7/claims.mjs): each piece of
// text, all that it may say with one more switch on, by the switch, and the claims it still makes without their evidence.
type site7Claims struct {
	Words  []string
	On     map[string]string
	Unheld []string
}

func readSite7Claims(t *testing.T, site string, ledger []byte) *site7Claims {
	t.Helper()
	command := exec.CommandContext(t.Context(), "node", filepath.Join("testdata", "site7", "claims.mjs"), filepath.Join(site, "claims"))
	command.Stdin = bytes.NewReader(ledger)
	output, err := command.Output()
	claims := &site7Claims{}
	if err != nil || json.Unmarshal(output, claims) != nil || len(claims.Words) == 0 {
		t.Fatalf("read what the page may say: %v\n%.2000s", err, output)
	}
	return claims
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

// What the page never says: a number that is projected, and that sidecar was audited.
var site7Never = regexp.MustCompile(`(?i)\b(?:projected|audited)\b`)

// A figure of value, speed or share: "36×", "10x", "72%", "4 times".
var site7Figure = regexp.MustCompile(`\d[\d.,]*\s*(?:×|%|[xX]\b|times\b)`)

// The words that wait for a switch of the claim ledger, by the switch: the page's own, those of the three points that
// left it (DESIGN-UI.md D-UI-105), and that ur sends mail outside. A page whose ledger has the switch off has none of them.
var site7Waits = map[string]*regexp.Regexp{
	"harnessPrompt":     regexp.MustCompile(`ur harness ["']|asks an agent|get the answer back`),
	"attachedWork":      regexp.MustCompile(`gives work to your other agents`),
	"mcpScript":         regexp.MustCompile(`runs a script`),
	"evsPaths":          regexp.MustCompile(`ur rg (?:-\w+ )?"[^"]*" /evs|/evs/\S+:\d+:`),
	"dnsCommand":        regexp.MustCompile(`\bur dns\b|public zone`),
	"goApps":            regexp.MustCompile(`\bur go\b|Go programs`),
	"mcpEnclave":        regexp.MustCompile(`(?i)MCP enclave|--enclave=`),
	"installAgy":        regexp.MustCompile(`Antigravity|\bagy\b`),
	"guidesPublished":   regexp.MustCompile(site7Docs + `\b|Each ur command has its page`),
	"zeroWaits":         regexp.MustCompile(`(?i)zero waits|parallel scheduler`),
	"noWorkLeftBehind":  regexp.MustCompile(`(?i)no work left behind|unmerged work`),
	"secretsStaySecret": regexp.MustCompile(`(?i)secrets stay secret|redacted from`),
	"outsideMail":       regexp.MustCompile(`(?i)mail edge|\bsends? (?:e-?)?mail\b`),
}

// Holds a page, or the version of it that agents read, to say nothing that waits for a switch its ledger has off, no
// figure of value, projected or measured, no "up to", and not that sidecar was audited.
func checkSite7Says(t *testing.T, what string, ledger *site7Ledger, claims *site7Claims, read *site7Read) {
	t.Helper()
	said := []string{strings.Replace(read.Text, read.Honesty, "", 1)}
	said = append(said, read.Commands...)
	for _, link := range read.Links {
		said = append(said, link.Href)
	}
	text := strings.Join(said, "\n")
	for name, on := range ledger.Switches {
		if on {
			continue
		}
		waits := site7Waits[name]
		if waits == nil {
			t.Errorf("%s: the switch %s is off, and this test has no words that wait for it", what, name)
			continue
		}
		if found := waits.FindString(text); found != "" {
			t.Errorf("%s: the page says %q, which waits for the switch %s", what, found, name)
		}
		// words that the page wouldn't say with the switch on either would hold nothing back
		if with, ok := claims.On[name]; ok && !waits.MatchString(with) {
			t.Errorf("%s: with the switch %s on the page says none of %q", what, name, waits)
		}
	}
	for _, never := range []*regexp.Regexp{site7Figure, site7UpTo, site7Never} {
		if found := never.FindAllString(text, -1); len(found) != 0 {
			t.Errorf("%s: the page says %q", what, found)
		}
	}
}

// Holds the page to the words that its ledger governs, each claim to its evidence, and to what it owes its reader until
// a release of ur is out.
func checkSite7Page(t *testing.T, what string, ledger *site7Ledger, claims *site7Claims, visit *site7Visit) {
	t.Helper()
	page := visit.Page
	if page.Title != "Get more from your AI" || page.Lang != "en" || page.Dir != "ltr" {
		t.Errorf("%s: the headline is %q, in %s, %s", what, page.Title, page.Lang, page.Dir)
	}
	checkSite7Says(t, what, ledger, claims, page)

	// a claim without evidence stops the words, and the page has no others: what is left names the three parts
	if len(claims.Unheld) != 0 {
		t.Errorf("%s: the page makes the claims %q without their evidence", what, claims.Unheld)
	}
	rest := strings.Replace(page.Text, page.Honesty, "", 1)
	for _, words := range slices.SortedFunc(slices.Values(claims.Words), func(a, b string) int { return len(b) - len(a) }) {
		rest = strings.ReplaceAll(rest, words, "\n")
	}
	if left := slices.DeleteFunc(strings.Fields(rest), func(word string) bool { return slices.Contains([]string{"ur", "to", ":", "·"}, word) }); len(left) != 0 {
		t.Errorf("%s: the page says %q, which no claim governs", what, strings.Join(left, " "))
	}
	if !strings.Contains(page.Honesty, "haven’t been audited yet") {
		t.Errorf("%s: the page does not say what was not audited: %q", what, page.Honesty)
	}
	if page.Notice != site7Unreleased || !strings.Contains(page.Robots, "noindex") {
		t.Errorf("%s: with no release out the page says %q, and to search engines %q", what, page.Notice, page.Robots)
	}
	if !strings.Contains(visit.Sitemap, "<loc>https://ur.io/") || strings.Contains(visit.Sitemap, "<loc>https://ur.io"+site7Page+"</loc>") {
		t.Errorf("%s: with no release out the sitemap lists the page, or is none: %.300q", what, visit.Sitemap)
	}
	if box := page.Install; !slices.Equal(box.Commands, []string{site7Commands}) || box.Copied != site7Commands {
		t.Errorf("%s: the install box shows %q and copied %q", what, box.Commands, box.Copied)
	}
}

// What a person has to know and the page no longer says, by the guide that says it. That ur sends no mail outside goes
// with its switch.
var site7Guides = map[string][]string{
	"/docs/cli-email":        {"can’t send mail to addresses outside URnetwork yet."},
	"/docs/cli-model-router": {"Antigravity and Claude: API plans only.", "URnetwork and Cathedral can run commands inside.", "The initial offering runs without a TEE."},
}

// Holds every link of the page to one that opened, the docs' index among them once the guides are published, and every
// guide and command the index links too.
func checkSite7Links(t *testing.T, what string, ledger *site7Ledger, visit *site7Visit) {
	t.Helper()
	docs := "/docs"
	if ledger.Switches["guidesPublished"] {
		docs = site7Docs
	}
	if !slices.ContainsFunc(visit.Page.Links, func(link site7Link) bool { return link.Href == docs }) {
		t.Errorf("%s: the page links %+v, and not %s", what, visit.Page.Links, docs)
	}
	for _, link := range visit.Page.Links {
		if opened := visit.Followed[link.Href]; opened == nil || opened.Status != http.StatusOK || opened.Path != link.Href || link.Text == "" {
			t.Errorf("%s: the link %+v opened %+v", what, link, opened)
		}
	}
	for href, guide := range visit.Guides {
		if guide.Status != http.StatusOK || guide.Title == "" {
			t.Errorf("%s: the docs link %s, which opened with %d as %q", what, href, guide.Status, guide.Title)
		}
	}
	if docs != site7Docs {
		return
	}
	for href, sentences := range site7Guides {
		for _, words := range sentences {
			if href == "/docs/cli-email" && ledger.Switches["outsideMail"] {
				continue
			}
			if guide := visit.Guides[href]; guide == nil || !strings.Contains(guide.Text, words) {
				t.Errorf("%s: %s does not say %q", what, href, words)
			}
		}
	}
}

// A word of a command line, in quotes or as it is.
var site7Word = regexp.MustCompile(`(?:'[^']*'|"[^"]*"|[^\s'"])+`)

// Holds each command that the page shows to one of ur's, with the options shown: ur help knows its words and names its
// options. help runs no command.
func checkSite7Commands(t testing.TB, commands []string, help func(words ...string) (said string, exit int)) {
	t.Helper()
	if len(commands) == 0 {
		t.Error("the page shows no command of ur")
	}
	for _, command := range commands {
		words, options := []string{}, []string{}
		for _, word := range site7Word.FindAllString(command, -1)[1:] {
			name, _, _ := strings.Cut(word, "=")
			switch {
			case word == "--help":
			case strings.HasPrefix(word, "--"):
				options = append(options, name)
			case strings.HasPrefix(word, "-"):
				// -ni is -n and -i
				for _, letter := range word[1:] {
					options = append(options, "-"+string(letter))
				}
			default:
				words = append(words, strings.Trim(word, `'"`))
			}
		}
		said, exit := help(words...)
		if exit != 0 {
			t.Errorf("the page shows %q, and ur help says, with status %d:\n%s", command, exit, said)
			continue
		}
		for _, option := range options {
			if !regexp.MustCompile(`(?m)(?:^|[\s,|(\[])` + regexp.QuoteMeta(option) + `(?:[\s=,|)\]\[]|$)`).MatchString(said) {
				t.Errorf("the page shows %q, and ur's help for it has no option %s:\n%s", command, option, said)
			}
		}
	}
}

// SITE-7 (INTEGRATION.md 11): ur.io/cli says what its claim ledger has evidence for and no more, on the site of today, once
// its guides are published and once the bench has measured the pair whose number the ledger has. Its links open, ur has
// its commands, and what its install box copies sets a computer up.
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
	// Two sites are what the bench's files make of the ledger the checkout ships, once its guides are published.
	shipped := site1Read(t, filepath.Join(site, "claims", "src", "config", "cli-claim-ledger.json"))
	if bytes.Count(shipped, []byte(`"guidesPublished": false`)) != 1 {
		t.Fatalf("the shipped ledger does not hold the guides back:\n%s", shipped)
	}
	before := writeSite7Ledger(t, site, bytes.Replace(shipped, []byte(`"guidesPublished": false`), []byte(`"guidesPublished": true`), 1), projections)
	requireSite7Ledger(t, "ledger-projected.json", before, projections)
	after := writeSite7Ledger(t, site, before, results)
	requireSite7Ledger(t, "ledger-measured.json", after, results)

	runSite7(t, run, closing, func(ctx context.Context, tb testing.TB, world *userOffWorld, variant string) {
		copied, commands := "", []string{}
		for index, state := range []struct {
			what, folder string
			ledger       []byte
		}{
			{"before the bench", site, before},
			{"after the bench", filepath.Join(site, "measured"), after},
			{"today", filepath.Join(site, "today"), shipped},
		} {
			address := net.JoinHostPort(world.kit.Address, fmt.Sprint(8080+index))
			serveInst20Site(t, state.folder, address, nil)
			visit := visitSite7(t, site, variant, address)
			ledger, claims := readSite7Ledger(t, state.ledger), readSite7Claims(t, site, state.ledger)
			checkSite7Page(t, state.what, ledger, claims, visit)
			checkSite7Links(t, state.what, ledger, visit)
			if variant == "headless" && visit.Page.Install.Said != "Copied" {
				t.Errorf("%s: the copy button says %q", state.what, visit.Page.Install.Said)
			}
			copied = visit.Page.Install.Copied
			commands = append(commands, visit.Page.Commands...)
			if state.what == "today" {
				// the version for agents is made of the ledger that ships
				if visit.Agents.Status != http.StatusOK || !strings.HasPrefix(visit.Agents.Text, "# "+visit.Page.Title+"\n") {
					t.Errorf("%s opened with %d: %.300q", site7Agents, visit.Agents.Status, visit.Agents.Text)
				}
				checkSite7Says(t, site7Agents, ledger, claims, visit.Agents)
				commands = append(commands, visit.Agents.Commands...)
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

		// The ur that it installed has every command the page shows.
		slices.Sort(commands)
		checkSite7Commands(tb, slices.Compact(commands), func(words ...string) (string, int) {
			result, err := laptop.Run(ctx, &computer.Command{Argv: append([]string{"ur", "help"}, words...), Env: laptop.Env})
			if err != nil {
				tb.Fatalf("ur help %q: %v", words, err)
			}
			return result.Stdout + result.Stderr, result.Exit
		})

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
