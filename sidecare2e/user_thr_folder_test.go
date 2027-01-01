//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What THR-14 to THR-16 share: Dana's git host with her own stored connection to it, commits of another day, and her
// laptop's terminal and app over the folders it watches.
package sidecare2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thrFolderClientId   = "thr-folder-desktop"
	thrFolderConnection = "git-host"
	// Past the hour a finding must stand unchanged and the sweep after it.
	thrFolderSettles = 80 * time.Minute
)

// What Dana's connection to her git host may do there. The threads need reading alone.
var thrFolderScopes = []string{"contents:write", "pull_requests:write"}

// Dana's git host, whose tokens its own issuer gives.
type thrFolderHost struct {
	*computetest.FakeGitHost
	issuer *computetest.FakeOauthIssuer
}

// Opens the git host with an account for each login; dana signs in at its issuer.
func openThrFolderHost(t testing.TB, logins ...string) *thrFolderHost {
	t.Helper()
	issuer, err := computetest.NewFakeOauthIssuer(&computetest.FakeOauthIssuerArgs{
		Mode: computetest.FakeOauthIssuerStrict, Seed: "thr-folder", Clock: sidecar.RealClock{}, Scopes: append([]string{"openid", "offline_access"}, thrFolderScopes...),
	})
	if err != nil {
		t.Fatalf("open the git host's issuer: %v", err)
	}
	t.Cleanup(issuer.Close)
	if err := issuer.AddUser(&computetest.FakeOauthUserArgs{Name: "dana"}); err != nil {
		t.Fatal(err)
	}
	host := &thrFolderHost{FakeGitHost: newWorldGitHost(t, &computetest.FakeGitHostArgs{TokenCheck: issuer.CheckAccessToken}, logins...), issuer: issuer}
	if err := host.ServeIssuer(issuer); err != nil {
		t.Fatal(err)
	}
	return host
}

