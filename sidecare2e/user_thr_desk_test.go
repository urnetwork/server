//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The desk a THR case works at (INTEGRATION.md THR-6 to THR-9): the TOOL world's computer and phone, a folder of the
// person's own repositories cloned from the git host, their connection to that host, and the scanner, whose sweeps run
// by a clock the case moves.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thrDay = 24 * time.Hour
	// How long the desk's claim on a run lasts. A desk that is awake renews it every half minute, which a jump of its
	// clock leaves no time for, so it outlasts every week a case lets pass.
	thrClaim = 40 * thrDay
	// How often a wait reads what an app shows. Each read brings the app's whole vault up to date, and the case's close
	// scans all that the world carried within the case's bound (INTEGRATION.md 10.3).
	thrReadEvery = 250 * time.Millisecond
	// How long a Finish may take, and how often its wait looks. In a session of another program each step of one asks the
	// session, the offers and the thread anew, over a thousand requests in all, one after another, and a look asks the
	// same store. The case's own bound holds beside it.
	thrFinishWait  = 2 * time.Minute
	thrFinishEvery = time.Second
)

// The desk of the THR cases: the person's repositories, their Harness and the clock it reads.
type thrDesk struct {
	*userToolWorld
	t     testing.TB
	login string
	// the desk's Harness reads its time here: its scanner, its threads' ages and its deadlines
	clock *dueClock
	host  *thrHost
	// the person's own git, on the desk
	git *computetest.FakeGitClient
	// the folder their repositories are in, which the scanner watches
	folder string
	// Claude Code on the laptop, where the case sets it up: the shared close quits it
	sessions *thrSessions
}

// Runs a case at login's desk, with the git host's other people beside them.
func runThrDesk(t *testing.T, caseId string, login string, others []string, run func(ctx context.Context, t testing.TB, desk *thrDesk)) {
	t.Helper()
	settings := defaultUserToolWorldSettings()
	settings.Case = caseId
	runThrDeskWith(t, settings, login, others, run)
}

// As runThrDesk, for a case that ends with the shared close of INTEGRATION.md 10.3, which closes readies.
func runThrCase(t *testing.T, caseId string, login string, others []string, run func(ctx context.Context, t testing.TB, desk *thrDesk)) {
	t.Helper()
	settings := defaultUserToolWorldSettings()
	settings.Case, settings.Close = caseId, caseId
	runThrDeskWith(t, settings, login, others, run)
}

// Opens the desk on a clock that the case moves by days, with the other people's accounts at the git host, and runs a
// test there.
func runThrDeskWith(t *testing.T, settings *userToolWorldSettings, login string, others []string, run func(ctx context.Context, t testing.TB, desk *thrDesk)) {
	t.Helper()
	clock := newDueClock()
	settings.Name, settings.Timeout = login+"-left-open", 9*time.Minute
	settings.DeskMethods = func(*sidecart3.T3Device) []*sidecar.DaemonMethod { return sidecar.DaemonConnectionMethods() }
	// the case's days pass on the phone too
	configure := settings.ConfigureComputer
	settings.ConfigureComputer = func(name string, device *sidecar.SidecarSettings) {
		if configure != nil {
			configure(name, device)
		}
		moveThrHarness(device, clock)
	}
	settings.OpenPhone = openThrPhone(clock)
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		folder, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		watchThrEvs(t, world.World)
		desk := &thrDesk{userToolWorld: world, t: t, login: login, clock: clock, folder: filepath.Join(folder, "src")}
		if err := os.Mkdir(desk.folder, 0o700); err != nil {
			t.Fatal(err)
		}
		desk.host = startThrHost(t, world.public, append([]string{login}, others...)...)
		desk.git = newWorldGitClient(t, desk.host.FakeGitHost, login, nil)
		installThrPolicy(t, world.desk.core, world.phone.app.Core())
		run(ctx, t, desk)
	})
}

// Puts a device's Harness on the case's clock. A run's claim outlives the days a case moves it by.
func moveThrHarness(device *sidecar.SidecarSettings, clock *dueClock) {
	if device.Harness == nil {
		device.Harness = sidecar.DefaultHarnessSettings()
	}
	device.Harness.SetClockForTest(clock)
	device.Harness.SessionClaimDuration, device.Harness.SessionClaimMaxDuration = thrClaim, thrClaim
	device.Harness.SessionClaimRenewAfter = thrClaim / 2
}

