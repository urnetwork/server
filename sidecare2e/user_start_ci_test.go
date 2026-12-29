//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// START-3's native token-file command against a fixture daemon with a memory-only core.
// Real enrollment, signed owner admission, EVS and client close run against the private team.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// What ur connect and ur login say of a new device: the network it is in, and its first generation there.
var userStartEnrolled = regexp.MustCompile(`(?m)\benrolled in network .+: generation 1\r?$`)

// A CI runner spends its token-file key, sees only its tagged repo, and closes its ephemeral lease.
func TestE2eUserStart3HostedTaggedRunner(t *testing.T) {
	qualification := readUserStart3Qualification(t, userStart3BeforeClose, userStart3AfterClose)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	runUserStart3TaggedRunner(t, false, qualification)
}

// A second runner uses the Team's OAuth client and leaves a signed output.
// Its hosted lease expires through the ordinary unattended-worker reap.
func TestE2eUserStart3ReapsASilentRunner(t *testing.T) {
	qualification := readUserStart3Qualification(t, userStart3BeforeClose, userStart3AfterClose, userStart3AfterReap)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	runUserStart3TaggedRunner(t, true, qualification)
}

func runUserStart3TaggedRunner(t *testing.T, oauthRun bool, qualification *userStart3Qualification) {
	closing := newCaseClose(t, "START-3", nil)
	requireUserSdkFixture(t)
	binary := os.Getenv("UR_START3_CLI")
	if binary == "" {
		t.Skip("requires a local ur binary in UR_START3_CLI")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("UR_START3_CLI must be an absolute path")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		worldSettings.NetworkCount = 0
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		worldSettings.KeyResyncInterval = time.Second
		closing.join(worldSettings)
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.Name = "ci-team"
		settings.OwnerDeviceCount = 1
		settings.Tags = []string{"ci"}
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			world.FailProgress(t, "create the CI team", err, nil)
		}
		owner := team.Owner.Devices()[0]
		tagId, ok := team.TagId("ci")
		if !ok {
			t.Fatal("the team policy does not hold tag:ci")
		}

		project, err := team.CreateRepo(ctx, owner, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatalf("create the build's repo: %v", err)
		}
		private, err := team.CreateRepo(ctx, owner, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatalf("create the unshared repo: %v", err)
		}
		if _, err := team.Grant(ctx, owner, project.RepoId(), tagId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatalf("grant tag:ci the build repo: %v", err)
		}
		const inputPath = "src/input.txt"
		const input = "fixture build input"
		for _, repo := range []*sidecar.EvsRepo{project, private} {
			if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: inputPath, Content: strings.NewReader(input), Size: int64(len(input))}); err != nil {
				t.Fatalf("write the fixture input: %v", err)
			}
		}

		api := world.T3().Api()
		status, answer, err := api.Call(ctx, http.MethodPost, "/network/auth-keys", team.Owner.Root, &model.CreateAuthKeyArgs{
			Tags:            []string{hex.EncodeToString(tagId.Bytes())},
			DurationSeconds: int64(time.Hour / time.Second),
			MaxUses:         1,
			Ephemeral:       true,
		})
		var key model.CreateAuthKeyResult
		if err != nil || status != http.StatusOK || json.Unmarshal(answer, &key) != nil || key.AuthKey == "" || key.Error != nil {
			t.Fatalf("create the one-use ephemeral key: HTTP %d, %v", status, err)
		}
		before, err := worldNetworkActiveClientIds(ctx, team.NetworkId)
		if err != nil {
			t.Fatal(err)
		}

		// Keep the mint's private capability in the fixture for the explicit close call.
		leaseReplies := make(chan userCiLeaseReply, 2)
		api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
			reply, err := serve()
			if err != nil || request.Method != http.MethodPost || request.URL.Path != "/network/enroll" {
				return reply, err
			}
			defer reply.Body.Close()
			body, err := io.ReadAll(reply.Body)
			if err != nil {
				return nil, err
			}
			lease := userCiLeaseReply{status: reply.StatusCode}
			if reply.StatusCode == http.StatusOK {
				if err := json.Unmarshal(body, &lease.enrolled); err != nil {
					return nil, err
				}
			}
			select {
			case leaseReplies <- lease:
			default:
				return nil, errors.New("the CI fixture observed extra enrollments")
			}
			reply.Body = io.NopCloser(bytes.NewReader(body))
			return reply, nil
		})
		defer api.SetApiHook(nil)
		transport, proxy := startUserCiProxy(t, owner.Settings, api.Transport())
		anchor, err := owner.Sidecar().Anchor()
		if err != nil {
			t.Fatalf("read Ana's team anchor: %v", err)
		}
		enrollAnchor := &sidecar.SidecarEnrollAnchor{GenesisSha256: anchor.GenesisSha256}
		runner := startUserCiRunner(ctx, t, binary, owner.Settings, transport, enrollAnchor)
		defer runner.close(t)

		path := runner.writeKey(t, key.AuthKey)
		envOutput, err := runner.connect(ctx, path, "FIXTURE_AUTH_KEY=ur-authkey-environment-check")
		if err == nil || !strings.Contains(envOutput, "environment") {
			t.Fatal("ur did not refuse an auth key in the environment")
		}
		if _, err := os.Stat(path); err != nil || len(leaseReplies) != 0 {
			t.Fatalf("environment refusal consumed the key file or reached enrollment: %v", err)
		}
		output, err := runner.connect(ctx, path)
		if err != nil || !userStartEnrolled.MatchString(output) {
			t.Fatalf("ur connect did not enroll the runner: %v, %s", err, sidecar.RedactAuthKey(output))
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) || strings.Contains(output, key.AuthKey) {
			t.Fatalf("the token file or its visible output retained the key: %v", err)
		}
		first := nextUserCiLease(ctx, t, leaseReplies)
		identity := awaitUserCiIdentity(ctx, t, runner.core)
		if first.status != http.StatusOK || first.enrolled.Close == "" || sidecar.Id(first.enrolled.ClientId) != identity.ClientId ||
			first.enrolled.ApprovalState != model.NetworkEnrollApprovalStatePending || identity.NetworkId != sidecar.Id(team.NetworkId) {
			t.Fatal("ur's enrollment did not mint the expected ephemeral client in the team")
		}

		projectFiles, privateFiles := admitUserCiRunner(ctx, t, team, owner, runner, identity, tagId, project, private)
		if content := readUserCiInput(ctx, t, projectFiles, inputPath); content != input {
			t.Fatal("the runner read a different build input")
		}
		var content bytes.Buffer
		if _, err := privateFiles.ReadHead(ctx, &sidecar.EvsReadArgs{Path: inputPath, Fresh: true}, &content); err == nil || ctx.Err() != nil || content.Len() != 0 {
			t.Fatal("the runner read an unshared input")
		}
		const outputPath = "out/result.txt"
		result := "built " + input
		firstOutput, err := projectFiles.Write(ctx, &sidecar.EvsWriteArgs{Path: outputPath, Content: strings.NewReader(result), Size: int64(len(result))})
		if err != nil {
			t.Fatalf("the runner writes its build result: %v", err)
		}
		written, err := project.ReadHead(ctx, &sidecar.EvsReadArgs{Path: outputPath, Fresh: true}, &content)
		if err != nil || written == nil || content.String() != result || written.SignerSidecarId != identity.SidecarId {
			t.Fatalf("Ana did not read the runner's signed build result: %v", err)
		}
		qualification.checkOutput(ctx, t, world, userStart3BeforeClose, owner, project, outputPath, result, firstOutput, identity.SidecarId)

		retry := startUserCiRunner(ctx, t, binary, owner.Settings, transport, enrollAnchor)
		defer retry.close(t)
		retryPath := retry.writeKey(t, key.AuthKey)
		retryOutput, err := retry.connect(ctx, retryPath)
		if err == nil || strings.Contains(retryOutput, key.AuthKey) || nextUserCiLease(ctx, t, leaseReplies).status != http.StatusUnauthorized {
			t.Fatal("a fresh runner did not get the spent-key refusal")
		}
		if _, err := os.Stat(retryPath); !errors.Is(err, os.ErrNotExist) || retry.core.Identity() != nil {
			t.Fatalf("the refused retry kept a key file or enrolled identity: %v", err)
		}
		active, err := worldNetworkActiveClientIds(ctx, team.NetworkId)
		if err != nil || len(active) != len(before)+1 || !active[first.enrolled.ClientId] {
			t.Fatalf("the server did not hold exactly one active CI lease: %v", err)
		}

		closeRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, owner.Settings.ApiUrl+"/sidecar/close", strings.NewReader(first.enrolled.Close))
		if err != nil {
			t.Fatal(err)
		}
		closeRequest.Header.Set("Content-Type", "text/plain")
		closed, err := transport.RoundTrip(closeRequest)
		if err != nil {
			t.Fatalf("close the runner's lease: %v", err)
		}
		closed.Body.Close()
		active, err = worldNetworkActiveClientIds(ctx, team.NetworkId)
		if err != nil || closed.StatusCode != http.StatusNoContent || active[first.enrolled.ClientId] || len(active) != len(before) {
			t.Fatalf("the runner's close did not immediately restore the active clients: HTTP %d, %v", closed.StatusCode, err)
		}
		for id := range before {
			if !active[id] {
				t.Fatal("the runner's close affected another active client")
			}
		}
		var proxyEnroll, proxyClose bool
		for _, flow := range proxy.Flows() {
			proxyEnroll = proxyEnroll || bytes.Contains(flow.ToTarget, []byte("POST /network/enroll "))
			proxyClose = proxyClose || bytes.Contains(flow.ToTarget, []byte("POST /sidecar/close "))
		}
		if !proxyEnroll || !proxyClose {
			t.Fatal("the private HTTPS proxy did not carry enrollment and close")
		}
		qualification.checkOutput(ctx, t, world, userStart3AfterClose, owner, project, outputPath, result, firstOutput, identity.SidecarId)
		names := map[sidecar.Id]string{owner.Sidecar().Identity().SidecarId: "Ana's laptop", identity.SidecarId: "first runner"}
		files := []*caseRepoFile{
			{repo: project, path: inputPath, versions: []*caseFileWrite{{"Ana's laptop", len(input)}}},
			{repo: private, path: inputPath, versions: []*caseFileWrite{{"Ana's laptop", len(input)}}},
			{repo: project, path: outputPath, versions: []*caseFileWrite{{"first runner", len(result)}}},
		}
		if oauthRun {
			key := mintUserCiOauthKey(ctx, t, team, owner.Settings.AuthUrl, transport, tagId)
			secondId, secondPath := runUserCiOauthJob(ctx, t, team, binary, transport, enrollAnchor, tagId, key, project, private,
				outputPath, result, written, before, identity, leaseReplies, qualification)
			names[secondId] = "second runner"
			files = append(files, &caseRepoFile{repo: project, path: secondPath, versions: []*caseFileWrite{{"second runner", 1}}})
		}
		if qualification != nil {
			qualification.finish(t, world)
		}

		capture := world.T3().Net().Capture()
		closing.Plant(capture, "build input", input)
		closing.Screens().Reads("Ana's laptop", "build result", func(ctx context.Context) (string, error) {
			var content bytes.Buffer
			_, err := project.ReadHead(ctx, &sidecar.EvsReadArgs{Path: outputPath, Fresh: true}, &content)
			return content.String(), err
		})
		closing.Screens().Says("Ana's laptop", "build result", result)
		closing.Screens().Showed("runner", "key in the environment", envOutput)
		closing.Screens().SaysError("runner", "key in the environment", "an auth key is in the environment", "takes a key from a file")
		closing.Effects().Refused("lease", "spent key")
		closing.Effects().Read("lease", func(ctx context.Context) ([]string, error) {
			active, err := worldNetworkActiveClientIds(ctx, team.NetworkId)
			if err != nil {
				return nil, err
			}
			keys := []string{}
			for id := range active {
				if !before[id] {
					keys = append(keys, id.String())
				}
			}
			return keys, nil
		})
		closing.expect(&caseNetwork{
			network: team.T3Network, client: owner.Follower().Client(), deviceNames: names, files: files,
			statements: slices.Concat([]string{
				"repo_create(directory) by Ana's laptop", "repo_create by Ana's laptop", "repo_create by Ana's laptop", "repo_grant by Ana's laptop",
			}, slices.Repeat([]string{"sidecar_admit by Ana's laptop"}, len(names)-1)),
		})
		closing.finish(ctx, t)
	})
}

