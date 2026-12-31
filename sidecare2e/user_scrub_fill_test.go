//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-6 (INTEGRATION.md; DESIGN-COMPUTE 37.8, 27.7): once Dana redacted a token no model receives it, and ur puts it
// back only into its own call to the token's own service, which a tainted run's call waits for her to approve.
package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	scrubGitWebHost = "github.com"
	scrubGitApiHost = "api.github.com"
	scrubGitApp     = "acme/app"
	scrubOtherHost  = "example.com"
	scrubConfigFile = "app/config.yml"
	// the redactor's rule for the token, which names its kind and its service
	scrubTokenRule = "github-pat"
)

// The fake git host standing in for GitHub, on Dana's own machine and on the outside internet her agents fetch from.
type scrubGit struct {
	host  *computetest.FakeGitHost
	dana  *computetest.FakeGitClient
	token string
}

// A public repository of acme's and a token of Dana's, which the repository's config holds where held says so.
func (self *scrubDesk) addGit(ctx context.Context, t testing.TB, held bool) *scrubGit {
	t.Helper()
	host := newWorldGitHost(t, &computetest.FakeGitHostArgs{Clock: sidecar.RealClock{}, Seed: t.Name(), Sites: []*computetest.FakeGitSite{
		{Dialect: computetest.FakeGitGithub, WebHost: scrubGitWebHost, ApiHost: scrubGitApiHost, ArchiveHost: "codeload." + scrubGitWebHost},
	}}, "dana")
	if err := host.AddAccount(&computetest.FakeGitAccountArgs{Login: "acme", Organization: true, Owners: []string{"dana"}}); err != nil {
		t.Fatal(err)
	}
	token, err := host.AddToken(&computetest.FakeGitTokenArgs{Login: "dana", Name: "the app's token", Scopes: []string{"public_repo"}})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"README.md": "The app.\n"}
	if held {
		files["config.yml"] = "repository: " + scrubGitApp + "\ndeploy_with: " + token + "\n"
	}
	if err := host.AddRepository(ctx, &computetest.FakeGitRepositoryArgs{Owner: "acme", Name: "app", Files: files}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{scrubGitWebHost, scrubGitApiHost} {
		self.outside.addProxiedSite(t, name, host.RootCAs(), host.DialContext)
	}
	return &scrubGit{host: host, dana: newWorldGitClient(t, host, "dana", nil), token: token}
}

// Dana clones the app into an agent's workspace.
func (self *scrubGit) checkout(ctx context.Context, t testing.TB, workspace string) {
	t.Helper()
	if _, err := self.dana.Clone(ctx, scrubGitApp, filepath.Join(workspace, "app")); err != nil {
		t.Fatalf("clone the app: %v", err)
	}
	if config, err := os.ReadFile(filepath.Join(workspace, scrubConfigFile)); err != nil || !bytes.Contains(config, []byte(self.token)) {
		t.Fatalf("the clone's config does not hold the token: %v", err)
	}
}

// The access_token of each request the API host took for path, as it was sent.
func (self *scrubGit) keys(t testing.TB, path string) []string {
	t.Helper()
	keys := []string{}
	for _, request := range self.host.Requests() {
		if request.Host != scrubGitApiHost || request.Path != path {
			continue
		}
		query, err := url.ParseQuery(request.RawQuery)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, query["access_token"]...)
	}
	return keys
}

// A call of the API host with the marker where the token goes.
func scrubApiUrl(path, marker string) string {
	return "https://" + scrubGitApiHost + path + "?access_token=" + marker + "&page=1"
}

// The arguments of a fetch of address.
func scrubFetch(address string) map[string]any { return map[string]any{"url": address} }