// Opens a phone's app with its Harness on the case's clock.
func openThrPhone(clock *dueClock) func(testing.TB, *userSdkPhone) *sdk.Sidecar {
	return func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings,
			func(settings *sidecar.SidecarSettings) { moveThrHarness(settings, clock) })
		if err != nil {
			t.Fatalf("open the phone's app: %v", err)
		}
		hearCaseApp(t, app)
		return app
	}
}

// How long evs may take over one short read of a desk's before the desk shows what is under way. A read of it takes
// milliseconds, and a device gives one up after 55 seconds.
const thrEvsReadWait = 20 * time.Second

// Shows what is under way when evs has not ended the answer to a device's refs or log page in time, while the read still
// waits: by the time the device gives up, nothing says where it stood.
func watchThrEvs(t testing.TB, world *World) {
	t.Helper()
	block := world.Block(WorldBlockEvs)
	lb, api := &worldLb{block: block}, world.T3().Api()
	if err := api.ServeService(block.service, nil); err != nil {
		t.Fatal(err)
	}
	if err := api.ServeService(block.service, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && (strings.HasSuffix(r.URL.Path, "/refs") || strings.HasSuffix(r.URL.Path, "/log")) {
			timer := time.AfterFunc(thrEvsReadWait, func() {
				if t.Context().Err() == nil {
					t.Logf("evs has not ended its answer to a device's %s after %s:\n%s", path.Base(r.URL.Path), thrEvsReadWait, thrRunning())
				}
			})
			defer timer.Stop()
		}
		lb.ServeHTTP(w, r)
	})); err != nil {
		t.Fatal(err)
	}
}

// Gives the person's devices a signed compute policy, as their fetch of it does: ur connect shows the disclosure of a
// service of the person's own out of it.
func installThrPolicy(t testing.TB, cores ...*sidecar.Sidecar) {
	t.Helper()
	policies, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "thr-desk", Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := policies.Sign(policies.NewPolicy(1), computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	for _, core := range cores {
		device, err := policies.NewDevice(&computetest.FakePolicyDeviceArgs{Clock: sidecar.RealClock{}, Release: signed})
		if err != nil {
			t.Fatal(err)
		}
		if err := sidecar.InstallComputePolicyForTest(core, device.Store, device.Gate); err != nil {
			t.Fatalf("give a device the signed policy: %v", err)
		}
	}
}

// Readies the shared close: what the person wrote, by what it is, which one of their devices showed; the host's own
// tokens, which none may show; each thread once on both devices; and nothing charged or approved for them. The laptop
// signed the repo of its connection to the host first, and one for each of its agents.
func (self *thrDesk) closes(ctx context.Context, t testing.TB, agentCount int, written map[string]string) {
	t.Helper()
	self.closesSigned(ctx, t, written, func() {
		for range agentCount {
			self.closing.registered(userToolLaptop)
		}
	})
}

// As closes, for a case whose devices signed more than its agents: signed says what followed the host's token, in order.
func (self *thrDesk) closesSigned(ctx context.Context, t testing.TB, written map[string]string, signed func()) {
	t.Helper()
	closing := self.closing
	if self.sessions != nil {
		self.sessions.quit(ctx, t)
	}
	rows := func(review *sidecar.ThreadReview) []string {
		rows := []string{}
		for _, group := range review.Groups {
			for _, row := range group.Rows {
				rows = append(rows, row.Id+" "+row.State+" "+row.Title)
			}
		}
		slices.Sort(rows)
		return rows
	}
	kept := rows(thrLeftOf(t, self.desk.app))
	// nothing runs the desk's record between its writes, as the record's component does in an app
	if err := flushCaseRecord(ctx, self.desk.record); err != nil {
		t.Fatalf("send the vault what the laptop wrote last: %v", err)
	}
	awaitThrLeft(ctx, t, self.phone.app, "what the laptop lists", func(review *sidecar.ThreadReview) bool { return slices.Equal(rows(review), kept) })
	closing.once("thread", func() []string { return rows(thrLeftOf(t, self.phone.app)) }, kept...)
	for device, app := range map[string]*sdk.Sidecar{userToolLaptop: self.desk.app, userToolPhone: self.phone.app} {
		listed, err := app.Threads().List()
		if err != nil {
			t.Fatalf("read the open threads on the %s: %v", device, err)
		}
		closing.shows(device, "open threads", listed)
	}
	closing.plant(written)
	for kind, value := range self.host.secrets() {
		closing.plantUnshown(kind, value, "ur keeps the host's tokens and shows them to nobody")
	}
	closing.sealed(userToolLaptop)
	signed()
	closing.costsNothing(0, "the agent's own model")
	closing.asksThePerson(t)
}

// The laptop dropped its first branch, whose bundle it erases once its time has passed. Where the phone made the person's
// vault, the laptop became an admin of it for that, by the Drop the person confirmed (DESIGN-COMPUTE 36.13). Where both
// filed one, the vault is the first that the setup states, and a phone's that came later and was taken away again counts
// for nothing: the laptop is the admin of its own from the start (DESIGN 11.12).
func (self *thrDesk) keepsBundles() {
	made := slices.IndexFunc(self.closing.statements, func(statement string) bool {
		return strings.HasPrefix(statement, "repo_create(vault) by ")
	})
	if made < 0 {
		self.t.Fatalf("the setup states no vault of the person's: %q", self.closing.statements)
	}
	if self.closing.statements[made] == "repo_create(vault) by "+userToolPhone {
		self.closing.signed("repo_admin by " + userToolLaptop)
	}
}

// The person names their laptop and their phone, in the config both follow.
func (self *thrDesk) nameDevices(ctx context.Context, laptop string, phone string) {
	self.t.Helper()
	device, app := self.desk.device, self.phone.app.Core()
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.ConfigNameTable{Names: []*protocol.ConfigName{
		{SidecarId: device.Sidecar().Identity().SidecarId.Bytes(), Name: laptop},
		{SidecarId: app.Identity().SidecarId.Bytes(), Name: phone},
	}})
	if err != nil {
		self.t.Fatal(err)
	}
	// opening the world saved the config too, and a network's saves are a minute apart
	pin, err := saveWorldBase(ctx, self.World.settings.RateLimitWaitTimeout, func(ctx context.Context) (*bridge.AuthPin, error) {
		return device.Follower().Client().ConfirmedWriter().SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadNamesPath, encoded)
		})
	})
	if err != nil {
		self.t.Fatalf("name the devices: %v", err)
	}
	for _, follower := range []*sidecar.SidecarConfigFollower{device.Follower(), app.ConfigFollower()} {
		if _, err := follower.Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			self.t.Fatalf("follow the devices' names: %v", err)
		}
	}
}

