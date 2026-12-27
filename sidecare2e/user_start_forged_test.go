//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// START-2's Also cases that need no browser: what a taken-over service forges about Dana's devices, and a team that has
// turned self_admit off.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/hpke"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

// One reader key gkm serves as the laptop's that no device may seal to.
type userStart2BadKey struct {
	name      string
	signed    *bridge.Signed
	publicKey []byte
}

// gkm serves four reader keys as the laptop's: one from each forger, then two the laptop truly signed, past its end and
// good for longer than seven days. Her phone and her desktop seal nothing to any of them, and once gkm is honest the
// laptop has each key it missed. Last api puts an admission no device of hers signed whole into the log: the devices it
// lies to refuse it and stop. With chaos the first key a device seals to the laptop after one of the four is refused or its
// answer lost.
func TestE2eUserStart2RefusesForgedKeys(t *testing.T) {
	run := newUserVariantRun(t, "START-2", userVariantHosted)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "START-2", nil)
	closing.leaveOut("nobody looks at a screen: the devices refuse what the services forge on their own", sidecartest.CaseCheckScreen)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) { settings.NetworkCount = 0 })
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana", 3, nil)
		if err != nil {
			world.FailProgress(t, "make Dana's network", err, nil)
		}
		phone, laptop, desktop := network.Clients[0], network.Clients[1], network.Clients[2]
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		files := func(device *sidecart3.T3Device) *sidecar.EvsRepo {
			client, err := device.EvsClient()
			if err != nil {
				t.Fatal(err)
			}
			return client.Repo(repoId)
		}
		const path = "note.txt"
		capture, writes := world.T3().Net().Capture(), []*caseFileWrite{}
		write := func(after string) {
			t.Helper()
			content := capture.CanaryText("Dana's note after " + after)
			ack := writeUserTeam5Version(ctx, t, files(phone), path, content)
			writes = append(writes, &caseFileWrite{deviceName: "phone", byteCount: len(content)})
			closing.Plant(capture, "note after "+after, content)
			readUserTeam5Version(ctx, t, files(laptop), userTeam5Version{path: path, ack: ack, content: content, signer: phone.Sidecar().Identity().SidecarId})
			closing.Screens().Showed("laptop", "note after "+after, content)
		}
		if _, err := worldKeysAwaitGeneration(ctx, laptop, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}
		write("the devices came")

		forgers := newSafeForgerTeamCase(t, world, &WorldTeam{WorldNetwork: network}, defaultSafeForgerSettings())
		front := newSafeForgerFront(t, world, WorldBlockGkm)
		var served atomic.Pointer[userStart2BadKey]
		var wrapCount, sealedCount, keyPackageCount atomic.Int64
		front.watch(func(request *http.Request, body []byte) {
			if strings.HasPrefix(request.URL.Path, "/gkm/key-packages") {
				keyPackageCount.Add(1)
			}
			bad := served.Load()
			if bad == nil || request.Method != http.MethodPost || !strings.Contains(request.URL.Path, "/wraps/") {
				return
			}
			wraps, sealed := safeWrapSealedTo(body, bad.publicKey)
			wrapCount.Add(int64(wraps))
			if sealed {
				sealedCount.Add(1)
			}
		})
		bads := []*userStart2BadKey{}
		for _, forger := range forgers.forgers {
			signed, publicKey := forger.readerKey(t, laptop.Sidecar(), sidecartest.ForgeHalfFromAnotherBody)
			bads = append(bads, &userStart2BadKey{name: "a key of " + forger.name, signed: signed, publicKey: publicKey})
		}
		now := time.Now()
		bads = append(bads,
			signUserStart2ReaderKey(t, laptop, "a key past its end", now.Add(-time.Hour)),
			signUserStart2ReaderKey(t, laptop, "a key good for eight days", now.Add(sidecar.GkmReaderKeyLifetime+24*time.Hour)))
		for i, bad := range bads {
			before, err := phone.Gkm.CurrentRepoKey(ctx, repoId)
			if err != nil {
				t.Fatal(err)
			}
			served.Store(bad)
			front.serve(forgers.forgers[0].serveReaderKey(t, laptop, bad.signed))
			rotated, err := phone.Gkm.RotateRepo(ctx, repoId)
			if err != nil || rotated.Generation() <= before.Generation() {
				t.Fatalf("the phone's next key while gkm serves %s: %v", bad.name, err)
			}
			if _, err := worldKeysAwaitGeneration(ctx, desktop, repoId, rotated.Generation(), defaultWorldKeysSettings()); err != nil {
				t.Fatal(err)
			}
			awaitPassiveVaultT3(t, ctx, "a holder reading "+bad.name, func(context.Context) (bool, error) {
				return 0 < front.changedCount(), nil
			})
			if held, err := laptop.Gkm.CurrentRepoKey(ctx, repoId); err == nil && rotated.Generation() <= held.Generation() {
				t.Fatalf("the laptop has generation %d while gkm serves %s", held.Generation(), bad.name)
			}
			// gkm is honest again, and the laptop has what it missed
			over := run.Disturb(t, world, uint64(i), uint64(len(bads)), sidecart3.T3ApiFault{Service: WorldBlockGkm, Method: http.MethodPost, Status: run.faultStatus(uint64(len(bads))),
				Count: 1, Match: func(request *http.Request) bool { return strings.Contains(request.URL.Path, "/wraps/") }})
			front.serve(nil)
			if _, err := worldKeysAwaitGeneration(ctx, laptop, repoId, rotated.Generation(), defaultWorldKeysSettings()); err != nil {
				t.Fatalf("after gkm served %s: %v", bad.name, err)
			}
			over()
			write(bad.name)
			if sealedCount.Load() != 0 || wrapCount.Load() == 0 {
				t.Fatalf("%d of %d wraps are sealed to %s", sealedCount.Load(), wrapCount.Load(), bad.name)
			}
		}
		// the stock clients keep every key by wraps, so a service has no KeyPackage to forge
		if count := keyPackageCount.Load(); count != 0 {
			t.Fatalf("Dana's devices asked gkm about KeyPackages %d times, and this case forges none", count)
		}
		t.Log("not run: a forged KeyPackage, since no stock device asks for one while the MLS groups are a draft (GkmGroupClientArgs takes no engine)")

		// api refuses the forged admission itself, and a taken-over api that sequences it is refused by the device. The forger
		// makes a new second entry for each read, and each is a fork of its own (DESIGN.md 6.4's alarms).
		victims := []*sidecart3.T3Device{laptop, desktop}
		forkMostCount := len(victims) * sidecar.DefaultConfigClientSettings().HeadForkAlarmCount
		if err := closing.Surprises().Expect("api puts an admission nobody signed whole into the log, which each device it is served to raises",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventHeadAlarm)+" "+string(sidecar.SidecarHeadAlarmFork)+`\b`, len(victims), forkMostCount); err != nil {
			t.Fatal(err)
		}
		if err := closing.Surprises().Expect("each device that api serves the second entry refuses its log there, and says so in its own log",
			sidecartest.CaseSurpriseError, `\[config\]\S+ run refused at [0-9]+: a second A_n at a position this log holds$`, len(victims), forkMostCount); err != nil {
			t.Fatal(err)
		}
		for i, forger := range forgers.forgers {
			intruder := forger.admission(network.MemberId())
			intruderId, err := sidecar.IdFromBytes(intruder.GetSidecarId())
			if err != nil {
				t.Fatal(err)
			}
			forger.fileStatement(ctx, t, phone, "admits a device", bridge.SignedType_SIGNED_SIDECAR_ADMIT, intruder)
			wire := forger.statement(t, phone, bridge.SignedType_SIGNED_SIDECAR_ADMIT, intruder, sidecartest.ForgeHalfFromAnotherBody)
			network.Retire(victims[i])
			forger.sequence(ctx, t, victims[i], wire, intruderId)
			if err := phone.Follower().Client().CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			if phone.Follower().Client().State().SidecarRow(intruderId) != nil {
				t.Fatalf("%s's device is in Dana's network", forger.name)
			}
		}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: phone.Follower().Client(),
			deviceNames: map[sidecar.Id]string{
				phone.Sidecar().Identity().SidecarId: "phone", laptop.Sidecar().Identity().SidecarId: "laptop", desktop.Sidecar().Identity().SidecarId: "desktop",
			},
			files:      []*caseRepoFile{{repo: files(phone), path: path, versions: writes}},
			statements: []string{"sidecar_admit by phone", "sidecar_admit by phone", "repo_create by phone", "repo_grant by phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// A reader key the device truly signs, with an end its own product code refuses to give one.
func signUserStart2ReaderKey(t testing.TB, device *sidecart3.T3Device, name string, notAfter time.Time) *userStart2BadKey {
	t.Helper()
	privateKey, err := hpke.MLKEM768X25519().GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	core := device.Sidecar()
	publicKey := privateKey.PublicKey().Bytes()
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.ReaderKey{
		SidecarId: core.Identity().SidecarId.Bytes(), XwingPublicKey: publicKey, NotAfter: notAfter.UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := core.Sign("reader-key", bridge.SignedType_SIGNED_READER_KEY, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sidecar.CheckGkmReaderKey(signed, core.Identity().SidecarId, core.Identity().IdentityPublicKey, time.Now().UnixMilli()); !errors.Is(err, sidecar.ErrGkmKeyMissing) {
		t.Fatalf("%s is refused for something else than its end: %v", name, err)
	}
	return &userStart2BadKey{name: name, signed: signed, publicKey: publicKey}
}

// Ana's team has self_admit off, so Ben's own device cannot let his new laptop in: the request comes up on Ana's phone
// with the laptop's number, and her signature admits it. With chaos api refuses that signature once, or its answer is lost.
func TestE2eUserStart2SelfAdmitOffNeedsAnAdmin(t *testing.T) {
	run := newUserVariantRun(t, "START-2", userVariantHosted)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "START-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags = "acme", 1, nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			world.FailProgress(t, "make acme", err, nil)
		}
		ana := team.Owner.Devices()[0]
		benMember, ben := addUserTeam5Member(ctx, t, world, team, ana, "ben")
		phone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, ana, phone.app)
		created, err := team.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		repoId := created.RepoId()
		if _, err := team.Grant(ctx, ana, repoId, benMember.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
			t.Fatal(err)
		}
		anaFiles, err := ana.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		capture := world.T3().Net().Capture()
		note := capture.CanaryText("acme's plan")
		ack := writeUserTeam5Version(ctx, t, anaFiles.Repo(repoId), "plan.md", note)

		off := false
		if _, err := ana.Sidecar().SaveServiceSettings(ctx, &sidecar.ServiceSettingsChange{SelfAdmit: &off}, sidecar.SidecarActConfirmed); err != nil {
			t.Fatalf("Ana turns self_admit off: %v", err)
		}
		config := ana.Follower().Client()
		if err := config.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if err := team.Sync(ctx, config.Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, config.Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		for name, core := range map[string]*sidecar.Sidecar{"Ben's first device": ben.Sidecar(), "Ana's phone": phone.app.Core()} {
			if admits, err := core.SelfAdmit(); err != nil || admits {
				t.Fatalf("%s reads self_admit as %t after Ana turned it off: %v", name, admits, err)
			}
		}

		enrolled, err := team.EnrollMemberDevices(ctx, benMember, 1, "ben-laptop")
		if err != nil {
			t.Fatal(err)
		}
		laptop := enrolled[0]
		identity := laptop.Sidecar().Identity()
		anchor, err := ana.Sidecar().Anchor()
		if err != nil {
			t.Fatal(err)
		}
		number, err := sidecar.SafetyNumber(anchor.GenesisSha256, bridge.SigningKeyHash(identity.IdentityPublicKey))
		if err != nil {
			t.Fatal(err)
		}
		before := config.Pin().GetVersion()
		// Ben's own device offers him no approval, and says whose the laptop needs
		_, err = ben.Sidecar().PreviewDeviceAdmission(ctx, identity.SidecarId)
		if !errors.Is(err, sidecar.ErrSidecarAdmissionAdmin) {
			t.Fatalf("Ben's own device answers for his laptop with %v", err)
		}
		closing.Screens().Showed("ben's phone", "the laptop's approval", err.Error())
		closing.Screens().SaysError("ben's phone", "the laptop's approval", "only with an Owner's or an Admin's approval", "ask one of them to approve it")
		// and a log that is asked anyway refuses the statement
		if _, err := team.FileStatement(ctx, ben, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
			NetworkId: sidecar.Id(team.NetworkId).Bytes(), SidecarId: identity.SidecarId.Bytes(), IdentityPublicKey: identity.IdentityPublicKey,
			IdentityAlg: "mldsa65-ed25519", MemberId: benMember.MemberId.Bytes(),
		}); err == nil {
			t.Fatal("the log took a member's own admission while self_admit is off")
		}
		if err := config.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if tip := config.Pin().GetVersion(); tip != before || config.State().SidecarRow(identity.SidecarId) != nil {
			t.Fatalf("the log moved from %d to %d on Ben's approval", before, tip)
		}

		if err := closing.Surprises().Expect("Ben's own device warns of a device under his name that none of his signed (DESIGN.md 5.6)",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventAdmissionAlarm)+`\b`, 1, 1); err != nil {
			t.Fatal(err)
		}
		over := run.Disturb(t, world, 0, 1, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/config/delta", Status: run.faultStatus(1),
			Count: 1, Match: userAskedBy(phone.app.Core().Identity().ClientId)})
		newCasePerson(closing, "ana", nil).approve(ctx, t, "ana's phone", phone.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{number, identity.SidecarId.String()},
		})
		if run.Chaos {
			// api refused the statement once, so her phone sends the same one again
			awaitPassiveVaultWithinT3(t, ctx, time.Minute, "Ana's kept approval in the log", func(ctx context.Context) (bool, error) {
				return config.State().SidecarRow(identity.SidecarId) != nil, config.CatchUp(ctx)
			})
		}
		if err := config.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		row, phoneId := config.State().SidecarRow(identity.SidecarId), phone.app.Core().Identity().SidecarId
		if row == nil || !bytes.Equal(row.GetMemberId(), benMember.MemberId.Bytes()) || len(row.GetAdmissionSigners()) != 1 ||
			!bytes.Equal(row.GetAdmissionSigners()[0], phoneId.Bytes()) {
			t.Fatal("Ben's laptop is not in acme by Ana's one signature")
		}
		over()
		if err := team.Follow(ctx, enrolled); err != nil {
			t.Fatalf("Ben's laptop follows acme: %v", err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, laptop, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}
		laptopFiles, err := laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		readUserTeam5Version(ctx, t, laptopFiles.Repo(repoId), userTeam5Version{path: "plan.md", ack: ack, content: note, signer: ana.Sidecar().Identity().SidecarId})
		closing.Screens().Showed("ben's laptop", "plan", note)

		closing.Plant(capture, "plan", note)
		closing.Screens().Says("ana's phone", "approval", number)
		closing.Screens().Says("ben's laptop", "plan", note)
		closing.expect(&caseNetwork{
			network: team.T3Network, client: config,
			deviceNames: map[sidecar.Id]string{
				ana.Sidecar().Identity().SidecarId: "ana's laptop", phoneId: "ana's phone",
				ben.Sidecar().Identity().SidecarId: "ben's phone", identity.SidecarId: "ben's laptop",
			},
			files: []*caseRepoFile{{repo: anaFiles.Repo(repoId), path: "plan.md", versions: []*caseFileWrite{{deviceName: "ana's laptop", byteCount: len(note)}}}},
			statements: []string{
				"repo_create(directory) by ana's laptop", "member_admit by ana's laptop", "sidecar_admit by ana's laptop", "sidecar_admit by ana's laptop",
				"repo_create by ana's laptop", "repo_grant by ana's laptop", "sidecar_admit by ana's phone",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
