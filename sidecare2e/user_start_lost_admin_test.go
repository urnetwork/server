//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// START-4's Also case of a lost phone that belongs to an Admin of a team: its removal takes two of the team's three
// signers, and the phone is out of use from the first.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// The command an Admin runs to sign a removal another began.
var userStart4ApproveLine = regexp.MustCompile(`ur approve ([0-9a-f]{64})`)

// What the command that begins the removal says at once, whether or not its device has read the proposal's own entry by
// then, which is what names those who may sign.
var userStart4SignedLine = regexp.MustCompile(`has not taken effect: it waits for (another|one more) Owner's or Admin's signature.* It lapses on \d{4}-\d\d-\d\d \d\d:\d\d UTC\.`)

// What the Admin who began the removal reads until another signs: whose signature may still count, and until when.
var userStart4WaitsLine = regexp.MustCompile(`has not taken effect: it waits for one more Owner's or Admin's signature \([^,()]+, [^,()]+\): .* It lapses on \d{4}-\d\d-\d\d \d\d:\d\d UTC\.`)

// Ana owns acme, and Ben and Cleo are its Admins, two of the three signing. Ben loses his phone and removes it on his
// laptop: the phone is suspended at once and reads and writes nothing, but it is still a device of acme's. Ben's laptop
// cannot sign twice, and says that the removal waits for Ana or Cleo and until when, and once it took effect says that
// it did. Cleo reads the proposal on her laptop and approves it, and the phone is removed. With chaos Cleo's
// signature gets no answer from api and is sent again, or evs takes the new plan and its answer is lost.
func TestE2eUserStart4AdminsPhoneNeedsSigners(t *testing.T) {
	run := newUserVariantRun(t, "START-4", userVariantHosted)
	requireUserSdkFixture(t)
	binary := os.Getenv("UR_S5_NATIVE_BINARY")
	if binary == "" {
		t.Skip("set UR_S5_NATIVE_BINARY to the paired native ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("UR_S5_NATIVE_BINARY must be an absolute path")
	}
	closing := newCaseClose(t, "START-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		defer worldRunConfigLogEffects(world.T3().Context())()
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags = "acme", 1, nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			world.FailProgress(t, "make acme", err, nil)
		}
		ana := team.Owner.Devices()[0]
		benMember, ben := addUserTeam5Member(ctx, t, world, team, ana, "ben")
		cleoMember, cleo := addUserTeam5Member(ctx, t, world, team, ana, "cleo")
		phone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(benMember.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, ben, phone.app)
		lostId := phone.app.Core().Identity().SidecarId

		created, err := team.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		repoId := created.RepoId()
		if _, err := team.Grant(ctx, ana, repoId, benMember.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatal(err)
		}
		admins, err := team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_ADMIN_SET, &protocol.AdminSet{
			Owners: [][]byte{team.Owner.MemberId.Bytes()}, Admins: [][]byte{benMember.MemberId.Bytes(), cleoMember.MemberId.Bytes()}, Threshold: 2,
		})
		if err != nil {
			t.Fatalf("make Ben and Cleo Admins, two of three to sign: %v", err)
		}
		if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, admins.GetVersion()); err != nil {
			t.Fatal(err)
		}
		anaFiles, err := ana.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		capture := world.T3().Net().Capture()
		before, after := capture.CanaryText("acme's plan"), capture.CanaryText("acme's plan without the phone")
		writeUserTeam5Version(ctx, t, anaFiles.Repo(repoId), "plan.md", before)
		sdkRepo, err := sdk.ParseId(repoId.String())
		if err != nil {
			t.Fatal(err)
		}
		userRecoveryWait(ctx, t, "acme's plan on Ben's phone", func() (bool, error) {
			read := readUserRevokeFile(ctx, t, phone.app.GetEvs(), sdkRepo, "plan.md")
			return read.Ok && string(read.Data) == before, errors.New(read.Code)
		})
		closing.Screens().Showed("ben's phone", "plan", before)
		oldKey, err := ana.Gkm.CurrentRepoKey(ctx, repoId)
		if err != nil || phone.app.Core().GkmHeldKey(repoId, oldKey.Generation()) == nil {
			t.Fatalf("Ben's phone does not hold the plan's key: %v", err)
		}

		// Ben removes it on his laptop, which says that it takes another Admin
		config := ana.Follower().Client()
		follow := func(what string) {
			t.Helper()
			if err := config.CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			if err := team.Sync(ctx, config.Pin().GetVersion()); err != nil {
				t.Fatalf("acme's laptops follow %s: %v", what, err)
			}
		}
		benCli := newUserRevokeCli(ctx, t, binary, ben.Sidecar())
		defer benCli.close(t)
		screen, err := benCli.converse(ctx, t, []string{"Revoke it?"}, "devices", "revoke", lostId.String(), "--compromise",
			"--since="+time.Now().UTC().Format(time.RFC3339Nano))
		proposed := userStart4ApproveLine.FindStringSubmatch(screen)
		if err != nil || proposed == nil || !strings.Contains(screen, "it takes 2 admins") ||
			!strings.Contains(screen, fmt.Sprintf("authority_pending: device %s is suspended", lostId)) || !userStart4SignedLine.MatchString(screen) {
			t.Fatalf("ur devices revoke on Ben's laptop: %v\n%s", err, screen)
		}
		closing.Screens().Showed("ben's laptop", "removal", screen)
		follow("the proposal")
		if state := config.State(); state.SidecarRow(lostId).GetRevokedAt() != 0 || !state.Suspended(lostId) {
			t.Fatalf("with one of two signatures the phone is revoked at %d and suspended %t", state.SidecarRow(lostId).GetRevokedAt(), state.Suspended(lostId))
		}

		// from that one signature on the phone is refused, though it is still acme's
		phoneRepo := phone.app.Core().EvsClient().Repo(repoId)
		userRevokeWait(ctx, t, "evs to refuse the suspended phone", func() (bool, error) {
			readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			var data bytes.Buffer
			_, err := phoneRepo.ReadHead(readCtx, &sidecar.EvsReadArgs{Path: "plan.md", Fresh: true}, &data)
			return err != nil && data.Len() == 0 && readCtx.Err() == nil, nil
		})
		assertUserRevokeWriteRefused(ctx, t, phone.app.GetEvs(), sdkRepo, "plan.md")

		// Ben's own laptop is one signer and cannot be the second
		again, err := benCli.converse(ctx, t, []string{"Approve the revocation?"}, "approve", proposed[1])
		if err == nil || strings.Contains(again, "approved at entry") {
			t.Fatalf("Ben's laptop signed his own proposal twice:\n%s", again)
		}
		follow("a refused second signature")
		if config.State().SidecarRow(lostId).GetRevokedAt() != 0 {
			t.Fatal("one Admin's two signatures removed the phone")
		}
		if listed, err := benCli.command(ctx, "approve").Output(); err != nil || !userStart4WaitsLine.Match(listed) {
			t.Fatalf("ur approve on Ben's laptop while the removal waits: %v\n%s", err, listed)
		}

		// Cleo reads what it is about and signs
		cleoCli := newUserRevokeCli(ctx, t, binary, cleo.Sidecar())
		defer cleoCli.close(t)
		// api refuses her signature once, or its answer is lost, and her laptop sends the same one again by itself
		signed, disturbed := "approved at entry", run.Chaos && run.Picks(0, 2)
		if disturbed {
			signed = "the network's answer was lost, so the same statement is sent again until it lands"
		}
		over := run.Disturb(t, world, 0, 2, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/config/delta", Status: run.faultStatus(2),
			Count: 1, Match: userAskedBy(cleo.Sidecar().Identity().ClientId)})
		approved, err := cleoCli.converse(ctx, t, []string{"Approve the revocation?"}, "approve", proposed[1])
		if err != nil || !strings.Contains(approved, lostId.String()) || !strings.Contains(approved, "suspended while the proposal waits") ||
			!strings.Contains(approved, signed) {
			t.Fatalf("ur approve on Cleo's laptop: %v\n%s", err, approved)
		}
		over()
		if disturbed {
			awaitPassiveVaultWithinT3(t, ctx, time.Minute, "Cleo's kept signature in the log", func(ctx context.Context) (bool, error) {
				return config.State().SidecarRow(lostId).GetRevokedAt() != 0, config.CatchUp(ctx)
			})
		}
		closing.Screens().Showed("cleo's laptop", "approval", approved)
		follow("the removal")
		if config.State().SidecarRow(lostId).GetRevokedAt() == 0 {
			t.Fatal("two of three signatures did not remove the phone")
		}
		userRevokeWait(ctx, t, "Ben's laptop to say that the removal took effect", func() (bool, error) {
			listed, err := benCli.command(ctx, "approve").Output()
			return strings.Contains(string(listed), "took effect") && !userStart4WaitsLine.Match(listed), err
		})

		// what acme writes from now on is under a key the phone never holds
		over = run.Disturb(t, world, 1, 2, userLostPush(1, repoId))
		writeUserTeam5Version(ctx, t, anaFiles.Repo(repoId), "plan.md", after)
		over()
		key, err := worldKeysAwaitGeneration(ctx, ana, repoId, oldKey.Generation()+1, defaultWorldKeysSettings())
		if err != nil {
			t.Fatal(err)
		}
		benFiles, err := ben.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		userRecoveryWait(ctx, t, "the new plan on Ben's laptop", func() (bool, error) {
			var data bytes.Buffer
			_, err := benFiles.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "plan.md", Fresh: true}, &data)
			return err == nil && data.String() == after, err
		})
		closing.Screens().Showed("ben's laptop", "new plan", after)
		assertUserRevokeFilesHeld(ctx, t, phone.app.GetEvs(), sdkRepo, "plan.md")
		if phone.app.Core().GkmHeldKey(repoId, key.Generation()) != nil {
			t.Fatal("the removed phone holds the key of what acme wrote afterwards")
		}

		closing.Plant(capture, "plan", before)
		closing.Plant(capture, "new plan", after)
		closing.Screens().Says("ben's phone", "plan", before)
		closing.Screens().Says("ben's laptop", "removal", "it takes 2 admins", "is suspended", proposed[1])
		closing.Screens().Says("cleo's laptop", "approval", lostId.String(), signed)
		closing.expect(&caseNetwork{
			network: team.T3Network, client: config,
			deviceNames: map[sidecar.Id]string{
				ana.Sidecar().Identity().SidecarId: "ana's laptop", ben.Sidecar().Identity().SidecarId: "ben's laptop",
				cleo.Sidecar().Identity().SidecarId: "cleo's laptop", lostId: "ben's phone",
			},
			files: []*caseRepoFile{{repo: anaFiles.Repo(repoId), path: "plan.md", versions: []*caseFileWrite{
				{deviceName: "ana's laptop", byteCount: len(before)}, {deviceName: "ana's laptop", byteCount: len(after)},
			}}},
			statements: []string{
				"repo_create(directory) by ana's laptop", "member_admit by ana's laptop", "sidecar_admit by ana's laptop",
				"member_admit by ana's laptop", "sidecar_admit by ana's laptop", "sidecar_admit by ben's laptop",
				"repo_create by ana's laptop", "repo_grant by ana's laptop", "admin_set by ana's laptop",
				"authority_proposal by ben's laptop", "suspend by ben's laptop", "authority_cosign by cleo's laptop",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// `ur arguments...` on this laptop's terminal, whose person answers each of questions with yes. Answers what it showed.
func (self *userRevokeCli) converse(ctx context.Context, t testing.TB, questions []string, arguments ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	terminal := startUserToolTerminal(t, self.command(ctx, arguments...))
	for _, question := range questions {
		terminal.expect(question)
		terminal.answer("yes")
	}
	return terminal.wait()
}