// Runs git in one of the person's repositories.
func (self *thrDesk) run(ctx context.Context, repository string, args ...string) string {
	self.t.Helper()
	output, err := self.git.Git(ctx, repository, args...)
	if err != nil {
		self.t.Fatal(err)
	}
	return output
}

// Adds a repository of the person's to the host, which writers may push to, and clones it into the desk's folder.
func (self *thrDesk) clone(ctx context.Context, name string, writers ...string) string {
	self.t.Helper()
	repository, err := self.git.Clone(ctx, self.host.addRepository(ctx, self.login, name, writers...), filepath.Join(self.folder, name))
	if err != nil {
		self.t.Fatal(err)
	}
	return repository
}

// Has the scanner watch the desk's folder, as ur threads add does once the person says yes at the terminal.
func (self *thrDesk) watchFolder(ctx context.Context) {
	self.t.Helper()
	terminal := startUserToolTerminal(self.t, self.desk.cli.command(ctx, self.desk.cli.executable, "threads", "add", self.folder))
	terminal.expect("Watch this folder for open work?")
	terminal.expect("[y/N] ")
	terminal.answer("y")
	if screen, err := terminal.wait(); err != nil {
		self.t.Fatalf("ur threads add: %v\n%s", err, screen)
	}
	if folders := self.desk.mustRun(ctx, "threads", "folders"); strings.TrimSpace(folders) != self.folder {
		self.t.Fatalf("ur threads folders shows %q, want %s", folders, self.folder)
	}
}

// Commits files on a branch made from from, "" for main, one commit for each, and leaves main checked out. It answers
// the branch's tip.
func (self *thrDesk) branch(ctx context.Context, repository string, name string, from string, commits ...map[string]string) string {
	self.t.Helper()
	if from == "" {
		from = "main"
	}
	self.run(ctx, repository, "checkout", "--quiet", "-b", name, from)
	return self.commit(ctx, repository, name, commits...)
}

