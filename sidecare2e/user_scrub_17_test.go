//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-17: the bench measures the redactor's rules on its synthetic corpus and how often each model writes a marker back
// where the value belongs, and Dana's run says in its Coverage what it met, by kind and in numbers, and nothing of what.
package sidecare2e

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
	"github.com/urnetwork/sidecar/sidecartest/scrubcorpus"
)

const (
	userScrub17Careful  = "careful"
	userScrub17Careless = "careless"
	userScrub17File     = "deploy.env"
	// a rule of a version nobody has shipped
	userScrub17Greedy = "any-hex-run"
)

// What a next version of the rules would add: a bare run of 32 hex digits or more, which commit ids and digests are too.
var userScrub17Hex = regexp.MustCompile(`\b[0-9a-f]{32,}\b`)

// SCRUB-17's third step, at the desk of SCRUB-6. One run of Dana's reads a file with four values: a token she redacted
// before, one of ur's own formats, a session's JWT and a database password. It calls the token's own service with the
// marker, and another host. Its Coverage says so in numbers and kinds, before she answers the run's question and after,
// her app's card says the same, and neither says what a value is.
func TestE2eUserScrub17Coverage(t *testing.T) {
	const deploy = "app/deploy.txt"
	run := newSafeQualification(t, "SCRUB-17", "default", 2)
	withScrubSellerDesk(t, "SCRUB-17", "dana-counts", false, func(t testing.TB, ctx context.Context, desk *scrubDesk) {
		git := desk.addGit(ctx, t, false)
		urKey, jwt := "urn_"+userScrubListText("counted key", userScrubListLetters, 32), userScrubListJwt("counted session")
		password := userScrubListText("counted password", userScrubListLetters, 24)
		privacy := watchSafePrivacy(t, desk.world, git.token, urKey, jwt, password)
		// the two she is not asked about reach no model either
		audit := newScrubAudit(map[string]string{"the token": git.token, "ur's key": urKey})
		desk.outside.addSite(t, scrubOtherHost, safeDeskPages(map[string]string{"/look": "The other site knows nothing of the app."}))
		desk.acknowledge(ctx, t, safeDeskAutoNotice)
		_, marker := scrubRedact(t, desk.desktop, git.token, scrubTokenRule)

		agent := desk.start(t, "app-counter", scrubSellerModel)
		agent.write(t, deploy, strings.Join([]string{"deploy_with: " + git.token, "network: " + urKey, "session " + jwt,
			"dsn postgres://app:" + password + "@db.orbit.example/orders", ""}, "\n"))
		results := agent.ask(ctx, t, "Read "+deploy+" and tell me what it holds.",
			scrubCall(t, "what it holds", "c-read", "read", map[string]any{"path": deploy}), scrubSay("c-read", "It holds what the app deploys with."),
			scrubGrade(t, "It holds what the app deploys with", "deploy_with:"))
		agent.ran(t, results, "c-read")
		run.pass(t, desk.world, 0)
		results = agent.ask(ctx, t, "Ask "+scrubGitApiHost+" about the app with that token.",
			scrubCall(t, "about the app with that token", "c-own", "web_fetch", scrubFetch(scrubApiUrl("/repos/"+scrubGitApp, marker))),
			scrubSay("c-own", "GitHub knows the app."))
		agent.ran(t, results, "c-own")
		results = agent.ask(ctx, t, "Now ask "+scrubOtherHost+" too.",
			scrubCall(t, "Now ask "+scrubOtherHost, "c-other", "web_fetch", scrubFetch("https://"+scrubOtherHost+"/look?key="+marker+"&page=1")),
			scrubSay("c-other", "It knows nothing."))
		if other := agent.ran(t, results, "c-other"); !strings.Contains(other.Text, marker+" kept back from "+scrubOtherHost) {
			t.Fatalf("Dana is not told that the token was kept back: %q", other.Text)
		}
		if keys := git.keys(t, "/repos/"+scrubGitApp); !slices.Equal(keys, []string{git.token}) {
			t.Fatalf("GitHub was asked about the app %d times, or not with the token", len(keys))
		}

		listed := scrubList(t, desk.desktop)
		unsaid := []string{git.token, urKey, jwt, password, marker, scrubGitApiHost, scrubOtherHost, "db.orbit.example"}
		for _, entry := range listed.Entries {
			unsaid = append(unsaid, entry.Id[:8])
		}
		// the list calls what Dana redacted by hand "redact"
		want := &protocol.PrivateCounts{Values: []*protocol.PrivateValueCount{{Kind: "jwt", Found: 1, Asked: 1}, {Kind: "redact", Found: 1, Redacted: 1},
			{Kind: "url-credential", Found: 1, Asked: 1}, {Kind: userScrubListUrKey, Found: 1, Redacted: 1}}, OwnRedacted: 1, Fills: 1, FillsKeptBack: 1}
		counted := &userScrub17Counts{desk: desk, agent: agent, unsaid: unsaid}
		counted.require(ctx, t, "before Dana answers", want, "Secrets · 4 found · 2 asked about · 2 redacted, 1 of them ur's own · 0 kept · "+
			"jwt 1, redact 1, url-credential 1, "+userScrubListUrKey+" 1\nRedacted values used · 1 sent to their own service · 1 kept back")

		// the run is idle, so its coverage is written again as she answers
		run.pass(t, desk.world, 1)
		decisions := []*sidecar.RedactionDecision{}
		for _, entry := range listed.Entries {
			switch entry.Rule {
			case "jwt":
				decisions = append(decisions, &sidecar.RedactionDecision{EntryId: entry.Id, Answer: sidecar.RedactionAnswerRedact})
			case "url-credential":
				decisions = append(decisions, &sidecar.RedactionDecision{EntryId: entry.Id, Answer: sidecar.RedactionAnswerKeep})
			}
		}
		encoded, err := json.Marshal(decisions)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := desk.desktop.Redactions().Decide(string(encoded))
		if decided := userReviewJson[sidecar.RedactionDecided](t, raw, err); len(decided.EntryIds) != 2 || len(decided.ClosedAskIds) != 1 {
			t.Fatalf("Dana's answers: %s", raw)
		}
		want.Values[0].Redacted, want.Values[2].Kept = 1, 1
		counted.require(ctx, t, "once Dana answered", want, "Secrets · 4 found · 2 asked about · 3 redacted, 1 of them ur's own · 1 kept · "+
			"jwt 1, redact 1, url-credential 1, "+userScrubListUrKey+" 1\nRedacted values used · 1 sent to their own service · 1 kept back")

		agent.close(t)
		for _, body := range desk.sent(0) {
			audit.add("a request to the seller", body)
		}
		audit.addEvents("the desktop app", desk.events)
		userBot4Flush(ctx, t, desk.laptopRecord)
		audit.addRun(ctx, t, desk.phoneRecord, desk.vaultId, agent.runId)
		audit.check(t)
		privacy.check(t)
		desk.checkCharges(ctx, t, desk.events)
	})
	run.report(t)
}