// Dana connects the git host on her laptop, a sign-in at its issuer, and keeps the connection. The host's name is
// private to her network, so its key is pinned (DESIGN-COMPUTE §25.4).
func (self *thrFolderHost) connect(ctx context.Context, t testing.TB, stack *dueStack) {
	t.Helper()
	laptop, phone := stack.laptop.Sidecar(), stack.phone.Core()
	policies, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "thr-folder", Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := policies.Sign(policies.NewPolicy(1), computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	for _, core := range []*sidecar.Sidecar{laptop, phone} {
		device, err := policies.NewDevice(&computetest.FakePolicyDeviceArgs{Clock: sidecar.RealClock{}, Release: signed})
		if err != nil {
			t.Fatal(err)
		}
		if err := sidecar.InstallComputePolicyForTest(core, device.Store, device.Gate); err != nil {
			t.Fatal(err)
		}
	}
	remove, err := laptop.InstallServiceEgressOverlay(self.Overlay())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
	if notice := safetyRouteView(t, stack.phone, sidecar.ServiceCustomDisclosure); !notice.Asks || notice.Summary == "" {
		t.Fatalf("the phone's notice for a service of Dana's own: %+v", notice)
	}
	if err := stack.phone.AckDisclosure(sidecar.ServiceCustomDisclosure); err != nil {
		t.Fatalf("acknowledge what a connected service of Dana's own reads: %v", err)
	}
	userRecoveryWait(ctx, t, "the laptop's reading of the acknowledged disclosure", func() (bool, error) {
		if err := flushCaseRecord(ctx, stack.phoneRecord); err != nil {
			return false, err
		}
		list, err := laptop.ComputeDisclosures(ctx, "en")
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(list.Disclosures, func(view *sidecar.ComputeDisclosureView) bool {
			return view.Id == sidecar.ServiceCustomDisclosure && view.Covered
		}), nil
	})

	egress, err := laptop.ServiceEgress()
	if err != nil {
		t.Fatal(err)
	}
	private, hosts := []*sidecar.ServicePrivateHost{}, []*sidecar.ServiceEgressHost{}
	for _, name := range append(self.issuer.Hosts(), computetest.FakeGitHostName) {
		pin, err := egress.PrivateKeyPin(ctx, name, 443)
		if err != nil {
			t.Fatalf("read the key of %s: %v", name, err)
		}
		private = append(private, &sidecar.ServicePrivateHost{Host: name, SpkiSha256: hex.EncodeToString(pin)})
		hosts = append(hosts, &sidecar.ServiceEgressHost{Name: name, Port: 443, Private: true, PinnedSpkiSha256: pin})
	}
	session := openUserHumanEgress(t, laptop, hosts)
	defer session.Close()
	definition, err := sidecar.ServiceDefinitionDiscover(ctx, &sidecar.ServiceDefinitionDiscoverArgs{
		Issuer: self.issuer.Issuer(), ClientId: thrFolderClientId, ApiHosts: []string{computetest.FakeGitHostName}, Scopes: thrFolderScopes, PrivateHosts: private,
		Fetch: sidecar.ServiceDiscoveryFetch(session, "thr-folder", sidecar.DefaultOauthSettings()),
	})
	if err != nil {
		t.Fatalf("discover the git host's issuer: %v", err)
	}
	client := definition.Client(sidecar.ServicePlatformDesktop)
	if client == nil || client.Redirect == nil {
		t.Fatal("the discovered issuer has no desktop client")
	}
	if err := self.issuer.AddClient(&computetest.FakeOauthClientArgs{
		Id: client.ClientId, Platform: computetest.FakeOauthPlatformDesktop, RedirectUris: []string{"http://127.0.0.1" + client.Redirect.Path},
	}); err != nil {
		t.Fatal(err)
	}
	connector, err := laptop.Connector()
	if err != nil {
		t.Fatal(err)
	}
	flow, err := connector.Begin(ctx, &sidecar.ConnectArgs{
		Origin: sidecar.SidecarActConfirmed, Purpose: sidecar.ConnectPurposeNew, OwnDefinition: definition,
		Features: []string{definition.Features[0].Name}, Label: thrFolderConnection,
	})
	if err != nil {
		t.Fatalf("begin the git host's sign-in: %v", err)
	}
	defer flow.Close()
	redirect, err := self.issuer.SignIn(ctx, flow.AuthorizationUrl(), &computetest.FakeOauthConsent{User: "dana"})
	if err != nil || redirect.Code == "" {
		t.Fatalf("Dana's consent in her browser: %v (%+v)", err, redirect)
	}
	delivered := make(chan error, 1)
	go func() {
		_, err := self.issuer.Deliver(ctx, redirect)
		delivered <- err
	}()
	if _, err := flow.Wait(ctx); err != nil {
		t.Fatalf("complete the git host's sign-in: %v", err)
	}
	if err := <-delivered; err != nil {
		t.Fatalf("the browser's return to the laptop: %v", err)
	}
}

// Fails unless the laptop only read at the host, each read with Dana's own connection.
func (self *thrFolderHost) wantOnlyDanasReads(t testing.TB, repository string) {
	t.Helper()
	read := 0
	for _, request := range self.Requests() {
		if !strings.HasPrefix(request.Path, "/api/") {
			continue
		}
		if !request.Reads() || request.Applied || request.Login != "dana" || request.Token != "dana's connection" {
			t.Errorf("the host was asked %s %s by %q with %q", request.Method, request.Path, request.Login, request.Token)
		}
		if request.Repository == repository {
			read++
		}
	}
	if read == 0 {
		t.Errorf("nothing read %s at the host", repository)
	}
	if writes := self.Writes(); len(writes) != 0 {
		t.Errorf("the host was changed %d times, first by %s %s", len(writes), writes[0].Method, writes[0].Path)
	}
}

// Commits everything in the repository's folder as of at, and returns the commit.
func (self *thrWorkRepo) commitAt(t testing.TB, at time.Time, message string) string {
	t.Helper()
	self.git(t, "add", "--all")
	command := exec.Command("git", "commit", "--quiet", "--message", message)
	command.Dir = self.dir
	stamp := at.UTC().Format(time.RFC3339)
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + self.dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "LC_ALL=C",
		"GIT_AUTHOR_NAME=Dana", "GIT_AUTHOR_EMAIL=dana@home.example", "GIT_COMMITTER_NAME=Dana", "GIT_COMMITTER_EMAIL=dana@home.example",
		"GIT_AUTHOR_DATE=" + stamp, "GIT_COMMITTER_DATE=" + stamp}
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("commit in %s: %v\n%s", self.dir, err, output)
	}
	return self.git(t, "rev-parse", "HEAD")
}

