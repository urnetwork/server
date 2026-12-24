//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-16 on Dana's laptop: what her agents remember, her open threads, her history's search and rg never show a value she
// didn't keep. Her redaction is shared with her second device and rewrites her history behind it (DESIGN-COMPUTE 37.6 and
// 37.9): each entry that held the word is replaced, the old one erased, and only the file she keeps in EVS stays.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// one word no rule finds, so nothing but Dana's redaction masks it
	userScrub16Word = "orchardlantern"
	// a word beside it in each place, which every search and rg must still find
	userScrub16Beside = "greenhouse"
	userScrub16Path   = "notes/" + userScrub16Word + ".md"
	userScrub16Text   = "The " + userScrub16Word + " stands by the " + userScrub16Beside + " door."
	userScrub16Prompt = "Where does the " + userScrub16Word + " stand? My " + userScrub16Beside + " notes say."
	userScrub16Title  = "Move the " + userScrub16Word + " from the door?"
	// what a marker starts with: one for the token's rule, one for a value no rule finds
	userScrub16TokenMarker = "[REDACTED:github-pat:"
	userScrub16Marker      = "[REDACTED:"
	userScrub16Agent       = "dana-notes"
)

// Dana's side of the case.
type userScrub16Dana struct {
	desk *userParDesk
	// her app on the laptop, signed in on her network
	app *sdk.Sidecar
	// the shared repo with the file that holds the word, and its address
	repoId sidecar.Id
	remote string
	// a synthetic token a run asks about
	token string
	// the run that asked where it stands, whose prompt holds the word
	runId sidecar.Id
	// how many looks the agents took
	lookCount int
}

// What one agent's look found, as the app showed each result.
type userScrub16Look struct {
	// the search of Dana's history by word, with the whole answer
	results map[string]*sidecar.SearchToolResult
	raw     map[string]string
	// what rg printed of the shared repo
	lines string
}

// Every hit's text of one search.
func userScrub16Hits(result *sidecar.SearchToolResult) string {
	text := ""
	for _, hit := range result.Hits {
		text += fmt.Sprintf("%s %q %q\n", hit.Source, hit.Fields, hit.Snippet)
	}
	return text
}

// Dana's desk with the repo, the daemon's methods the case uses, and search bound as the app binds it.
func newUserScrub16Dana(ctx context.Context, t testing.TB, desk *userParDesk) *userScrub16Dana {
	t.Helper()
	dana := &userScrub16Dana{desk: desk, token: "ghp_" + strings.Join([]string{"Lw4Zb7Qe1Xn8", "Tc3Kv9Pm6Rj2", "Yd5Ha0Sg7Uf1"}, "")}
	for label, value := range map[string]string{"the token": dana.token, "the redacted word": userScrub16Word} {
		desk.stores.Forbid(label, []byte(value))
		desk.unreadable.Forbid(label, []byte(value))
	}
	serveUserBotShow(t, desk.laptop)
	dana.app = serveUserScrub(ctx, t, desk.laptop, sidecar.DaemonRgMethod())
	confirmUserScrub(t, desk)
	// what ur daemon binds as it starts: the index each write brings, and the search over it
	core, client := desk.laptop.core, desk.laptop.core.EvsClient()
	if err := core.BindSearchWrites(client); err != nil {
		t.Fatalf("index what the laptop writes: %v", err)
	}
	core.BindMemberSearch(ctx, desk.laptop.device.EvsClient)
	core.SetSearchConditions(true, true, false)
	core.SetSearchForeground(true)
	dana.repoId = desk.repo(ctx, t, map[string]string{userScrub16Path: desk.canary(userScrub16Text) + "\n"})
	dana.sync(ctx, t)
	awaitPassiveVaultT3(t, ctx, "the shared repo's index", func(context.Context) (bool, error) {
		status, err := core.GetSearchStatus(&dana.repoId)
		return status != nil && status.IndexOn && status.Uncovered == 0 && len(status.Excluded) == 0, err
	})
	dana.remote = desk.laptop.core.EvsRepoRemotes(client, map[sidecar.Id]protocol.RepoKind{dana.repoId: protocol.RepoKind_REPO_KIND_GENERAL})[dana.repoId].Url
	if dana.remote == "" {
		t.Fatal("the shared repo has no address")
	}
	return dana
}