// Adds commits to a branch, and leaves main checked out.
func (self *thrDesk) commit(ctx context.Context, repository string, name string, commits ...map[string]string) string {
	self.t.Helper()
	self.run(ctx, repository, "checkout", "--quiet", name)
	for index, files := range commits {
		if _, err := self.git.Commit(ctx, repository, fmt.Sprintf("Work on %s, part %d", name, index+1), files); err != nil {
			self.t.Fatal(err)
		}
	}
	tip := self.run(ctx, repository, "rev-parse", "HEAD")
	if name != "main" {
		self.run(ctx, repository, "checkout", "--quiet", "main")
	}
	return tip
}

// Moves the desk's clock by and waits for the sweep the scanner then makes to end. Each sweep reads the host once more.
func (self *thrDesk) sweep(ctx context.Context, by time.Duration) {
	self.t.Helper()
	before := len(self.host.connectionRequests(self.login))
	self.clock.advanceTo(self.t, self.clock.Now().Add(by))
	awaitPassiveVaultWithinT3(self.t, ctx, time.Minute, "the scanner's next sweep", func(context.Context) (bool, error) {
		return before < len(self.host.connectionRequests(self.login)), nil
	})
	// the scanner answers one request at a time, so this one after the sweep
	self.desk.mustRun(ctx, "threads", "folders")
}

// Lets the scanner see new work and find it unchanged an hour later, when it files it.
func (self *thrDesk) settle(ctx context.Context) {
	self.t.Helper()
	settings := sidecar.DefaultThreadSettings()
	self.sweep(ctx, settings.FolderInterval+time.Second)
	self.sweep(ctx, settings.FolderStable+time.Second)
}

// The review an app shows now.
func thrLeftOf(t testing.TB, app *sdk.Sidecar) *sidecar.ThreadReview {
	t.Helper()
	list, err := app.Threads().List()
	if err != nil {
		t.Fatalf("read the open threads: %v", err)
	}
	review := &sidecar.ThreadReview{}
	if err := json.Unmarshal([]byte(list), review); err != nil {
		t.Fatal(err)
	}
	return review
}

// Waits until an app's review holds.
func awaitThrLeft(ctx context.Context, t testing.TB, app *sdk.Sidecar, what string, holds func(*sidecar.ThreadReview) bool) *sidecar.ThreadReview {
	t.Helper()
	return awaitThrLeftWithin(ctx, t, app, 30*time.Second, thrReadEvery, what, holds)
}

// The same wait for what a Finish leaves once it ends.
func awaitThrFinish(ctx context.Context, t testing.TB, app *sdk.Sidecar, what string, holds func(*sidecar.ThreadReview) bool) *sidecar.ThreadReview {
	t.Helper()
	return awaitThrLeftWithin(ctx, t, app, thrFinishWait, thrFinishEvery, what, holds)
}

// The same wait for limit, with every between two looks.
func awaitThrLeftWithin(ctx context.Context, t testing.TB, app *sdk.Sidecar, limit, every time.Duration, what string, holds func(*sidecar.ThreadReview) bool) *sidecar.ThreadReview {
	t.Helper()
	var review *sidecar.ThreadReview
	defer func() {
		if t.Failed() && review != nil {
			t.Logf("the review when %s was waited for:\n%s\nand what ran then:\n%s", what, thrLeftText(review), thrRunning())
		}
	}()
	awaitPassiveVaultEveryT3(t, ctx, limit, every, what, func(context.Context) (bool, error) {
		review = thrLeftOf(t, app)
		return holds(review), nil
	})
	return review
}

// A wait's check that reads at once and then every thrReadEvery, however often the wait asks.
func thrPaced(check func(context.Context) (bool, error)) func(context.Context) (bool, error) {
	var read time.Time
	return func(ctx context.Context) (bool, error) {
		if !read.IsZero() && time.Since(read) < thrReadEvery {
			return false, nil
		}
		ok, err := check(ctx)
		read = time.Now()
		return ok, err
	}
}