// Leaves one commit on a branch of its own, made at at, and goes back to main.
func (self *thrWorkRepo) branchAt(t testing.TB, at time.Time, branch string, files map[string]string) string {
	t.Helper()
	self.git(t, "switch", "--quiet", "--create", branch, "main")
	self.write(t, files)
	tip := self.commitAt(t, at, "Work on "+branch)
	self.git(t, "switch", "--quiet", "main")
	return tip
}

// What ur harness at the laptop's terminal calls beside the Harness, and the model it picks for chats.
func (self *dueDesk) thrFolderServe(ctx context.Context, t testing.TB, model string) {
	t.Helper()
	methods := slices.Concat(sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}), userReviewApprovalMethods(self.laptop.Sidecar()),
		sidecar.DaemonAgentsMethods(&sidecar.DaemonAgentsBackends{UnderHarness: func(ctx context.Context, call *sidecar.DaemonCall) bool {
			return call.Hello == nil || call.Hello.PeerPid <= 0 || call.Sidecar == nil || call.Sidecar.HarnessAncestor(ctx, int(call.Hello.PeerPid))
		}}))
	for _, method := range methods {
		if err := self.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	server := mcp.NewMcpServer(mcp.DaemonOf(self.daemon), mcp.NewMcpServerSettings(self.laptop.Settings, sidecar.Version))
	if err := self.daemon.RegisterMode(sidecar.DaemonModeMcp, server.Serve); err != nil {
		t.Fatal(err)
	}
	if err := self.app.Models().SetPick(string(sidecar.PickerChat), model, false); err != nil {
		t.Fatalf("pick the model for chats: %v", err)
	}
}

// Types ur harness in folder and waits for its empty prompt.
func (self *dueDesk) thrFolderConsole(ctx context.Context, t testing.TB, folder string) *userPar12Console {
	t.Helper()
	command := self.terminal.command(ctx, self.terminal.executable, "harness")
	command.Dir = folder
	console := startUserPar12Console(t, command, "ur harness")
	console.await(ctx, t, "a new session", func(screen *userPar12Screen) bool { return screen.prompt() == "> " && screen.holds("[Session]") })
	return console
}

// Lets the findings of the folders just added stand unchanged for an hour, as nobody works in them, and waits until the
// review shows them.
func (self *dueDesk) thrFolderSettle(ctx context.Context, t testing.TB, what string, ready func(review *sidecar.ThreadReview) bool) *sidecar.ThreadReview {
	t.Helper()
	self.clock.advanceTo(t, self.clock.Now().Add(thrFolderSettles))
	return thrWorkAwaitReview(ctx, t, what, self.app, nil, ready)
}

// The review's group of a kind, nil for none.
func thrFolderGroup(review *sidecar.ThreadReview, kind string) *sidecar.ThreadReviewGroup {
	at := slices.IndexFunc(review.Groups, func(group sidecar.ThreadReviewGroup) bool { return group.Kind == kind })
	if at < 0 {
		return nil
	}
	return &review.Groups[at]
}

// The review's rows on branches, each by its branch, whichever group holds them.
func thrFolderBranches(review *sidecar.ThreadReview, branches ...string) map[string]*sidecar.ThreadReviewRow {
	rows := map[string]*sidecar.ThreadReviewRow{}
	for _, row := range thrWorkRows(review, true) {
		if slices.Contains(branches, row.Branch) {
			rows[row.Branch] = row
		}
	}
	return rows
}

// Does what the app's sheet does with a choice: shows its preview, which must hold each of want, and confirms it.
func (self *dueDesk) thrFolderDrop(t testing.TB, choice *sidecar.ThreadChoice, want ...string) *sidecar.ThreadPreview {
	t.Helper()
	raw, err := json.Marshal(choice)
	if err != nil {
		t.Fatal(err)
	}
	threads := self.app.Threads()
	shown, err := threads.Preview(string(raw))
	if err != nil {
		t.Fatalf("preview the drop: %v", err)
	}
	preview := &sidecar.ThreadPreview{}
	if err := json.Unmarshal([]byte(shown), preview); err != nil {
		t.Fatal(err)
	}
	text := preview.Title + "\n" + strings.Join(preview.Lines, "\n")
	for _, line := range want {
		if !strings.Contains(text, line) {
			t.Errorf("the drop's sheet does not say %q:\n%s", line, text)
		}
	}
	if preview.Blocked != "" || preview.Digest == "" {
		t.Fatalf("the drop can not be confirmed: %+v", preview)
	}
	if err := threads.Drop(string(raw), preview.Digest); err != nil {
		t.Fatalf("drop: %v", err)
	}
	return preview
}