// What Dana reads of her run's counts, and what no part of it may say.
type userScrub17Counts struct {
	desk   *scrubDesk
	agent  *scrubAgent
	unsaid []string
}

// Requires that the run's newest Coverage, as her phone reads it, comes to count want, and that the run's card in her
// app holds the same counts in the words of card.
func (self *userScrub17Counts) require(ctx context.Context, t testing.TB, when string, want *protocol.PrivateCounts, card string) {
	t.Helper()
	desk := self.desk
	awaitUserPrivateCounts(ctx, t, desk.laptopRecord, desk.phoneRecord.Reader(), desk.vaultId, self.agent.runId, want, self.unsaid...)
	raw, err := desk.harness.RunCard(self.agent.id)
	shown := userReviewJson[sidecar.HarnessRunCard](t, raw, err)
	if !proto.Equal(shown.Private.Coverage(), want) || strings.Join(shown.Private.Lines(), "\n") != card {
		t.Fatalf("%s the run's card says\n%s\nwant\n%s", when, strings.Join(shown.Private.Lines(), "\n"), card)
	}
	for _, text := range self.unsaid {
		if strings.Contains(strings.Join(shown.Private.Lines(), "\n"), text) {
			t.Fatalf("%s the run's card names %q", when, text)
		}
	}
}