const (
	userStart3BeforeClose = "before the first runner closes"
	userStart3AfterClose  = "after the first runner closes"
	userStart3AfterReap   = "after the unattended runner is reaped"
)

type userStart3Qualification struct {
	seed       string
	checkpoint string
	chaos      bool
	verified   bool
	faults     int
	completed  bool
}

// The scheduled run, whose seed picks one of the checkpoints that the case reaches; nil for a run outside the schedule.
func readUserStart3Qualification(t testing.TB, checkpoints ...string) *userStart3Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("START-3 scheduled runs require the hosted stack, an explicit chaos mode and a decimal seed")
	}
	return &userStart3Qualification{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// The Owner reads the acknowledged output under her own signed admission on
// both sides of an EVS interruption on the existing private stores.
func (self *userStart3Qualification) checkOutput(ctx context.Context, t testing.TB, world *World, checkpoint string,
	owner *sidecart3.T3Device, repo *sidecar.EvsRepo, path, expected string, ack *sidecar.EvsWriteResult, signer sidecar.Id,
) {
	t.Helper()
	if self == nil || checkpoint != self.checkpoint {
		return
	}
	reader := owner.Sidecar()
	identity := reader.Identity()
	if self.verified || identity == nil || !reader.Admitted() || identity.SidecarId == signer ||
		ack == nil || ack.PushId == (sidecar.Id{}) || ack.PathVersion == 0 || ack.Version == 0 {
		t.Fatal("the selected START-3 checkpoint needs an independent Owner and an acknowledged runner output")
	}
	read := func() (*sidecar.EvsFileInfo, string, error) {
		step, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var content bytes.Buffer
		file, err := repo.ReadVersion(step, &sidecar.EvsReadArgs{Path: path, Version: ack.PathVersion,
			Fresh: true, MaxByteCount: int64(len(expected))}, &content)
		return file, content.String(), err
	}
	verify := func() sidecar.Id {
		t.Helper()
		file, content, err := read()
		if err != nil || file == nil || file.RefId == (sidecar.Id{}) || file.Path != path || content != expected ||
			file.PushId != ack.PushId || file.CommitVersion != ack.Version || file.Version != ack.PathVersion ||
			file.SignerSidecarId != signer {
			t.Fatalf("the Owner did not verify the runner's acknowledged bytes and signature %s: %v", checkpoint, err)
		}
		return file.RefId
	}
	ref := verify()
	if self.chaos {
		evs := world.Block(WorldBlockEvs)
		if evs == nil || evs.RunCount() != 1 {
			t.Fatal("the START-3 checkpoint needs the original private EVS service")
		}
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("stop private EVS for the selected START-3 checkpoint: %v", err)
		}
		file, content, err := read()
		unavailable, ok := sidecar.EvsErrorOf(err)
		if file != nil || content != "" || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
			t.Fatalf("the Owner did not see a retryable EVS 503 with zero bytes %s: %v", checkpoint, err)
		}
		if _, available := evs.Status(); available || evs.RunCount() != 1 {
			t.Fatal("private EVS changed before the Owner observed its outage")
		}
		t.Logf("START-3 Owner observed a retryable EVS 503 with zero bytes %s", checkpoint)
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatalf("restore private EVS on its existing stores: %v", err)
		}
		if evs.RunCount() != 2 || verify() != ref {
			t.Fatal("the Owner did not recover the original signed ref after exactly one EVS restart")
		}
		self.faults++
	}
	t.Logf("START-3 Owner verified the acknowledged output %s", checkpoint)
	self.verified = true
}

