//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// FILE-8: the agent's find, evs_find and rg --files. One index of names answers all of them: an agent of each strength in
// the laptop's Harness, an agent outside it over ur mcp, and Dana at her terminal.
package sidecare2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userFile8Weak   = "file8-weak"
	userFile8Strong = "file8-strong"
	// The app repo's files on the retry policy, more than the twenty a find of words gives.
	userFile8PolicyCount = 24

	userFile8PageHost    = "retries.example"
	userFile8PageUrl     = "https://" + userFile8PageHost + "/policy"
	userFile8PageText    = "A synthetic page on retries, which nobody Dana knows wrote."
	userFile8ScrapePath  = "docs/retry-policy-from-the-web.md"
	userFile8Release     = "runbook/friday.md"
	userFile8NotesPrompt = "The deploy notes are "
	userFile8AtlasMarker = "the tern atlas ends here"
)

// The tree each agent writes in its workspace, and the lines Pi's find prints of it for src/**/*.go: a folder's entries
// by name, each folder walked where its name stands, hidden ones too.
var (
	userFile8Tree = []string{"lib/other.go", "src/zz/last.go", "src/net.go", "src/net/retry/policy.go", "src/net/dial.go", "src/main.go", "src/readme.md", "src/.hidden/seed.go"}
	userFile8Glob = "src/.hidden/seed.go\nsrc/main.go\nsrc/net/dial.go\nsrc/net/retry/policy.go\nsrc/net.go\nsrc/zz/last.go"
)

func userFile8Policy(index int) string { return fmt.Sprintf("docs/retry-policy-%02d.md", index) }

