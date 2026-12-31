//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// What the FIND cases with an agent on each of Dana's devices share: the two agents over one scripted model each, the
// repos they search with the files the case wrote there, stock git's checkout of a repo's head with ripgrep over it as
// the oracle, and which contents each device opened. Dana's laptop is two programs here: the app her agent runs in,
// in this process, and a stock `ur` daemon for her terminal, her git and an external harness.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The barrier each file content a device opens passes, its key <sidecar id>:<git blob id>.
const userFindOpenedBarrier = "evs.reconstruct.opened"

// The longest a FIND case waits for one thing: longer than two rounds of an index, whose pushes a minute apart land in
// one, and short enough that the case ends by itself.
const userFindWaitTimeout = 150 * time.Second

// How many hits one page of an app's search shows.
const userFindPageSize = 50

// The barrier each search request passes before it goes to an indexer, its key the first repo it names.
const userFindAskedBarrier = "search.remote.asked"

// How ur rg ends a search with no match, after ripgrep's own empty output.
const userFindNoMatch = "exit 1 (no match)\n"

// The contents the devices of this process opened, in order, and the repos they asked an indexer about, by the barriers
// the world's own driver saw them pass. Safe for concurrent use.
type userFindOpened struct {
	barriers *sidecartest.BarrierDriver
}

// The keys that passed a barrier, in their order.
func (self *userFindOpened) keysAt(barrier string) []string {
	keys := []string{}
	for _, event := range self.barriers.Trace() {
		if event.Kind == sidecartest.BarrierPassed && event.Name == barrier {
			keys = append(keys, event.Key)
		}
	}
	return keys
}

// The first repo of each request to an indexer so far.
func (self *userFindOpened) askedOf() []string { return self.keysAt(userFindAskedBarrier) }

// Where the contents opened from now on begin.
func (self *userFindOpened) mark() int { return len(self.keysAt(userFindOpenedBarrier)) }

// Whether core's device opened content since mark.
func (self *userFindOpened) has(core *sidecar.Sidecar, mark int, content string) bool {
	return slices.Contains(self.keysAt(userFindOpenedBarrier)[mark:], core.Identity().SidecarId.String()+":"+userFindBlobOid(content))
}

// The git blob id of content.
func userFindBlobOid(content string) string {
	oid := sha1.Sum([]byte(fmt.Sprintf("blob %d\x00", len(content)) + content))
	return hex.EncodeToString(oid[:])
}

// Dana's devices for a case where an agent on each searches.
type userFindWorld struct {
	*userVariantWorld
	run     *userVariantRun
	privacy *userVariantPrivacy
	opened  *userFindOpened
	git     string
	// the release of the ripgrep that every rg call is held to
	oracle  string
	vaultId sidecar.Id
	// the laptop's app, and the agent in it, which holds the text of what it pushes
	deskPhone *userSdkPhone
	desk      *userFindAgent
	// the agent in the phone's app
	phone *userFindAgent
}

// One agent in one of Dana's apps, whose every prompt is a script of tool calls.
type userFindAgent struct {
	*userToolStation
	name string
	// what the case's close calls the app the agent runs in
	device string
	agent  sidecar.HarnessAgent
	// the prompts Dana sent it
	promptCount int
	// the scripted turns that a session a lost store ended never came to
	abandoned int
}

// One tool call of a prompt.
type userFindCall struct {
	name string
	args any
	// It changes something: the prompt files a plan first, and the call runs alone and in order.
	writes bool
	// It may answer an error, which the case reads.
	mayFail bool
}

// The tools an agent of the FIND cases works with.
func userFindTools() []string {
	tools := userBot1Tools()
	for _, name := range []string{sidecar.AgentToolWorkPlan, sidecar.HarnessToolJobWait, sidecar.HarnessToolRecordAppend, sidecar.HarnessToolRecordQuery, sidecar.HarnessToolRg, "grep", sidecar.HarnessToolSearch, sidecar.HarnessToolEvsRepos,
		sidecar.HarnessToolEvsRead, sidecar.HarnessToolEvsWrite, sidecar.HarnessToolEvsDelete, sidecar.HarnessToolGit} {
		if !slices.Contains(tools, name) {
			tools = append(tools, name)
		}
	}
	return tools
}

// What a FIND case's world is made of.
type userFindSettings struct {
	// The stack variant of the devices, the run's own where empty.
	Variant string
	// How long the whole case may take once its devices are open.
	Timeout time.Duration
	// Dana's network has mail, and she has an address.
	Mail bool
	// How each app opens, nil for openUserSdkApp.
	OpenApp func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar
}

func DefaultUserFindSettings() *userFindSettings {
	return &userFindSettings{Timeout: 6 * time.Minute}
}