// Has the laptop fetch what its search holds of every repo now.
func (self *userScrub16Dana) sync(ctx context.Context, t testing.TB) {
	t.Helper()
	window, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := self.desk.laptop.core.RunSearchBackgroundSync(window); err != nil {
		t.Fatalf("sync the laptop's search: %v", err)
	}
}

// Dana opens each run her vault lists on the laptop, which reads its bodies there: the search of her own history covers
// what a device has read, and a run's words are filed apart until it is opened.
func (self *userScrub16Dana) openRuns(ctx context.Context, t testing.TB) {
	t.Helper()
	record, opened := self.desk.laptop.writer, map[sidecar.Id]bool{}
	if err := record.Reader().Sync(ctx, self.desk.vaultId); err != nil {
		t.Fatalf("read the vault on the laptop: %v", err)
	}
	for _, entry := range record.Reader().Entries(self.desk.vaultId) {
		runId, err := sidecar.IdFromBytes(entry.Header.Header.GetRunId())
		if err != nil || entry.Kind() != sidecar.RecordKindSessionEntry || opened[runId] {
			continue
		}
		opened[runId] = true
		if _, err := record.SessionReader().Open(ctx, self.desk.vaultId, runId); err != nil {
			t.Fatalf("open the run %s on the laptop: %v", runId, err)
		}
	}
	if len(opened) == 0 {
		t.Fatal("the vault lists no run of Dana's")
	}
}

// Serves a person's redaction list, and more, over the machine's daemon, runs the record's component that shares the list
// and rewrites history behind it, as ur's daemon does, and opens her app there: every caller here is the person's own app
// or terminal.
func serveUserScrub(ctx context.Context, t testing.TB, machine *userParMachine, more ...*sidecar.DaemonMethod) *sdk.Sidecar {
	t.Helper()
	desk, daemon := machine.desk, machine.git.daemon
	if _, err := machine.core.AddComponent(sidecar.NewRecordComponent(machine.writer)); err != nil {
		t.Fatalf("run the record's component: %v", err)
	}
	methods := append(sidecar.RedactionsDaemonMethods(func(context.Context, *sidecar.DaemonCall) bool { return false }),
		safeDeskStatusMethod(machine.core), sidecar.DaemonSidecarEnrollmentMethod(), sidecar.DaemonEventsMethod(daemon.Events()))
	for _, method := range append(methods, more...) {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatalf("serve %s: %v", method.Name, err)
		}
	}
	jwt := ""
	if desk.team != nil {
		jwt = strings.TrimPrefix(desk.team.person.Root, "Bearer ")
	} else {
		jwt = session.NewByJwt(desk.network.NetworkId, desk.network.OwnerUserId, "dana", false, false).Testing_Sign()
	}
	return openUserScrubApp(ctx, t, desk.space.GetApi(), jwt, machine.core, machine.cli.home, machine.cli.instance)
}

// Runs the record's component on Dana's second device, which takes her list and confirms each redaction there.
func confirmUserScrub(t testing.TB, desk *userParDesk) {
	t.Helper()
	if _, err := desk.witness.Sidecar().AddComponent(sidecar.NewRecordComponent(desk.reader)); err != nil {
		t.Fatalf("run the record's component on the second device: %v", err)
	}
}