// What the process has under way in the vault, a Finish, a git command or an answer of the world's: the stacks of a wait
// that did not end. Equal ones are shown once.
func thrRunning() string {
	buffer := make([]byte, 64*1024*1024)
	buffer = buffer[:runtime.Stack(buffer, true)]
	counts := map[string]int{}
	stacks := []string{}
	for _, stack := range strings.Split(string(buffer), "\n\n") {
		head, body, _ := strings.Cut(stack, "\n")
		if !slices.ContainsFunc([]string{"(*RecordReader)", "(*recordReadLog)", "(*evsHttp)", "(*threadDecision)", "(*FakeGitClient)", "serveServiceRequest", "(*t3Service", "evsservice.",
			"evshost.", "http.(*persistConn)", "http.(*conn).serve"},
			func(name string) bool { return strings.Contains(body, name) }) {
			continue
		}
		calls := []string{head[strings.Index(head, "[")+1:]}
		for _, line := range strings.Split(body, "\n") {
			// the call without its arguments, which differ from one stack to the next
			if !strings.HasPrefix(line, "\t") && len(calls) < 24 {
				calls = append(calls, "  "+line[:max(strings.LastIndex(line, "("), 0)])
			}
		}
		text := strings.Join(calls, "\n")
		if counts[text] == 0 {
			stacks = append(stacks, text)
		}
		counts[text]++
	}
	for i, text := range stacks {
		stacks[i] = fmt.Sprintf("%d x %s", counts[text], text)
	}
	return strings.Join(stacks, "\n")
}

// A review as text, for a failure to show.
func thrLeftText(review *sidecar.ThreadReview) string {
	lines := []string{fmt.Sprintf("%d questions, %d work, %d problems, amber %t", review.Questions, review.Work, review.Problems, review.Amber)}
	for _, group := range review.Groups {
		lines = append(lines, group.Kind+" "+group.Name)
		for _, row := range group.Rows {
			lines = append(lines, fmt.Sprintf("  %s %s %q next %q branch %q state %s waits on %s age %s amber %t closed %q", row.Id, row.What, row.Title, row.Next,
				row.Branch, row.State, row.WaitsOn, time.Duration(row.AgeMillis)*time.Millisecond, row.Amber, row.Closed))
		}
	}
	return strings.Join(lines, "\n")
}

// A branch's row of a review, with the kind of the group it is in; nil for none, and a failure for two.
func thrBranchRow(t testing.TB, review *sidecar.ThreadReview, repository string, branch string) (*sidecar.ThreadReviewRow, string) {
	t.Helper()
	return thrRow(t, review, branch, func(row *sidecar.ThreadReviewRow) bool {
		return row.Kind == "work" && row.Repository == repository && row.Branch == branch
	})
}

// The row with that title.
func thrTitleRow(t testing.TB, review *sidecar.ThreadReview, title string) (*sidecar.ThreadReviewRow, string) {
	t.Helper()
	return thrRow(t, review, title, func(row *sidecar.ThreadReviewRow) bool { return row.Title == title })
}

// The one row of the review that is what the case looks for, and its group.
func thrRow(t testing.TB, review *sidecar.ThreadReview, name string, is func(*sidecar.ThreadReviewRow) bool) (*sidecar.ThreadReviewRow, string) {
	t.Helper()
	var found *sidecar.ThreadReviewRow
	kind := ""
	for _, group := range review.Groups {
		for _, row := range group.Rows {
			if !is(row) {
				continue
			}
			if found != nil {
				t.Fatalf("%s is shown twice:\n%s", name, thrLeftText(review))
			}
			found, kind = row, group.Kind
		}
	}
	return found, kind
}

// Drops a thread in an app: the sheet the person reads, then their yes. It answers the sheet.
func thrDropInApp(t testing.TB, app *sdk.Sidecar, id string) *sidecar.ThreadPreview {
	t.Helper()
	choice, err := json.Marshal(&sidecar.ThreadChoice{Verb: sidecar.ThreadDrop, Id: id})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := app.Threads().Preview(string(choice))
	if err != nil {
		t.Fatalf("read what dropping %s does: %v", id, err)
	}
	preview := &sidecar.ThreadPreview{}
	if err := json.Unmarshal([]byte(encoded), preview); err != nil {
		t.Fatal(err)
	}
	if preview.Blocked != "" || preview.Digest == "" {
		t.Fatalf("the sheet offers no drop of %s: %+v", id, preview)
	}
	if err := app.Threads().Drop(string(choice), preview.Digest); err != nil {
		t.Fatalf("drop %s: %v", id, err)
	}
	return preview
}