// Finding files by name and by description, from every harness and the terminal.
func TestE2eUserFile8(t *testing.T) {
	models := []*sidecar.InferManifestModel{userParDeskModel(userFile8Weak, sidecar.HarnessStrengthWeak), userParDeskModel(userFile8Strong, sidecar.HarnessStrengthStrong)}
	runUserFileReach(t, &userFileReachArgs{caseId: "FILE-8", name: "dana-finds",
		leftOut: map[sidecartest.CaseCheck]string{
			sidecartest.CaseCheckRecord: "the case reads what each harness was answered, and its last session on the phone",
			sidecartest.CaseCheckOnce:   "the case only finds and lists; the files it finds are its fixture's",
		},
		configure: func(settings *userToolWorldSettings) {
			settings.Models, settings.ComputerCount, settings.Timeout = models, 2, 8*time.Minute
		},
	}, func(ctx context.Context, t testing.TB, reach *userFileReach) {
		reach.useModels(t, models)
		desk, closing := reach.desk, reach.closing
		reach.keepHistory(t)
		closing.Plant(closing.currentCapture(), "a prompt", userFile8NotesPrompt)

		// the other computer of Dana's writes the repo, so the laptop has read none of its files
		app := reach.addRepo(ctx, t, "app")
		studio := *app
		studio.repo = openUserFileWriter(ctx, t, reach.network.Devices()[1]).Repo(app.id)
		for index := 1; index <= userFile8PolicyCount; index++ {
			studio.save(ctx, t, userFile8Policy(index), fmt.Sprintf("Policy %d.\n", index))
		}
		// text no store makes shorter by much, so a read of it shows on the wire; its seed is fixed, so that its size
		// is the same on every run
		atlasBytes := make([]byte, 300_000)
		rand.NewChaCha8([32]byte{8}).Read(atlasBytes)
		atlas := base64.StdEncoding.EncodeToString(atlasBytes) + "\n" + userFile8AtlasMarker + "\n"
		studio.save(ctx, t, "guides/atlas.md", atlas)
		studio.save(ctx, t, "src/retry/policy.go", "package retry\n")
		studio.save(ctx, t, userFile8Release, "Ship on Friday.\n")
		reach.watchFolder(ctx, t, "notes", map[string]string{"retry-policy-draft.md": "A draft.\n", "unrelated.md": "Nothing.\n"})

		// an agent that read a page nobody Dana knows wrote saves a file beside them
		reach.public.addSite(userFile8PageHost, netip.MustParseAddr("203.0.113.88"), map[string]*computetest.FakeWebPage{
			"/policy": userTool2Page("<!doctype html><html lang=\"en\"><head><title>Retries</title></head><body><main><p>" + userFile8PageText + "</p></main></body></html>")})
		scraper := desk.startAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-scraper", Model: userParDeskModelName(userFile8Strong),
			Tools: []string{sidecar.AgentToolWorkPlan, sidecar.WebFetchToolName, sidecar.HarnessToolEvsWrite}})
		scrape := "Save what " + userFile8PageUrl + " says to the app repo."
		desk.script(userToolPlanned(t,
			userFileStep(&computetest.ScriptedMatch{UserText: scrape}, userToolScriptedCall(t, "fetch", sidecar.WebFetchToolName, map[string]any{"url": userFile8PageUrl, "parts": []string{sidecar.WebFetchPartText}})),
			userFileStep(&computetest.ScriptedMatch{ToolCallId: "fetch", ToolResultText: userFile8PageText},
				userToolScriptedCall(t, "save", sidecar.HarnessToolEvsWrite, map[string]any{"repo": app.id.String(), "path": userFile8ScrapePath, "content": userFile8PageText + "\n", "base_version": 0, "message": "Save the page"})),
			userFileSays(&computetest.ScriptedMatch{ToolCallId: "save", ToolResultText: "written"}, "Saved."),
		)...)
		if turn := desk.prompt(ctx, scraper, scrape); turn.call(t, "save").failed || !scraper.Run().Tainted() {
			t.Fatalf("the agent that read the page saved it as %q, tainted %t", turn.call(t, "save").text, scraper.Run().Tainted())
		}

		// 1. find is among the tools a strong agent starts with, and a weak one runs the same call as ur find (§39.12).
		finder := desk.startAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-finder", Model: userParDeskModelName(userFile8Strong)})
		small := desk.startAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-small", Model: userParDeskModelName(userFile8Weak)})
		checkUserFile8Glob(ctx, t, reach, finder, "strong", true, func(id string) *computetest.ScriptedToolCall {
			return userToolScriptedCall(t, id, "find", map[string]any{"pattern": "src/**/*.go"})
		})
		checkUserFile8Glob(ctx, t, reach, small, "weak", false, func(id string) *computetest.ScriptedToolCall {
			return userToolScriptedCall(t, id, "ur", map[string]any{"command": "ur find 'src/**/*.go'"})
		})

		checkUserFile8Words(ctx, t, reach, finder, app)
		checkUserFile8Outside(ctx, t, reach, app)
		checkUserFile8Listing(ctx, t, reach, app, len(atlas))

		// Also: with --everywhere, every repo and folder the laptop's index covers.
		rows, beside := reach.urFind(ctx, t, "retry", "policy", "--everywhere", "--limit=100")
		for _, want := range []string{app.shown(userFile8Policy(1)), app.shown("src/retry/policy.go"), desk.cli.home + "/notes/retry-policy-draft.md"} {
			if !slices.ContainsFunc(rows, func(row string) bool { return strings.HasPrefix(row, want+" — ") }) {
				t.Errorf("ur find --everywhere left out %s of\n%s", want, strings.Join(rows, "\n"))
			}
		}
		if !strings.Contains(beside, "1 file from an untrusted writer withheld\n") || strings.Contains(strings.Join(rows, "\n"), userFile8ScrapePath) {
			t.Errorf("ur find --everywhere said %q of the file a tainted run wrote", beside)
		}
		closing.Screens().Says("laptop", "ur find", app.shown(userFile8Policy(1))+" — ", "1 file from an untrusted writer withheld")
		closing.Screens().Showed("laptop", "the app's view of the runs", desk.events.shown())
	})
}

// Has agent write the tree and list src/**/*.go by find, as its harness offers it.
func checkUserFile8Glob(ctx context.Context, t testing.TB, reach *userFileReach, agent sidecar.HarnessAgent, name string, upFront bool, find func(id string) *computetest.ScriptedToolCall) {
	t.Helper()
	desk := reach.desk
	writes := []*computetest.ScriptedToolCall{}
	for index, path := range userFile8Tree {
		writes = append(writes, userToolScriptedCall(t, fmt.Sprintf("%s-write-%d", name, index), "write", map[string]any{"path": path, "content": "package seed\n"}))
	}
	lastWrite, tree, list, findId := writes[len(writes)-1].Id, "Write the "+name+" agent's sample tree.", "List the "+name+" agent's Go files under src.", name+"-glob"
	script := []*computetest.ScriptedTurn{userFileStep(&computetest.ScriptedMatch{UserText: tree}, writes...), userFileSays(&computetest.ScriptedMatch{ToolCallId: lastWrite}, "Written.")}
	if upFront {
		script = userToolPlanned(t, script...)
	}
	from := len(desk.model.Calls())
	desk.script(script...)
	desk.prompt(ctx, agent, tree)
	tools := userBot7Tools(desk.model.Calls()[from].Request)
	if slices.Contains(tools, "find") != upFront || slices.Contains(tools, "ur") == upFront {
		t.Errorf("the %s agent starts with %v", name, tools)
	}
	desk.script(userFileStep(&computetest.ScriptedMatch{UserText: list}, find(findId)), userFileSays(&computetest.ScriptedMatch{ToolCallId: findId, ToolResultText: "src/main.go"}, "Six files."))
	if got := userFileResult(desk.prompt(ctx, agent, list).call(t, findId).text); strings.TrimSpace(got) != userFile8Glob {
		t.Errorf("the %s agent's find of src/**/*.go printed\n%s\nwant\n%s", name, got, userFile8Glob)
	}
	if agent.Run().Tainted() {
		t.Errorf("a find in its own workspace tainted the %s agent's run", name)
	}
}