// Opens the variant's world with an agent on the laptop and one on the phone.
func newUserFindWorld(t testing.TB, run *userVariantRun, settings *userFindSettings) (context.Context, *userFindWorld) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	if _, err := exec.LookPath(userFindRgOracle()); err != nil {
		t.Skip("requires ripgrep, the oracle of every rg call")
	}
	self := &userFindWorld{run: run, privacy: newUserVariantPrivacy(t), git: git}
	useUserFindModel(t)
	name := settings.Variant
	if name == "" {
		name = run.Variant
	}
	variant := DefaultUserVariantSettings(name)
	variant.OpenApp = settings.OpenApp
	// the NAS answers dry runs, which a store whose clock the kernel calls unsynchronized runs none of
	variant.ClockGuarded = []string{userVariantNas}
	if settings.Mail {
		variant.PhoneComponents = append(variant.PhoneComponents, sdk.SidecarComponentMail)
		self.userVariantWorld = newUserVariantMailWorld(t, variant)
	} else {
		self.userVariantWorld = newUserVariantWorld(t, variant)
	}
	self.opened = &userFindOpened{barriers: self.World.T3().Net().Barriers()}
	ctx, cancel := self.World.StepContext(t.Context(), settings.Timeout)
	t.Cleanup(cancel)
	version, err := exec.CommandContext(ctx, userFindRgOracle(), "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	self.oracle, _, _ = strings.Cut(string(version), "\n")
	if os.Getenv(userFindRgEnv) == "" {
		t.Logf("the oracle is the worker's own %s: %s names no %s", self.oracle, userFindRgEnv, userFindRgReference)
	} else {
		t.Logf("the oracle is %s, which the run was handed", self.oracle)
		if !strings.HasPrefix(self.oracle, userFindRgReference) {
			t.Fatalf("%s names %s, and ur rg follows %s", userFindRgEnv, self.oracle, userFindRgReference)
		}
	}

	self.deskPhone = self.AddPhone(ctx, t)
	owner := self.Phone.app.Core()
	if self.Nas != nil {
		// an index is storage format 2's, which a Community store takes from when its person turns it on (§11.12)
	}
	self.vaultId = openUserFindVault(ctx, t, owner, owner.EvsClient(), owner.ConfigFollower().Client(), self.Network.MemberId())
	for _, app := range []*sdk.Sidecar{self.deskPhone.app, self.Phone.app} {
		self.awaitKey(ctx, t, app.Core(), self.vaultId)
		// Dana has the app open, on Wi-Fi and power
		app.GetSearch().SetConditions(true, true, false)
		app.GetSearch().SetForeground(true)
	}
	self.desk = openUserFindAgent(ctx, t, "laptop", userFindDeskName, self.deskPhone.app, false)
	self.phone = openUserFindAgent(ctx, t, "phone", userVariantPhone, self.Phone.app, true)
	return ctx, self
}

// With chaos, Dana's store goes away from both of her apps while check runs, her NAS or every hosted service, and comes
// back.
func (self *userFindWorld) loseStore(ctx context.Context, t testing.TB, repo *userFindRepo, check func()) {
	t.Helper()
	if !self.run.Chaos {
		return
	}
	if self.Nas != nil {
		self.Nas.Stop()
		check()
		self.Nas.Start(ctx, t)
	} else {
		// only a request the cut met shows that it acted
		cut := func() int {
			count := 0
			for _, call := range self.Ingress.Calls(userVariantPhone, "", "") {
				if call.Fault == "offline" {
					count += 1
				}
			}
			return count
		}
		before := cut()
		self.Ingress.SetOffline(userVariantPhone, true)
		check()
		if err := waitUserFind(ctx, t, func() error {
			if cut() == before {
				return errors.New("no app has asked for anything")
			}
			return nil
		}); err != nil {
			t.Fatalf("the hosted services away from Dana's apps: %v", err)
		}
		self.returnOnline()
	}
	self.awaitOnline(ctx, t, repo)
	self.run.AddFaults(1)
}

// The network of both apps is back, which the system of each tells its app, as it does when flight mode ends. An app that
// nothing tells tries again within ReconnectMaxTimeout.
func (self *userFindWorld) returnOnline() {
	self.Ingress.SetOffline(userVariantPhone, false)
	for _, phone := range []*userSdkPhone{self.Phone, self.deskPhone} {
		phone.device.NetworkChanged()
	}
}

// Waits until both apps reach the store again, and starts anew the agent of one whose session ended meanwhile.
func (self *userFindWorld) awaitOnline(ctx context.Context, t testing.TB, repo *userFindRepo) {
	t.Helper()
	start := time.Now()
	defer func() {
		t.Logf("both apps reached their store %s after it was back", time.Since(start).Round(time.Millisecond))
	}()
	for _, agent := range []*userFindAgent{self.phone, self.desk} {
		if err := waitUserFind(ctx, t, func() error {
			_, err := agent.core.EvsClient().Repo(repo.id).List(ctx, &sidecar.EvsReadArgs{Fresh: true, NoWait: true})
			return err
		}); err != nil {
			t.Fatalf("the %s's app does not reach the store again: %v", agent.name, err)
		}
		if self.run.Variant != userVariantStore && !agent.open() {
			t.Logf("the session of the %s's agent ended while its store was away", agent.name)
			agent.agent = agent.openAgent("dana-find-"+agent.name, userFindTools()...)
		}
	}
}