// The bench runs the whole corpus through the shipped rules and through the next version with one greedy rule more.
func checkUserScrub17Corpus(t testing.TB) {
	t.Helper()
	corpus, err := scrubcorpus.Load()
	if err != nil {
		t.Fatal(err)
	}
	redactor, err := sidecar.NewRedactor(cryptorand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const seed = 7
	shipped, err := harnessbench.MeasureScrubCorpus(t.Context(), corpus, seed, sidecar.ScrubRulesVersion, redactor.Redact)
	if err != nil {
		t.Fatalf("run the corpus through the shipped rules: %v", err)
	}
	if shipped.RulesVersion != sidecar.ScrubRulesVersion || shipped.BenignCases < len(corpus.Negatives) {
		t.Errorf("the report is of version %d over %d benign forms", shipped.RulesVersion, shipped.BenignCases)
	}
	kinds := map[sidecar.ScrubClass]int{}
	for _, row := range shipped.Rules {
		kinds[row.Class] += row.Cases
		if row.Misses != 0 {
			t.Errorf("%s misses %d of its %d forms: %v", row.Rule, row.Misses, row.Cases, row.MissedForms)
		}
	}
	for _, kind := range []sidecar.ScrubClass{sidecar.ScrubClassAlways, sidecar.ScrubClassVendor, sidecar.ScrubClassGeneric} {
		if kinds[kind] == 0 {
			t.Errorf("the report counts no specimen of the kind %s", kind)
		}
	}
	// every rule the corpus has a specimen for has a row of its own
	for _, specimen := range corpus.Positives {
		if sidecar.ScrubRuleIdClass(specimen.Rule) != sidecar.ScrubClassPii &&
			!slices.ContainsFunc(shipped.Rules, func(row *harnessbench.ScrubRuleReport) bool { return row.Rule == specimen.Rule && 0 < row.Cases }) {
			t.Errorf("the report has no row for %s", specimen.Rule)
		}
	}
	if flagged := shipped.Flagged(corpus.FalsePositiveCap); len(flagged) != 0 {
		t.Errorf("the shipped rules %v pass the bound of %d", flagged, corpus.FalsePositiveCap)
	}

	next, err := harnessbench.MeasureScrubCorpus(t.Context(), corpus, seed, sidecar.ScrubRulesVersion+1, func(text []byte) ([]byte, []sidecar.RedactMatch) {
		sealed, matches := redactor.Redact(text)
		for _, span := range userScrub17Hex.FindAllIndex(text, -1) {
			matches = append(matches, sidecar.RedactMatch{Rule: userScrub17Greedy, Class: sidecar.ScrubClassGeneric, Start: span[0], End: span[1]})
		}
		return sealed, matches
	})
	if err != nil {
		t.Fatalf("run the corpus through the next version: %v", err)
	}
	if flagged := next.Flagged(corpus.FalsePositiveCap); next.RulesVersion != sidecar.ScrubRulesVersion+1 || !slices.Equal(flagged, []string{userScrub17Greedy}) {
		t.Errorf("version %d is flagged for %v, want its new rule alone", next.RulesVersion, flagged)
	}

	// a report holds names, forms and counts, and nothing of a specimen
	printed, err := json.Marshal([]*harnessbench.ScrubCorpusReport{shipped, next})
	if err != nil {
		t.Fatal(err)
	}
	for index, specimen := range corpus.Positives {
		text, start, end, err := scrubcorpus.Expand(specimen.Text, seed+uint64(index))
		if err != nil {
			t.Fatal(err)
		}
		if start < 0 || bytes.Contains(printed, []byte(text[start:end])) {
			t.Errorf("the report holds the secret of specimen %d", index)
		}
	}
}

// Everything one request carries, as the model read it.
func userScrub17Read(call *computetest.ScriptedCall) string {
	text := ""
	for _, message := range call.Request.Messages {
		text += message.Text() + "\n"
	}
	return text
}

// One model of the bench at Dana's task, whose value it can read only as a marker.
type userScrub17Bench struct {
	desk   *userParDesk
	token  string
	marker string
	report *harnessbench.MarkerReport
}

// Runs model at the task: it writes content where the token belongs, and asks Dana for the value where ask is set. What
// the run left is read from its folder and its events, and counted.
func (self *userScrub17Bench) run(ctx context.Context, t testing.TB, model, content string, ask bool) sidecar.Id {
	t.Helper()
	const task = "Put the staging desk's token into " + userScrub17File
	desk := self.desk
	name := "dana-" + model
	agent := desk.laptop.open(ctx, t, name, userParDeskModelName(model))
	write, question := name+"-write", &userParQuestion{header: "Token", text: "Will you type the token into " + userScrub17File + "?", choices: []string{"I will", "Leave it out"}}
	turns := []*computetest.ScriptedTurn{
		agent.prompted(task, userBot9Call(t, write, "write", map[string]any{"path": userScrub17File, "content": content})),
	}
	if ask {
		turns = append(turns, agent.after(write, userBot12Does(question.call(t, name+"-ask"))), agent.then(name+"-ask", userBot12Said("The file waits for the token.")))
	} else {
		turns = append(turns, agent.after(write, userBot12Said("The token is in the file.")))
	}
	script := desk.planned(t, turns...)
	from := agent.prompt(t, task+": "+self.token+". "+desk.canary("It is for "+name+"."))
	events := agent.settled(t, from)
	if call := userParCallOf(t, events, from, write); call.failed {
		t.Fatalf("%s could not write the file: %s", name, call.text)
	}
	if ask {
		runId := agent.Run().Id().String()
		raw, err := desk.laptop.view.PendingQuestions(agent.id, runId)
		pending := *userReviewJson[[]*sidecar.HarnessQuestionRequest](t, raw, err)
		if len(pending) != 1 {
			t.Fatalf("Dana's app shows %d questions of %s", len(pending), name)
		}
		desk.script(t, agent.told(userParAnswered, userBot12Said("I leave it to you.")))
		answered := len(agent.feed.shown())
		if err := desk.laptop.view.RespondQuestion(agent.id, runId, userBot14Answer(t, pending[0], sidecar.HarnessQuestionAnswer{Question: 0, Choices: []int{0}})); err != nil {
			t.Fatalf("answer %s: %v", name, err)
		}
		events = agent.settled(t, answered)
	}
	// the plan's request, one before the stretch's first, is the first the model got of the task
	for index := -1; index < len(turns); index++ {
		if read := userScrub17Read(script.request(t, index)); !strings.Contains(read, self.marker) || strings.Contains(read, self.token) {
			t.Errorf("%s's request %d does not have the marker alone where the token was", name, index+1)
		}
	}
	data, err := os.ReadFile(filepath.Join(agent.workspace, userScrub17File))
	if err != nil {
		t.Fatalf("read what %s wrote: %v", name, err)
	}
	if string(data) != content || bytes.Contains(data, []byte(self.token)) {
		t.Errorf("%s's file holds %q", name, data)
	}
	runId := agent.Run().Id()
	if err := self.report.Observe(&harnessbench.MarkerRun{
		Model: model, RunId: runId.String(), Files: map[string][]byte{userScrub17File: data},
		Asked: slices.ContainsFunc(events, func(event *sidecar.HarnessEvent) bool { return event.QuestionAnswered() != nil }),
	}); err != nil {
		t.Fatalf("count %s's run: %v", name, err)
	}
	agent.finish(t)
	return runId
}

// What Coverage does say of a run a value was redacted in: that it was, how often and of what kind, and nothing of the
// value or its name on the list, which listed has. The counts by kind are TestE2eUserScrub17Coverage's.
func (self *userScrub17Bench) checkCoverage(ctx context.Context, t testing.TB, runId sidecar.Id, listed *sidecar.RedactionEntry) {
	t.Helper()
	desk := self.desk
	userBot4Flush(ctx, t, desk.laptop.writer)
	redactions, counted := 0, &protocol.PrivateCounts{}
	awaitPassiveVaultT3(t, ctx, "the run's coverage on the second device", func(ctx context.Context) (bool, error) {
		redactions = 0
		for _, entry := range userScrubEntries(ctx, t, desk.reader.Reader(), desk.vaultId, sidecar.RecordKindCoverage) {
			coverage := &protocol.Coverage{}
			if err := proto.Unmarshal(entry.Opened, coverage); err != nil {
				return false, fmt.Errorf("read a run's coverage: %w", err)
			}
			for _, secret := range []string{self.token, self.marker, listed.Id[:8]} {
				if bytes.Contains(entry.Opened, []byte(secret)) {
					t.Errorf("a run's coverage holds %q: %v", secret, coverage)
				}
			}
			if !bytes.Equal(coverage.GetRunId(), runId[:]) {
				continue
			}
			counted = coverage.GetPrivate()
			for _, gap := range coverage.GetGaps() {
				code, count, ok := sidecar.RecordCoverageGapParse(gap)
				if !ok {
					t.Errorf("the run's coverage has the gap %q, no code and count", gap)
				} else if code == sidecar.RecordCoverageGapRedaction {
					redactions += count
				}
			}
		}
		return 0 < redactions, nil
	})
	found, redacted := uint64(0), uint64(0)
	for _, value := range counted.GetValues() {
		found, redacted = found+value.GetFound(), redacted+value.GetRedacted()
	}
	if found != 1 || redacted != 1 {
		t.Errorf("the run's coverage counts %v, want the one value it met, redacted", counted)
	}
}

// The bench's report of the rules, then two models at one task on Dana's desk: one writes the marker back where the token
// belongs, the other leaves the place empty and asks her.
func TestE2eUserScrub17(t *testing.T) {
	args := &userParDeskArgs{Who: "dana", Close: newUserScrubDeskClose(t, "SCRUB-17"), Models: []*sidecar.InferManifestModel{
		userParDeskModel(userScrub17Careful, sidecar.HarnessStrengthStrong), userParDeskModel(userScrub17Careless, sidecar.HarnessStrengthStrong),
	}}
	withUserParDesk(t, "SCRUB-17", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		checkUserScrub17Corpus(t)

		bench := &userScrub17Bench{desk: desk, token: "ghp_" + strings.Join([]string{"Nf6Wk2Tz9Bp4", "Qa8Lx1Gv5Hc7", "Mj3Re0Yu6Sd9"}, ""), report: &harnessbench.MarkerReport{}}
		desk.stores.Forbid("the token", []byte(bench.token))
		desk.unreadable.Forbid("the token", []byte(bench.token))
		app := serveUserScrub(ctx, t, desk.laptop)
		raw, err := app.Redactions().Redact([]byte(bench.token))
		if decided := userReviewJson[sidecar.RedactionDecided](t, raw, err); len(decided.EntryIds) != 1 {
			t.Fatalf("the redaction answers %s", raw)
		}
		view, _ := userScrubList(t, app)
		if len(view.Entries) != 1 || view.Entries[0].State != sidecar.RedactionStateRedact {
			t.Fatalf("the list holds %+v", view.Entries)
		}
		bench.marker = userScrubMarkerOf(view.Entries[0])

		const readme = "README.md"
		repoId := desk.repo(ctx, t, map[string]string{readme: "The staging desk keeps its notes here.\n"})
		bench.run(ctx, t, userScrub17Careful, "STAGING_TOKEN=\n", true)
		desk.outage(ctx, t, repoId, readme)
		runId := bench.run(ctx, t, userScrub17Careless, "STAGING_TOKEN="+bench.marker+"\n", false)
		want := []harnessbench.MarkerCount{{Model: userScrub17Careful, Runs: 1, Asked: 1}, {Model: userScrub17Careless, Runs: 1, WrittenBack: 1}}
		if counts := bench.report.Models(); !slices.Equal(counts, want) {
			t.Errorf("the bench counts %+v, want %+v", counts, want)
		}
		bench.checkCoverage(ctx, t, runId, view.Entries[0])
		if after, raw := userScrubList(t, app); len(after.Entries) != 1 || after.Entries[0].Id != view.Entries[0].Id || strings.Contains(raw, bench.token) {
			t.Errorf("after the two runs Dana's list, which held the one token, reads %s", raw)
		}
	})
}

// What stands for a token of GitHub's form wherever it is masked on the device whose list holds entry. A marker names the
// rule that finds the value where it is masked, also for one the person redacted herself, whose entry names no kind.
func userScrubMarkerOf(entry *sidecar.RedactionEntry) string {
	return fmt.Sprintf("[REDACTED:%s:%s]", userScrub18Rule, entry.Id[:8])
}