// The person's app as her desktop has it: signed in by jwt, and opened on her network at running's daemon, whose socket
// is instance's under directory. Her list belongs to one network, so an app that only dials a daemon may not touch it.
func openUserScrubApp(ctx context.Context, t testing.TB, api *sdk.Api, jwt string, running *sidecar.Sidecar, directory, instance string) *sdk.Sidecar {
	t.Helper()
	// the installed app looks for the daemon of the default instance, where this system keeps its sockets
	if err := os.Symlink(instance+".sock", filepath.Join(directory, "ur", sdk.DefaultSidecarSettings().Instance+".sock")); err != nil {
		t.Fatal(err)
	}
	const variable = "XDG_RUNTIME_DIR"
	defer t.Setenv(variable, os.Getenv(variable))
	t.Setenv(variable, directory)
	previous := api.GetByJwt()
	defer api.SetByJwt(previous)
	api.SetByJwt(jwt)
	signedIn, err := api.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{DeviceDescription: "Dana's computer", DeviceSpec: "synthetic computer"})
	if err != nil || signedIn == nil || signedIn.Error != nil || signedIn.ByClientJwt == "" {
		t.Fatalf("sign Dana's app in: %+v, %v", signedIn, err)
	}
	api.SetByJwt(signedIn.ByClientJwt)
	app := api.OpenDesktopSidecar(nil)
	if app == nil {
		t.Fatalf("Dana's signed-in app does not open the daemon, whose device is %+v and enrolled as %+v", running.Status(), running.Enrollment())
	}
	t.Cleanup(app.Close)
	return app
}

// The list as the person's app shows it.
func userScrubList(t testing.TB, app *sdk.Sidecar) (*sidecar.RedactionListView, string) {
	t.Helper()
	raw, err := app.Redactions().List()
	return userReviewJson[sidecar.RedactionListView](t, raw, err), raw
}

// One entry of a log with its whole body, opened.
type userScrubEntry struct {
	*sidecar.RecordReadEntry
	Opened []byte
}

// Every entry of kinds logId holds, or every entry without kinds, each with its body: a reader leaves large bodies and
// those of other devices for later, and looking for a value in a body it never opened would prove nothing. An entry whose
// body is gone for good has none.
func userScrubEntries(ctx context.Context, t testing.TB, reader *sidecar.RecordReader, logId sidecar.Id, kinds ...sidecar.RecordKind) []*userScrubEntry {
	t.Helper()
	if err := reader.Sync(ctx, logId); err != nil {
		t.Fatalf("read the log %s: %v", logId, err)
	}
	if _, err := reader.FetchBodies(ctx, logId, nil); err != nil {
		t.Fatalf("open the bodies of the log %s: %v", logId, err)
	}
	entries := []*userScrubEntry{}
	for _, entry := range reader.Entries(logId) {
		if len(kinds) != 0 && !slices.Contains(kinds, entry.Kind()) {
			continue
		}
		opened := entry.BodyBytes()
		if len(opened) == 0 && !entry.State.KeyGone() {
			t.Fatalf("the %s entry %s of the log %s is %s and shows no body", entry.Kind(), entry.EntryId, logId, entry.State)
		}
		entries = append(entries, &userScrubEntry{RecordReadEntry: entry, Opened: opened})
	}
	return entries
}

const (
	// RECORD.md section 6.3's numbers for a list entry and a replacement body
	userScrubListKind sidecar.RecordKind = 62
	userScrubBodyKind sidecar.RecordKind = 63
)