func (self *userStart3Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	if !self.verified || self.faults != wantFaults || evs == nil || evs.RunCount() != 1+wantFaults ||
		gkm == nil || gkm.RunCount() != 1 {
		t.Fatalf("START-3 selected read completed=%t with %d verified EVS outages, expected %d and the original GKM run",
			self.verified, self.faults, wantFaults)
	}
	self.completed = true
}

func (self *userStart3Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatal("START-3 did not complete the scheduled hosted journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"START-3","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.faults)
}

// A key for tag:ci holds only as long as the Admin who made it is one: the same key enrolls a job before Ana loses the
// role and none after. With chaos the refused job's first try gets no
// answer from api, and it is started again.
func TestE2eUserStart3RefusesAKeyWhoseMakerLostTheRole(t *testing.T) {
	run := newUserVariantRun(t, "START-3", userVariantHosted)
	requireUserSdkFixture(t)
	binary := os.Getenv("UR_START3_CLI")
	if binary == "" {
		t.Skip("requires a local ur binary in UR_START3_CLI")
	}
	closing := newCaseClose(t, "START-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		worldSettings.NetworkCount = 0
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		closing.join(worldSettings)
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.Name, settings.OwnerDeviceCount, settings.Tags = "acme", 1, []string{"ci"}
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			world.FailProgress(t, "create the team", err, nil)
		}
		owner := team.Owner.Devices()[0]
		tagId, ok := team.TagId("ci")
		if !ok {
			t.Fatal("the team policy does not hold tag:ci")
		}
		// what the job would build, which only the Owner's laptop holds
		project, err := team.CreateRepo(ctx, owner, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatalf("create the build's repo: %v", err)
		}
		const input = "fixture build input of the refused job"
		if _, err := project.Write(ctx, &sidecar.EvsWriteArgs{Path: userStart3InputPath, Content: strings.NewReader(input), Size: int64(len(input))}); err != nil {
			t.Fatalf("write the build's input: %v", err)
		}
		ana := userTeam4Enroll(ctx, t, world, team, owner, "ana", bridge.MemberRole_MEMBER_ROLE_ADMIN, false).member
		if _, err := team.SetAdmins(ctx, owner, []*WorldTeamMember{ana}); err != nil {
			t.Fatalf("make Ana an Admin: %v", err)
		}
		if err := team.AwaitServerRole(ctx, ana, model.NetworkMemberRoleAdmin); err != nil {
			t.Fatal(err)
		}
		api := world.T3().Api()
		status, answer, err := api.Call(ctx, http.MethodPost, "/network/auth-keys", ana.Root, &model.CreateAuthKeyArgs{
			Tags: []string{hex.EncodeToString(tagId.Bytes())}, DurationSeconds: int64(time.Hour / time.Second), MaxUses: 2, Ephemeral: true,
		})
		var key model.CreateAuthKeyResult
		if err != nil || status != http.StatusOK || json.Unmarshal(answer, &key) != nil || key.AuthKey == "" || key.Error != nil {
			t.Fatalf("Ana's key for the job: HTTP %d, %v", status, err)
		}
		used := func() int {
			t.Helper()
			held, err := model.PeekAuthKey(ctx, key.AuthKey)
			if err != nil || held == nil {
				t.Fatalf("read Ana's key: %v", err)
			}
			return int(held.UseCount)
		}

		transport, _ := startUserCiProxy(t, owner.Settings, api.Transport())
		anchor, err := owner.Sidecar().Anchor()
		if err != nil {
			t.Fatal(err)
		}
		enrollAnchor := &sidecar.SidecarEnrollAnchor{GenesisSha256: anchor.GenesisSha256}
		first := startUserCiRunner(ctx, t, binary, owner.Settings, transport, enrollAnchor)
		defer first.close(t)
		if output, err := first.connect(ctx, first.writeKey(t, key.AuthKey)); err != nil || !userStartEnrolled.MatchString(output) || used() != 1 {
			t.Fatalf("Ana's key did not enroll the first job: %v, %s", err, sidecar.RedactAuthKey(output))
		}
		clients, err := worldNetworkActiveClientIds(ctx, team.NetworkId)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := team.SetAdmins(ctx, owner, nil); err != nil {
			t.Fatalf("take the role from Ana: %v", err)
		}
		if err := team.AwaitServerRole(ctx, ana, model.NetworkMemberRoleMember); err != nil {
			t.Fatal(err)
		}
		second := startUserCiRunner(ctx, t, binary, owner.Settings, transport, enrollAnchor)
		defer second.close(t)
		if run.Chaos {
			// the job's first try ends with no answer, and its runner starts it again with the same key
			over := run.Disturb(t, world, 0, 1, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/enroll", Status: run.faultStatus(1), Count: 1})
			output, err := second.connect(ctx, second.writeKey(t, key.AuthKey))
			if err == nil || strings.Contains(output, "enrolled") || strings.Contains(output, key.AuthKey) || second.core.Identity() != nil {
				t.Errorf("a job enrolled without an answer: %v, %s", err, sidecar.RedactAuthKey(output))
			}
			over()
		}
		path := second.writeKey(t, key.AuthKey)
		output, err := second.connect(ctx, path)
		if err == nil || strings.Contains(output, "enrolled") || strings.Contains(output, key.AuthKey) || second.core.Identity() != nil {
			t.Errorf("a key whose maker lost the role enrolled a job: %v, %s", err, sidecar.RedactAuthKey(output))
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the refused job keeps its key's file: %v", err)
		}
		after, err := worldNetworkActiveClientIds(ctx, team.NetworkId)
		if err != nil || !maps.Equal(after, clients) || used() != 1 {
			t.Errorf("the refused key was spent %d times or made a client: %v", used(), err)
		}

		closing.Screens().Showed("second runner", "connect", sidecar.RedactAuthKey(output))
		closing.Screens().SaysError("second runner", "connect", "the auth key is not valid", "Make a new key")
		closing.Plant(world.T3().Net().Capture(), "build input", input)
		closing.Screens().Reads("Olga's laptop", "build input", func(ctx context.Context) (string, error) {
			var content bytes.Buffer
			_, err := project.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userStart3InputPath, Fresh: true}, &content)
			return content.String(), err
		})
		closing.Screens().Says("Olga's laptop", "build input", input)
		closing.Effects().Refused("lease", "second runner")
		closing.Effects().Read("lease", func(ctx context.Context) ([]string, error) {
			active, err := worldNetworkActiveClientIds(ctx, team.NetworkId)
			made := []string{}
			for id := range active {
				if !clients[id] {
					made = append(made, id.String())
				}
			}
			return made, err
		})
		names := map[sidecar.Id]string{owner.Sidecar().Identity().SidecarId: "Olga's laptop"}
		for i, device := range ana.Devices() {
			names[device.Sidecar().Identity().SidecarId] = "Ana's device " + strconv.Itoa(i+1)
		}
		closing.expect(&caseNetwork{
			network: team.T3Network, client: owner.Follower().Client(), deviceNames: names,
			files: []*caseRepoFile{{repo: project, path: userStart3InputPath, versions: []*caseFileWrite{{deviceName: "Olga's laptop", byteCount: len(input)}}}},
			statements: []string{"repo_create(directory) by Olga's laptop", "repo_create by Olga's laptop", "member_admit by Olga's laptop",
				"sidecar_admit by Olga's laptop", "admin_set by Olga's laptop", "admin_set by Olga's laptop"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The Team Owner configures an OAuth client. It can mint one-hour ephemeral keys for the approved tag.
func mintUserCiOauthKey(ctx context.Context, t testing.TB, team *WorldTeam, authOrigin string, transport *http.Transport, tagId sidecar.Id) string {
	t.Helper()
	api := team.world.T3().Api()
	status, body, err := api.Call(ctx, http.MethodPost, "/network/oauth-clients", team.Owner.Root, &model.CreateNetworkOauthClientArgs{
		Scopes: []string{model.ApiKeyScopeAuthKeys},
	})
	var client model.CreateNetworkOauthClientResult
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &client) != nil || client.Error != nil ||
		client.OauthClientId == nil || client.ClientId == "" || client.ClientSecret == "" ||
		!slices.Equal(client.Scopes, []string{model.ApiKeyScopeAuthKeys}) {
		t.Fatalf("create the Team OAuth client: HTTP %d", status)
	}
	made := &userCiOauthClient{Id: *client.OauthClientId, ClientId: client.ClientId, ClientSecret: client.ClientSecret,
		NetworkId: team.NetworkId, MemberId: server.Id(team.Owner.MemberId), UserId: team.Owner.UserId}
	return made.mintKey(ctx, t, api, authOrigin, transport, tagId)
}

// An OAuth client that may make auth keys, and whose it is.
type userCiOauthClient struct {
	Id           server.Id
	ClientId     string
	ClientSecret string
	NetworkId    server.Id
	MemberId     server.Id
	UserId       server.Id
}

// The client's own token at /oauth/token, and an hour's one-use key for tagId by it. A longer key is refused.
func (self *userCiOauthClient) mintKey(ctx context.Context, t testing.TB, api *sidecart3.T3Api, authOrigin string, transport *http.Transport, tagId sidecar.Id) string {
	t.Helper()
	defer installUserCiOauthSigner(t)()
	form := url.Values{"grant_type": {"client_credentials"}, "scope": {model.ApiKeyScopeAuthKeys}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(authOrigin, "/")+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal("build the Team OAuth exchange request")
	}
	request.SetBasicAuth(self.ClientId, self.ClientSecret)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal("exchange Team OAuth credentials over the private HTTPS fixture")
	}
	defer response.Body.Close()
	var token oauth.TokenResponse
	if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&token) != nil ||
		token.AccessToken == "" || token.TokenType != "Bearer" || token.RefreshToken != "" || token.Scope != model.ApiKeyScopeAuthKeys ||
		token.ExpiresIn != int(time.Hour/time.Second) {
		t.Fatalf("the Team OAuth grant did not issue the scoped one-hour token: HTTP %d", response.StatusCode)
	}
	claims, err := oauth.VerifyOauthClientToken(token.AccessToken)
	if err != nil || claims == nil || claims.NetworkId != self.NetworkId || claims.MemberId != self.MemberId ||
		claims.OauthClientId != self.Id || claims.Scope != model.ApiKeyScopeAuthKeys ||
		claims.ExpiresAt.Sub(claims.IssuedAt.Time) != time.Hour {
		t.Fatal("the OAuth token did not bind the Team, its Owner, and its scoped client")
	}

	const hour = int64(time.Hour / time.Second)
	args := &model.CreateAuthKeyArgs{
		Tags:            []string{hex.EncodeToString(tagId.Bytes())},
		DurationSeconds: hour + 1,
		MaxUses:         1,
		Ephemeral:       true,
	}
	status, body, err := api.Call(ctx, http.MethodPost, "/network/auth-keys", "Bearer "+token.AccessToken, args)
	var refused model.CreateAuthKeyResult
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &refused) != nil ||
		refused.AuthKey != "" || refused.AuthKeyId != nil || refused.Error == nil ||
		refused.Error.Message != "An OAuth client's auth key lives at most 3600 seconds." {
		t.Fatalf("the OAuth key lifetime limit did not refuse the longer key: HTTP %d", status)
	}
	args.DurationSeconds = hour
	status, body, err = api.Call(ctx, http.MethodPost, "/network/auth-keys", "Bearer "+token.AccessToken, args)
	var minted model.CreateAuthKeyResult
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &minted) != nil || minted.Error != nil ||
		minted.AuthKeyId == nil || minted.AuthKey == "" {
		t.Fatalf("the OAuth client did not mint the one-hour tagged key: HTTP %d", status)
	}
	key, err := model.PeekAuthKey(ctx, minted.AuthKey)
	if err != nil || key == nil || key.AuthKeyId != *minted.AuthKeyId || key.NetworkId != self.NetworkId ||
		key.CreatorUserId != self.UserId || !key.Ephemeral || key.MaxUses != 1 || key.UseCount != 0 ||
		key.ExpireTime.Sub(key.CreateTime) != time.Hour || len(key.TagIds) != 1 ||
		!bytes.Equal(key.TagIds[0], tagId.Bytes()) {
		t.Fatal("the hosted store did not hold the scoped one-hour ephemeral key")
	}
	return minted.AuthKey
}

