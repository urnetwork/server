//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The repository Dana names to an import (DESIGN-COMPUTE 43.12; IMP-9, IMP-10, IMP-14, IMP-20). acme/api is on the git
// host, whose signed definition lists its push with write access; she connects it at her desk's terminal, and her
// laptop's git brings her checkout to her store. The import's harness works on it with the image's `ur git`, whose
// calls cross the container's socket to the room's Harness and come back down the git pipe; this test binary is the
// worker at the container's end of that pipe, as it is the image's `ur` for the gateway.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userImportRepositoryName = "acme/api"
	userImportHostClientId   = "sidecar-at-acme"
	userImportHostService    = "git-host"
	userImportHostDisclosure = "connect:" + userImportHostService
	// An import's branches, as its name makes them.
	userImportBranches = "ur/" + computetest.FakePackStack + "/"
)

// A test binary started as the container's end of the git pipe is that end, before the testing package reads a flag.
func init() {
	if filepath.Base(os.Args[0]) != userImportRoomUrName || !sidecar.GitContainerWorkerCommandForTest(os.Args) {
		return
	}
	if err := sidecar.ServeGitContainerWorkerForTest(os.Args, os.Getenv(userImportRoomRootEnv)); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// Has the git host sign people in, before it is made.
func (self *userImportRoomWorld) startHostIssuer(t testing.TB) {
	t.Helper()
	var err error
	if self.hostIssuer, err = computetest.NewFakeOauthIssuer(&computetest.FakeOauthIssuerArgs{
		Mode: computetest.FakeOauthIssuerStrict, Clock: &directFixtureClock{}, Seed: userPublicNetSeed, Host: thrHostIssuerHost, Realm: "people",
		Scopes: []string{"openid", "offline_access", "contents:read", "pull_requests:read", "checks:read", "statuses:read", "actions:read",
			"contents:write", "pull_requests:write"},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(self.hostIssuer.Close)
	if err := errors.Join(
		self.hostIssuer.AddClient(&computetest.FakeOauthClientArgs{Id: userImportHostClientId, Platform: computetest.FakeOauthPlatformDesktop,
			RedirectUris: []string{"http://127.0.0.1/cb/" + userImportHostService}}),
		self.hostIssuer.AddUser(&computetest.FakeOauthUserArgs{Name: self.settings.Name}),
	); err != nil {
		t.Fatal(err)
	}
}

// Puts acme/api and Dana's account on the host, and its issuer beside it.
func (self *userImportRoomWorld) addHostRepository(t testing.TB) {
	t.Helper()
	owner, name, _ := strings.Cut(userImportRepositoryName, "/")
	if err := errors.Join(
		self.git.ServeIssuer(self.hostIssuer),
		self.git.AddAccount(&computetest.FakeGitAccountArgs{Login: self.settings.Name}),
		self.git.AddAccount(&computetest.FakeGitAccountArgs{Login: owner, Organization: true, Owners: []string{self.settings.Name}}),
		self.git.AddRepository(t.Context(), &computetest.FakeGitRepositoryArgs{Owner: owner, Name: name, Private: true,
			Files: map[string]string{"README.md": "# api\n", "limits.md": "None yet.\n"}}),
	); err != nil {
		t.Fatal(err)
	}
}

// Lists the host in the compute policy, as its signers would once its definition passed their review.
func (self *userImportRoomWorld) listHost(t testing.TB, policy *sidecar.ComputePolicy) {
	t.Helper()
	definition, err := self.git.ServiceDefinition(&computetest.FakeGitServiceArgs{Id: userImportHostService, Issuer: self.hostIssuer, ClientId: userImportHostClientId})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := definition.Json()
	if err != nil {
		t.Fatal(err)
	}
	if policy.Services, err = json.Marshal([]json.RawMessage{encoded}); err != nil {
		t.Fatal(err)
	}
	policy.Disclosures = append(policy.Disclosures, &sidecar.ComputePolicyDisclosure{Id: userImportHostDisclosure, Version: 1, GraceDays: 14,
		SinceMs: policy.Disclosures[0].SinceMs, Locales: []*sidecar.ComputePolicyDisclosureText{{Locale: "en",
			Summary: "Synthetic text of " + userImportHostDisclosure + ".", Exposed: []string{"What a connection to the host could expose."},
			Private: []string{"What a connection to the host keeps private."}}}})
}

// Dana's own copy of acme/api: the repository in her store and her laptop's clone of it, whose remotes name both.
type userImportRepository struct {
	*userStoreGitDevice
	id  sidecar.Id
	url string
}

// Brings Dana's checkout of the host's repository to her store, over the local tier of her laptop's git. Call it
// before a Get, so that the import's device is given the repository's key as it is admitted.
func (self *userImportRoomWorld) publishRepository(ctx context.Context, t testing.TB) *userImportRepository {
	t.Helper()
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	id, err := self.network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatalf("make %s in Dana's store: %v", userImportRepositoryName, err)
	}
	awaitWorldRepoKeys(t, ctx, self.World, self.network, id)
	programs := t.TempDir()
	for _, name := range []string{"ur", "git-remote-ur"} {
		if err := os.Symlink(self.executable, filepath.Join(programs, name)); err != nil {
			t.Fatal(err)
		}
	}
	mine := newWorldGitClient(t, self.git, self.settings.Name, nil)
	checkout, err := mine.Clone(ctx, userImportRepositoryName, "api")
	if err != nil {
		t.Fatalf("Dana's checkout of %s: %v", userImportRepositoryName, err)
	}
	// a git asks once with no token before it shows its own
	self.hostAsked = len(self.git.Requests())
	state, err := os.MkdirTemp("", "ur-import-git-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(state) })
	// this world gives no network a label, so the address names the network by its id
	repository := &userImportRepository{id: id, url: "ur://" + self.desk.core.Identity().NetworkId.String() + "/id:" + id.String()}
	if self.settings.Product {
		// the desk's own daemon keeps the enclaves of a device that launches them, and no second one may
		environment := slices.DeleteFunc(slices.Clone(self.desk.cli.env), func(entry string) bool {
			return !strings.HasPrefix(entry, "UR_INSTANCE=") && !strings.HasPrefix(entry, "XDG_RUNTIME_DIR=")
		})
		repository.userStoreGitDevice = serveUserStoreGit(ctx, t, self.desk.device, self.desk.daemon, gitBinary, programs, state, environment)
	} else {
		repository.userStoreGitDevice = openUserStoreGitDeviceNamed(ctx, t, self.desk.device, gitBinary, programs, state, "")
	}
	repository.run("clone", "--quiet", repository.url, repository.cloneDir)
	repository.mount(id, "Dana")
	repository.git("remote", "add", "acme", self.git.CloneUrl(userImportRepositoryName))
	// its commits are other people's, which a push does not carry: they go in as `ur evs import` brings them
	if _, err := repository.evs.Repo(id).Import(ctx, &sidecar.EvsImportArgs{Dir: checkout, Ref: "refs/heads/main"}); err != nil {
		t.Fatalf("bring %s to Dana's store: %v", userImportRepositoryName, err)
	}
	repository.git("fetch", "--quiet", "origin", "main")
	repository.git("checkout", "--quiet", "-B", "main", "FETCH_HEAD")
	return repository
}

// The commit a branch is at in Dana's store, "" for one that isn't there.
func (self *userImportRepository) tip(branch string) string {
	line, _, _ := strings.Cut(self.git("ls-remote", "origin", "refs/heads/"+branch), "\t")
	return strings.TrimSpace(line)
}

// Connects the git host at Dana's terminal, with its reads and its writes, and signs in as her there.
func (self *userImportRoomWorld) connectHost(ctx context.Context, t testing.TB) {
	t.Helper()
	const (
		question   = " [y/N] "
		disclosure = "or anything else for Not now: "
		page       = "Sign in at:"
	)
	terminal := startUserToolTerminal(t, self.desk.cli.command(ctx, self.desk.cli.executable, "connect", userImportHostService, "--feature=read", "--feature=write"))
	for asked := -1; asked != 2; {
		switch _, asked = terminal.expectAny(question, disclosure, page); asked {
		case 0:
			terminal.answer("y")
		case 1:
			terminal.answer(sidecar.HarnessDisclosureAcknowledgment)
		}
	}
	terminal.expect("\n")
	redirect, err := self.hostIssuer.SignIn(ctx, strings.TrimSpace(terminal.expect("\n")), &computetest.FakeOauthConsent{User: self.settings.Name})
	if err != nil || redirect.Url == "" {
		t.Fatalf("Dana's browser at the page ur connect printed: %+v %v", redirect, err)
	}
	if _, err := self.hostIssuer.Deliver(ctx, redirect); err != nil {
		t.Fatalf("return from the host's sign-in: %v", err)
	}
	if screen, err := terminal.wait(); err != nil {
		t.Fatalf("ur connect %s: %v\n%s", userImportHostService, err, screen)
	}
}

// Ends the connection at Dana's terminal.
func (self *userImportRoomWorld) disconnectHost(ctx context.Context, t testing.TB) {
	t.Helper()
	terminal := startUserToolTerminal(t, self.desk.cli.command(ctx, self.desk.cli.executable, "disconnect", userImportHostService))
	terminal.expect(" [y/N] ")
	terminal.answer("y")
	if screen, err := terminal.wait(); err != nil || !strings.Contains(screen, "disconnected ") {
		t.Fatalf("ur disconnect %s: %v\n%s", userImportHostService, err, screen)
	}
}

// One piece of work the import's harness commits on a branch of its own and pushes: its topic, the file it writes and
// the commit's paragraphs, the subject first.
type userImportWork struct {
	topic, file, content string
	message              []string
	// The harness runs the work up to its commit as one command, where each command of its own costs a payment check.
	oneCommand bool
}

// The branch this work is on.
func (self *userImportWork) branch() string { return userImportBranches + self.topic }

// What the stand-in harness's commits end with, as Claude Code's do.
var userImportTrailers = []string{"Generated with [Claude Code](https://claude.example)", "Co-Authored-By: Claude <noreply@claude.example>"}

// Dana sends "/ship in acme/api" and the harness does work with the image's git. Answers what its push printed.
func (self *userImportRoom) ships(ctx context.Context, t testing.TB, repository *userImportRepository, work *userImportWork) string {
	t.Helper()
	self.commits(ctx, t, repository, work)
	return self.pushes(ctx, t, work)
}

// ships up to the push: the work is on its branch of the import's own clone.
func (self *userImportRoom) commits(ctx context.Context, t testing.TB, repository *userImportRepository, work *userImportWork) {
	t.Helper()
	if _, err := self.turn(ctx, &userFlHarnessCall{Op: "prompt", Text: "/ship in " + userImportRepositoryName}); err != nil {
		t.Fatalf("Dana's message to the import: %v", err)
	}
	quote := func(text string) string { return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'" }
	commit := []string{"ur", "git", "commit"}
	for _, paragraph := range work.message {
		commit = append(commit, "-m", quote(paragraph))
	}
	branch := work.branch()
	steps := []string{
		"test -d api || ur git clone " + repository.url + " api",
		"cd api && ur git switch main",
		"cd api && ur git switch -c " + branch,
		"cd api && printf '%s' " + quote(work.content) + " >" + work.file + " && ur git add " + work.file,
		"cd api && " + strings.Join(commit, " "),
	}
	if work.oneCommand {
		// each step in a shell of its own, so that each begins in the workspace
		steps = []string{"(" + strings.Join(steps, ") && (") + ")"}
	}
	for _, step := range steps {
		if reply, err := self.turn(ctx, &userFlHarnessCall{Op: "shell", Text: step}); err != nil || reply.ExitCode != 0 {
			t.Fatalf("the import's harness runs %s: %+v, %v\n%s", step, reply, err, self.world.logged(self, "[harness]"))
		}
	}
}

// Pushes the branch of work. Answers what the push printed.
func (self *userImportRoom) pushes(ctx context.Context, t testing.TB, work *userImportWork) string {
	t.Helper()
	branch := work.branch()
	reply, err := self.turn(ctx, &userFlHarnessCall{Op: "shell", Text: "cd api && ur git push origin " + branch})
	if err != nil || reply.ExitCode != 0 {
		t.Fatalf("the import pushes %s: %+v, %v\n%s\n%s", branch, reply, err, self.world.logged(self, "[harness]"), self.world.deskLogged("[programs]"))
	}
	return reply.Output
}

// The lines of a part's name in the desk's own log.
func (self *userImportRoomWorld) deskLogged(part string) string {
	lines := []string{}
	for _, body := range self.T3().Net().Capture().Bodies(sidecartest.PrivacyClassLog, "sidecar "+self.desk.device.Name) {
		if line := strings.TrimSpace(string(body)); strings.Contains(line, part) {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// The pull requests that wait on Dana's phone, each a kind 26 card.
func (self *userImportRoomWorld) pullCards() []*sdk.SidecarApprovalItem {
	cards := []*sdk.SidecarApprovalItem{}
	if items := self.phone.app.GetApprovals().GetPending(); items != nil {
		for index := range items.Len() {
			if item := items.Get(index); item.Action == "service_write" {
				cards = append(cards, item)
			}
		}
	}
	return cards
}

// Waits for the card of work's pull request, and fails unless it shows her all of it, nothing the harness signed for a
// tool among it, for one decision.
func (self *userImportRoomWorld) pullCard(ctx context.Context, t testing.TB, repository *userImportRepository, work *userImportWork) *sdk.SidecarApprovalItem {
	t.Helper()
	waiting, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	card, err := self.awaitCard(waiting, func(item *sdk.SidecarApprovalItem) bool {
		return item.Action == "service_write" && strings.Contains(item.Text, work.branch())
	})
	if err != nil {
		t.Fatalf("the card of %s: %v\n%s", work.branch(), err, self.deskLogged("[programs]"))
	}
	if card.Kind != sdk.SidecarApprovalKindRequest || card.Uses != 1 || card.Channel != "device" || card.Refused != "" {
		t.Fatalf("the pull request of %s is not one device decision: %+v", work.branch(), card)
	}
	shown := append(slices.Clone(work.message), userImportRepositoryName, computetest.FakePackStack, work.file, repository.tip(work.branch()))
	shown = slices.DeleteFunc(shown, func(text string) bool { return slices.Contains(userImportTrailers, text) })
	for _, text := range shown {
		if !strings.Contains(card.Text, text) {
			t.Errorf("the card of %s does not show %q:\n%s", work.branch(), text, card.Text)
		}
	}
	for _, trailer := range userImportTrailers {
		if strings.Contains(card.Text, trailer) {
			t.Errorf("the card of %s shows %q:\n%s", work.branch(), trailer, card.Text)
		}
	}
	return card
}

// Approves work's card on the phone and answers the pull request the desk then opens at the host by itself.
func (self *userImportRoomWorld) opensPull(ctx context.Context, t testing.TB, card *sdk.SidecarApprovalItem, work *userImportWork) *computetest.FakeGitPull {
	t.Helper()
	deskId := self.desk.device.Sidecar().Identity().SidecarId
	asked, answered := self.evsRequests.of(deskId), time.Now()
	self.answerCard(ctx, t, card, sdk.SidecarDecisionApprove)
	var pull *computetest.FakeGitPull
	defer func() {
		if pull == nil {
			t.Logf("the desk said of its imports:\n%s", self.deskLogged("[programs]"))
		}
	}()
	// the desk proves the import by her store right before each thing it does (DESIGN-COMPUTE §43.12)
	awaitPassiveVaultWithinT3(t, ctx, 150*time.Second, "the draft pull request of "+work.branch()+" to open", func(context.Context) (bool, error) {
		pulls, err := self.git.Pulls(userImportRepositoryName)
		for _, opened := range pulls {
			if opened.Head == work.branch() {
				pull = opened
			}
		}
		return pull != nil, err
	})
	// each request is a round trip of her line, so their count is what the delivery takes on a real one
	count := self.evsRequests.of(deskId) - asked
	t.Logf("the draft of %s opened %s after the yes, and the desk asked the store %d times", work.branch(), time.Since(answered).Round(time.Millisecond), count)
	if bound := self.settings.DeliveryRequestMaxCount; bound != 0 && bound < count {
		t.Errorf("the desk asked the store %d times for one delivery, more than %d", count, self.settings.DeliveryRequestMaxCount)
	}
	return pull
}

// Fails unless everything the host was asked of acme/api since Dana's own checkout of it came from her connection, and
// answers the pushes that made.
func (self *userImportRoomWorld) hostPushes(t testing.TB) []*computetest.FakeGitPush {
	t.Helper()
	connection := self.settings.Name + "'s connection"
	for _, request := range self.git.Requests()[self.hostAsked:] {
		if request.Repository == userImportRepositoryName && request.Token != connection {
			t.Errorf("somebody else asked the host %s %s: %q", request.Method, request.Path, request.Token)
		}
	}
	pushes := []*computetest.FakeGitPush{}
	for _, push := range self.git.Pushes() {
		if push.Repository != userImportRepositoryName {
			continue
		}
		if push.Token != connection {
			t.Errorf("the host took a push of %s with %q", push.Ref, push.Token)
		}
		pushes = append(pushes, push)
	}
	return pushes
}

// Waits until Dana's phone lists branch in Left open as what, and answers its row.
func (self *userImportRoomWorld) awaitBranchLeft(ctx context.Context, t testing.TB, branch string, what string) *sidecar.ThreadReviewRow {
	t.Helper()
	var found *sidecar.ThreadReviewRow
	defer func() {
		if found == nil {
			t.Logf("the desk said of its imports:\n%s", self.deskLogged("[programs]"))
		}
	}()
	awaitThrLeft(ctx, t, self.phone.app, "the phone to list "+branch+" as "+what, func(review *sidecar.ThreadReview) bool {
		found = nil
		// the desk's record goes out only as the case sends it, as in awaitCard; one it adds to meanwhile, at the next look
		self.desk.record.Flush(ctx)
		for _, group := range review.Groups {
			for _, row := range group.Rows {
				if row.Branch == branch && row.What == what {
					found = row
				}
			}
		}
		return found != nil
	})
	return found
}

// What both parts of IMP-9 start from: acme/api in Dana's store, her connection to its host, and an import at work.
type userImportRepositoryWorld struct {
	*userImportRoomWorld
	closing    *caseClose
	repository *userImportRepository
	room       *userImportRoom
	// Her main, which no import moves.
	main string
}

// Runs one part of IMP-9, whose cards wait approvalTimeout for Dana, and ends it with the close.
func runUserImportRepositoryWorld(t *testing.T, approvalTimeout time.Duration, run func(ctx context.Context, t testing.TB, world *userImportRepositoryWorld)) {
	qualification := readUserToolQualification(t, "IMP-9")
	settings := defaultUserImportRoomWorldSettings()
	settings.HostsRepository, settings.ApprovalTimeout, settings.Timeout = true, approvalTimeout, 7*time.Minute
	// counted at 169 and at 271, by how much of the import's stop is still under way at the yes; it was some 950 while a
	// delivery read the import's record again at every step
	settings.DeliveryRequestMaxCount = 500
	closing := newCaseClose(t, "IMP-9", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, rooms *userImportRoomWorld) {
		rooms.public.expectImportWindows(closing)
		world := &userImportRepositoryWorld{userImportRoomWorld: rooms, closing: closing, repository: rooms.publishRepository(ctx, t)}
		world.connectHost(ctx, t)
		world.room = world.getWithFault(ctx, t, qualification, computetest.FakePackStack, "stackpack/stackpack", "--harness", "claude")
		world.applyEgress(ctx, t, world.room)
		world.showsImport(ctx, t, closing, computetest.FakePackStack, world.room)
		world.main = world.repository.tip("main")
		run(ctx, t, world)
		if tip := world.repository.tip("main"); tip != world.main {
			t.Errorf("Dana's main moved from %s to %s", world.main, tip)
		}
		tokens := map[string]string{}
		for index, presentation := range world.hostIssuer.Presentations() {
			tokens[fmt.Sprintf("the git host's %s, presented %d", presentation.Kind, index)] = presentation.Token
		}
		world.requirePrivate(t, tokens)
		world.finishClose(ctx, t, closing, world.room)
		qualification.hold()
	})
}

// IMP-9: the repository Dana names reaches the import through the git pipe, its work comes back on branches of its own
// in her store alone, and one yes on her phone is all that opens a pull request, from her desk and with her connection.
func TestE2eUserImp9(t *testing.T) {
	// the delivery has to end inside the card's limit
	runUserImportRepositoryWorld(t, 3*time.Minute, func(ctx context.Context, t testing.TB, world *userImportRepositoryWorld) {
		closing, repository, room, main := world.closing, world.repository, world.room, world.main

		// 1. the clone, the commit and the push go through the pipe, and the branch is in her store
		limits := &userImportWork{topic: "rate-limits", file: "limits.md", content: "100 a minute, saffron.\n",
			message: append([]string{"Add rate limits", "Keeps each key to 100 requests a minute, saffron."}, userImportTrailers...)}
		if said := room.ships(ctx, t, repository, limits); strings.Contains(said, "git fetch") {
			t.Errorf("the import was told to have its branch fetched, with a connection to the host standing:\n%s", said)
		}
		if text, err := os.ReadFile(room.path("work/api/README.md")); err != nil || string(text) != "# api\n" {
			t.Fatalf("the import's workspace has no clone of the repository: %q, %v", text, err)
		}
		if repository.tip(limits.branch()) == "" || repository.tip("main") != main {
			t.Fatal("the import's branch is not in Dana's store, or her main moved")
		}

		// 2. the card shows the whole of it, without the lines the harness signed for its maker
		card := world.pullCard(ctx, t, repository, limits)
		closing.showsImportCard(card, limits.message[0], limits.message[1])
		if pushes := world.hostPushes(t); len(pushes) != 0 {
			t.Fatalf("the host was pushed to before Dana decided: %+v", pushes[0])
		}

		// 3. the import stops before she comes to the card, as it does with nothing to do: her one yes on the phone still
		// opens the draft, from her desk, and starts nothing
		world.expectRoomEnds(closing, room)
		world.mustPress(t, computetest.FakePackStack, "stop")
		pull := world.opensPull(ctx, t, card, limits)
		tip := repository.tip(limits.branch())
		if !pull.Draft || !pull.Open || pull.Author != world.settings.Name || pull.Title != limits.message[0] || !strings.Contains(pull.Body, limits.message[1]) ||
			strings.Contains(pull.Body, "Claude") || pull.Head != limits.branch() || pull.HeadCommit != tip || pull.Base != "main" {
			t.Fatalf("the host opened %+v, and the branch is at %s", pull, tip)
		}
		if pushes := world.hostPushes(t); len(pushes) != 1 || pushes[0].Ref != "refs/heads/"+limits.branch() || pushes[0].New != tip || pushes[0].Forced || pushes[0].Refused != "" {
			t.Fatalf("the host was pushed to %d times: %+v", len(pushes), pushes)
		}
		repository.git("fetch", "--quiet", "origin", "refs/heads/"+limits.branch())
		if said := repository.git("log", "-1", "--format=%B", "FETCH_HEAD"); strings.Contains(said, "Claude") || !strings.Contains(said, limits.message[1]) {
			t.Errorf("the branch's commit says %q", said)
		}
		opened := world.awaitBranchLeft(ctx, t, limits.branch(), "pull request")
		closing.Screens().Showed("phone", "the pull request in Left open", opened.Title)

		// and the import's own page lists it, the import still stopped
		shown := world.desk.mustRun(ctx, "import", "show", computetest.FakePackStack)
		for _, line := range []string{computetest.FakePackStack + "  stopped  ", fmt.Sprintf("\n%s  open  pull request #%d  %s\n", limits.branch(), pull.Number, opened.Fetch)} {
			if !strings.Contains(shown, line) {
				t.Errorf("ur import show lacks %q:\n%s", line, shown)
			}
		}
		closing.Screens().Showed("laptop", "ur import show", shown)
	})
}

// IMP-9: a pull request Dana doesn't say yes to opens nothing, and one that can't be opened is hers to fetch: either way
// the branch stays open work in her store, and the import works on.
func TestE2eUserImp9Undecided(t *testing.T) {
	// the first card is left past its limit
	runUserImportRepositoryWorld(t, 45*time.Second, func(ctx context.Context, t testing.TB, world *userImportRepositoryWorld) {
		closing, repository, room := world.closing, world.repository, world.room

		// 1. one nobody decides opens nothing, and its branch stays open work of hers
		sorting := &userImportWork{topic: "sorting", file: "sorting.md", content: "By age, bramble.\n",
			message: append([]string{"Sort the keys", "Lists the oldest key first, bramble."}, userImportTrailers...)}
		room.ships(ctx, t, repository, sorting)
		card := world.pullCard(ctx, t, repository, sorting)
		closing.showsImportCard(card, sorting.message[0], sorting.message[1])
		late, err := sidecar.ParseId(card.ApprovalId.String())
		if err != nil {
			t.Fatal(err)
		}
		// the import works on meanwhile, though a large file of hers now lies in the repository: its LFS objects have a
		// ref of their own beside the branches, as its search index does, which any device writes when it comes to it
		large := []byte("a large file, juniper")
		if _, err := sidecar.NewEvsLfsStore(world.desk.device.Sidecar().EvsClient().Repo(repository.id)).Put(ctx, sha256.Sum256(large), int64(len(large)), bytes.NewReader(large)); err != nil {
			t.Fatal(err)
		}
		paging := &userImportWork{topic: "paging", file: "paging.md", content: "Fifty a page, thistle.\n", message: []string{"Page the list", "Shows fifty keys a page, thistle."}}
		room.commits(ctx, t, repository, paging)
		awaitPassiveVaultWithinT3(t, ctx, 75*time.Second, "the card to pass its limit", func(context.Context) (bool, error) {
			status, err := world.desk.gate.Inbox().Status(late)
			return err == nil && status.State == sidecar.ApprovalStatusExpired, err
		})
		if err := world.decideLate(ctx, card, sdk.SidecarDecisionApprove); err == nil {
			t.Error("the phone took an approval of a pull request past its limit")
		}
		if repository.tip(sorting.branch()) == "" {
			t.Fatal("the undecided branch left Dana's store")
		}
		world.awaitBranchLeft(ctx, t, sorting.branch(), "child branch")

		// 2. with no connection no card can be decided: the branch's row says what brings it to her own clone
		world.disconnectHost(ctx, t)
		said := room.pushes(ctx, t, paging)
		left := world.awaitBranchLeft(ctx, t, paging.branch(), "child branch")
		if left.Fetch == "" || !strings.Contains(said, left.Fetch) {
			t.Fatalf("Get the branch shows %q, and the import was told:\n%s", left.Fetch, said)
		}
		closing.Screens().Showed("phone", "Get the branch", left.Fetch)
		shown := world.desk.mustRun(ctx, "import", "show", computetest.FakePackStack)
		for _, branch := range []string{sorting.branch() + "  open  git fetch ", paging.branch() + "  open  " + left.Fetch} {
			if !strings.Contains(shown, "\n"+branch) {
				t.Errorf("ur import show lacks %q:\n%s", branch, shown)
			}
		}
		closing.Screens().Showed("laptop", "ur import show", shown)
		repository.git(strings.Fields(left.Fetch)[1:]...)
		if got := repository.git("show", "FETCH_HEAD:"+paging.file); got != strings.TrimSpace(paging.content) {
			t.Errorf("Dana's clone got %q", got)
		}
		if cards := world.pullCards(); len(cards) != 0 {
			t.Errorf("a branch with no host to go to asked Dana: %s", cards[0].Text)
		}
		pulls, err := world.git.Pulls(userImportRepositoryName)
		if pushes := world.hostPushes(t); err != nil || len(pulls) != 0 || len(pushes) != 0 {
			t.Errorf("the host has %d pull requests after %d pushes, %v", len(pulls), len(pushes), err)
		}
	})
}