// What ur install wrote for a harness beside Claude Code, read from the hooks file at path: the command it put on each
// event. The harness shares the laptop and the home of host.
func thrFolderInstalled(t testing.TB, host *userRecordHarness, harness, path string) *userRecordHarness {
	t.Helper()
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ur install %s wrote no hooks: %v", harness, err)
	}
	file := struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}{}
	if err := json.Unmarshal(written, &file); err != nil {
		t.Fatalf("read %s's hooks: %v", harness, err)
	}
	installed := *host
	installed.config = userRecordInstalledConfig{hookCommands: map[string]string{}, relay: host.config.relay,
		relayArgs: []string{"mcp", "--harness", harness, "--agent", "rehearsal", "--instance", host.cli.instance}}
	for event, groups := range file.Hooks {
		for _, group := range groups {
			for _, hook := range group.Hooks {
				installed.config.hookCommands[event] = hook.Command
			}
		}
	}
	return &installed
}

// One session of an attached harness, in a process of its own as a harness has: ur tells by the ancestry of a command
// whether a harness or Dana runs it. DEC-8's stand-in is that process: it holds ur's MCP server and runs the hooks.
type thrFolderSession struct {
	host    *userRecordHarness
	id      string
	project string
	socket  string
	relay   *mcpclient.ClientSession
}

// Opens the harness that host was installed for in project.
func openThrFolderSession(ctx context.Context, t testing.TB, host *userRecordHarness, id, project string) *thrFolderSession {
	t.Helper()
	// a socket's path has 100 characters at most, which the test's own folder can pass
	directory, err := os.MkdirTemp("", "thr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	self := &thrFolderSession{host: host, id: id, project: project, socket: filepath.Join(directory, "hooks.sock")}
	args, err := json.Marshal(&userDec8ProcessArgs{ParentPid: os.Getpid(), Socket: self.socket, Relay: append([]string{host.config.relay}, host.config.relayArgs...)})
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := host.cli.command(ctx, program, "-test.run=^TestUserDec8HarnessProcess$")
	command.Dir, command.Stderr = project, os.Stderr
	command.Env = append(slices.Clone(command.Env), userDec8ProcessEnv+"="+string(args))
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "thr-session", Version: "1"}, nil)
	self.relay, err = client.Connect(ctx, &mcpclient.CommandTransport{Command: command}, &mcpclient.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatalf("start session %s with ur's MCP server: %v", id, err)
	}
	t.Cleanup(func() { self.close(t) })
	return self
}

// Leaves the session, whose process ends with it.
func (self *thrFolderSession) close(t testing.TB) {
	t.Helper()
	if self.relay == nil {
		return
	}
	relay := self.relay
	self.relay = nil
	if err := relay.Close(); err != nil {
		t.Errorf("leave session %s: %v", self.id, err)
	}
}

// Has the harness run the command ur install put on one of its events, and returns what that printed.
func (self *thrFolderSession) hook(ctx context.Context, t testing.TB, event string, fields map[string]any) string {
	t.Helper()
	command := self.host.config.hookCommands[event]
	if command == "" {
		t.Fatalf("ur install put nothing on %s: %v", event, self.host.config.hookCommands)
	}
	payload := map[string]any{"session_id": self.id, "cwd": self.project, "hook_event_name": event, "permission_mode": "default",
		"transcript_path": self.host.transcriptPath(self.id)}
	maps.Copy(payload, fields)
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", self.socket)
	if err != nil {
		t.Fatalf("reach session %s: %v", self.id, err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	if err := json.NewEncoder(conn).Encode(&userDec8HookCall{Command: command, Payload: encoded}); err != nil {
		t.Fatal(err)
	}
	answer := &userDec8HookAnswer{}
	if err := json.NewDecoder(conn).Decode(answer); err != nil || answer.Exit != 0 || answer.Stderr != "" {
		t.Fatalf("session %s's %s hook: %v, exit %d\n%s", self.id, event, err, answer.Exit, answer.Stderr)
	}
	return answer.Stdout
}