// Keeps the world's service signers while installing an issuer key for this private grant.
func installUserCiOauthSigner(t testing.TB) func() {
	t.Helper()
	serviceKey, err := oauth.SigningKeyOf(oauth.SignerKeySetService)
	if err != nil {
		t.Fatalf("load the world's service signing key: %v", err)
	}
	mcpKey, err := oauth.SigningKeyOf(oauth.SignerKeySetMcp)
	if err != nil {
		t.Fatalf("load the world's MCP signing key: %v", err)
	}
	adminKey := oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetAdmin)
	return oauth.Testing_SetSignerKeys(adminKey, serviceKey, mcpKey)
}

// Another native runner verifies the preceding output and signs a distinct result before going silent.
func runUserCiOauthJob(
	ctx context.Context,
	t testing.TB,
	team *WorldTeam,
	binary string,
	transport *http.Transport,
	anchor *sidecar.SidecarEnrollAnchor,
	tagId sidecar.Id,
	key string,
	project, private *sidecar.EvsRepo,
	outputPath, result string,
	written *sidecar.EvsFileInfo,
	before map[server.Id]bool,
	firstIdentity *sidecar.SidecarIdentity,
	replies <-chan userCiLeaseReply,
	qualification *userStart3Qualification,
) (sidecar.Id, string) {
	t.Helper()
	owner := team.Owner.Devices()[0]
	runner := startUserCiRunner(ctx, t, binary, owner.Settings, transport, anchor)
	stopped := false
	defer func() {
		if !stopped {
			runner.close(t)
		}
	}()
	path := runner.writeKey(t, key)
	output, err := runner.connect(ctx, path)
	if err != nil || !userStartEnrolled.MatchString(output) || strings.Contains(output, key) {
		t.Fatal("the second native runner did not enroll with the OAuth-minted key")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the OAuth-minted token file remained after enrollment: %v", err)
	}
	lease := nextUserCiLease(ctx, t, replies)
	identity := awaitUserCiIdentity(ctx, t, runner.core)
	if lease.status != http.StatusOK || lease.enrolled.Close == "" || sidecar.Id(lease.enrolled.ClientId) != identity.ClientId ||
		lease.enrolled.ApprovalState != model.NetworkEnrollApprovalStatePending || identity.NetworkId != sidecar.Id(team.NetworkId) ||
		identity.SidecarId == firstIdentity.SidecarId || identity.ClientId == firstIdentity.ClientId {
		t.Fatal("the OAuth-minted key did not create an independent ephemeral Team runner")
	}
	projectFiles, _ := admitUserCiRunner(ctx, t, team, owner, runner, identity, tagId, project, private)
	if readUserCiInput(ctx, t, projectFiles, outputPath) != result {
		t.Fatal("the later CI job did not read the preceding build")
	}
	var content bytes.Buffer
	read, err := projectFiles.ReadVersion(ctx, &sidecar.EvsReadArgs{
		Path: outputPath, Version: written.Version, Fresh: true,
	}, &content)
	if err != nil || read == nil || content.String() != result || read.PushId != written.PushId ||
		read.CommitVersion != written.CommitVersion || read.SignerSidecarId != firstIdentity.SidecarId {
		t.Fatalf("the later CI job did not independently verify the preceding runner's signed version: %v", err)
	}

	const secondPath = "out/second-result.txt"
	const secondResult = "verified the preceding build"
	second, err := projectFiles.Write(ctx, &sidecar.EvsWriteArgs{
		Path: secondPath, Content: strings.NewReader(secondResult), Size: int64(len(secondResult)),
	})
	if err != nil || second == nil || second.PushId == (sidecar.Id{}) || second.Version <= written.CommitVersion {
		t.Fatalf("the second CI job did not sign a distinct build result: %v", err)
	}
	clientId := lease.enrolled.ClientId
	active, err := worldNetworkActiveClientIds(ctx, team.NetworkId)
	if err != nil || len(active) != len(before)+1 || !active[clientId] {
		t.Fatalf("the second CI job did not have its own hosted lease: %v", err)
	}
	for id := range before {
		if !active[id] {
			t.Fatal("the second CI job displaced an existing active client")
		}
	}

	// Close local transport without submitting the hosted close capability.
	runner.close(t)
	stopped = true
	awaitUserCiSilentReap(ctx, t, team, clientId, before)
	verifyUserCiReapTick(ctx, t, team, owner, project.RepoId(), firstIdentity.SidecarId, identity.SidecarId)

	content.Reset()
	retained, err := project.ReadHead(ctx, &sidecar.EvsReadArgs{Path: secondPath, Fresh: true}, &content)
	if err != nil || retained == nil || content.String() != secondResult || retained.PushId != second.PushId ||
		retained.CommitVersion != second.Version || retained.Version != second.PathVersion || retained.SignerSidecarId != identity.SidecarId {
		t.Fatalf("after the lease reap the Owner could not verify the signed second build result: %v", err)
	}
	qualification.checkOutput(ctx, t, team.world, userStart3AfterReap, owner, project, secondPath, secondResult, second, identity.SidecarId)
	return identity.SidecarId, secondPath
}