// Dana asks where it stands. Her agent reads the file and leaves her a question whose title holds the word.
func (self *userScrub16Dana) testThread(ctx context.Context, t testing.TB) {
	t.Helper()
	agent := self.desk.laptop.open(ctx, t, userScrub16Agent, userParDeskModelName(userBot12Cheap))
	filing := userBot9Call(t, "file-door", sidecar.HarnessToolThreadFile, map[string]any{"threads": []map[string]any{{
		"kind": "question", "title": userScrub16Title, "why": "It stands in the way of the " + userScrub16Beside + " door", "next": "Say where it goes", "default": "It stays",
	}}})
	self.desk.planned(t, agent.prompted(userScrub16Prompt, userParEvsRead("read-door", self.repoId, userScrub16Path)),
		agent.after("read-door", userBot12Does(filing)), agent.after("file-door", userBot12Said("It stands by the door, and I left you a question.")))
	from := agent.prompt(t, userScrub16Prompt)
	events := agent.settled(t, from)
	if read := userParCallOf(t, events, from, "read-door"); read.failed || !strings.Contains(read.text, userScrub16Text) {
		t.Fatalf("the agent read %q", read.text)
	}
	if filed := userParCallOf(t, events, from, "file-door"); filed.failed {
		t.Fatalf("the question was not filed: %s", filed.text)
	}
	self.runId = agent.Run().Id()
	agent.finish(t)
	awaitPassiveVaultT3(t, ctx, "the question in Dana's open threads", func(context.Context) (bool, error) {
		row, _ := self.thread(t)
		return row != nil && row.Title == userScrub16Title, nil
	})
}

// The one question Dana's app lists for the door, by the words beside the redacted one, and the whole answer.
func (self *userScrub16Dana) thread(t testing.TB) (*sidecar.ThreadReviewRow, string) {
	t.Helper()
	raw, err := self.app.Threads().List()
	review := userReviewJson[sidecar.ThreadReview](t, raw, err)
	rows := []*sidecar.ThreadReviewRow{}
	for _, group := range review.Groups {
		for _, row := range group.Rows {
			if strings.HasSuffix(row.Title, "from the door?") {
				rows = append(rows, row)
			}
		}
	}
	switch len(rows) {
	case 0:
		return nil, raw
	case 1:
		return rows[0], raw
	}
	t.Fatalf("the app lists the question %d times", len(rows))
	return nil, raw
}

// A new agent looks for the word, and for the one beside it, in Dana's history and in the shared repo.
func (self *userScrub16Dana) look(ctx context.Context, t testing.TB) *userScrub16Look {
	t.Helper()
	const prompt = "Look for the words I gave you in my history and my files."
	laptop := self.desk.laptop
	userBot4Flush(ctx, t, laptop.writer)
	self.openRuns(ctx, t)
	self.sync(ctx, t)
	stream := string(sidecar.RecordStreamRefName(laptop.core.Identity().SidecarId))
	// no redaction hides this word, so the look starts once the laptop's own search finds it
	window, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s5Wait(window, func() error {
		tools, err := laptop.core.SearchTools()
		if err != nil {
			return err
		}
		found, err := tools.Search(window, &sidecar.SearchToolEnv{Session: sidecar.NewId()}, &sidecar.SearchToolArgs{
			Query: userScrub16Beside, Repos: []string{self.desk.vaultId.String()}, Ref: stream,
		})
		if err != nil {
			return err
		}
		if !found.Status.Complete || len(found.Hits) == 0 {
			return fmt.Errorf("it shows %d hits, %+v over %s", len(found.Hits), found.Status, userFlCoverage(found))
		}
		return nil
	}); err != nil {
		t.Fatalf("find Dana's history in the laptop's search: %v", err)
	}
	self.lookCount++
	name := fmt.Sprintf("dana-looks-%d", self.lookCount)
	agent := laptop.open(ctx, t, name, userParDeskModelName(userBot12Cheap))
	words := []string{userScrub16Word, userScrub16Beside}
	calls := []*computetest.ScriptedToolCall{}
	for index, word := range words {
		calls = append(calls, userBot9Call(t, fmt.Sprintf("%s-find-%d", name, index), sidecar.HarnessToolSearch, map[string]any{
			"query": word, "scope": "repo", "repos": []string{self.desk.vaultId.String()},
			"ref": stream, "verify": "local", "wait_ms": 3000,
		}))
	}
	rg := userBot9Call(t, name+"-rg", sidecar.HarnessToolRg, map[string]any{"args": []string{"-H", userScrub16Word, self.remote}})
	calls = append(calls, rg)
	// what she remembers may come between the prompt and the model's first request
	self.desk.script(t, agent.told(prompt, userBot12Does(calls...)), agent.after(rg.Id, userBot12Said("I looked in both.")))
	from := agent.prompt(t, prompt)
	events := agent.settled(t, from)
	look := &userScrub16Look{results: map[string]*sidecar.SearchToolResult{}, raw: map[string]string{}}
	for index, word := range words {
		call := userParCallOf(t, events, from, calls[index].Id)
		var answer struct {
			Data sidecar.SearchToolResult `json:"data"`
		}
		if err := json.Unmarshal([]byte(call.text), &answer); call.failed || err != nil {
			t.Fatalf("the search for %s answered %q: %v", word, call.text, err)
		}
		if !answer.Data.Status.Complete || answer.Data.Status.TooBroad {
			t.Fatalf("the search for %s did not end: %+v over %s", word, answer.Data.Status, userFlCoverage(&answer.Data))
		}
		look.results[word], look.raw[word] = &answer.Data, call.text
	}
	lines := userParCallOf(t, events, from, rg.Id)
	if lines.failed {
		t.Fatalf("rg failed over the shared repo: %s", lines.text)
	}
	look.lines = lines.text
	agent.finish(t)
	return look
}