// Drops a thread at the terminal: ur threads drop, no to closing its pull request too, and yes. It answers all the
// terminal showed.
func (self *thrDesk) dropAtTerminal(ctx context.Context, id string) string {
	self.t.Helper()
	const (
		pull    = "Ask separately to close the pull request too? [y/N] "
		confirm = "Confirm drop? [y/N] "
	)
	terminal := startUserToolTerminal(self.t, self.desk.cli.command(ctx, self.desk.cli.executable, "threads", "drop", id))
	for asked := 0; asked == 0; {
		if _, asked = terminal.expectAny(pull, confirm); asked == 0 {
			terminal.answer("n")
		}
	}
	terminal.answer("y")
	screen, err := terminal.wait()
	if err != nil {
		self.t.Fatalf("ur threads drop %s: %v\n%s", id, err, screen)
	}
	return screen
}

// The groups and rows ur threads prints, each group's heading before its rows' ids.
func thrPrinted(output string) []string {
	printed := []string{}
	for _, line := range strings.Split(output, "\n") {
		if row, found := strings.CutPrefix(line, "  "); found && !strings.HasPrefix(row, "  ") {
			id, _, _ := strings.Cut(row, "  ")
			printed = append(printed, id)
		} else if line != "" && !found {
			printed = append(printed, line)
		}
	}
	return printed
}

// The same of a review.
func thrPrintedOf(review *sidecar.ThreadReview) []string {
	printed := []string{}
	if review.Questions+review.Work+review.Problems == 0 {
		printed = append(printed, "Nothing left behind")
	}
	for _, group := range review.Groups {
		printed = append(printed, fmt.Sprintf("%s (%d)", group.Name, len(group.Rows)))
		for _, row := range group.Rows {
			printed = append(printed, sidecar.ToolIdTextOf(row.Id))
		}
	}
	return printed
}

// The person's full-screen terminal, wide enough for a row's every part, on an agent of its own that nobody prompts.
type thrConsole struct {
	*userPar12Console
	t testing.TB
}

const (
	thrConsoleColumns = 320
	// how the console colors a number that waits too long
	thrAmber = "\x1b[38;5;214m"
	thrUp    = "\x1b[A"
	thrClear = "\x03"
)

// Opens the agent's console at the desk, that many columns wide.
func (self *thrDesk) openConsole(ctx context.Context, agent string, columns uint16) *thrConsole {
	self.t.Helper()
	command := self.desk.cli.command(ctx, self.desk.cli.executable, "harness", "--agent", agent, "--model", computetest.ScriptedModelDefaultName)
	command.Dir = self.folder
	console := &thrConsole{userPar12Console: startUserPar12Console(self.t, command, agent), t: self.t}
	console.resize(columns)
	console.await(ctx, self.t, "an empty prompt", func(screen *userPar12Screen) bool { return screen.prompt() == "> " && screen.holds("[Session]") })
	return console
}

// Makes the window that many columns wide.
func (self *thrConsole) resize(columns uint16) {
	self.t.Helper()
	if err := pty.Setsize(self.terminal, &pty.Winsize{Rows: userPar12Rows, Cols: columns}); err != nil {
		self.t.Fatal(err)
	}
}

// Waits for the indicator to read badge at the pills' right end, amber or not.
func (self *thrConsole) awaitBadge(ctx context.Context, badge string, amber bool) *userPar12Screen {
	self.t.Helper()
	return self.await(ctx, self.t, fmt.Sprintf("%q at the pills' end, amber %t", badge, amber), func(screen *userPar12Screen) bool {
		shown := strings.HasSuffix(strings.TrimRight(screen.rows[userPar12Rows], " "), "["+badge+"]")
		return shown && strings.Contains(self.painted(), thrAmber+badge) == amber
	})
}

// The row the selection is on, and its place among the rows; -1 for none.
func (self *thrConsole) selected(screen *userPar12Screen) (string, int) {
	for index := 1; index <= userPar12Rows; index++ {
		if row, found := strings.CutPrefix(screen.rows[index], "› "); found {
			return row, index
		}
	}
	return "", -1
}

