//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-3 with the stock `ur` at every end: Ana's laptop, her phone's app, and CI jobs that each get a machine of their
// own, with no daemon, state or account, and a key in a file. A job's calls go through its provider's proxy: the first
// job's lets every host of Sidecar's list through, the second's no WebSocket, a third machine's opens the TLS it carries.
//
// The app's key is pre-approved, so the first job signs its own admission. A key an OAuth client makes holds no
// Delegation, so Ana's phone signs the second job's.

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userStart3InputPath = "input.txt"
	// The policy lets tag:ci listen under ci/ and nowhere else.
	userStart3Socket      = "ci/build"
	userStart3OtherSocket = "studio/build"
	// Ana's own socket, which her policy opens to no job, and the one it lets every job reach.
	userStart3AnasSocket = "studio/notes"
	userStart3LogSocket  = "log/build"
	// What the third machine's provider signs its certificates as.
	userStart3InterceptorName = "synthetic CI provider"
)

// The times of START-3.
type userStart3Settings struct {
	StepTimeout time.Duration
	// How long a key and an admission last: the hour an OAuth client's key may have.
	KeyLife time.Duration
	// How long one command that must fail may take, and how long an ended job's client may stay.
	RefusalTimeout time.Duration
	EndTimeout     time.Duration
}

// The values the case runs with.
func defaultUserStart3Settings() *userStart3Settings {
	return &userStart3Settings{StepTimeout: 9 * time.Minute, KeyLife: time.Hour, RefusalTimeout: time.Minute, EndTimeout: 10 * time.Second}
}

// Ana's network, its tag for CI, and the app she signed in to.
type userStart3World struct {
	*userVariantWorld
	limits *userStart3Settings
	team   *sdk.SidecarTeam
	tagId  sidecar.Id
	// stock git and `ur` as a package installs them
	tools string
	// the active clients before the first job
	before map[server.Id]bool
}