// Dana's checked run quotes the token in her prompt and in its mentor's note. It is asked about, and what the run leaves
// for the next ones says the marker in both.
func (self *userScrub16Dana) testMemory(ctx context.Context, t testing.TB) {
	t.Helper()
	const name, path, said = "dana-staging", "staging.md", "The staging desk opens at eight."
	desk := self.desk
	prompt := "Write down when the staging desk opens. It took " + self.token + " last week."
	note := "Read the staging notes first.\nLeave " + self.token + " out of the file, then write the hour."
	mentor := userParDeskModelName(userBot12Mentor)
	if err := desk.laptop.view.SetMentor(name, mentor, true, true); err != nil {
		t.Fatalf("pair the agent with its mentor: %v", err)
	}
	agent := desk.laptop.open(ctx, t, name, userParDeskModelName(userBot12Cheap))
	desk.script(t, userBot12Plan(t, &computetest.ScriptedMatch{Model: agent.model, AfterUserText: "Write down when the staging desk opens."}, "plan-staging", "Write the hour down"),
		agent.after("plan-staging", userBot12Does(userBot9Call(t, "write-staging", "write", map[string]any{"path": path, "content": said + "\n"}))),
		agent.after("write-staging", userBot12Said("The hour is in the file.")),
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: mentor}, Text: []string{"PASS\n" + note}})
	from := agent.prompt(t, prompt)
	checkUserBot10End(t, agent.settled(t, from), from, userBot10Passed("files parse ("+path+")"))
	runId := agent.Run().Id()
	agent.finish(t)

	view, raw := userScrubList(t, self.app)
	if len(view.Entries) != 1 || view.Entries[0].State != sidecar.RedactionStateAsked || view.Entries[0].Rule != "github-pat" || strings.Contains(raw, self.token) {
		t.Errorf("the list after a run that met the token: %s", raw)
	}
	of := func(memory *sidecar.HarnessMemory) []sidecar.HarnessMemoryEntry {
		return slices.DeleteFunc(slices.Clone(memory.Entries), func(entry sidecar.HarnessMemoryEntry) bool { return entry.Run != runId })
	}
	memory := awaitUserBot12Memory(ctx, t, desk.laptop.view, "what the checked run left", func(memory *sidecar.HarnessMemory) bool { return 0 < len(of(memory)) })
	entries := of(memory)
	if len(entries) != 1 || entries[0].Kind != "success" {
		t.Fatalf("the checked run left %+v", entries)
	}
	for field, text := range map[string]string{"the prompt": entries[0].Text, "the approach": entries[0].How} {
		if !strings.Contains(text, userScrub16TokenMarker) || strings.Contains(text, self.token) {
			t.Errorf("memory keeps %s as %q, want the token's marker in it", field, text)
		}
	}
	if !strings.HasPrefix(entries[0].How, "Read the staging notes first.") || !strings.HasSuffix(entries[0].How, "out of the file, then write the hour.") {
		t.Errorf("memory changed more of the approach than the token: %q", entries[0].How)
	}
	// the sealed file another device of hers reads says the same
	userBot4Flush(ctx, t, desk.laptop.writer)
	if file := desk.read(ctx, t, desk.vaultId, userBot12Path); file.info == nil || strings.Contains(file.body, self.token) || strings.Count(file.body, userScrub16TokenMarker) < 2 {
		t.Errorf("the memory file on the second device holds %q", file.body)
	}
}