// Runs the hosted worker at its normal boundaries using the job's actual stored activity time.
func awaitUserCiSilentReap(ctx context.Context, t testing.TB, team *WorldTeam, clientId server.Id, before map[server.Id]bool) {
	t.Helper()
	readyCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	check := time.NewTicker(100 * time.Millisecond)
	defer check.Stop()
	var lastActivity time.Time
	for {
		var seen time.Time
		var disconnected *time.Time
		var connected bool
		var readErr error
		server.Db(readyCtx, func(conn server.PgConn) {
			readErr = conn.QueryRow(readyCtx, `
				SELECT lease.seen_time,
				       (SELECT MAX(disconnect_time) FROM network_client_connection WHERE client_id = lease.client_id),
				       EXISTS (SELECT 1 FROM network_client_connection WHERE client_id = lease.client_id AND connected)
				FROM network_client_lease AS lease
				WHERE lease.client_id = $1
			`, clientId).Scan(&seen, &disconnected, &connected)
		})
		if readErr != nil || seen.IsZero() {
			t.Fatalf("the unattended runner did not retain its hosted lease: %v", readErr)
		}
		if !connected {
			lastActivity = seen
			if disconnected != nil && disconnected.After(lastActivity) {
				lastActivity = *disconnected
			}
			break
		}
		select {
		case <-check.C:
		case <-readyCtx.Done():
			t.Fatalf("the silent CI job's hosted transport did not disconnect: %v", readyCtx.Err())
		}
	}

	settings := model.DefaultNetworkClientLeaseSettings()
	if settings.ReapAfter != 35*time.Minute || settings.ReapInterval != time.Minute {
		t.Fatal("the private hosted worker does not use the documented CI lease schedule")
	}
	cutoff := lastActivity.Add(settings.ReapAfter)
	early, err := model.ReapEphemeralClients(ctx, cutoff, nil, settings)
	if err != nil || early == nil || early.ReapedCount != 0 {
		t.Fatalf("the hosted worker reaped a CI job before its next interval: %v", err)
	}
	active, err := worldNetworkActiveClientIds(ctx, team.NetworkId)
	if err != nil || !active[clientId] {
		t.Fatalf("the CI job was no longer active at the exact inactivity cutoff: %v", err)
	}
	due, err := model.ReapEphemeralClients(ctx, cutoff.Add(settings.ReapInterval), nil, settings)
	if err != nil || due == nil || due.ReapedCount != 1 {
		t.Fatalf("the next hosted pass did not reap the silent CI job: %v", err)
	}
	active, err = worldNetworkActiveClientIds(ctx, team.NetworkId)
	if err != nil || !maps.Equal(active, before) {
		t.Fatalf("the hosted reap did not restore precisely the original clients: %v", err)
	}
	var remains bool
	var readErr error
	server.Db(ctx, func(conn server.PgConn) {
		readErr = conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM network_client_lease WHERE client_id = $1)", clientId).Scan(&remains)
	})
	if readErr != nil || remains {
		t.Fatalf("the reaped runner still has a hosted lease: %v", readErr)
	}
}