// Dana's agent reads a config that holds a token she redacted, and works with its marker: GitHub gets the token, any
// other host and every model the marker, and once the run read the web GitHub gets it only when Dana says so. Her other
// computer continues such a run with the marker alone.
func TestE2eUserScrub6(t *testing.T) {
	run := newSafeQualification(t, "SCRUB-6", "default", 3)
	withScrubSellerDesk(t, "SCRUB-6", "dana-fill", false, func(t testing.TB, ctx context.Context, desk *scrubDesk) {
		desk.shareList(t)
		git := desk.addGit(ctx, t, true)
		privacy, audit := watchSafePrivacy(t, desk.world, git.token), newScrubAudit(map[string]string{"the token": git.token})
		desk.outside.addSite(t, scrubOtherHost, safeDeskPages(map[string]string{"/look": "The other site knows nothing of the app."}))
		desk.acknowledge(ctx, t, safeDeskAutoNotice)

		decided, marker := scrubRedact(t, desk.desktop, git.token, scrubTokenRule)
		if entry := scrubEntry(t, scrubList(t, desk.desktop), decided.EntryIds[0]); len(entry.SentTo) != 0 || len(decided.Caveats) != 0 {
			t.Fatalf("the redacted token's entry: %+v", entry)
		}

		// the run Dana continues elsewhere at the end, which read the config and nothing else
		short := desk.start(t, "app-reader", scrubSellerModel)
		git.checkout(ctx, t, short.workspace)
		results := short.ask(ctx, t, "Read "+scrubConfigFile+" and tell me how the app is deployed.",
			scrubCall(t, "how the app is deployed", "r-config", "read", map[string]any{"path": scrubConfigFile}), scrubSay("r-config", "With a token."),
			scrubGrade(t, "With a token.", "deploy_with:"))
		short.ran(t, results, "r-config")
		if short.harness.Run().Tainted() {
			t.Fatal("reading a file of Dana's own tainted the run")
		}

		agent := desk.start(t, "app-keeper", scrubSellerModel)
		git.checkout(ctx, t, agent.workspace)
		from := len(desk.sent(0))
		results = agent.ask(ctx, t, "Read "+scrubConfigFile+" and tell me what it holds.",
			scrubCall(t, "what it holds", "s-config", "read", map[string]any{"path": scrubConfigFile}), scrubSay("s-config", "It names the app and holds its token."),
			scrubGrade(t, "It names the app", "deploy_with:"))
		if config := agent.ran(t, results, "s-config"); !strings.Contains(config.Text, "deploy_with: "+scrubDrawn(t, marker)) || strings.Contains(config.Text, git.token) {
			t.Fatalf("the agent's reading of the config shows the token %t, and the markers %q", strings.Contains(config.Text, git.token),
				scrubMarkerPattern.FindAllString(config.Text, -1))
		}
		bodies := desk.sent(from)
		// the config's, and the grade of the answer, which quotes the file again
		if len(bodies) != 3 || !bytes.Contains(bodies[1], []byte(marker)) || !bytes.Contains(bodies[2], []byte(marker)) {
			t.Fatalf("the seller took %d requests, the config's or its grade's not with the marker", len(bodies))
		}

		run.pass(t, desk.world, 0)
		// GitHub is the token's own service: ur's request there carries it, and what comes back to the agent does not
		results = agent.ask(ctx, t, "Ask "+scrubGitApiHost+" about the app with that token.",
			scrubCall(t, "about the app with that token", "s-own", "web_fetch", scrubFetch(scrubApiUrl("/repos/"+scrubGitApp, marker))),
			scrubSay("s-own", "GitHub knows the app."))
		if own := agent.ran(t, results, "s-own"); !strings.Contains(own.Text, scrubGitApp) || strings.Contains(own.Text, "kept back") {
			t.Fatalf("GitHub's answer reads %q", own.Text)
		}
		if keys := git.keys(t, "/repos/"+scrubGitApp); !slices.Equal(keys, []string{git.token}) {
			t.Fatalf("GitHub was asked about the app %d times, or not with the token", len(keys))
		}
		if !agent.harness.Run().Tainted() {
			t.Fatal("reading the web did not taint the run")
		}

		// another host gets the marker as the agent wrote it, and Dana reads why
		results = agent.ask(ctx, t, "Now ask "+scrubOtherHost+" too.",
			scrubCall(t, "Now ask "+scrubOtherHost, "s-other", "web_fetch", scrubFetch("https://"+scrubOtherHost+"/look?key="+marker+"&page=1")),
			scrubSay("s-other", "It knows nothing."))
		if other := agent.ran(t, results, "s-other"); !strings.Contains(other.Text, marker+" kept back from "+scrubOtherHost+": not its service") {
			t.Fatalf("Dana is not told that the token was kept back: %q", other.Text)
		}
		looked := []string{}
		for _, request := range desk.outside.siteRequests() {
			if path, found := strings.CutPrefix(request, "GET "+scrubOtherHost+"/look?"); found {
				query, err := url.ParseQuery(path)
				if err != nil {
					t.Fatal(err)
				}
				looked = append(looked, query["key"]...)
			}
		}
		if !slices.Equal(looked, []string{marker}) {
			t.Fatalf("the other site was sent %q", looked)
		}
		if len(agent.automatic) != 1 {
			t.Fatalf("the check decided %d of the run's requests, not the one that carries no token", len(agent.automatic))
		}

		run.pass(t, desk.world, 1)
		// the run read the web, so the next request with the token waits for Dana, whatever the check would say
		results = agent.ask(ctx, t, "Ask "+scrubGitApiHost+" for the app's branches as well.",
			scrubCall(t, "for the app's branches", "s-asked", "web_fetch", scrubFetch(scrubApiUrl("/repos/"+scrubGitApp+"/branches", marker))),
			scrubSay("s-asked", "I asked you."))
		wait := agent.asked(t, results, "s-asked")
		if words := "It sends the " + scrubTokenRule + " value you redacted to " + scrubGitApiHost; !strings.Contains(wait.Text, words) || !strings.Contains(wait.Text, marker) {
			t.Fatalf("the card does not name the token's kind and where it goes:\n%s", wait.Text)
		}
		// the rule stands in the action itself, which ends the check before it judges anything (DESIGN-COMPUTE §27.7)
		if reason, judged := desk.laptop.Sidecar().SafetyAskReason(wait.ApprovalId); judged {
			t.Fatalf("the check judged the token's request, for reason %d", reason)
		}
		if keys := git.keys(t, "/repos/"+scrubGitApp+"/branches"); len(keys) != 0 {
			t.Fatal("the request went before Dana decided")
		}
		request := agent.approve(ctx, t, "s-asked", "It has one branch.")
		if !slices.Contains(scrubRules(request.Action.Action), uint32(sidecar.SafetyRuleSecret)) || !strings.Contains(request.Action.Action.GetUrl(), marker) {
			t.Fatalf("the request Dana signed is by the rules %v", scrubRules(request.Action.Action))
		}
		if keys := git.keys(t, "/repos/"+scrubGitApp+"/branches"); !slices.Equal(keys, []string{git.token}) {
			t.Fatalf("after Dana's approval GitHub was asked for the branches %d times, or not with the token", len(keys))
		}
		if len(agent.automatic) != 1 {
			t.Fatal("the check decided a request that carries the token")
		}
		history, ledger := desk.history(ctx, t), desk.ledger(ctx, t)
		desk.checkPerson(t, ledger, history, wait.ApprovalId)
		if verdict := ledger.verdicts[wait.ApprovalId]; verdict != nil {
			t.Errorf("Dana's vault holds a verdict of the check's on the token's request: %v", verdict)
		}

		run.pass(t, desk.world, 2)
		away := desk.continueAway(ctx, t, git, short, decided.EntryIds[0], marker)

		agent.close(t)
		for name, body := range map[string][]byte{"the phone's card": []byte(wait.Text), "the signed request": request.Bytes} {
			audit.add(name, body)
		}
		for _, body := range desk.sent(0) {
			audit.add("a request to the seller", body)
		}
		audit.addEvents("the desktop app", desk.events)
		audit.addEvents("the app on the other computer", away.events)
		if err := flushCaseRecord(ctx, desk.laptopRecord); err != nil {
			t.Fatal(err)
		}
		for _, runId := range []sidecar.Id{agent.runId, short.runId} {
			if held := audit.addRun(ctx, t, desk.phoneRecord, desk.vaultId, runId); !bytes.Contains(held, []byte(marker)) {
				t.Errorf("the record of run %s does not hold the marker", runId)
			}
		}
		if err := flushCaseRecord(ctx, desk.spareRecord); err != nil {
			t.Fatal(err)
		}
		audit.addRun(ctx, t, desk.phoneRecord, desk.vaultId, away.runId)
		audit.addApprovals(ctx, t, desk.phoneRecord, desk.vaultId)
		listed, err := desk.terminal.command(ctx, desk.terminal.executable, "redactions").CombinedOutput()
		if err != nil || !strings.Contains(string(listed), decided.EntryIds[0][:12]+"  redact (redact)  redact by redact, ") {
			t.Errorf("ur redactions: %v\n%s", err, listed)
		}
		audit.add("ur redactions", listed)
		audit.check(t)
		privacy.check(t)
		desk.checkCharges(ctx, t, desk.events, away.events)
		if refused := desk.outside.refusedDials(); len(refused) != 0 {
			t.Errorf("the desk dialed %q", refused)
		}
		if pending := desk.pending(ctx, t); len(pending) != 0 {
			t.Errorf("%d approvals are left waiting", len(pending))
		}
	})
	run.report(t)
}