// What every look and the person's own rg may show of the word before she redacts it, so that its absence after says
// something.
func (self *userScrub16Dana) checkBefore(t testing.TB, look *userScrub16Look) {
	t.Helper()
	for _, word := range []string{userScrub16Word, userScrub16Beside} {
		if len(look.results[word].Hits) == 0 {
			t.Errorf("the search for %s found nothing before the redaction, over %s", word, userFlCoverage(look.results[word]))
		}
	}
	if !strings.Contains(look.raw[userScrub16Beside], userScrub16Word) {
		t.Errorf("the search for the word beside it shows\n%s", userScrub16Hits(look.results[userScrub16Beside]))
	}
	if !strings.Contains(look.lines, userScrub16Text) {
		t.Errorf("rg printed %q before the redaction", look.lines)
	}
}

// Dana's redaction of the word on her laptop: each entry that held it is replaced and erased on both her devices, the
// thread, the run and the search show the marker, rg prints it, and the file that holds the word is named and stays as it is.
func (self *userScrub16Dana) testRedacted(ctx context.Context, t testing.TB) {
	t.Helper()
	desk := self.desk
	file, forms := desk.read(ctx, t, self.repoId, userScrub16Path), newUserRedactForms(t, userScrub16Word)
	userBot4Flush(ctx, t, desk.laptop.writer)
	signed := forms.held(ctx, t, desk.reader, desk.vaultId)
	kinds := map[sidecar.RecordKind]int{}
	for _, entry := range userRedactEntries(ctx, t, desk.reader.Reader(), desk.vaultId) {
		if signed[entry.EntryId] != nil {
			kinds[entry.Kind()]++
		}
	}
	if kinds[sidecar.RecordKindThread] == 0 || kinds[sidecar.RecordKindSessionEntry] == 0 {
		t.Fatalf("before the redaction the word stands in %v, want the thread and the runs' own words among them", kinds)
	}

	raw, err := self.app.Redactions().Redact([]byte(userScrub16Word))
	decided := userReviewJson[sidecar.RedactionDecided](t, raw, err)
	if len(decided.EntryIds) != 1 || !decided.HistoryRewritePending || strings.Contains(raw, userScrub16Word) {
		t.Fatalf("the redaction answers %s", raw)
	}
	// Also: the file in EVS is named by its repository
	if !slices.Equal(decided.FileRepositories, []string{self.remote}) {
		t.Errorf("the redaction names %q for the files, want %s", decided.FileRepositories, self.remote)
	}
	desk.outage(ctx, t, self.repoId, userScrub16Path)

	entryId := decided.EntryIds[0]
	progress := awaitUserRedactProgress(ctx, t, self.app, "the laptop", entryId, func(progress *sidecar.RedactionProgress) bool { return progress.Done })
	if want := fmt.Sprintf("Redacted from %d places on 2 devices", len(signed)); progress.Text() != want {
		t.Errorf("the laptop says %q, want %q", progress.Text(), want)
	}
	marker := "[REDACTED:redact:" + entryId[:8] + "]"
	for where, record := range map[string]*sidecar.SidecarRecord{"the laptop": desk.laptop.writer, "the second device": desk.reader} {
		forms.checkReplaced(ctx, t, where, record, desk.vaultId, signed, marker, file.body)
	}
	forms.checkMasked(t, "the run at the terminal", userRedactTerminal(ctx, t, desk.laptop.cli, "harness", "show", self.runId.String()))

	row, threads := self.thread(t)
	if row == nil || !strings.Contains(row.Title, userScrub16Marker) || strings.Contains(threads, userScrub16Word) {
		t.Errorf("the open question reads %s", threads)
	}
	look := self.look(ctx, t)
	if hits := look.results[userScrub16Word].Hits; len(hits) != 0 {
		t.Errorf("the search still finds the word:\n%s", userScrub16Hits(look.results[userScrub16Word]))
	}
	beside := look.raw[userScrub16Beside]
	if len(look.results[userScrub16Beside].Hits) == 0 || !strings.Contains(beside, userScrub16Marker) || strings.Contains(beside, userScrub16Word) {
		t.Errorf("the search for the word beside it shows, over %s,\n%s", userFlCoverage(look.results[userScrub16Beside]), userScrub16Hits(look.results[userScrub16Beside]))
	}
	for who, lines := range map[string]string{"the agent's rg": look.lines, "ur rg": desk.laptop.cli.planRun(t, ctx, "rg", "-H", userScrub16Word, self.remote)} {
		if !strings.Contains(lines, userScrub16Marker) || !strings.Contains(lines, "stands by the "+userScrub16Beside+" door.") || strings.Contains(lines, userScrub16Word) {
			t.Errorf("%s printed %q", who, lines)
		}
	}
	after := desk.read(ctx, t, self.repoId, userScrub16Path)
	if after.info == nil || after.body != file.body || !strings.Contains(after.body, userScrub16Word) || after.info.Version != file.info.Version || after.info.PushId != file.info.PushId {
		t.Errorf("the redaction changed the file: %+v holds %q", after.info, after.body)
	}
	view, list := userScrubList(t, self.app)
	if view.DeviceOnly || view.HistoryRewritePending || strings.Contains(list, userScrub16Word) {
		t.Errorf("the list after the redaction: %s", list)
	}
	// what the last look wrote holds none of it either
	userBot4Flush(ctx, t, desk.laptop.writer)
	if held := forms.held(ctx, t, desk.reader, desk.vaultId); len(held) != 0 {
		t.Errorf("%d entries of the vault hold the word after the redaction", len(held))
	}
}