// Waits until the agent's app says that its store is away. A store that is switched off says no goodbye: a request on a
// connection that was open answers nothing until the store's silence ends it (DESIGN 6.6's PeerSilenceTimeout), which is
// longer than a tool call may take. Until then the device knows its copies to be no older than that, and a search of them,
// which asks the store nothing, says so little; from then on each search answers at once and says that the store is away.
func (self *userFindAgent) awaitStoreAway(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := waitUserFind(ctx, t, func() error {
		if self.core.StoreHolderAway() == nil {
			return fmt.Errorf("the %s still takes its store for reachable", self.name)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Runs one rg call on the phone while the repo's store is away from it, older being ripgrep's output over the last head
// the phone saw.
func (self *userFindRepo) searchAway(ctx context.Context, t testing.TB, older string, search ...string) {
	t.Helper()
	call := userFindRg(append(slices.Clone(search), self.url)...)
	call.mayFail = true
	phone := self.world.phone
	if self.world.run.Variant != userVariantStore {
		// Only Community answers from a device's own copies (DESIGN §11.11, owner decision 816). Hosted must say it
		// could not search rather than print the older lines as the head's, or nothing. The agent's session may end
		// there first, and a search of the next repo then has nobody to ask.
		if !phone.open() {
			return
		}
		shown, stopped := phone.askCut(ctx, t, call)
		if shown == nil && !stopped {
			t.Fatalf("the offline phone's turn over %s showed no search", self.url)
		}
		if shown != nil {
			showUserFind(phone.device, "its agent's work", shown.text)
			text, _ := userFindRgText(shown)
			if !shown.failed && !strings.HasSuffix(text, "exit 2\n") || strings.Contains(text, userFindNoMatch) || strings.Contains(text, self.shown()+"/") {
				t.Fatalf("the offline phone's rg over %s answered %q", self.url, shown.text)
			}
		}
		return
	}
	phone.awaitStoreAway(ctx, t)
	shown := phone.ask(ctx, t, call)[0]
	text, notices := userFindRgText(shown)
	if text != older {
		t.Fatalf("the offline phone's rg printed %q, wanted its last head's %q", text, older)
	}
	if len(notices) != 1 || !strings.HasPrefix(notices[0], "[sidecar] searched "+self.shown()+" as of ") || !strings.HasSuffix(notices[0], ": this device can't reach its store.") {
		t.Fatalf("the offline phone does not say how old its answer is: %q", notices)
	}
}

// The agents' model, whose window holds all that a case's searches show: an agent out of room asks its model to sum up
// what it read, and no script answers that.
func userFindModel() *sidecar.InferManifestModel {
	model := computetest.ScriptedManifestModel(computetest.ScriptedModelDefault)
	model.ContextWindow = 1024 * 1024
	return model
}

// Has every app of the test list the agents' model. Call it before the first one starts.
func useUserFindModel(t testing.TB) {
	t.Helper()
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{userFindModel()}})
	if err != nil {
		t.Fatal(err)
	}
	sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
}

// Opens an agent in app, on a phone where mobile is set. device is what the case's close calls the app.
func openUserFindAgent(ctx context.Context, t testing.TB, name string, device string, app *sdk.Sidecar, mobile bool) *userFindAgent {
	t.Helper()
	prepareUserBotFileRecord(ctx, t, app.Core())
	self := &userFindAgent{userToolStation: newUserToolStation(t, app.Core(), userFindModel()), name: name, device: device}
	// an agent whose turns leave its plan's step behind is reminded of the step it wrote itself, and a turn that wrote a
	// file leaves a memory, which a later prompt of like words begins with; a tainted run leaves neither
	self.model.own = []string{"the plan", "memory"}
	view, err := app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":%t}`, t.TempDir(), mobile))
	if err != nil {
		t.Fatal(err)
	}
	self.app, self.view = app, view
	subscription := view.AddListener(self.events)
	t.Cleanup(subscription.Close)
	self.agent = self.openAgent("dana-find-"+name, userFindTools()...)
	return self
}

// Runs a ur command that asks the person one question at the terminal, and answers yes.
func answerUserFind(ctx context.Context, t testing.TB, native *userVariantNative, args ...string) *userVariantTerminal {
	t.Helper()
	terminal := native.Terminal(ctx, t, args...)
	terminal.Await("[y/N] ")
	terminal.Answer("yes")
	return terminal
}

// Turns mail on at a computer's terminal. One that just joined says it has nothing to work on until it has read the
// network's settings and keys, so its person types the command again.
func enableUserFindMail(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	if err := waitUserFind(ctx, t, func() error {
		words, err := answerUserFind(ctx, t, native, "mail", "enable").End()
		if err != nil && !strings.Contains(words, "nothing to work on yet") {
			t.Fatalf("ur mail enable on the %s: %v\n%s", native.Name, err, words)
		}
		return err
	}); err != nil {
		t.Fatalf("ur mail enable on the %s: %v", native.Name, err)
	}
}

// Waits until core's device can open repoId.
func (self *userFindWorld) awaitKey(ctx context.Context, t testing.TB, core *sidecar.Sidecar, repoId sidecar.Id) {
	t.Helper()
	if err := waitUserFind(ctx, t, func() error {
		_, err := core.EvsClient().Repo(repoId).RefIdOf(ctx, sidecar.RecordStreamRefName(core.Identity().SidecarId))
		return err
	}); err != nil {
		t.Fatalf("wait for the key of repo %s: %v", repoId, err)
	}
}

// Sends the agent one prompt whose script is calls, and answers where its turn's events begin and each call's id. Reads
// that follow one another go out together, as a model batches them.
func (self *userFindAgent) request(ctx context.Context, t testing.TB, calls ...*userFindCall) (int, []string) {
	t.Helper()
	self.promptCount += 1
	id := fmt.Sprintf("%s-%03d", self.name, self.promptCount)
	prompt := "Do request " + id + "."
	last := ""
	// each turn goes out once the calls before it gave their results, those that became jobs with them
	next := func(turn *computetest.ScriptedTurn) {
		if last != "" {
			self.model.follow(last, turn)
			return
		}
		turn.Match = &computetest.ScriptedMatch{AfterUserText: prompt}
		self.script(turn)
	}
	add := func(calls []*computetest.ScriptedToolCall) {
		if len(calls) == 0 {
			return
		}
		next(&computetest.ScriptedTurn{ToolCalls: calls})
		last = calls[len(calls)-1].Id
	}
	if slices.ContainsFunc(calls, func(call *userFindCall) bool { return call.writes }) {
		add([]*computetest.ScriptedToolCall{userParPlan(t, id+"-plan", "Keep Dana's docs up to date, request "+id)})
	}
	ids := []string{}
	reads := []*computetest.ScriptedToolCall{}
	for index, call := range calls {
		ids = append(ids, fmt.Sprintf("%s-%d", id, index))
		scripted := userToolScriptedCall(t, ids[index], call.name, call.args)
		if !call.writes {
			reads = append(reads, scripted)
			continue
		}
		add(reads)
		reads = nil
		add([]*computetest.ScriptedToolCall{scripted})
	}
	add(reads)
	next(&computetest.ScriptedTurn{Text: []string{"Request " + id + " is done."}})
	return self.send(ctx, self.agent, prompt), ids
}

// Has the agent run call while a store that URnetwork hosts is out of its device's reach. An agent's session ends there at
// the first renewal of its claim that fails (DESIGN-COMPUTE §34.10), whether the call had answered or not: it answers
// the call as the app showed it, nil for one it did not, and whether the session was stopped.
func (self *userFindAgent) askCut(ctx context.Context, t testing.TB, call *userFindCall) (*userToolCall, bool) {
	t.Helper()
	from, ids := self.request(ctx, t, call)
	ctx, cancel := context.WithTimeout(ctx, userToolTurnTimeout)
	defer cancel()
	turn := &userToolTurn{calls: map[string]*userToolCall{}}
	for {
		event := self.events.await(ctx, t, "the turn of "+self.agent.Name()+" away from its store to settle", &from, nil)
		switch event.Type {
		case sidecar.HarnessEventToolExecutionEnd:
			id, failed := "", false
			var result struct{ Content []*sidecar.HarnessPiBlock }
			if !event.Decode("toolCallId", &id) || !event.Decode("isError", &failed) || !event.Decode("result", &result) || id != ids[0] && id != userToolWaitId(ids[0]) {
				t.Fatalf("the app showed the result of %q, which it was not asked for", id)
			}
			shown := &userToolCall{name: call.name, failed: failed}
			for _, block := range result.Content {
				if block != nil && block.Type() == sidecar.HarnessPiBlockText {
					shown.text += block.Text()
				}
			}
			turn.calls[id] = shown
		case sidecar.HarnessEventAgentSettled:
			stop, detail := "", ""
			event.Decode("stopReason", &stop)
			event.Decode("errorMessage", &detail)
			switch stop {
			case sidecar.HarnessStopEnded:
				return turn.outcome(ids[0]), false
			case sidecar.HarnessStopAborted:
				self.abandoned = self.model.Remaining()
				return turn.outcome(ids[0]), true
			}
			t.Fatalf("the turn of %s away from its store ended with %q (%s)", self.agent.Name(), stop, detail)
		}
	}
}

// Holds the agent's model to its script, but for the turns that a stopped session never came to.
func (self *userFindAgent) checkModel(t testing.TB) {
	t.Helper()
	if self.abandoned == 0 {
		self.model.check(t)
		return
	}
	if remaining := self.model.Remaining(); remaining != self.abandoned {
		t.Fatalf("%d scripted turns were never asked for, %d of them of a stopped session", remaining, self.abandoned)
	}
	for index, call := range self.model.Calls() {
		if call.Err != nil && !errors.Is(call.Err, context.Canceled) {
			t.Fatalf("model call %d failed: %v", index+1, call.Err)
		}
	}
	self.model.stateLock.Lock()
	defer self.model.stateLock.Unlock()
	if len(self.model.untainted) != 0 {
		t.Fatalf("the model read %v", self.model.untainted)
	}
}

// Whether the agent's session still stands.
func (self *userFindAgent) open() bool {
	return slices.ContainsFunc(self.harness.Agents(), func(agent sidecar.HarnessAgent) bool { return agent.Id() == self.agent.Id() })
}

// Has the agent run calls in one prompt, and answers each call as the app showed it, one that became a job with its
// job's result.
func (self *userFindAgent) ask(ctx context.Context, t testing.TB, calls ...*userFindCall) []*userToolCall {
	t.Helper()
	from, ids := self.request(ctx, t, calls...)
	turn := self.awaitTurn(ctx, self.agent, from)
	shown := []*userToolCall{}
	for index, call := range calls {
		id := ids[index]
		result := turn.outcome(id)
		if result == nil {
			t.Fatalf("the %s shows no result of %s after %v: %+v, waited for as %+v", self.name, id, turn.order, turn.calls[id], turn.calls[userToolWaitId(id)])
		}
		if result != turn.calls[id] {
			t.Logf("%s on the %s became a job, whose result job_wait gave: %d bytes", id, self.name, len(result.text))
		}
		if result.failed && !call.mayFail {
			t.Fatalf("%s %.300v on the %s failed: %s", call.name, call.args, self.name, result.text)
		}
		showUserFind(self.device, "its agent's work", result.text)
		shown = append(shown, result)
	}
	return shown
}

func userFindRg(args ...string) *userFindCall {
	return &userFindCall{name: sidecar.HarnessToolRg, args: map[string]any{"args": args}}
}

// One git command of the agent's in the clone it works in.
func userFindGit(args ...string) *userFindCall {
	return &userFindCall{name: sidecar.HarnessToolGit, writes: true, args: map[string]any{"args": append([]string{"-C", userBot1CloneDir}, args...)}}
}

// The timings in --json's end and summary lines, which no two searches share.
var userFindJsonTiming = regexp.MustCompile(`"(?:nanos|secs)":[0-9]+|"human":"[0-9.]+s"`)

// The last two lines of --stats.
var userFindStatsTiming = regexp.MustCompile(`^[0-9]+\.[0-9]{6} seconds`)

// The status line of a -q that found a match, where ripgrep prints nothing at all.
const userFindQuietMatch = "exit 0 (a match)\n"

// A line of rg's output, with a mark in place of each timing where it is one of --json's or of --stats'.
func userFindUntimed(line string) string {
	if userFindStatsTiming.MatchString(line) {
		return userFindStatsTiming.ReplaceAllString(line, "timing seconds")
	}
	if !strings.HasPrefix(line, `{"type":"end",`) && !strings.HasPrefix(line, `{"data":{"elapsed_total":`) {
		return line
	}
	return userFindJsonTiming.ReplaceAllString(line, "timing")
}

// The same for a whole output.
func userFindUntimedText(text string) string {
	untimed := strings.Builder{}
	for line := range strings.Lines(text) {
		untimed.WriteString(userFindUntimed(line))
	}
	return untimed.String()
}

var userFindJsonPrinted = regexp.MustCompile(`"bytes_printed":[0-9]+`)

// ripgrep's --json as it prints it over files whose names are longer or shorter: it counts the bytes of what it
// printed for each file, and of all files.
func userFindRenamedJson(text string) string {
	printed, all := 0, 0
	renamed := strings.Builder{}
	for line := range strings.Lines(text) {
		switch {
		case strings.HasPrefix(line, `{"type":"end",`):
			line = userFindJsonPrinted.ReplaceAllString(line, fmt.Sprintf(`"bytes_printed":%d`, printed))
			printed, all = 0, all+printed
		case strings.HasPrefix(line, `{"data":{"elapsed_total":`):
			line = userFindJsonPrinted.ReplaceAllString(line, fmt.Sprintf(`"bytes_printed":%d`, all))
		default:
			printed += len(line)
		}
		renamed.WriteString(userFindUntimed(line))
	}
	return renamed.String()
}

var userFindStatsPrinted = regexp.MustCompile(`(?m)^([1-9][0-9]*) bytes printed$`)

// The same for --stats, which counts the bytes of the lines above it: each name in them is added longer by its folder's
// address. A search that prints names or counts alone says 0 bytes.
func userFindRenamedStats(text string, added int) string {
	return userFindUntimedText(userFindStatsPrinted.ReplaceAllStringFunc(text, func(line string) string {
		printed, _, _ := strings.Cut(line, " ")
		count, err := strconv.Atoi(printed)
		if err != nil {
			return line
		}
		return fmt.Sprintf("%d bytes printed", count+added)
	}))
}

// The one file of the corpus whose text is shorter than its bytes: UTF-16, which every other search reads as its text.
const userFindWideText = "fn parse_wide() {}\nwide text\n"

var userFindJsonSearched = regexp.MustCompile(`(?m)^(\{"data":\{"elapsed_total":.*"bytes_searched":)([0-9]+)`)

// want, ripgrep's output for args, with the one number changed that ur rg may count otherwise, where text has it so: the
// bytes that --json's summary says were searched, in a search of the whole repo that prints nothing of docs/wide.txt.
// The index rules that file out, and then its bytes count as the tree states them, 31 more than its text has, since only
// a read tells that they are UTF-16 (DESIGN-COMPUTE §32.4, Narrowing). Nothing else may differ, nor this number in
// another way.
func userFindRgCounted(args []string, want string, text string) string {
	if !slices.Contains(args, "--json") || slices.Contains(args, "-g") || strings.Contains(want, "/docs/wide.txt") {
		return want
	}
	counted := userFindJsonSearched.ReplaceAllStringFunc(want, func(summary string) string {
		parts := userFindJsonSearched.FindStringSubmatch(summary)
		count, err := strconv.Atoi(parts[2])
		if err != nil {
			return summary
		}
		return parts[1] + strconv.Itoa(count+len(userFindUtf16(userFindWideText))-len(userFindWideText))
	})
	if strings.TrimSuffix(counted, userFindNoMatch) == strings.TrimSuffix(text, userFindNoMatch) {
		return counted
	}
	return want
}

// What ur rg printed, apart from the Harness's own lines and --json's timings.
func userFindRgText(call *userToolCall) (string, []string) {
	text, notices := strings.Builder{}, []string{}
	for line := range strings.Lines(call.text) {
		if strings.HasPrefix(line, "[sidecar] ") {
			notices = append(notices, strings.TrimSpace(line))
			continue
		}
		text.WriteString(userFindUntimed(line))
	}
	return text.String(), notices
}

// One repo of Dana's, and the files its head holds as the case wrote them.
type userFindRepo struct {
	world *userFindWorld
	id    sidecar.Id
	sdkId *sdk.Id
	// the address evs_repos gives the repo, which rg takes
	url string
	// what git clones it by
	remote   string
	files    map[string]string
	versions map[string]uint64
	// every version the case wrote of each path, oldest first, a removal among them
	written map[string][]*caseFileWrite
}

// Dana makes a repo on her phone, and waits until each of her apps can open it.
func (self *userFindWorld) makeRepo(ctx context.Context, t testing.TB, name string) *userFindRepo {
	t.Helper()
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.settings.Privacy.UnshownKindReasons[name+" repo"] = "every view the apps bind names a repo by its id, none by the name given at its making"
	}
	sdkId, err := sdk.ParseId(userVariantResult(ctx, t, "create the repo "+name, func(callback sdk.SidecarResultCallback) {
		self.Phone.app.GetEvs().CreateRepo("general", self.privacy.Canary(name+" repo"), false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	self.Grant(ctx, t, sdkId, self.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	repo := &userFindRepo{world: self, id: sidecar.Id(sdkId.Bytes()), sdkId: sdkId, files: map[string]string{}, versions: map[string]uint64{}, written: map[string][]*caseFileWrite{}}
	repo.remote = "ur://" + self.NetworkId().String() + "/id:" + repo.id.String()
	for _, core := range []*sidecar.Sidecar{self.desk.core, self.phone.core} {
		self.awaitKey(ctx, t, core, repo.id)
		url := core.EvsRepoRemotes(core.EvsClient(), map[sidecar.Id]protocol.RepoKind{repo.id: protocol.RepoKind_REPO_KIND_GENERAL})[repo.id].Url
		if url == "" || repo.url != "" && repo.url != url {
			t.Fatalf("the devices name the repo %q and %q", repo.url, url)
		}
		repo.url = url
	}
	return repo
}

// Writes a file from the laptop's app, as its sync client does.
func (self *userFindRepo) write(ctx context.Context, t testing.TB, path string, content string) {
	t.Helper()
	written, err := self.world.desk.core.EvsClient().Repo(self.id).Write(ctx, &sidecar.EvsWriteArgs{
		Path: path, Content: strings.NewReader(content), Size: int64(len(content)),
	})
	if err != nil {
		t.Fatalf("write %s from the laptop: %v", path, err)
	}
	if queued := written.Queued; queued != nil {
		written.PathVersion = self.landed(ctx, t, queued.QueueId)
	}
	self.took(userFindDeskName, path, content, written.PathVersion)
}

// Waits until the laptop's change that was queued is in the store, and answers its path's version. In a Community
// network a change queues behind whatever that device still has on its way there, so that none overtakes an earlier one
// (DESIGN §11.11).
func (self *userFindRepo) landed(ctx context.Context, t testing.TB, queueId sidecar.Id) uint64 {
	t.Helper()
	version := uint64(0)
	if err := waitUserFind(ctx, t, func() error {
		entry, ok, err := self.world.desk.core.EvsClient().QueueEntry(queueId)
		if err != nil || !ok {
			return fmt.Errorf("the queue knows of %s: %t %v", queueId, ok, err)
		}
		if entry.State == sidecar.EvsQueueWaiting {
			return fmt.Errorf("%s of %q waits behind %d", queueId, entry.Paths, entry.Count)
		}
		if entry.State != sidecar.EvsQueueCommitted || len(entry.PathVersions) != 1 {
			t.Fatalf("the queued change of %q ended %s %s", entry.Paths, entry.State, entry.Code)
		}
		version = entry.PathVersions[0]
		return nil
	}); err != nil {
		t.Fatalf("a change the laptop queued did not land: %v", err)
	}
	return version
}

// Takes a version that device wrote of path.
func (self *userFindRepo) took(device string, path string, content string, version uint64) {
	self.files[path], self.versions[path] = content, version
	self.written[path] = append(self.written[path], &caseFileWrite{deviceName: device, byteCount: len(content)})
}

// The agent's evs_write of content to path, on the version the repo holds.
func (self *userFindRepo) writeCall(path string, content string) *userFindCall {
	return &userFindCall{name: sidecar.HarnessToolEvsWrite, writes: true, args: map[string]any{
		"repo": self.id.String(), "path": path, "content": content, "base_version": self.versions[path],
	}}
}

// A deletion of the version the case knows, as an agent calls it.
func (self *userFindRepo) deleteCall(path string) *userFindCall {
	return &userFindCall{name: sidecar.HarnessToolEvsDelete, writes: true, args: map[string]any{
		"repo": self.id.String(), "path": path, "base_version": self.versions[path],
	}}
}

// What an evs_write or evs_delete answers: its version, or the change it queued.
type userFindWritten struct {
	Data struct {
		Status  string
		Version uint64
		QueueId sidecar.Id `json:"queue_id"`
	}
}

// Whether the store's device had not taken the change yet when the tool answered.
func (self *userFindWritten) queued() bool { return self.Data.Status == "queued" }

// Reads what a change answered.
func readUserFindWritten(t testing.TB, call *userToolCall) *userFindWritten {
	t.Helper()
	written := &userFindWritten{}
	if err := json.Unmarshal([]byte(call.text), written); err != nil {
		t.Fatalf("a change answered %q: %v", call.text, err)
	}
	return written
}

// Takes what an evs_write of path to content answered.
func (self *userFindRepo) wrote(ctx context.Context, t testing.TB, call *userToolCall, path string, content string) {
	t.Helper()
	written := readUserFindWritten(t, call)
	version := written.Data.Version
	if written.queued() && self.world.Settings.Variant == userVariantStore {
		version = self.landed(ctx, t, written.Data.QueueId)
	} else if written.Data.Status != "written" || version == 0 {
		t.Fatalf("evs_write of %s answered %q", path, call.text)
	}
	self.took(userFindDeskName, path, content, version)
}

// Forgets a file that was deleted, and keeps the deletion as a version for the close.
func (self *userFindRepo) removed(path string) {
	delete(self.files, path)
	delete(self.versions, path)
	self.written[path] = append(self.written[path], &caseFileWrite{deviceName: userFindDeskName})
}

// The repo's head as stock git checks it out: the laptop exports the signed repo, and the checkout must hold the files
// the case wrote, neither more nor less.
func (self *userFindRepo) checkout(ctx context.Context, t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	archive, tip := exportUserBotFileTip(ctx, t, self.world.desk.core.EvsClient().Repo(self.id))
	git := &userStartReturnGit{binary: self.world.git, env: os.Environ(), dir: dir}
	git.run(ctx, t, "--git-dir="+archive, "--work-tree="+dir, "checkout", "--force", tip, "--", ".")
	held := map[string]string{}
	if err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		name, err := filepath.Rel(dir, path)
		held[filepath.ToSlash(name)] = string(content)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(held, self.files) {
		t.Fatalf("the exported head holds %q, wanted %q", slices.Sorted(maps.Keys(held)), slices.Sorted(maps.Keys(self.files)))
	}
	return dir
}

// Writes one file of the folder that the stock tools read.
func writeUserFindFile(t testing.TB, dir string, path string, content string) {
	t.Helper()
	name := filepath.Join(dir, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// What ripgrep prints for args over dir, as ur rg prints it for a repo at url.
func userFindRipgrep(ctx context.Context, t testing.TB, dir string, url string, args ...string) string {
	t.Helper()
	args = slices.Clone(args)
	for index, word := range args {
		// a file a flag names lies in the work tree too
		args[index] = strings.ReplaceAll(word, url, dir)
	}
	command := exec.CommandContext(ctx, userFindRgOracle(), slices.Concat([]string{"--no-config", "--sort", "path"}, args, []string{dir})...)
	// a glob with a slash counts from the work tree's root
	command.Dir = dir
	var output, errorOutput bytes.Buffer
	command.Stdout, command.Stderr = &output, &errorOutput
	err := command.Run()
	printedDir, printedUrl := dir, url
	if index := slices.Index(args, "--path-separator"); 0 <= index {
		printedDir, printedUrl = strings.ReplaceAll(dir, "/", args[index+1]), strings.ReplaceAll(url, "/", args[index+1])
	}
	text := strings.ReplaceAll(output.String(), printedDir, printedUrl)
	if slices.Contains(args, "--json") {
		text = userFindRenamedJson(text)
	}
	if slices.Contains(args, "--stats") {
		text = userFindRenamedStats(text, strings.Count(output.String(), printedDir)*(len(printedUrl)-len(printedDir)))
	}
	var exit *exec.ExitError
	switch {
	case err == nil && slices.Contains(args, "-q"):
		return text + userFindQuietMatch
	case err == nil:
		return text
	case errors.As(err, &exit) && exit.ExitCode() == 1 && errorOutput.Len() == 0:
		return text + userFindNoMatch
	}
	t.Fatalf("ripgrep %q: %v (%s)", args, err, errorOutput.String())
	return ""
}

// What an agent's device reads of each file that is in want's lines and not in text's, for a failure's message.
func (self *userFindRepo) missed(ctx context.Context, agent *userFindAgent, text string, want string) string {
	words := []string{}
	for _, path := range slices.Sorted(maps.Keys(self.files)) {
		if name := self.shown() + "/" + path; !strings.Contains(want, name) || strings.Contains(text, name) {
			continue
		}
		info, err := agent.core.EvsClient().Repo(self.id).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true, NoWait: true, Provenance: true}, io.Discard)
		if err != nil {
			words = append(words, fmt.Sprintf("it reads %s as %v", path, err))
			continue
		}
		words = append(words, fmt.Sprintf("it reads %s at version %d of head %d, the case wrote %d, its writer %+v", path, info.Version, info.HeadVersion,
			self.versions[path], info.Provenance))
	}
	return strings.Join(words, "\n")
}

// Runs the same rg calls on an agent's device and holds each to ripgrep over the repo's head. writes run first, in the
// same prompt; it answers their results and the notices of the searches. A write that says it is queued is not in the
// repo yet, and the searches are asked again once it is.
func (self *userFindRepo) searchOn(ctx context.Context, t testing.TB, agent *userFindAgent, writes []*userFindCall, landed func([]*userToolCall),
	searches ...[]string) []string {
	t.Helper()
	calls := slices.Clone(writes)
	for _, args := range searches {
		calls = append(calls, userFindRg(append(slices.Clone(args), self.url)...))
	}
	shown := agent.ask(ctx, t, calls...)
	if landed != nil {
		landed(shown[:len(writes)])
	}
	queued := false
	for index, call := range writes {
		if call.name != sidecar.HarnessToolEvsWrite && call.name != sidecar.HarnessToolEvsDelete {
			continue
		}
		if written := readUserFindWritten(t, shown[index]); written.queued() {
			queued = true
			self.landed(ctx, t, written.Data.QueueId)
		}
	}
	if queued {
		shown = append(shown[:len(writes):len(writes)], agent.ask(ctx, t, calls[len(writes):]...)...)
	}
	dir := self.checkout(ctx, t)
	kept := []string{}
	for index, args := range searches {
		text, notices := userFindRgText(shown[len(writes)+index])
		if want := self.ripgrep(ctx, t, dir, args...); text != want {
			t.Fatalf("rg %q on the %s printed\n%s\nand said %q; ripgrep over the repo's head printed\n%s\n%s", args, agent.name, text, notices, want,
				self.missed(ctx, agent, text, want))
		}
		kept = append(kept, notices...)
	}
	return kept
}

// What an agent's search answered for one repo.
type userFindSearched struct {
	result *sidecar.SearchToolResult
	// the hits' paths, in order
	paths []string
	// the recent changes the result says it cannot see yet
	uncovered int
}

func (self *userFindRepo) searchCall(query string) *userFindCall {
	return &userFindCall{name: sidecar.HarnessToolSearch, args: map[string]any{"query": query, "repos": []string{self.id.String()}}}
}

// How a tool's and ur's answers name the repo, which has no name, so its id stands for one.
func (self *userFindRepo) shown() string { return "/evs/id:" + self.id.String() }

// What ripgrep prints over dir, as `ur rg` over the repo prints it: an argument takes the repo's address, and the answer
// names the repo.
func (self *userFindRepo) ripgrep(ctx context.Context, t testing.TB, dir string, args ...string) string {
	t.Helper()
	shown := []string{}
	for _, arg := range args {
		shown = append(shown, strings.ReplaceAll(arg, self.url, self.shown()))
	}
	return userFindRipgrep(ctx, t, dir, self.shown(), shown...)
}

// Reads a search's answer, each hit by the file it opens. A stub, and a text from a writer nobody vouches for, names no
// file: it opens by its hit's id alone (DESIGN §16.10), and its path here is "".
func (self *userFindRepo) searched(t testing.TB, call *userToolCall) *userFindSearched {
	t.Helper()
	var answer struct{ Data *sidecar.SearchToolResult }
	if err := json.Unmarshal([]byte(call.text), &answer); err != nil || answer.Data == nil {
		t.Fatalf("search answered %q: %v", call.text, err)
	}
	searched := &userFindSearched{result: answer.Data}
	for _, hit := range answer.Data.Hits {
		path := ""
		if hit.Stub || hit.Trust == "untrusted" {
			if hit.Path != "" || hit.HitId == "" || hit.Open == nil || len(hit.Open.Arguments) != 1 || hit.Open.Arguments["hit"] != hit.HitId {
				t.Fatalf("the hit %q, whose text is not trusted, opens by more than its id: %s", hit.HitId, call.text)
			}
		} else if hit.Open != nil {
			opened, _ := hit.Open.Arguments["path"].(string)
			inside, ok := strings.CutPrefix(opened, self.shown()+"/")
			if !ok {
				t.Fatalf("a hit of the repo opens %q: %s", opened, call.text)
			}
			path = inside
		}
		searched.paths = append(searched.paths, path)
	}
	covered, counted := false, false
	for _, row := range answer.Data.Coverage {
		if row.Repo == "id:"+self.id.String() && row.State == "searched" {
			covered = true
			if row.Uncovered != nil {
				counted = true
				searched.uncovered += *row.Uncovered
			}
		}
	}
	if !covered {
		t.Fatalf("search left the repo out: %s", call.text)
	}
	if !counted {
		t.Fatalf("search does not say how many changes of the repo are to come: %s", call.text)
	}
	return searched
}

// Waits until check answers nil, at most userFindWaitTimeout, and logs each new reason it gives, so that a case that
// runs out of time says what it waited for.
func waitUserFind(ctx context.Context, t testing.TB, check func() error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userFindWaitTimeout)
	defer cancel()
	said := ""
	return s5Wait(ctx, func() error {
		err := check()
		if err != nil && err.Error() != said {
			said = err.Error()
			t.Logf("still waiting: %.600s", said)
		}
		return err
	})
}

// Waits until the agent's device holds the repo's index through every push it knows of, by the status its app shows.
func (self *userFindRepo) awaitIndexed(ctx context.Context, t testing.TB, agent *userFindAgent) {
	t.Helper()
	self.awaitWord(ctx, t, agent, userFindGuideWord)
}

// Waits until the index of a repo's one git push stands. It follows the push at once, in a push of its own to a ref beside
// the branch.
func (self *userFindWorld) awaitGitIndex(ctx context.Context, t testing.TB, repo *userFindRepo) {
	t.Helper()
	if err := waitUserFind(ctx, t, func() error {
		listing, err := self.desk.core.EvsClient().Repo(repo.id).ListRefs(ctx, nil)
		if err != nil {
			return err
		}
		if len(listing.Refs) != 2 {
			return fmt.Errorf("the repo lists %d refs, wanted the branch and the index", len(listing.Refs))
		}
		return nil
	}); err != nil {
		t.Fatalf("wait for the index of what git pushed: %v", err)
	}
}

// Waits until the device's index covers the head and finds word, which files of the repo hold. An rg there first tells
// the device of the head.
func (self *userFindRepo) awaitWord(ctx context.Context, t testing.TB, agent *userFindAgent, word string) {
	t.Helper()
	agent.ask(ctx, t, userFindRg("--files", "-g", "README*", self.url))
	if err := waitUserFind(ctx, t, func() error {
		paths, uncovered, err := self.appSearch(ctx, agent, word)
		status := agent.app.GetSearch().GetStatus(self.sdkId)
		if err == nil && status != nil && status.IndexOn && status.Uncovered == 0 && uncovered == 0 && len(paths) != 0 {
			return nil
		}
		return fmt.Errorf("its index shows %+v, the search %d files and %d changes uncovered: %v", status, len(paths), uncovered, err)
	}); err != nil {
		t.Fatalf("wait for the %s's index: %v", agent.name, err)
	}
}

// One search of the repo in the agent's app: the paths its first page shows, and the recent changes it says it cannot see yet.
func (self *userFindRepo) appSearch(ctx context.Context, agent *userFindAgent, query string) ([]string, int, error) {
	repoIds := sdk.NewIdList()
	repoIds.Add(self.sdkId)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pages, handle := startUserFindSearch(ctx, agent.app.GetSearch(), &sdk.SidecarSearchQuery{Text: query, RepoIds: repoIds, PageSize: userFindPageSize, Remote: sdk.SidecarSearchRemoteOff})
	defer handle.Cancel()
	paths := []string{}
	for {
		select {
		case page := <-pages:
			// A page is shown again as it fills. A full one stays as it is until Dana asks for more.
			if !page.done && page.hits.Len() < userFindPageSize && page.progress.Waiting == "" {
				continue
			}
			for index := range page.hits.Len() {
				paths = append(paths, page.hits.Get(index).Path)
			}
			if page.progress.Code != "" || page.progress.Waiting != "" {
				return nil, 0, fmt.Errorf("the search stopped at %q %q", page.progress.Code, page.progress.Waiting)
			}
			return paths, int(page.progress.Uncovered), nil
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
}