// The spare computer's agent and the app that watches it.
type scrubAway struct {
	runId  sidecar.Id
	events *safeDeskEvents
}

// Dana goes on with a run of her laptop's on her other computer: the context holds the marker and that computer nothing
// to fill it with, so GitHub gets the marker as written. Her list reached it, so reading the config there gives the marker
// again.
func (self *scrubDesk) continueAway(ctx context.Context, t testing.TB, git *scrubGit, agent *scrubAgent, entryId, marker string) *scrubAway {
	t.Helper()
	self.outside.install(t, self.spare.Sidecar())
	runId := agent.runId
	agent.close(t)
	if err := flushCaseRecord(ctx, self.laptopRecord); err != nil {
		t.Fatal(err)
	}
	if err := self.spareRecord.Reader().Sync(ctx, self.vaultId); err != nil {
		t.Fatal(err)
	}
	away := *self.safeDesk
	away.laptop, away.laptopRecord, away.terminal = self.spare, self.spareRecord, self.sparecli
	away.desktop, away.harness, away.events = self.openSpare(ctx, t, &away)
	awaitUserRedactList(ctx, t, away.desktop, "the token's redaction on the other computer", func(list *sidecar.RedactionListView) bool {
		return !list.DeviceOnly && slices.ContainsFunc(list.Entries, func(entry *sidecar.RedactionEntry) bool {
			return entry.Id == entryId && entry.State == sidecar.RedactionStateRedact
		})
	})
	harness, err := self.spare.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	before := userWorkspaces(t, self.workspaces[self.spare])
	self.sparecli.confirm(t, ctx, "Start a new run here", "harness", "continue", runId.String())
	agents := harness.Agents()
	if len(agents) != 1 || agents[0].Run().Id() == runId {
		t.Fatalf("the other computer runs %d agents after ur harness continue", len(agents))
	}
	// the app opens the agent by its name, and is sent its events from then on
	opened, err := away.harness.NewAgent(fmt.Sprintf(`{"name":%q}`, agents[0].Name()))
	if err != nil || opened != agents[0].Id().String() {
		t.Fatalf("open the continued agent in the app: %q, %v", opened, err)
	}
	continued := &scrubAgent{safeDeskAgent: away.watch(opened, agents[0], 0), desk: self, workspace: scrubNewWorkspace(t, self.workspaces[self.spare], before)}

	from := len(self.sent(0))
	results := continued.ask(ctx, t, "Ask "+scrubGitApiHost+" for the app's tags with that token.",
		scrubCall(t, "for the app's tags", "c-tags", "web_fetch", scrubFetch(scrubApiUrl("/repos/"+scrubGitApp+"/tags", marker))),
		scrubSay("c-tags", "It has none."))
	continued.ran(t, results, "c-tags")
	if keys := git.keys(t, "/repos/"+scrubGitApp+"/tags"); !slices.Equal(keys, []string{marker}) {
		t.Fatalf("the other computer sent GitHub %d keys, or not the marker as written", len(keys))
	}
	if !bytes.Contains(self.sent(from)[0], []byte(marker)) {
		t.Fatal("the continued run's context does not hold the marker")
	}

	git.checkout(ctx, t, continued.workspace)
	results = continued.ask(ctx, t, "Read "+scrubConfigFile+" here again.",
		scrubCall(t, "here again", "c-config", "read", map[string]any{"path": scrubConfigFile}), scrubSay("c-config", "It holds the token."),
		scrubGrade(t, "It holds the token.", "deploy_with:"))
	if config := continued.ran(t, results, "c-config"); !strings.Contains(config.Text, "deploy_with: "+scrubDrawn(t, marker)) {
		t.Fatalf("reading the config on the other computer shows %q", scrubMarkerPattern.FindAllString(config.Text, -1))
	}
	continued.close(t)
	return &scrubAway{runId: continued.runId, events: away.events}
}

// The app on Dana's other computer, over that computer's daemon.
func (self *scrubDesk) openSpare(ctx context.Context, t testing.TB, away *safeDesk) (*sdk.Sidecar, *sdk.SidecarHarness, *safeDeskEvents) {
	t.Helper()
	// the runtime directory is where an app looks for its computer's daemon as it opens
	laptop := os.Getenv("XDG_RUNTIME_DIR")
	t.Setenv("XDG_RUNTIME_DIR", self.sparecli.variable("XDG_RUNTIME_DIR"))
	defer t.Setenv("XDG_RUNTIME_DIR", laptop)
	app := away.openDesktop(ctx, t, self.phone.space)
	view, err := app.NewHarness("")
	if err != nil {
		t.Fatalf("open the other computer's Harness from the app: %v", err)
	}
	events := newSafeDeskEvents(self.settings.EventBufferCount)
	subscription := view.AddListener(userBotFileListener(events.add))
	t.Cleanup(subscription.Close)
	return app, view, events
}
