//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-3's pre-approved key (DESIGN 5.6, 7.8, 7.9) with the stock `ur`: Ana's phone makes the key and its Delegation, a
// CI job's machine admits itself by the key's client-only bundle with nobody to approve it, and works as its tag alone.
// The world and the job's steps are user_start_ci_stock_test.go's.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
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
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// A job's key admits its machine by itself: from the file alone, once, as tag:ci and with the Delegation's end, on a
// hosted log and on the store of Ana's NAS, where no one compares a number. The bundle reaches no request, log, record
// or server. Once Ana ends a key's Delegation, its copy admits nothing and leaves nothing.
func TestE2eUserStart3PreApprovedKeyAdmitsItsDevice(t *testing.T) {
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
		world.OpenDevices(ctx, t)
		world.openTeam(t)
		world.allowCi(ctx, t)
		phone, laptop := world.Phone.app, world.Laptop
		phoneId := phone.Core().Identity().SidecarId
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

		key, delegationId := world.makePreApprovedKey(t)
		_, bundle, _ := strings.Cut(key, "#")

		// on the command line, where the shell keeps it, it is refused with nothing sent and none of it said back
		job := world.openRunner(t, "first job", world.Ingress.proxyFor(t, "first job"))
		refused, err := job.run(ctx, "connect", "--token="+key, "--ephemeral")
		if err == nil || !strings.Contains(refused, "--token-file") || strings.Contains(refused, bundle) || len(world.Ingress.Calls(job.Name, "", "")) != 0 {
			t.Errorf("a pre-approved key on the command line: %v %s", err, sidecar.RedactAuthKey(refused))
		}

		// from its file it enrolls, and nobody admits it; a call of the job to its vault host fails on the way, or on a store of
		// Dana's own the one that asks where the network is
		failing := userVariantFault{Device: job.Name, Service: "evs"}
		if run.Variant == userVariantStore {
			failing = userVariantFault{Device: job.Name, Service: "api", PathPrefix: "/sidecar/sync/core"}
		}
		disturbed := run.DisturbDevice(t, world.userVariantWorld, 0, 1, failing)
		world.enroll(ctx, t, job, world.writeKey(t, job, key), key)
		row := world.awaitPreApproved(ctx, t, job)
		delegation := phone.Core().ConfigFollower().Client().State().Delegation(delegationId)
		if delegation == nil || delegation.GetAdmissions() != 1 || delegation.GetMaxAdmits() != 1 {
			t.Fatalf("the key's Delegation: %+v", delegation)
		}
		if !bytes.Equal(row.GetDelegationId(), delegationId) || row.GetNotAfter() != delegation.GetNotAfter() || !row.GetEphemeral() ||
			len(row.GetMemberId()) != 0 || len(row.GetTagIds()) != 1 || !bytes.Equal(row.GetTagIds()[0], world.tagId.Bytes()) {
			t.Errorf("the job's admission is not its Delegation's: %+v", row)
		}
		if _, leaf := phone.Core().ConfigFollower().Client().State().LeafRank(job.Binding.SidecarId); leaf {
			t.Error("the job is a group's leaf")
		}
		job.AwaitStorage(ctx, t, world.mode())
		job.AwaitConfig(ctx, t, row.GetAdmittedAt())
		disturbed()

		// it reads by the wrap of its Delegation, and works as its tag
		result := privacy.Capture.CanaryText("build result")
		journey.awaitRepo(ctx, t, job)
		built := world.build(ctx, t, journey, job, "result.txt", input, result, privacy.Capture.CanaryText("build message"))
		world.awaitResult(ctx, t, journey.repoId, "result.txt", built, job)
		world.checkNothingOf(ctx, t, job, private)

		// the key was good for one machine, though a copy of it keeps the bundle
		spent := world.openRunner(t, "spent job", world.Ingress.proxyFor(t, "spent job"))
		output := world.refusePreApproved(ctx, t, spent, key)
		world.end(ctx, t, job)

		// once Ana ends its Delegation in the app, a key nobody used admits nothing, though api still takes its bearer
		names := map[sidecar.Id]string{phoneId: "phone", laptop.Binding.SidecarId: "laptop", job.Binding.SidecarId: "first job"}
		statements := []string{"delegation by phone", "sidecar_admit by " + caseDelegationSigner}
		if !community {
			ended, endedId := world.makePreApprovedKey(t)
			revoked, err := world.team.RevokeAuthKey(`{"delegation_id":"` + hex.EncodeToString(endedId) + `"}`)
			if act := userDecTeamAct(t, "the Delegation's end", revoked, err); !act.Ok {
				t.Fatalf("the app did not end the key's Delegation: %s %s", act.Code, act.Message)
			}
			late := world.openRunner(t, "late job", world.Ingress.proxyFor(t, "late job"))
			world.refusePreApproved(ctx, t, late, ended)
			if jobs, err := world.jobs(ctx); err != nil || len(jobs) != 0 {
				t.Errorf("a refused machine left %d clients: %v", len(jobs), err)
			}
			statements = append(statements, "delegation by phone", "delegation_revoke by phone")
			_, endedBundle, _ := strings.Cut(ended, "#")
			closing.settings.Privacy.UnshownKindReasons["ended key's bundle"] = "as the first key's"
			closing.Plant(world.World.T3().Net().Capture(), "ended key's bundle", endedBundle)
		}

		privacy.Check(ctx, t)
		capture := world.World.T3().Net().Capture()
		const unshown = "the app answers a new key once, and the case keeps its bundle out of everything it records"
		closing.settings.Privacy.UnshownKindReasons["auth key's bundle"] = unshown
		closing.Plant(capture, "auth key's bundle", bundle)
		closing.Plant(capture, "build input", input)
		closing.Plant(capture, "build result", result)
		evs := phone.Core().EvsClient().Repo(sidecar.Id(journey.repoId.Bytes()))
		closing.Screens().Reads("phone", "build result", func(ctx context.Context) (string, error) {
			var content bytes.Buffer
			_, err := evs.ReadHead(ctx, &sidecar.EvsReadArgs{Path: "result.txt", Fresh: true}, &content)
			return content.String(), err
		})
		closing.Screens().Says("phone", "build result", built)
		closing.Screens().Showed("first job", "key on the command line", refused)
		closing.Screens().SaysError("first job", "key on the command line", "a pre-approved auth key is not taken on the command line", "--token-file")
		closing.Screens().Showed("spent job", "connect", sidecar.RedactAuthKey(output))
		closing.Screens().SaysError("spent job", "connect", "the auth key is not valid", "Make a new key")
		closing.Effects().Refused("lease", "spent key")
		closing.Effects().Read("lease", func(ctx context.Context) ([]string, error) { return world.jobs(ctx) })
		admitter, opening := userStore1Owner, []string{}
		if community {
			admitter = world.Nas.Name
			names[world.Nas.Binding.SidecarId] = admitter
			opening = append(opening, "indexer_set by "+admitter)
		} else {
			names[world.Owner.Sidecar().Identity().SidecarId] = admitter
		}
		closing.expect(&caseNetwork{
			network: world.Network, client: phone.Core().ConfigFollower().Client(), community: community, reached: true, deviceNames: names,
			files: []*caseRepoFile{
				{repo: evs, path: userStart3InputPath, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(input)}}},
				{repo: evs, path: "result.txt", versions: []*caseFileWrite{{deviceName: "first job", byteCount: len(built)}}},
			},
			statements: slices.Concat(opening, []string{"sidecar_admit by " + admitter, "sidecar_admit by " + admitter,
				"repo_create by laptop", "repo_create by laptop", "repo_grant by phone"}, statements),
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The pre-approved, ephemeral, one-use key for tag:ci that Ana makes in the app, and its Delegation's id. Its log holds
// exactly the key's tag, uses and expiry as the app answers.
func (self *userStart3World) makePreApprovedKey(t testing.TB) (string, []byte) {
	t.Helper()
	request, err := json.Marshal(map[string]any{"duration_seconds": int64(self.limits.KeyLife / time.Second), "max_uses": 1, "ephemeral": true,
		"pre_approved": true, "tags": []string{hex.EncodeToString(self.tagId.Bytes())}})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := self.team.CreateAuthKey(string(request))
	made := userDecTeamAct(t, "Ana's new pre-approved key", answer, err)
	if !made.Ok {
		t.Fatalf("the app made no pre-approved key: %s %s", made.Code, made.Message)
	}
	authKey, err := sidecar.ParseAuthKey(made.AuthKey, nil)
	if err != nil || authKey.Bundle() == nil {
		t.Fatalf("the app's key carries no bundle: %v", err)
	}
	delegationId := bytes.Clone(authKey.Bundle().DelegationId)
	authKey.Erase()
	row := self.Phone.app.Core().ConfigFollower().Client().State().Delegation(delegationId)
	if row == nil || row.GetMaxAdmits() != 1 || row.GetAdmissions() != 0 || len(row.GetTagAtoms()) != 1 || !bytes.Equal(row.GetTagAtoms()[0], self.tagId.Bytes()) ||
		self.Now().Add(self.limits.KeyLife+time.Minute).UnixMilli() < row.GetNotAfter() {
		t.Fatalf("the key's Delegation: %+v", row)
	}
	return made.AuthKey, delegationId
}

// The job's row on Ana's phone, once the job admitted itself.
func (self *userStart3World) awaitPreApproved(ctx context.Context, t testing.TB, runner *userVariantNative) *bridge.SidecarRow {
	t.Helper()
	client := self.Phone.app.Core().ConfigFollower().Client()
	var row *bridge.SidecarRow
	userRecoveryWait(ctx, t, "the "+runner.Name+"'s own admission", func() (bool, error) {
		if err := client.CatchUp(ctx); err != nil {
			return false, err
		}
		row = client.State().SidecarRow(runner.Binding.SidecarId)
		return row != nil, nil
	})
	return row
}

// The job reads nothing of a repo its tag was not given: `ur evs ls` and `ur evs export` fail, and the bare repository
// an export begins holds no object and no ref.
func (self *userStart3World) checkNothingOf(ctx context.Context, t testing.TB, runner *userVariantNative, private *sdk.Id) {
	t.Helper()
	copied := filepath.Join(runner.dir, "copied")
	for _, arguments := range [][]string{{"evs", "ls", private.String()}, {"evs", "export", private.String(), copied}} {
		if output, err := self.refused(ctx, runner, arguments...); err == nil {
			t.Errorf("ur %s ended well on the %s:\n%s", strings.Join(arguments, " "), runner.Name, output)
		}
	}
	for _, folder := range []string{"objects", "refs"} {
		err := filepath.WalkDir(filepath.Join(copied, folder), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() {
				t.Errorf("the %s copied %s of a repo it was not given", runner.Name, strings.TrimPrefix(path, copied))
			}
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Error(err)
		}
	}
}

// `ur connect` with a key that admits nothing: it fails, unlinks the key's file, says none of the key and leaves the
// machine without an identity. Answers what it said.
func (self *userStart3World) refusePreApproved(ctx context.Context, t testing.TB, runner *userVariantNative, key string) string {
	t.Helper()
	path := self.writeKey(t, runner, key)
	output, err := runner.run(ctx, "connect", "--token-file="+path, "--ephemeral")
	_, bundle, _ := strings.Cut(key, "#")
	if err == nil || strings.Contains(output, "enrolled") || strings.Contains(output, key) || strings.Contains(output, bundle) {
		t.Errorf("the %s connected with a key that admits nothing: %v %s", runner.Name, err, sidecar.RedactAuthKey(output))
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused %s keeps its key's file: %v", runner.Name, err)
	}
	runner.EndSpawned(ctx, t)
	return output
}