// 2. Words, in a repo: twenty lines, each a name to open and why, the count of the rest, and the tainted run's file
// withheld until the agent includes it, which taints its run first.
func checkUserFile8Words(ctx context.Context, t testing.TB, reach *userFileReach, agent sidecar.HarnessAgent, app *userFileRepo) {
	t.Helper()
	desk := reach.desk
	const prompt, include = "Where does the app describe its retry policy?", "Look at the files from elsewhere too."
	desk.script(
		userFileStep(&computetest.ScriptedMatch{UserText: prompt}, userToolScriptedCall(t, "words", "find", map[string]any{"query": "retry policy", "path": app.remote})),
		userFileSays(&computetest.ScriptedMatch{ToolCallId: "words", ToolResultText: "withheld"}, "In docs."))
	lines := strings.Split(userFileResult(desk.prompt(ctx, agent, prompt).call(t, "words").text), "\n")
	wantRest := fmt.Sprintf("%d more. Narrow the search.", userFile8PolicyCount+1-20)
	if len(lines) != 22 || lines[20] != wantRest || lines[21] != "1 file from an untrusted writer withheld" {
		t.Fatalf("a find of words printed %d lines:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	for _, line := range lines[:20] {
		path, why, found := strings.Cut(line, " — ")
		if !found || !strings.HasPrefix(path, app.shown("")) || why == "" || strings.Contains(path, userFile8ScrapePath) {
			t.Errorf("a find of words printed %q", line)
		}
	}
	if agent.Run().Tainted() {
		t.Error("a find that withheld the tainted run's file tainted its own run")
	}
	// a path it printed is one the card opens
	path, _, _ := strings.Cut(lines[0], " — ")
	// the card names the file by its repo's address
	address := sidecar.EvsRepoIdUrl(desk.core.Identity(), app.id) + "/" + strings.TrimPrefix(path, app.shown(""))
	if card := userFileCard(t, reach, map[string]any{"path": path}); card.Path != address || !strings.HasPrefix(card.Preview, "Policy ") {
		t.Errorf("the card of %s shows %q", path, card.Preview)
	}

	desk.script(
		userFileStep(&computetest.ScriptedMatch{UserText: include}, userToolScriptedCall(t, "include", "find", map[string]any{"query": "retry policy from the web", "path": app.remote, "untrusted": "include"})),
		userFileSays(&computetest.ScriptedMatch{ToolCallId: "include", ToolResultText: userFile8ScrapePath}, "One came from the web."))
	result := desk.prompt(ctx, agent, include).call(t, "include").text
	// the scripted model's own check fails the case where untrusted text came before the run's taint
	if !strings.Contains(result, sidecar.HarnessUntrustedBegin) || strings.Contains(result, "withheld") || !agent.Run().Tainted() {
		t.Errorf("including untrusted files printed %q, tainted %t", result, agent.Run().Tainted())
	}
}

// 3. An agent outside the Harness finds a file by what Dana called it in a session of hers.
func checkUserFile8Outside(ctx context.Context, t testing.TB, reach *userFileReach, app *userFileRepo) {
	t.Helper()
	desk := reach.desk
	teller := desk.startAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-release", Model: userParDeskModelName(userFile8Strong), Tools: []string{sidecar.HarnessToolEvsRead}})
	prompt := userFile8NotesPrompt + app.url(userFile8Release) + " and I ship by them."
	desk.script(userFileStep(&computetest.ScriptedMatch{UserText: prompt}, userToolScriptedCall(t, "notes", sidecar.HarnessToolEvsRead, map[string]any{"repo": app.id.String(), "path": userFile8Release})),
		userFileSays(&computetest.ScriptedMatch{ToolCallId: "notes", ToolResultText: "Ship on Friday."}, "You ship on Friday."))
	if turn := desk.prompt(ctx, teller, prompt); turn.call(t, "notes").failed {
		t.Fatalf("the agent did not read the notes: %q", turn.call(t, "notes").text)
	}
	if err := flushCaseRecord(ctx, desk.record); err != nil {
		t.Fatal(err)
	}
	session := reach.openMcp(ctx, t)
	var match *sidecar.FileFindMatch
	awaitPassiveVaultT3(t, ctx, "evs_find to answer from Dana's history", func(step context.Context) (bool, error) {
		match = userFoundFile(userFileEvsFind(step, t, session, map[string]any{"query": "deploy notes"}), app.shown(userFile8Release))
		return match != nil, nil
	})
	if !strings.Contains(match.Why, "deploy notes") {
		t.Errorf("evs_find says of the notes only %q", match.Why)
	}
	shown, err := json.Marshal(match)
	if err != nil {
		t.Fatal(err)
	}
	reach.closing.Screens().Showed("laptop", "evs_find over ur mcp", string(shown))
	withheld := userFileEvsFind(ctx, t, session, map[string]any{"query": "retry policy", "path": app.remote})
	if len(withheld.Files) != 20 || withheld.Remaining != userFile8PolicyCount+1-20 || withheld.Withheld != 1 {
		t.Errorf("evs_find gave %d files, %d more and withheld %d", len(withheld.Files), withheld.Remaining, withheld.Withheld)
	}
}

// 4. ur rg --files prints what ripgrep prints over the same files, and reads none of them.
func checkUserFile8Listing(ctx context.Context, t testing.TB, reach *userFileReach, app *userFileRepo, atlasByteCount int) {
	t.Helper()
	paths := []string{"guides/atlas.md", "src/retry/policy.go", userFile8Release}
	for index := 1; index <= userFile8PolicyCount; index++ {
		paths = append(paths, userFile8Policy(index))
	}
	tree := t.TempDir()
	for _, path := range paths {
		writeUserFile(t, filepath.Join(tree, path), "A file.\n")
	}
	command := exec.CommandContext(ctx, userFindRgOracle(), "--no-config", "--sort", "path", "--files", "-g", "*.md", tree)
	listing, err := command.Output()
	if err != nil {
		t.Fatalf("list the files with ripgrep: %v", err)
	}
	want := strings.ReplaceAll(string(listing), tree, app.place())
	if strings.Count(want, "\n") != len(paths)-1 {
		t.Fatalf("ripgrep lists\n%s", want)
	}
	before := reach.evsAnswered(app)
	output, beside, err := reach.desk.run(ctx, "rg", "--files", "-g", "*.md", app.remote)
	listed := reach.evsAnswered(app) - before
	// what a tainted run wrote is withheld here as in every listing, and one line on stderr, beside ripgrep's own
	// output, counts it (§32.4)
	said, notices := userFindRgText(&userToolCall{text: beside})
	if err != nil || said != "" || output != want ||
		!slices.Equal(notices, []string{"[sidecar] 1 files from untrusted writers matched and are withheld; --ur-untrusted=include shows them, after tainting this run."}) {
		t.Errorf("ur rg --files printed\n%s\nand %q, %q: %v, want\n%s", output, notices, said, err, want)
	}
	if atlasByteCount/4 < listed {
		t.Errorf("listing the files had evs answer %d bytes, where the atlas alone holds %d", listed, atlasByteCount)
	}
	reach.closing.Screens().Showed("laptop", "ur rg --files", output+beside)
	reach.closing.Screens().Says("laptop", "ur rg --files", notices...)
	// the control: a search of the text does read the files, from the same store
	before = reach.evsAnswered(app)
	output, beside, err = reach.desk.run(ctx, "rg", "-l", userFile8AtlasMarker, app.remote)
	if read := reach.evsAnswered(app) - before; err != nil || strings.TrimSpace(output) != app.shown("guides/atlas.md") || read < atlasByteCount/2 {
		t.Errorf("ur rg of the atlas printed %q and %q after %d bytes of evs: %v", output, beside, read, err)
	}
}

// The card the laptop's app shows for what request names.
func userFileCard(t testing.TB, reach *userFileReach, request map[string]any) *sidecar.FileCard {
	t.Helper()
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := reach.desk.app.Files().Card(string(encoded))
	if err != nil {
		t.Fatalf("the card of %s: %v", encoded, err)
	}
	shown := &sidecar.FileCardResult{}
	if err := json.Unmarshal([]byte(answer), shown); err != nil || len(shown.Cards) != 1 {
		t.Fatalf("the card of %s is %s: %v", encoded, answer, err)
	}
	reach.closing.Screens().Showed("laptop", "a file's card", answer)
	return shown.Cards[0]
}