// Publishes the network's reap tick through the hosted issuer and checks the Owner's verified projection.
func verifyUserCiReapTick(ctx context.Context, t testing.TB, team *WorldTeam, owner *sidecart3.T3Device,
	projectId, firstRunnerId, secondRunnerId sidecar.Id,
) {
	t.Helper()
	config := owner.Follower().Client()
	const noRevoke = uint64(0)
	before := config.State()
	if before == nil || before.SidecarRow(secondRunnerId) == nil ||
		before.SidecarRow(secondRunnerId).GetRevokedAt() != noRevoke {
		t.Fatal("the Owner did not have the silent runner's standing signed admission before the tick")
	}
	worker := session.NewLocalClientSession(ctx, "", nil)
	defer worker.Cancel()
	tick, err := model.PublishConfigLogTickTask(&model.AppendConfigLogTickArgs{NetworkId: team.NetworkId}, worker)
	if err != nil || tick == nil || tick.N == nil || *tick.N <= before.Pin().GetVersion() {
		t.Fatalf("the hosted issuer did not file a new reap tick: %v", err)
	}
	observeCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	after, err := config.WaitFor(observeCtx, *tick.N)
	if err != nil || after == nil {
		t.Fatalf("the Owner did not follow the issuer's reap tick: %v", err)
	}
	firstRow := after.SidecarRow(firstRunnerId)
	secondRow := after.SidecarRow(secondRunnerId)
	ownerRow := after.SidecarRow(owner.Sidecar().Identity().SidecarId)
	if firstRow == nil || firstRow.GetRevokedAt() == noRevoke ||
		secondRow == nil || secondRow.GetRevokedAt() != *tick.N ||
		ownerRow == nil || ownerRow.GetRevokedAt() != noRevoke {
		t.Fatal("the Owner's signed projection did not revoke both finished runners and preserve the Owner")
	}
	acl, err := after.Acl()
	if err != nil {
		t.Fatalf("read the Owner's policy at the reap tick: %v", err)
	}
	for _, runnerId := range []sidecar.Id{firstRunnerId, secondRunnerId} {
		access := acl.EvsAccess(sidecar.AclSidecarSubject(runnerId), projectId, sidecar.AclTokenAudienceEvs, time.Now())
		if access.Rights != 0 || access.Reason != sidecar.AclReasonRevoked {
			t.Fatal("a reaped CI runner retained its signed project scope")
		}
	}
}