// The review's rows as painted, its title left out.
func (self *thrConsole) rows(screen *userPar12Screen) []string {
	rows := []string{}
	for index := 2; index <= userPar12Rows; index++ {
		row := screen.rows[index]
		if !strings.HasPrefix(row, "› ") && !strings.HasPrefix(row, "  ") {
			break
		}
		rows = append(rows, row[len("  "):])
		if strings.HasPrefix(row, "› ") {
			rows[len(rows)-1] = row[len("› "):]
		}
	}
	return rows
}

// Presses Down to the pills and Right to the indicator, then Enter, and waits for the review.
func (self *thrConsole) openReview(ctx context.Context, badge string) *userPar12Screen {
	self.t.Helper()
	self.press(self.t, userPar12Down)
	focused := func(screen *userPar12Screen) string {
		_, rest, found := strings.Cut(screen.prompt(), "<")
		pill, _, closed := strings.Cut(rest, ">")
		if !found || !closed || !strings.Contains(screen.prompt(), "[") && pill != badge {
			return ""
		}
		return pill
	}
	pill := focused(self.await(ctx, self.t, "a pill in focus", func(screen *userPar12Screen) bool { return focused(screen) != "" }))
	for passed := []string{}; pill != badge; {
		if slices.Contains(passed, pill) {
			self.t.Fatalf("the window has no %q among its pills %q", badge, passed)
		}
		passed = append(passed, pill)
		self.press(self.t, userPar12Right)
		pill = focused(self.await(ctx, self.t, "the pill after "+pill, func(screen *userPar12Screen) bool {
			return focused(screen) != "" && focused(screen) != pill
		}))
	}
	self.press(self.t, userPar12Enter)
	return self.awaitReviewTitle(ctx, badge)
}

// Waits for the review's own title.
func (self *thrConsole) awaitReviewTitle(ctx context.Context, badge string) *userPar12Screen {
	self.t.Helper()
	return self.await(ctx, self.t, "the review of "+badge, func(screen *userPar12Screen) bool {
		return screen.rows[1] == "Left open · "+badge
	})
}

// Presses one arrow and waits until the selection moved by exactly one row.
func (self *thrConsole) step(ctx context.Context, arrow string) string {
	self.t.Helper()
	_, from := self.selected(self.await(ctx, self.t, "a selected row", func(screen *userPar12Screen) bool {
		_, at := self.selected(screen)
		return 0 < at
	}))
	want := from + 1
	if arrow == thrUp {
		want = from - 1
	}
	self.press(self.t, arrow)
	moved := self.await(ctx, self.t, fmt.Sprintf("the selection one row on from row %d", from), func(screen *userPar12Screen) bool {
		_, at := self.selected(screen)
		return at == want
	})
	row, _ := self.selected(moved)
	return row
}

// Moves the selection down to the row holding text.
func (self *thrConsole) choose(ctx context.Context, text string) {
	self.t.Helper()
	screen := self.await(ctx, self.t, "a row with "+text, func(screen *userPar12Screen) bool {
		_, at := self.selected(screen)
		return 0 < at && screen.holds(text)
	})
	row, _ := self.selected(screen)
	for !strings.Contains(row, text) {
		row = self.step(ctx, userPar12Down)
	}
}

// Moves the selection down to the row that reads text and nothing else.
func (self *thrConsole) chooseRow(ctx context.Context, text string) {
	self.t.Helper()
	screen := self.await(ctx, self.t, "the row "+text, func(screen *userPar12Screen) bool {
		_, at := self.selected(screen)
		return 0 < at && slices.Contains(self.rows(screen), text)
	})
	row, _ := self.selected(screen)
	for row != text {
		row = self.step(ctx, userPar12Down)
	}
}

// Drops the thread whose row holds text, in the review the pill opens, and waits for the review to come back.
func (self *thrConsole) drop(ctx context.Context, badge string, text string) {
	self.t.Helper()
	self.openReview(ctx, badge)
	self.choose(ctx, text)
	self.press(self.t, userPar12Enter)
	self.chooseRow(ctx, "Drop")
	self.press(self.t, userPar12Enter)
	self.chooseRow(ctx, "Confirm drop")
	self.press(self.t, userPar12Enter)
	self.await(ctx, self.t, "the review again", func(screen *userPar12Screen) bool {
		return strings.HasPrefix(screen.rows[1], "Left open · ") && screen.rows[1] != "Left open · "+badge
	})
}