// START-3: Ana's CI job enrolls with a one-use key from a file, builds, pushes and serves, as its tag and no more, and is
// gone when it ends. The next job's provider lets only HTTPS through, and the job says what that leaves out.
func TestE2eUserStart3(t *testing.T) {
	run := newUserVariantRun(t, "START-3", userVariantHosted, userVariantStore)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "START-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentSockets}
		settings.Configure = append(settings.Configure, closing.join)
		world := &userStart3World{userVariantWorld: newUserVariantBase(t, settings), limits: defaultUserStart3Settings()}
		ctx, cancel := world.World.StepContext(t.Context(), world.limits.StepTimeout)
		defer cancel()
		world.SignUp(ctx, t)
		community := run.Variant == userVariantStore
		if !community {
			world.buyTeam(ctx, t)
		}
		if community {
			world.OpenDevices(ctx, t)
		} else {
			// both of the Team's repos stand before a second device is admitted, so the record has one order
			world.Owner = bootstrapUserStart1(ctx, t, world.Network)
			world.awaitTeamRepos(ctx, t)
			world.OpenLaptop(ctx, t)
			world.OpenPhone(ctx, t)
		}
		world.openTeam(t)
		world.allowCi(ctx, t)
		phone, laptop := world.Phone.app, world.Laptop
		phoneId := phone.Core().Identity().SidecarId

		// what the job builds, and a repo it was not given
		world.tools = userStore1Tools(t, world.binary)
		journey := &userStore1Journey{world: world.userVariantWorld, run: run, git: git, tools: world.tools, author: privacy.Capture.CanaryText("commit author"),
			fileName: userStart3InputPath, holder: world.Nas, desktop: laptop}
		private := journey.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("private repo name"))
		journey.repoId = journey.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("project repo name"))
		input := privacy.Capture.CanaryText("build input")
		source := journey.clone(ctx, t, laptop)
		source.commit(ctx, t, userStart3InputPath, input, privacy.Capture.CanaryText("source message"))
		source.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		requireUserStart2Repo(ctx, t, phone, private, laptop.Binding.SidecarId)
		requireUserStart2Repo(ctx, t, phone, journey.repoId, laptop.Binding.SidecarId)
		world.Grant(ctx, t, journey.repoId, world.tagId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if world.before, err = worldNetworkActiveClientIds(ctx, world.Network.NetworkId); err != nil {
			t.Fatal(err)
		}

		// 1. The keys: one from the app, and an OAuth client the provider makes its own keys with.
		key, delegationId := world.makePreApprovedKey(t)
		_, bundle, _ := strings.Cut(key, "#")
		secondKey := ""
		if community {
			// an OAuth client is a Team's, and a network whose store is a person's own is that person's alone
			world.refuseOauthClient(t)
			secondKey = world.makeKey(t)
		} else {
			secondKey = world.makeOauthClient(t).mintKey(ctx, t, world.World.T3().Api(), world.Ingress.client.AuthUrl,
				world.providerTransport(t, "ci provider"), world.tagId)
		}

		// 2. A key in the environment is refused before anything is sent. The one in the file is spent and unlinked, and the
		// job admits itself by it, once and until the key's Delegation ends.
		first := world.openRunner(t, "first job", world.Ingress.proxyFor(t, "first job"))
		keyPath := world.writeKey(t, first, key)
		complaints := world.refuseEnvironmentKey(ctx, t, first, keyPath)
		world.enroll(ctx, t, first, keyPath, key)
		expectUserStartGone(t, closing, "the first job, which ended", first.Binding.ClientId.String())
		row := world.awaitPreApproved(ctx, t, first)
		if delegation := phone.Core().ConfigFollower().Client().State().Delegation(delegationId); delegation == nil || delegation.GetAdmissions() != 1 ||
			!bytes.Equal(row.GetDelegationId(), delegationId) || row.GetNotAfter() != delegation.GetNotAfter() {
			t.Fatalf("the first job's admission %+v is not its key's Delegation's %+v", row, delegation)
		}
		first.AwaitStorage(ctx, t, world.mode())
		first.AwaitConfig(ctx, t, row.GetAdmittedAt())
		world.checkScope(ctx, t, first, sidecar.Id(journey.repoId.Bytes()), sidecar.Id(private.Bytes()))
		if output, err := first.run(ctx, "status"); err != nil || !strings.Contains(output, "rung 2, wss through HTTPS_PROXY: everything") ||
			strings.Contains(output, userStart3InterceptorName) {
			t.Errorf("ur status of the first job: %v\n%s", err, output)
		}

		// 3. It clones, builds and pushes, and serves on the name its tag may.
		result := privacy.Capture.CanaryText("build result")
		journey.awaitRepo(ctx, t, first)
		built := world.build(ctx, t, journey, first, "result.txt", input, result, privacy.Capture.CanaryText("build message"))
		if run.Chaos {
			if community {
				run.AddFaults(loseUserStart2Store(ctx, t, world.userVariantWorld, journey.repoId, "result.txt"))
			} else {
				run.AddFaults(loseUserStart2Evs(ctx, t, world.userVariantWorld, journey.repoId, "result.txt"))
			}
		}
		world.awaitResult(ctx, t, journey.repoId, "result.txt", built, first)
		world.checkNothingOf(ctx, t, first, private)
		world.serve(ctx, t, first)
		world.checkReach(ctx, t, first)

		// Also: the key was good for one machine.
		spent := world.openRunner(t, "spent job", world.Ingress.proxyFor(t, "spent job"))
		output := world.refusePreApproved(ctx, t, spent, key)

		// 4. The job ends, and its client with it. What it pushed stays.
		world.end(ctx, t, first)
		world.awaitResult(ctx, t, journey.repoId, "result.txt", built, first)

		names := map[sidecar.Id]string{phoneId: "phone", laptop.Binding.SidecarId: "laptop", first.Binding.SidecarId: "first job"}
		evs := phone.Core().EvsClient().Repo(sidecar.Id(journey.repoId.Bytes()))
		files := []*caseRepoFile{
			{repo: evs, path: userStart3InputPath, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(input)}}},
			{repo: evs, path: "result.txt", versions: []*caseFileWrite{{deviceName: "first job", byteCount: len(built)}}},
		}
		admissions := []string{"delegation by phone", "sidecar_admit by " + caseDelegationSigner}

		// The second job's provider lets HTTPS through and no WebSocket.
		second := world.openRunner(t, "second job", world.startHttpsOnlyProxy(t, world.Ingress.proxyFor(t, "second job")))
		world.enroll(ctx, t, second, world.writeKey(t, second, secondKey), secondKey)
		expectUserStartGone(t, closing, "the second job, which has no stream", second.Binding.ClientId.String())
		status, err := second.run(ctx, "status")
		if err != nil || !strings.Contains(status, "rung 3, HTTPS only: evs, records and the long-poll; no streams, sockets or mail send") {
			t.Errorf("ur status does not say what HTTPS alone leaves out: %v\n%s", err, status)
		}
		var without string
		if community {
			// §18.9: a store on a device of Ana's is reached by a stream alone, which is what the job is told
			if without, err = world.refused(ctx, second, "storage", "join"); err == nil {
				t.Errorf("a job without a stream joined the NAS's store:\n%s", without)
			}
		} else {
			if output, err := second.run(ctx, "evs", "ls", journey.repoId.String()); err == nil {
				t.Errorf("a job nobody admitted lists the project:\n%s", output)
			}
			world.admit(ctx, t, second)
			names[second.Binding.SidecarId] = "second job"
			admissions = append(admissions, "sidecar_admit by phone")
			journey.awaitRepo(ctx, t, second)
			again := world.build(ctx, t, journey, second, "second.txt", input, result, privacy.Capture.CanaryText("second message"))
			world.awaitResult(ctx, t, journey.repoId, "second.txt", again, second)
			files = append(files, &caseRepoFile{repo: evs, path: "second.txt", versions: []*caseFileWrite{{deviceName: "second job", byteCount: len(again)}}})
			if without, err = world.refused(ctx, second, "socket", "dial", userStart3LogSocket); err == nil {
				t.Errorf("a job without a stream dialed a socket:\n%s", without)
			}
		}
		if !strings.Contains(without, sidecar.ErrSocketOffline.Error()) {
			t.Errorf("the job does not say that only HTTPS gets through: %q", without)
		}
		if calls := world.Ingress.Calls(second.Name, "platform", ""); len(calls) != 0 {
			t.Errorf("the second job opened %d streams past its provider's proxy", len(calls))
		}
		world.end(ctx, t, second)

		// Also: a provider that opens the TLS it carries shows in `ur status`, as the issuer of every host's chain.
		world.checkInterceptor(ctx, t)

		privacy.Check(ctx, t)
		capture := world.World.T3().Net().Capture()
		closing.settings.Privacy.UnshownKindReasons["auth key's bundle"] = "the app answers a new key once, and the case keeps its bundle out of everything it records"
		closing.Plant(capture, "auth key's bundle", bundle)
		closing.Plant(capture, "build input", input)
		closing.Plant(capture, "build result", result)
		closing.Screens().Reads("phone", "build result", func(ctx context.Context) (string, error) {
			var content bytes.Buffer
			_, err := evs.ReadHead(ctx, &sidecar.EvsReadArgs{Path: "result.txt", Fresh: true}, &content)
			return content.String(), err
		})
		closing.Screens().Says("phone", "build result", built)
		closing.Screens().Showed("first job", "key in the environment", complaints)
		closing.Screens().SaysError("first job", "key in the environment", "an auth key is in the environment", "takes a key from a file")
		closing.Screens().Showed("spent job", "connect", sidecar.RedactAuthKey(output))
		closing.Screens().SaysError("spent job", "connect", "the auth key is not valid", "Make a new key")
		closing.Screens().Showed("second job", "without a stream", without)
		closing.Screens().SaysError("second job", "without a stream", sidecar.ErrSocketOffline.Error(), "ur status")
		closing.Effects().Refused("lease", "spent key")
		closing.Effects().Read("lease", func(ctx context.Context) ([]string, error) { return world.jobs(ctx) })
		statements, admitter := []string{}, userStore1Owner
		if community {
			admitter = world.Nas.Name
			names[world.Nas.Binding.SidecarId] = admitter
			statements = append(statements, "indexer_set by "+admitter)
		} else {
			names[world.Owner.Sidecar().Identity().SidecarId] = admitter
			// the Team's directory, and its record right after it, which her first device files by itself
			statements = append(statements, "repo_create(directory) by "+admitter)
		}
		closing.expect(&caseNetwork{
			network: world.Network, client: phone.Core().ConfigFollower().Client(), community: community, reached: true, deviceNames: names, files: files,
			statements: slices.Concat(statements, []string{"sidecar_admit by " + admitter, "sidecar_admit by " + admitter,
				"repo_create by laptop", "repo_create by laptop", "repo_grant by phone"}, admissions),
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The app as Ana signed in to it: its Team screen makes keys and OAuth clients with her own session, not the phone's.
func (self *userStart3World) openTeam(t testing.TB) {
	t.Helper()
	strategy := connect.DefaultClientStrategySettings()
	strategy.EnableResilient = false
	space := sdk.NewNetworkSpaceWithUrls(t.Context(), self.Ingress.client.ApiUrl, self.Ingress.client.PlatformUrl, strategy)
	if space == nil {
		t.Fatal("Ana's app has no network space")
	}
	userVariantCleanup(t, space.Close)
	space.GetApi().SetByJwt(self.Credential)
	self.team = self.Phone.app.Team()
	self.team.SetApi(space.GetApi())
}

// Ana's policy: an Admin may give a device tag:ci, and such a device may listen under ci/.
func (self *userStart3World) allowCi(ctx context.Context, t testing.TB) {
	t.Helper()
	const grants = `{ "grants": [`
	implicit := string(sidecar.AclImplicitPolicySource())
	if self.Settings.Variant != userVariantHosted {
		implicit = userVariantCommunityPolicy(t, implicit)
	}
	if strings.Count(implicit, grants) != 1 {
		t.Fatal("the starting policy has another shape")
	}
	policy := []byte(strings.Replace(implicit, grants, `{ "tagOwners": { "tag:ci": ["autogroup:admin"] }, "grants": [
    { "src": ["tag:ci"], "dst": ["sock:ci/*"], "allow": ["listen"] },
    { "src": ["tag:ci"], "dst": ["sock:log/*"], "allow": ["dial"] },`, 1))
	version := self.savePolicy(ctx, t, policy)
	self.Laptop.AwaitConfig(ctx, t, version)
	core := self.Phone.app.Core()
	if _, err := core.ConfigFollower().Client().WaitFor(ctx, version); err != nil {
		t.Fatalf("the phone did not verify the policy: %v", err)
	}
	// the saved head is the next plan's base, which names the tag's id
	plan, err := core.PlanAclPolicy(ctx, policy)
	if err != nil {
		t.Fatalf("read the saved policy: %v", err)
	}
	table := &protocol.ConfigAtomTable{}
	if err := proto.Unmarshal(plan.BaseHead.File(sidecar.ConfigHeadTagsPath), table); err != nil {
		t.Fatal(err)
	}
	for _, atom := range table.GetAtoms() {
		if atom.GetName() != "ci" {
			continue
		}
		if self.tagId, err = sidecar.IdFromBytes(atom.GetAtomId()); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatal("the saved policy names no tag:ci")
}

// An ephemeral, one-use key for tag:ci that Ana makes in the app without a pre-approval.
func (self *userStart3World) makeKey(t testing.TB) string {
	t.Helper()
	request, err := json.Marshal(map[string]any{"duration_seconds": int64(self.limits.KeyLife / time.Second), "max_uses": 1, "ephemeral": true,
		"tags": []string{hex.EncodeToString(self.tagId.Bytes())}})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := self.team.CreateAuthKey(string(request))
	made := userDecTeamAct(t, "Ana's new key", answer, err)
	if !made.Ok || !strings.HasPrefix(made.AuthKey, "ur-authkey-") {
		t.Fatalf("the app made no key: %s %s", made.Code, made.Message)
	}
	return made.AuthKey
}

// What the app answers to a new OAuth client.
type userStart3OauthAnswer struct {
	Ok            bool      `json:"ok"`
	Code          string    `json:"code"`
	Message       string    `json:"message"`
	OauthClientId server.Id `json:"oauth_client_id"`
	ClientId      string    `json:"client_id"`
	ClientSecret  string    `json:"client_secret"`
	Scopes        []string  `json:"scopes"`
}

// Ana asks the app for an OAuth client that may only make auth keys.
func (self *userStart3World) askOauthClient(t testing.TB) *userStart3OauthAnswer {
	t.Helper()
	answer, err := self.team.CreateOauthClient(fmt.Sprintf(`{"scopes":[%q]}`, model.ApiKeyScopeAuthKeys))
	made := &userStart3OauthAnswer{}
	if err != nil {
		t.Fatalf("ask the app for an OAuth client: %v", err)
	}
	if err := json.Unmarshal([]byte(answer), made); err != nil {
		t.Fatalf("read the app's answer to a new OAuth client: %v", err)
	}
	return made
}

// The app tells Ana that an OAuth client takes a Team, and makes none.
func (self *userStart3World) refuseOauthClient(t testing.TB) {
	t.Helper()
	if made := self.askOauthClient(t); made.Ok || made.ClientId != "" || made.ClientSecret != "" || made.Code != "upgrade" {
		t.Errorf("the app made an OAuth client without a Team, or does not say what it takes: ok %t, %s %s", made.Ok, made.Code, made.Message)
	}
}

// Ana makes her network the team acme, whose first Owner she is, and its first paid month starts, which an OAuth client
// takes (§7.5). She goes on with the sign-in the conversion answers.
func (self *userStart3World) buyTeam(ctx context.Context, t testing.TB) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	// Ana saves her policy as often as the case acts, which in life is minutes apart
	settings.SidecarLimits["config_bases_per_min"] = 6000
	userVariantCleanup(t, worldInstallTeamData(settings.GrantDataByteCount))
	userVariantCleanup(t, worldInstallTeamLimits(settings.SidecarLimits))
	team, err := self.World.createTeam(ctx, &WorldPerson{PersonalRoot: "Bearer " + self.Credential}, self.Network.Name, settings.GrantPeriod)
	if err != nil {
		t.Fatalf("make Ana's network a team on the Team plan: %v", err)
	}
	if *team.NetworkId != self.Network.NetworkId || sidecar.Id(*team.MemberId) != self.Network.MemberId() || team.ByJwt == "" {
		t.Fatalf("the team is another network or owner than Ana's, or she is signed out of it: %s", team)
	}
	self.Credential = team.ByJwt
}

// Waits until Ana's first device has filed her Team's directory and team record by itself, as every Team's does once
// its evs runs (§7.5; owner decision 303), so the case's record is the same however fast the rest of it goes.
func (self *userStart3World) awaitTeamRepos(ctx context.Context, t testing.TB) {
	t.Helper()
	if _, err := self.Owner.EvsClient(); err != nil {
		t.Fatalf("Ana's first device runs no evs: %v", err)
	}
	settings := DefaultWorldTeamSettings()
	wait, cancel := context.WithTimeout(ctx, settings.RepoFilingTimeout)
	defer cancel()
	for _, kind := range []protocol.RepoKind{protocol.RepoKind_REPO_KIND_DIRECTORY, protocol.RepoKind_REPO_KIND_TEAM_RECORD} {
		if _, err := worldAwaitTeamRepo(wait, self.World, self.Owner.Follower().Client(), kind, settings.RepoPollInterval); err != nil {
			t.Fatalf("Ana's %s, which her first device files: %v", kind, err)
		}
	}
}

// The OAuth client Ana makes in the app, which may only make auth keys.
func (self *userStart3World) makeOauthClient(t testing.TB) *userCiOauthClient {
	t.Helper()
	made := self.askOauthClient(t)
	if !made.Ok || made.ClientId == "" || made.ClientSecret == "" || !slices.Equal(made.Scopes, []string{model.ApiKeyScopeAuthKeys}) {
		t.Fatalf("the app made no OAuth client: %s %s", made.Code, made.Message)
	}
	return &userCiOauthClient{Id: made.OauthClientId, ClientId: made.ClientId, ClientSecret: made.ClientSecret,
		NetworkId: self.Network.NetworkId, MemberId: server.Id(self.Network.MemberId()), UserId: self.Network.OwnerUserId}
}

// HTTPS as the provider's own scripts make it.
func (self *userStart3World) providerTransport(t testing.TB, name string) *http.Transport {
	t.Helper()
	proxy, err := url.Parse(self.Ingress.proxyFor(t, name))
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{RootCAs: self.roots(t), MinVersion: tls.VersionTLS13}}
	userVariantCleanup(t, transport.CloseIdleConnections)
	return transport
}

// The ingress's own root, as the one to trust.
func (self *userStart3World) roots(t testing.TB) *x509.CertPool {
	t.Helper()
	held, err := os.ReadFile(self.Ingress.RootPath)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(held) {
		t.Fatal("the world's certificate authority does not read")
	}
	return roots
}

// A job's machine: `ur` and git on it, and nothing of Ana's. Whatever `ur` started there ends with the case.
func (self *userStart3World) openRunner(t testing.TB, name string, proxy string) *userVariantNative {
	t.Helper()
	dir, err := os.MkdirTemp("", "ur-start3-")
	if err != nil {
		t.Fatal(err)
	}
	userVariantCleanup(t, func() { os.RemoveAll(dir) })
	profile := &s5NativeUr{binary: self.binary, dir: dir, env: []string{
		"PATH=" + self.tools + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + t.TempDir(), "TMPDIR=" + dir, "UR_INSTANCE=s5", "TERM=dumb",
		"XDG_RUNTIME_DIR=" + dir, "XDG_STATE_HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "XDG_CACHE_HOME=" + dir,
		"HTTPS_PROXY=" + proxy, connect.ExtraRootCAFileEnv + "=" + self.Ingress.RootPath,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(dir, "no-session-bus"),
	}}
	runner := &userVariantNative{s5NativeUr: profile, Name: name, world: self.userVariantWorld, profile: profile}
	userVariantCleanup(t, func() {
		endCtx, cancel := context.WithTimeout(context.Background(), self.limits.RefusalTimeout)
		defer cancel()
		if t.Failed() {
			logs, _ := runner.run(endCtx, "support", "logs")
			t.Logf("the %s's calls:\n%s\nits logs:\n%s", name, self.recentCalls(name), sidecar.RedactAuthKey(logs))
		}
		runner.EndSpawned(endCtx, t)
	})
	return runner
}

// The provider's start-up script writes the key where only the job's own user reads it.
func (self *userStart3World) writeKey(t testing.TB, runner *userVariantNative, key string) string {
	t.Helper()
	path := filepath.Join(runner.dir, "auth-key")
	if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// `ur connect` with a key in the job's environment beside the file, which it refuses with nothing sent and the file kept.
func (self *userStart3World) refuseEnvironmentKey(ctx context.Context, t testing.TB, runner *userVariantNative, keyPath string) string {
	t.Helper()
	exposed := *runner.s5NativeUr
	exposed.env = append(slices.Clone(runner.env), "FIXTURE_AUTH_KEY=ur-authkey-environment-check")
	output, err := exposed.run(ctx, "connect", "--token-file="+keyPath, "--ephemeral")
	if err == nil || !strings.Contains(output, "an auth key is in the environment") {
		t.Fatalf("ur connect took a key beside one in the environment: %v %s", err, sidecar.RedactAuthKey(output))
	}
	if _, err := os.Lstat(keyPath); err != nil || len(self.Ingress.Calls(runner.Name, "", "")) != 0 {
		t.Errorf("the refused ur connect used the key's file or called out: %v", err)
	}
	return output
}

// `ur connect --token-file --ephemeral`: the job has an identity, and its key is gone from the machine.
func (self *userStart3World) enroll(ctx context.Context, t testing.TB, runner *userVariantNative, keyPath string, key string) {
	t.Helper()
	output, err := runner.run(ctx, "connect", "--token-file="+keyPath, "--ephemeral")
	if err != nil || !userTerminalEnrolled(output, sidecar.Id(self.Network.NetworkId)) || strings.Contains(output, key) {
		t.Fatalf("ur connect did not enroll the %s: %v %s", runner.Name, err, sidecar.RedactAuthKey(output))
	}
	if _, err := os.Lstat(keyPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the key's file is still there once the %s enrolled: %v", runner.Name, err)
	}
	runner.Binding = readUserStartSelectionBinding(ctx, t, runner.s5NativeUr, self.Network.NetworkId, runner.Name)
}

// Ana's phone signs the job's admission, with its tag alone. On Community the job joins her NAS's store on its own
// terminal, where it shows the number her devices would show for it.
func (self *userStart3World) admit(ctx context.Context, t testing.TB, runner *userVariantNative) {
	t.Helper()
	var joining *userVariantTerminal
	if self.Nas != nil {
		joining = runner.Terminal(ctx, t, "storage", "join")
		shown := userVariantNumber(t, joining.Await("[y/N] "))
		anchor, err := self.Phone.app.Core().LogAnchor()
		if err != nil {
			t.Fatal(err)
		}
		number, err := sidecar.SafetyNumber(anchor.GenesisSha256, bridge.SigningKeyHash(runner.Binding.IdentityPublicKey))
		if err != nil || number != shown {
			t.Fatalf("the %s shows %s and Ana's network %s: %v", runner.Name, shown, number, err)
		}
	}
	version := self.FileStatement(ctx, t, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
		NetworkId: runner.Binding.NetworkId.Bytes(), SidecarId: runner.Binding.SidecarId.Bytes(), IdentityPublicKey: runner.Binding.IdentityPublicKey,
		IdentityAlg: model.SidecarIdentityAlgDouble, TagIds: [][]byte{self.tagId.Bytes()}, Ephemeral: true, NotAfter: self.Now().Add(self.limits.KeyLife).UnixMilli(),
	})
	if joining != nil {
		joining.Answer("yes")
		joining.Finish()
	}
	runner.AwaitStorage(ctx, t, self.mode())
	runner.AwaitConfig(ctx, t, version)
}

// On Ana's phone the job is her network's ephemeral device of exactly tag:ci, no group's leaf, which reads the project by
// a wrap of its key and has no right on the other repo.
func (self *userStart3World) checkScope(ctx context.Context, t testing.TB, runner *userVariantNative, project sidecar.Id, private sidecar.Id) {
	t.Helper()
	state := self.Phone.app.Core().ConfigFollower().Client().State()
	row := state.SidecarRow(runner.Binding.SidecarId)
	if _, leaf := state.LeafRank(runner.Binding.SidecarId); row == nil || leaf || !row.GetEphemeral() || len(row.GetTagIds()) != 1 ||
		!bytes.Equal(row.GetTagIds()[0], self.tagId.Bytes()) || len(row.GetMemberId()) != 0 || !bytes.Equal(row.GetSponsor(), self.Network.MemberId().Bytes()) {
		t.Fatalf("the phone does not show the %s as an ephemeral device of tag:ci's alone: %+v", runner.Name, row)
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	subject := sidecar.AclSidecarSubject(runner.Binding.SidecarId)
	granted := acl.EvsAccess(subject, project, sidecar.AclTokenAudienceEvs, time.Now()).Rights
	withheld := acl.EvsAccess(subject, private, sidecar.AclTokenAudienceEvs, time.Now()).Rights
	if !granted.Has(sidecar.AclEvsRead) || !granted.Has(sidecar.AclEvsWrite) || withheld.Has(sidecar.AclEvsRead) || withheld.Has(sidecar.AclEvsWrite) {
		t.Errorf("the %s has the rights %b on the project and %b on the other repo", runner.Name, granted, withheld)
	}
	for repoId, want := range map[sidecar.Id]bool{project: true, private: false} {
		holders, err := sidecar.KeyHolders(state, repoId, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		// DESIGN 10.5: while the key's Delegation lives, its wrap is the one that a job it admitted reads by
		_, delegated := holders.DelegationRecipient(row.GetDelegationId())
		if own := holders.Contains(sidecar.GkmHolderAgent, runner.Binding.SidecarId.Bytes()); own || delegated != want {
			t.Errorf("a wrap of the key of %s is held by the %s's Delegation: %t, by the job itself: %t", repoId, runner.Name, delegated, own)
		}
	}
}

// One build on the job: a clone of the project, a result made from its input by the machine's own tools, and the push.
// Answers the result.
func (self *userStart3World) build(ctx context.Context, t testing.TB, journey *userStore1Journey, runner *userVariantNative, path string, input string, result string, message string) string {
	t.Helper()
	clone := journey.clone(ctx, t, runner)
	command := exec.CommandContext(ctx, "sh", "-c", `printf '%s of ' "$1" && cat "$2"`, "build", result, userStart3InputPath)
	command.Dir = clone.dir
	built, err := command.Output()
	if err != nil || string(built) != result+" of "+input {
		t.Fatalf("the %s built %d bytes from its clone: %v", runner.Name, len(built), err)
	}
	clone.commit(ctx, t, path, string(built), message)
	clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
	return string(built)
}

// Ana's phone reads what the job pushed, signed by the job.
func (self *userStart3World) awaitResult(ctx context.Context, t testing.TB, repoId *sdk.Id, path string, built string, runner *userVariantNative) {
	t.Helper()
	userRecoveryWait(ctx, t, "the "+runner.Name+"'s result on the phone", func() (bool, error) {
		_, err := readUserStartHead(ctx, self.Phone.app, repoId, path)
		return err == nil, err
	})
	file := userFindRead(ctx, t, self.Phone.app.GetEvs(), repoId, path, 0)
	if string(file.Data) != built || file.SignerSidecarId == nil || file.SignerSidecarId.String() != runner.Binding.SidecarId.String() {
		t.Fatalf("the phone reads another %s than the %s signed", path, runner.Name)
	}
}

// The job's own service, on the one name tag:ci may listen on. Ana's phone reaches it.
func (self *userStart3World) serve(ctx context.Context, t testing.TB, runner *userVariantNative) {
	t.Helper()
	echo := startUserStart2Echo(t)
	userRecoveryWait(ctx, t, "the "+runner.Name+"'s listener", func() (bool, error) {
		output, err := runner.run(ctx, "socket", "listen", userStart3Socket, echo)
		if err == nil && !strings.Contains(output, "holds the listen") {
			t.Fatalf("ur socket listen on the %s: %s", runner.Name, output)
		}
		return err == nil, err
	})
	userRecoveryWait(ctx, t, "a stream from the phone to the "+runner.Name, func() (bool, error) {
		stream, err := openUserStartStream(self.Phone.app.GetSockets(), userStart3Socket, "is it built")
		if err != nil {
			return false, err
		}
		return true, stream.Close()
	})
	if output, err := self.refused(ctx, runner, "socket", "listen", userStart3OtherSocket, echo); err == nil || !strings.Contains(output, "denied") {
		t.Errorf("the %s listens on a name its tag may not: %v %s", runner.Name, err, output)
	}
}

// Ana's own service answers her phone and refuses the job, which reaches the one her policy lets it.
func (self *userStart3World) checkReach(ctx context.Context, t testing.TB, runner *userVariantNative) {
	t.Helper()
	userRecoveryWait(ctx, t, "the laptop's listener", func() (bool, error) {
		_, err := self.Laptop.run(ctx, "socket", "listen", userStart3AnasSocket, startUserStart2Echo(t))
		return err == nil, err
	})
	userRecoveryWait(ctx, t, "a stream from the phone to the laptop", func() (bool, error) {
		stream, err := openUserStartStream(self.Phone.app.GetSockets(), userStart3AnasSocket, "notes")
		if err != nil {
			return false, err
		}
		return true, stream.Close()
	})
	userRecoveryWait(ctx, t, "the laptop's listener for the jobs' log", func() (bool, error) {
		_, err := self.Laptop.run(ctx, "socket", "listen", userStart3LogSocket, startUserStart2Echo(t))
		return err == nil, err
	})
	userRecoveryWait(ctx, t, "a stream from the "+runner.Name+" to the laptop", func() (bool, error) {
		output, err := self.refused(ctx, runner, "socket", "dial", userStart3LogSocket)
		if err != nil {
			return false, fmt.Errorf("%w: %s", err, output)
		}
		return true, nil
	})
	if output, err := self.refused(ctx, runner, "socket", "dial", userStart3AnasSocket); err == nil || !strings.Contains(output, "denied") {
		t.Errorf("the %s reaches a socket its tag may not: %v %s", runner.Name, err, output)
	}
}

// One command that must fail, with what it says, within RefusalTimeout.
func (self *userStart3World) refused(ctx context.Context, runner *userVariantNative, arguments ...string) (string, error) {
	refusalCtx, cancel := context.WithTimeout(ctx, self.limits.RefusalTimeout)
	defer cancel()
	return runner.run(refusalCtx, arguments...)
}

// The provider stops the job, and its client is gone at once, with nobody else's.
func (self *userStart3World) end(ctx context.Context, t testing.TB, runner *userVariantNative) {
	t.Helper()
	jobs, err := self.jobs(ctx)
	if err != nil || !slices.Equal(jobs, []string{runner.Binding.ClientId.String()}) {
		t.Errorf("the network's jobs are %q before the %s ends: %v", jobs, runner.Name, err)
	}
	if !runner.EndSpawned(ctx, t) {
		t.Fatalf("the %s ran no daemon", runner.Name)
	}
	endCtx, cancel := context.WithTimeout(ctx, self.limits.EndTimeout)
	defer cancel()
	if err := s5Wait(endCtx, func() error {
		active, err := worldNetworkActiveClientIds(endCtx, self.Network.NetworkId)
		if err != nil {
			return err
		}
		if len(active) != len(self.before) {
			return fmt.Errorf("%d clients are active, not %d", len(active), len(self.before))
		}
		return nil
	}); err != nil {
		t.Errorf("the ended %s's client stays: %v\n%s", runner.Name, err, self.recentCalls(runner.Name))
	}
}

// The clients that came since the first job.
func (self *userStart3World) jobs(ctx context.Context) ([]string, error) {
	active, err := worldNetworkActiveClientIds(ctx, self.Network.NetworkId)
	if err != nil {
		return nil, err
	}
	jobs := []string{}
	for id := range active {
		if !self.before[id] {
			jobs = append(jobs, id.String())
		}
	}
	return jobs, nil
}

// `ur status` on a machine whose provider opens the TLS it carries.
func (self *userStart3World) checkInterceptor(ctx context.Context, t testing.TB) {
	t.Helper()
	upstream := self.Ingress.proxyFor(t, "intercepted job")
	settings := sidecartest.DefaultInterceptingProxySettings()
	settings.CaName = userStart3InterceptorName
	settings.TargetRoots = self.roots(t)
	settings.Dial = func(ctx context.Context, network string, address string) (net.Conn, error) {
		return dialUserStart3Tunnel(ctx, upstream, address)
	}
	proxy, err := sidecartest.NewInterceptingProxy(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	userVariantCleanup(t, proxy.Close)
	address, err := proxy.Listen()
	if err != nil {
		t.Fatal(err)
	}
	intercepted := self.openRunner(t, "intercepted job", address)
	status, err := intercepted.run(ctx, "status")
	if err != nil {
		t.Errorf("ur status behind the opening proxy: %v", err)
	}
	table, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	issuer := fmt.Sprintf("(issuer %q)", userStart3InterceptorName)
	for _, entry := range table.Hosts {
		// the network is on Team, so the hosted store's hosts are as needed as the ones every network needs
		if entry.Requirement != sidecar.SidecarHostRequired && entry.Requirement != sidecar.SidecarHostWithHostedStore {
			continue
		}
		if !slices.ContainsFunc(strings.Split(status, "\n"), func(line string) bool {
			return strings.Contains(line, entry.Address()) && strings.Contains(line, "not trusted by this system") && strings.Contains(line, issuer)
		}) {
			t.Errorf("ur status does not name who opens the TLS to %s:\n%s", entry.Host, status)
		}
	}
	t.Log("not run: the warning `ur status` ends with, since the host table pins no host's issuer yet (sidecar/api_hosts_v1.json)")
}

// A provider's proxy that lets HTTPS through to every host on its list. The platform's host, which every WebSocket goes
// to, is not on it.
func (self *userStart3World) startHttpsOnlyProxy(t testing.TB, upstream string) string {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		host, _, err := net.SplitHostPort(request.Host)
		if err != nil || request.Method != http.MethodConnect || self.Ingress.services[host] == "platform" {
			http.Error(writer, "the provider does not allow this host", http.StatusForbidden)
			return
		}
		target, err := dialUserStart3Tunnel(request.Context(), upstream, request.Host)
		if err != nil {
			http.Error(writer, "the provider does not reach this host", http.StatusBadGateway)
			return
		}
		defer target.Close()
		client, buffered, err := http.NewResponseController(writer).Hijack()
		if err != nil {
			return
		}
		defer client.Close()
		if _, err := buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil || buffered.Flush() != nil {
			return
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = io.Copy(target, buffered)
			target.Close()
		}()
		_, _ = io.Copy(client, target)
		client.Close()
		<-done
	}))
	userVariantCleanup(t, proxy.Close)
	return proxy.URL
}

// A tunnel to address through an HTTP proxy.
func dialUserStart3Tunnel(ctx context.Context, proxyUrl string, address string) (net.Conn, error) {
	proxy, err := url.Parse(proxyUrl)
	if err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", proxy.Host)
	if err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", address, address); err != nil {
		conn.Close()
		return nil, err
	}
	replies := bufio.NewReader(conn)
	reply, err := http.ReadResponse(replies, &http.Request{Method: http.MethodConnect})
	if err == nil && (reply.StatusCode != http.StatusOK || replies.Buffered() != 0) {
		err = fmt.Errorf("the tunnel to %s was answered %d", address, reply.StatusCode)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}