// Ana approves the runner's exact tag. The runner follows the signed row
// and obtains a wrapped project reader without becoming a group leaf.
func admitUserCiRunner(ctx context.Context, t testing.TB, team *WorldTeam, owner *sidecart3.T3Device, runner *userCiRunner,
	identity *sidecar.SidecarIdentity, tagId sidecar.Id, project, private *sidecar.EvsRepo,
) (*sidecar.EvsRepo, *sidecar.EvsRepo) {
	t.Helper()
	// Ana files the fixture's tagged admission from her consented owner device.
	pin, err := team.FileStatement(ctx, owner, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
		NetworkId:         identity.NetworkId.Bytes(),
		SidecarId:         identity.SidecarId.Bytes(),
		IdentityPublicKey: identity.IdentityPublicKey,
		IdentityAlg:       model.SidecarIdentityAlgDouble,
		TagIds:            [][]byte{tagId.Bytes()},
		Ephemeral:         true,
		NotAfter:          time.Now().Add(time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("Ana admits the tagged runner: %v", err)
	}
	replica, err := runner.core.OpenMemberReplica(ctx)
	if err != nil {
		t.Fatalf("start the runner's hosted member replica: %v", err)
	}
	follower := runner.core.ConfigFollower()
	followCtx, cancelFollow := context.WithTimeout(ctx, time.Minute)
	defer cancelFollow()
	config, err := follower.WaitStanding(followCtx)
	if err != nil {
		t.Fatalf("the ephemeral runner follows the team's log: %v (%+v)", err, follower.Status())
	}
	state, err := config.WaitFor(ctx, pin.GetVersion())
	if err != nil || state == nil || !state.OnChain(pin) {
		t.Fatalf("the runner applies its admission: %v", err)
	}
	row := state.SidecarRow(identity.SidecarId)
	_, leaf := state.LeafRank(identity.SidecarId)
	if row == nil || !row.GetEphemeral() || len(row.GetTagIds()) != 1 || !bytes.Equal(row.GetTagIds()[0], tagId.Bytes()) ||
		len(row.GetMemberId()) != 0 || !bytes.Equal(row.GetSponsor(), team.Owner.MemberId.Bytes()) || leaf {
		t.Fatal("the signed runner row did not hold exactly tag:ci as an ephemeral non-leaf")
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	subject := sidecar.AclSidecarSubject(identity.SidecarId)
	granted := acl.EvsAccess(subject, project.RepoId(), sidecar.AclTokenAudienceEvs, time.Now()).Rights
	unshared := acl.EvsAccess(subject, private.RepoId(), sidecar.AclTokenAudienceEvs, time.Now()).Rights
	if !granted.Has(sidecar.AclEvsRead) || !granted.Has(sidecar.AclEvsWrite) || unshared != 0 {
		t.Fatal("the runner's signed scope did not separate the project and unshared repos")
	}

	holders, err := sidecar.KeyHolders(state, project.RepoId(), time.Now())
	if err != nil || !slices.ContainsFunc(holders, func(holder sidecar.GkmHolder) bool {
		return holder.Kind == sidecar.GkmHolderAgent && bytes.Equal(holder.Id, identity.SidecarId.Bytes())
	}) {
		t.Fatalf("the project key does not name the runner as a wrapped reader: %v", err)
	}

	files := replica.Evs()
	if files == nil {
		t.Fatal("the verified runner has no EVS client")
	}
	return files.Repo(project.RepoId()), files.Repo(private.RepoId())
}

// Reads on the runner once the owner's late wrap for this repo has reached it.
func readUserCiInput(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	ready := time.NewTicker(250 * time.Millisecond)
	defer ready.Stop()
	for {
		var content bytes.Buffer
		_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &content)
		if err == nil {
			return content.String()
		}
		if !errors.Is(err, sidecar.ErrGkmKeyMissing) && !errors.Is(err, sidecar.ErrGkmUnavailable) {
			t.Fatalf("the runner reads the tagged repo input: %v", err)
		}
		select {
		case <-ready.C:
		case <-ctx.Done():
			t.Fatalf("the runner did not receive the tagged repo's key: %v", err)
		}
	}
}

// The status and private close capability returned by the real enrollment handler.
type userCiLeaseReply struct {
	status   int
	enrolled model.NetworkEnrollResult
}

// Waits for the enrollment observed on the hosted API.
func nextUserCiLease(ctx context.Context, t testing.TB, replies <-chan userCiLeaseReply) userCiLeaseReply {
	t.Helper()
	select {
	case reply := <-replies:
		return reply
	case <-ctx.Done():
		t.Fatalf("runner enrollment did not reach the hosted API: %v", ctx.Err())
		return userCiLeaseReply{}
	}
}

// Waits for the enrolled identity to be visible through the runner's own core.
func awaitUserCiIdentity(ctx context.Context, t testing.TB, running *sidecar.Sidecar) *sidecar.SidecarIdentity {
	t.Helper()
	changed := make(chan struct{}, 1)
	remove := running.AddEventCallback(func(sidecar.SidecarEvent) {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	defer remove()
	for {
		if identity := running.Identity(); identity != nil {
			return identity
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the runner did not adopt its enrolled identity: %v", ctx.Err())
		}
	}
}

// A private CONNECT proxy admits only the fixture's HTTPS origins and uses independently verified TLS on each hop.
func startUserCiProxy(t testing.TB, settings *sidecar.SidecarSettings, upstream http.RoundTripper, extraOrigins ...string) (*http.Transport, *sidecartest.InterceptingProxy) {
	t.Helper()
	hosts := map[string]bool{}
	origins := append([]string{settings.ApiUrl, settings.AuthUrl, settings.EvsUrl, settings.GkmUrl}, extraOrigins...)
	for _, origin := range origins {
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" {
			t.Fatalf("invalid CI fixture origin: %v", err)
		}
		hosts[parsed.Hostname()] = true
	}
	certificate, root := s12SdkCertificate(t, hosts)
	rootPem, err := os.ReadFile(root)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(rootPem) {
		t.Fatal("the CI fixture has no HTTPS root")
	}
	ingress := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hosts[r.Host] {
			http.NotFound(w, r)
			return
		}
		request, err := caseIngressRequest(w, r)
		if err != nil {
			t.Errorf("answer while the request is read: %v", err)
			http.Error(w, "CI fixture request failed", http.StatusInternalServerError)
			return
		}
		request.URL.Scheme, request.URL.Host = "https", r.Host
		reply, err := upstream.RoundTrip(request)
		if err != nil {
			http.Error(w, "CI fixture request failed", http.StatusBadGateway)
			return
		}
		defer reply.Body.Close()
		for name, values := range reply.Header {
			w.Header()[name] = values
		}
		w.WriteHeader(reply.StatusCode)
		io.Copy(w, reply.Body)
	}))
	ingress.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	ingress.StartTLS()
	t.Cleanup(ingress.Close)

	proxySettings := sidecartest.DefaultInterceptingProxySettings()
	proxySettings.TargetRoots = roots
	proxySettings.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || !hosts[host] || port != "443" {
			return nil, errors.New("the destination is outside the CI fixture")
		}
		return (&net.Dialer{}).DialContext(ctx, network, ingress.Listener.Addr().String())
	}
	proxy, err := sidecartest.NewInterceptingProxy(nil, proxySettings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(proxy.Close)
	proxyAddress, err := proxy.Listen()
	if err != nil {
		t.Fatal(err)
	}
	proxyUrl, err := url.Parse(proxyAddress)
	if err != nil {
		t.Fatal(err)
	}
	clientRoots := x509.NewCertPool()
	clientRoots.AddCert(proxy.Certificate())
	transport := &http.Transport{Proxy: http.ProxyURL(proxyUrl), TLSClientConfig: &tls.Config{RootCAs: clientRoots, MinVersion: tls.VersionTLS12}}
	t.Cleanup(transport.CloseIdleConnections)
	return transport, proxy
}