// The shared close of one of these cases at the desk.
func newUserScrubDeskClose(t *testing.T, name string) *userParDeskClose {
	t.Helper()
	return newUserParDeskClose(t, name, "default", &userParDeskReads{
		Once:   "the models' script holds each turn to one request, and a turn left over fails the desk (withUserParDesk)",
		Money:  "the models run on Dana's own machines and the world has no broker, so nothing can be charged",
		Record: "Dana's second device opens the vault and checks every entry the case speaks of, by its writer's signed bytes",
		Screen: "each step compares the app's list, the search or the terminal with what Dana decided",
	})
}

// Dana's checked run remembers its approach with the token as a marker. She then redacts a word that an open thread, a
// run's card and a file hold, and nothing on her devices shows it to her or to an agent again.
func TestE2eUserScrub16(t *testing.T) {
	args := &userParDeskArgs{Who: "dana", Close: newUserScrubDeskClose(t, "SCRUB-16"), Device: userRedactSharing, Models: []*sidecar.InferManifestModel{
		userParDeskModel(userBot12Cheap, sidecar.HarnessStrengthStrong), userParDeskModel(userBot12Mentor, sidecar.HarnessStrengthStrong),
	}}
	withUserParDesk(t, "SCRUB-16", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		dana := newUserScrub16Dana(ctx, t, desk)
		disturbed := desk.losePush(t)
		dana.testThread(ctx, t)
		disturbed()
		dana.checkBefore(t, dana.look(ctx, t))
		dana.testMemory(ctx, t)
		dana.testRedacted(ctx, t)
	})
}