// The private exchange continues to host connect while all runner API traffic uses HTTPS through the proxy.
type userCiPlatform struct {
	sidecar.SidecarPlatform
	transport http.RoundTripper
}

// Supplies the runner's proxied API transport to the core.
func (self *userCiPlatform) ApiTransport() http.RoundTripper {
	return self.transport
}

// A memory-only host with no account credential.
type userCiHost struct {
	store    sidecar.SidecarStore
	keyStore sidecar.SidecarKeyStore
}

// The runner's local, memory-only store.
func (self *userCiHost) Store() sidecar.SidecarStore { return self.store }

// The runner's memory-only key store.
func (self *userCiHost) KeyStore() sidecar.SidecarKeyStore { return self.keyStore }

// The auth key is the runner's sole enrollment credential.
func (self *userCiHost) TokenSource() sidecar.SidecarTokenSource { return nil }

// One isolated native CLI profile and its fixture daemon.
type userCiRunner struct {
	binary   string
	dir      string
	instance *sidecar.SidecarInstance
	core     *sidecar.Sidecar
	daemon   *sidecar.Daemon
	done     chan error
}

// Points the normal CLI enroll RPC at a memory-only core with the fixture's URLs and trusted genesis.
func startUserCiRunner(ctx context.Context, t testing.TB, binary string, template *sidecar.SidecarSettings, transport http.RoundTripper, anchor *sidecar.SidecarEnrollAnchor) *userCiRunner {
	t.Helper()
	dir, err := os.MkdirTemp("", "ur-ci-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	settings := *template
	connectSettings := *template.Connect
	connectSettings.Platform = &userCiPlatform{SidecarPlatform: template.Connect.Platform, transport: transport}
	settings.Connect = &connectSettings
	settings.Instance = "ci"
	keyStore := sidecar.NewSidecarMemoryKeyStore()
	instance, err := sidecar.NewSidecarInstance(ctx, &sidecar.SidecarInstanceArgs{Backend: sidecar.NewSidecarMemoryBackend(), KeyStore: keyStore, Settings: &settings})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(instance.Close)
	if err := instance.Unlock(nil); err != nil {
		t.Fatal(err)
	}
	core, err := sidecar.NewSidecar(ctx, &userCiHost{store: instance.Store(nil), keyStore: keyStore}, nil, &settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(core.Close)
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{Instance: "ci", Home: dir, StateDirectory: dir,
		Version: sidecar.Version, SocketPath: filepath.Join(dir, "ur", "ci.sock"), Local: settings.LocalSettings})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(daemon.Close)
	if err := daemon.RegisterMethod(&sidecar.DaemonMethod{Name: "enroll", Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
		var params struct {
			AuthKey   string `json:"auth_key"`
			Ephemeral bool   `json:"ephemeral"`
		}
		if err := json.Unmarshal(call.Params, &params); err != nil || !params.Ephemeral || params.AuthKey == "" {
			return nil, errors.New("the runner needs a token-file key and ephemeral enrollment")
		}
		if err := core.Enroll(ctx, &sidecar.SidecarEnrollCredential{AuthKey: params.AuthKey, Ephemeral: true, Anchor: anchor}); err != nil {
			return nil, err
		}
		// as ur's own daemon answers (urEnrollReply): the network by its id and the name its token gives, and the generation
		return map[string]any{"generation": core.BoundGeneration(), "network_id": core.NetworkId(), "network": core.TokenNetworkName()}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	runner := &userCiRunner{binary: binary, dir: dir, instance: instance, core: core, daemon: daemon, done: make(chan error, 1)}
	go func() { runner.done <- daemon.Run() }()
	return runner
}

// A setup step writes the key into this isolated profile with owner-only permissions.
func (self *userCiRunner) writeKey(t testing.TB, key string) string {
	t.Helper()
	path := filepath.Join(self.dir, "enroll-key")
	if err := os.WriteFile(path, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The key lives in the file so the native process's arguments and regular environment carry only its path.
func (self *userCiRunner) connect(ctx context.Context, path string, extraEnv ...string) (string, error) {
	command := exec.CommandContext(ctx, self.binary, "connect", "--token-file="+path, "--ephemeral")
	command.Dir = self.dir
	command.Env = append([]string{"HOME=" + self.dir, "XDG_RUNTIME_DIR=" + self.dir, "XDG_CONFIG_HOME=" + self.dir,
		"XDG_STATE_HOME=" + self.dir, "UR_INSTANCE=ci", "TERM=dumb"}, extraEnv...)
	output, err := caseTyped(command).CombinedOutput()
	casePrinted(command, string(output))
	return string(output), err
}

// Stops the local daemon and its in-memory replica before the user's world closes.
func (self *userCiRunner) close(t testing.TB) {
	t.Helper()
	self.daemon.Close()
	if err := <-self.done; err != nil {
		t.Errorf("close the CI control listener: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := self.core.CloseAndWait(ctx); err != nil {
		t.Errorf("close the ephemeral core: %v", err)
	}
	self.instance.Close()
}
