//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEAM-9 follows signed ownership from Ana to Ben with one of Ben's devices offline, up to Ben's own deletion of the
// Team in the app, which returns its eligible card credit and says first what still bills in a store.
//
// Ana made the Team of her own network, which it then is (owner decisions 831 and 934): she holds no other while she is
// in it, and her departure gives her a new, empty one (QD-1722).
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/server/task"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const userTeam9SocketName = "studio/handoff"

// The successor's returning device signs the retained file. Ben's deletion first names the App Store subscription Ana's
// network brought along, then ends the Team and queues its cleanup.
func TestE2eUserTeam9(t *testing.T) {
	userTeam9HostedHandoffAndClose(t, qualifyUserTeam(t, "TEAM-9", 1, computeLedgerStripeChildEnv))
}

// See the file's comment.
func userTeam9HostedHandoffAndClose(t *testing.T, qualification *userTeamQualification) {
	t.Helper()
	requireLoopbackOnly(t, "the Team closure fixture")
	requireUserSdkFixture(t)
	// nil in the fixture's parent, which has no world
	closing := newTierWholeClose(t, "TEAM-9", true)
	if closing != nil {
		closing.leaveOut("the case reads both card lots, their one refund and the closed balance itself", sidecartest.CaseCheckMoney)
		closing.leaveOut("the case checks each signed statement of the handover where it lands", sidecartest.CaseCheckRecord)
	}
	var space *sdk.NetworkSpace
	runComputeLedgerStripeTestWithWorld(t, nil, userTeam9World(&space), func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		const closureRefundWindow = 90 * 24 * time.Hour
		if world.settings.ClosureRefundWindow != closureRefundWindow {
			t.Fatalf("the default closure refund window is %s, want %s", world.settings.ClosureRefundWindow, closureRefundWindow)
		}
		block, err := world.newBlock(WorldBlockSockets)
		if err != nil {
			t.Fatal(err)
		}
		world.blocks = append(world.blocks, block)
		if err := block.start(); err != nil {
			t.Fatal(err)
		}
		if err := world.awaitStartStatus(block); err != nil {
			t.Fatal(err)
		}

		settings := DefaultWorldTeamSettings()
		settings.Name = "ownership-handover"
		settings.OwnerDeviceCount = 1
		settings.OwnerDeviceSettings = world.configureStripeBuyer
		settings.Tags = nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		defer space.Close()
		// a deletion asks the same Stripe which subscriptions the network still has
		restoreStripe, err := controller.Testing_UseLoopbackStripeOrigin(world.stripe.Url())
		if err != nil {
			t.Fatal(err)
		}
		defer restoreStripe()
		var renewing *userTeam9AppStore
		var ownerSignIn string
		settings.Create = func(ctx context.Context, person *WorldPerson, networkName string) (*model.CreateNetworkTeamResult, error) {
			renewing = openUserTeam9AppStore(ctx, t, world, person)
			created, err := world.createTeam(ctx, person, networkName, settings.GrantPeriod)
			if err == nil {
				ownerSignIn = created.ByJwt
			}
			return created, err
		}
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			world.FailProgress(t, "create Ana's Team", err, nil)
		}
		ana := team.Owner
		if ana.PersonalNetworkId != team.NetworkId {
			t.Fatal("Ana's own network did not become the Team")
		}
		anaDevice := ana.Devices()[0]
		anaId := anaDevice.Sidecar().Identity().SidecarId
		anaBearer := anaDevice.Bearer()
		api := world.T3().Api()
		// the Team is the network she was signed in to, so its making renewed her sign-in as its Owner's
		claims, err := session.ParseByJwt(ctx, ownerSignIn)
		if err != nil || claims == nil || claims.NetworkId != team.NetworkId || claims.UserId != ana.UserId ||
			claims.MemberId == nil || sidecar.Id(*claims.MemberId) != ana.MemberId {
			t.Fatalf("the Team's making did not answer Ana's sign-in as its Owner: %v", err)
		}
		ana.Root = "Bearer " + ownerSignIn

		benPerson, err := world.NewPerson(ctx, "team-handoff-ben")
		if err != nil {
			t.Fatal(err)
		}
		benPerson.PersonalRoot = userTeam9PersonalSession(ctx, t, benPerson)
		invitation, err := team.Invite(ctx, ana, anaDevice, benPerson.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		defer invitation.invite.Erase()
		ben, err := team.Accept(ctx, benPerson, invitation)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.AdmitMember(ctx, anaDevice, ben); err != nil {
			t.Fatal(err)
		}
		ben.Root = userTeam9NetworkSwitch(ctx, t, api, team, ben)
		benDevices, err := team.AddMemberDevices(ctx, ben, invitation, 2)
		if err != nil {
			t.Fatal(err)
		}
		benDevice, offline := benDevices[0], benDevices[1]
		benId := benDevice.Sidecar().Identity().SidecarId
		offlineId := offline.Sidecar().Identity().SidecarId
		if anaId == benId || anaId == offlineId || benId == offlineId {
			t.Fatal("the handoff needs three independent device identities")
		}

		repo, err := team.CreateRepo(ctx, anaDevice, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		repoId := repo.RepoId()
		if _, err := team.Grant(ctx, anaDevice, repoId, ben.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatal(err)
		}
		for _, device := range []*sidecart3.T3Device{anaDevice, benDevice, offline} {
			if _, err := worldKeysAwaitGeneration(ctx, device, repoId, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("a current device did not receive the Team repo key: %v", err)
			}
		}
		const originalPath = "shared/handoff.txt"
		const originalBody = "Ana leaves the studio's field notes with the team.\n"
		if closing != nil {
			closing.Plant(world.T3().Net().Capture(), "the Team's field notes", originalBody)
		}
		original := writeUserTeam9File(ctx, t, repo, originalPath, originalBody)
		benEvs, err := benDevice.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		benRepo := benEvs.Repo(repoId)
		readUserTeam9File(ctx, t, benRepo, originalPath, originalBody, original, anaId)
		listener := openUserTeam9Socket(ctx, t, world.World, team, anaDevice, benDevice)
		defer listener.Close()
		if err := world.StartSockets(ctx, anaDevice); err != nil {
			t.Fatal(err)
		}
		visitUserTeam9Socket(ctx, t, anaDevice, listener)

		world.awaitApiProjection(ctx, anaDevice)
		buyer := world.client(anaDevice)
		computeledger.RegisterComputeSpendableService(settings.Name, computeLedgerStripeBuyer{networkId: sidecar.Id(team.NetworkId)})
		pack := &sidecar.ComputeCheckoutArgs{Credits: 10}
		amount := pack.Credits * computeLedgerCredit
		expiredIntent, expired := world.purchase(ctx, buyer, pack)
		world.clock.Advance(time.Millisecond)
		eligibleIntent, eligible := world.purchase(ctx, buyer, pack)
		if eligible.LotId == expired.LotId || eligible.CreateTime.Sub(expired.CreateTime) != time.Millisecond {
			t.Fatal("the two checkout receipts did not create distinct lots on either side of the closure cutoff")
		}
		funded, err := computemodel.ComputeAccountGet(world.env, ctx, team.NetworkId)
		if err != nil || funded == nil || funded.SettledNanoUsd != 2*amount || funded.State != computemodel.ComputeAccountStateActive {
			t.Fatalf("the Team did not have two settled card lots: %v", err)
		}

		seatTime := server.NowUtc()
		footprint := userLife4Footprint(ctx, t, team.NetworkId, seatTime)
		if footprint.seats != 2 || footprint.balanceBytes <= 0 {
			t.Fatal("the Team did not hold two seats and its provisioned transfer balance")
		}
		refusal := callUserTeam9Deletion(ctx, t, space, ana, func(api *sdk.Api, callback sdk.NetworkDeleteCallback) {
			api.NetworkDelete(callback)
		})
		if refusal.Error == nil || refusal.Error.Code != "last_team_owner" || refusal.Error.TeamNetworkId != team.NetworkId.String() ||
			refusal.Error.TeamNetworkName != team.networkName || !strings.Contains(refusal.Error.Message, "Make another member Owner") {
			t.Fatalf("Ana's last-Owner refusal did not name this Team and the next step: %+v", refusal.Error)
		}
		if closing != nil {
			closing.Screens().Showed("ana's phone", "the deletion of her account", refusal.Error.Message)
			closing.Screens().Says("ana's phone", "the deletion of her account", "Make another member Owner")
		}
		if model.GetNetworkUser(ctx, ana.UserId) == nil || model.IsNetworkDeleted(ctx, ana.PersonalNetworkId) ||
			model.IsNetworkDeleted(ctx, team.NetworkId) || userLife4Footprint(ctx, t, team.NetworkId, seatTime) != footprint {
			t.Fatal("the refused deletion changed Ana's account or the Team's seat, transfer or admin state")
		}
		userTeam9ReadCleanupTask(ctx, t, team.NetworkId, nil)
		requireUserLife4Identity(ctx, t, api, anaId, anaBearer, true)
		readUserTeam9File(ctx, t, benRepo, originalPath, originalBody, original, anaId)
		world.checkCharge(expiredIntent, amount, 0)
		world.checkCharge(eligibleIntent, amount, 0)
		t.Log("Ana's last-Owner refusal named the Team and preserved its access and both card purchases")

		team.Retire(offline)
		if err := offline.Sidecar().CloseAndWait(ctx); err != nil {
			t.Fatalf("take Ben's second device offline through the handoff: %v", err)
		}
		// Ana makes Ben an Owner beside her. He then makes her a member again.
		promoted, err := team.ChangeRole(ctx, anaDevice, ben, bridge.MemberRole_MEMBER_ROLE_OWNER)
		if err != nil {
			t.Fatalf("Ana could not make Ben an Owner: %v", err)
		}
		if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleOwner); err != nil {
			t.Fatal(err)
		}
		ben.Root = userTeam9NetworkSwitch(ctx, t, api, team, ben)
		// Ana's laptop, which made the Team's record, lets Ben's in as an Owner's. Its own admin row ends with her role
		// (§8.8), so nobody could hand Ben the key once she is a member again, and his act waits for it (§7.5). The
		// generation is read here, since the end of her reading makes the next
		recordKey, err := worldKeysAwaitGeneration(ctx, benDevice, team.RecordId(), 1, defaultWorldKeysSettings())
		if err != nil {
			t.Fatalf("Ben became an Owner with no key to the Team's record: %v", err)
		}
		soleOwner, err := team.ChangeRole(ctx, benDevice, ana, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatalf("Ben could not take Ana's Owner role: %v", err)
		}
		if err := team.AwaitServerRole(ctx, ana, model.NetworkMemberRoleMember); err != nil {
			t.Fatal(err)
		}
		removed, err := team.RemoveMember(ctx, ben, benDevice, ana)
		if err != nil {
			t.Fatalf("Ben could not file and apply Ana's departure: %v", err)
		}
		openUserTeam9OwnNetwork(ctx, t, team, ana)
		if owner := model.GetLastOwnerTeam(ctx, ben.UserId, ben.PersonalNetworkId); owner == nil || owner.NetworkId != team.NetworkId {
			t.Fatal("the server does not identify Ben as the surviving Team Owner")
		}
		if model.GetNetworkMember(ctx, server.Id(ana.MemberId)) != nil || model.GetLastOwnerTeam(ctx, ana.UserId, ana.PersonalNetworkId) != nil {
			t.Fatal("the server still holds Ana in the Team after her signed departure")
		}
		if err := offline.Restart(ctx); err != nil {
			t.Fatalf("bring Ben's device back with its existing profile: %v", err)
		}
		if got := offline.Sidecar().Identity(); got == nil || got.SidecarId != offlineId {
			t.Fatal("the returning device lost or replaced its enrolled identity")
		}
		state, err := offline.Follower().Client().WaitFor(ctx, removed.GetVersion())
		if err != nil || state == nil || state.Member(ben.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER ||
			state.Member(ana.MemberId) != nil || state.SidecarRow(anaId).GetRevokedAt() != removed.GetVersion() {
			t.Fatalf("Ben's returning device did not verify the signed handoff and Ana's revocation: %v", err)
		}
		userTeam9VerifyOwnership(t, ana.MemberId, ben.MemberId, anaId, promoted, soleOwner, removed, benDevice, offline)
		userTeam9VerifyRecord(ctx, t, world.World, team, recordKey.Generation(), benDevice, offline)
		offlineEvs, err := offline.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		offlineRepo := offlineEvs.Repo(repoId)
		readUserTeam9File(ctx, t, offlineRepo, originalPath, originalBody, original, anaId)
		const nextPath = "shared/successor.txt"
		const nextBody = "Ben schedules the next field shift with the remaining team.\n"
		latest := writeUserTeam9File(ctx, t, benRepo, nextPath, nextBody)
		readUserTeam9File(ctx, t, offlineRepo, nextPath, nextBody, latest, benId)
		if closing != nil {
			closing.Plant(world.T3().Net().Capture(), "the Team's next shift", nextBody)
			closing.Screens().Showed("ben's second laptop", "the Team's files", originalBody+nextBody)
			closing.Screens().Says("ben's second laptop", "the Team's files", originalBody, nextBody)
		}
		userTeam9VerifyReturningWriter(ctx, t, world.World, benRepo, offlineRepo, originalPath, originalBody, original, latest.Version, anaId, offlineId)
		requireUserLife4Identity(ctx, t, api, anaId, anaBearer, false)
		requireUserLife4ReadRefused(ctx, t, api, anaDevice, repo, nextPath)
		refuseUserTeam9Socket(ctx, t, anaDevice)
		if err := world.StartSockets(ctx, offline); err != nil {
			t.Fatal(err)
		}
		visitUserTeam9Socket(ctx, t, offline, listener)
		afterHandoff, err := computemodel.ComputeAccountGet(world.env, ctx, team.NetworkId)
		if err != nil || afterHandoff == nil || afterHandoff.Version != funded.Version || afterHandoff.SettledNanoUsd != funded.SettledNanoUsd {
			t.Fatalf("ownership reassignment changed the Team's compute balance: %v", err)
		}
		t.Log("Ben's delayed device verified the signed handoff and opened both authors' files. Ana's former device lost hosted reads and socket reach")
		if qualification != nil {
			qualification.checkpoint(t, world.World, WorldBlockEvs)
		}
		benBearer, offlineBearer := benDevice.Bearer(), offline.Bearer()
		head, err := model.GetNetworkAclHead(ctx, team.NetworkId)
		if err != nil || head == nil || !head.HasDocument || head.Version < removed.GetVersion() {
			t.Fatalf("the Team did not have a published authorization head before closure: %v", err)
		}
		pin := &bridge.AuthPin{Version: head.Version, Chain: head.Chain}
		for _, device := range []*sidecart3.T3Device{benDevice, offline} {
			state, err := device.Follower().Client().WaitFor(ctx, head.Version)
			if err != nil || state == nil || !state.OnChain(pin) {
				t.Fatalf("%s did not verify the Team's final published head: %v", device.Name, err)
			}
		}

		refundDeadline := expired.CreateTime.Add(closureRefundWindow)
		world.clock.AdvanceTo(refundDeadline)
		if now := world.clock.Now(); !now.Equal(refundDeadline) || eligible.CreateTime.Add(closureRefundWindow).Sub(now) != time.Millisecond {
			t.Fatal("the closure must run exactly at the older lot's deadline and one millisecond before the younger lot's deadline")
		}
		if renewing != nil {
			billed := renewing.requireNamed(ctx, t, world, space, team, ben, funded)
			if closing != nil {
				closing.Screens().Showed("ben's phone", "the Team's deletion", billed)
				closing.Screens().Says("ben's phone", "the Team's deletion", "Cancel the Team's subscription in the App Store")
			}
			world.checkCharge(expiredIntent, amount, 0)
			world.checkCharge(eligibleIntent, amount, 0)
			readUserTeam9File(ctx, t, benRepo, nextPath, nextBody, latest, benId)
			if err := renewing.store.TurnOffRenewal(renewing.purchase.OriginalTransactionId); err != nil {
				t.Fatal(err)
			}
		}
		deleted, clients := closeUserTeam9Network(ctx, t, world, space, team, ben, amount)
		if head, err := model.GetNetworkAclHead(ctx, team.NetworkId); err != nil || head != nil {
			t.Fatalf("the deleted Team retained its published authorization head: %v", err)
		}
		deleted = userTeam9ReadCleanupTask(ctx, t, team.NetworkId, deleted)
		userTeam9ReadCleanupTask(ctx, t, ana.PersonalNetworkId, nil)
		userTeam9ReadCleanupTask(ctx, t, ben.PersonalNetworkId, nil)
		world.checkCharge(expiredIntent, amount, 0)
		world.checkCharge(eligibleIntent, amount, amount)
		if count := world.stripe.RequestCount("POST /v1/refunds"); count != 1 {
			t.Fatalf("the eligible closure refund sent %d Stripe creations, want one", count)
		}
		requireUserLife4Identity(ctx, t, api, benId, benBearer, false)
		requireUserLife4Identity(ctx, t, api, offlineId, offlineBearer, false)
		requireUserLife4ReadRefused(ctx, t, api, offline, offlineRepo, nextPath)
		refuseUserTeam9Socket(ctx, t, offline)
		checkUserTeam9Retention(ctx, t, deleted, clients)
		if model.GetNetworkUser(ctx, ana.UserId) == nil || model.GetNetworkUser(ctx, ben.UserId) == nil ||
			model.IsNetworkDeleted(ctx, ana.PersonalNetworkId) || model.IsNetworkDeleted(ctx, ben.PersonalNetworkId) {
			t.Fatal("closing the Team also deleted a member's separate personal account")
		}
		// nothing holds Ana's account back any more
		own := callUserTeam9Deletion(ctx, t, space, ana, func(api *sdk.Api, callback sdk.NetworkDeleteCallback) {
			api.NetworkDelete(callback)
		})
		if own.Error != nil || own.DeletedNetworkId != ana.PersonalNetworkId.String() || model.GetNetworkUser(ctx, ana.UserId) != nil ||
			!model.IsNetworkDeleted(ctx, ana.PersonalNetworkId) || model.GetNetworkUser(ctx, ben.UserId) == nil {
			t.Fatalf("Ana could not delete her account once she had left the Team: %+v", own.Error)
		}
		t.Log("Team closure returned the unspent lot still inside the refund window, refused new hosted access, and reaped client rows on their retention clock")
		if closing != nil {
			const refundEffect = "refund to a card"
			closing.Effects().Did(refundEffect, eligibleIntent)
			closing.Effects().Read(refundEffect, func(context.Context) ([]string, error) {
				return slices.Repeat([]string{eligibleIntent}, world.stripe.RequestCount("POST /v1/refunds")), nil
			})
			closing.finish(ctx, t)
		}
		if qualification != nil {
			qualification.finish(t)
		}
	})
}

// The compute world behind the SDK's own TLS ingress, so each person deletes through the app. space is set once it is up.
func userTeam9World(space **sdk.NetworkSpace) func(testing.TB) *computeLedgerWorld {
	return func(t testing.TB) *computeLedgerWorld {
		t.Helper()
		world, opened := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.CaseClose = caseCloseRunning.Load()
			configureComputeLedgerWorld(settings, "")
		})
		*space = opened
		ledger := attachComputeLedgerWorld(t, world)
		if err := world.Start(worldBlockComputeLedger); err != nil {
			world.Close()
			t.Fatalf("start the compute block behind the SDK's ingress: %v", err)
		}
		return ledger
	}
}

// One deletion as the person's app sends it, signed in with their Root.
func callUserTeam9Deletion(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, member *WorldTeamMember,
	send func(api *sdk.Api, callback sdk.NetworkDeleteCallback),
) *sdk.NetworkDeleteResult {
	t.Helper()
	api := space.GetApi()
	previous := api.GetByJwt()
	api.SetByJwt(strings.TrimPrefix(member.Root, "Bearer "))
	defer api.SetByJwt(previous)
	type answer struct {
		result *sdk.NetworkDeleteResult
		err    error
	}
	answers := make(chan answer, 1)
	send(api, connect.NewApiCallback(func(result *sdk.NetworkDeleteResult, err error) {
		answers <- answer{result: result, err: err}
	}))
	select {
	case got := <-answers:
		if got.err != nil || got.result == nil {
			t.Fatalf("%s's app got no answer to the deletion: %v", member.Name, got.err)
		}
		return got.result
	case <-ctx.Done():
		t.Fatalf("%s's app waited for the deletion's answer: %v", member.Name, ctx.Err())
		return nil
	}
}

// The app's Delete Team, with the three values its confirmation showed.
func deleteUserTeam9(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, team *WorldTeam, owner *WorldTeamMember) *sdk.NetworkDeleteResult {
	t.Helper()
	return callUserTeam9Deletion(ctx, t, space, owner, func(api *sdk.Api, callback sdk.NetworkDeleteCallback) {
		api.TeamDelete(team.NetworkId.String(), team.networkName, owner.MemberId.String(), callback)
	})
}

// The person's sign-in lands in the one new, empty network their departure gave them.
func openUserTeam9OwnNetwork(ctx context.Context, t testing.TB, team *WorldTeam, member *WorldTeamMember) {
	t.Helper()
	signIns := model.GetNetworkSignInsOfUser(ctx, member.UserId, server.NowUtc())
	if len(signIns) != 1 || signIns[0].MemberId != nil || signIns[0].NetworkId == team.NetworkId {
		t.Fatalf("%s's departure left %d sign-ins, not one to a network of their own", member.Name, len(signIns))
	}
	member.PersonalNetworkId = signIns[0].NetworkId
	if count, _ := userLife4ClientCounts(ctx, t, member.PersonalNetworkId); count != 0 {
		t.Fatalf("%s's new network holds %d clients", member.Name, count)
	}
	member.PersonalRoot = userTeam9PersonalSession(ctx, t, member.WorldPerson)
	member.Root = member.PersonalRoot
}

// The App Store account that Pro on Ana's own network was bought with, which goes on billing once that network is the
// Team.
type userTeam9AppStore struct {
	store    *computetest.FakeAppStore
	purchase *computetest.FakeAppleTransaction
}

// Points the API at the fixture's App Store. The person subscribes there to Pro and their app reports it.
func openUserTeam9AppStore(ctx context.Context, t testing.TB, world *computeLedgerStripeFixture, person *WorldPerson) *userTeam9AppStore {
	t.Helper()
	apple, app := world.markets.AppStore, computetest.DefaultFakeAppStoreSettings()
	key, err := apple.ApiKeyPem()
	if err != nil {
		t.Fatal(err)
	}
	productIds := []string{userPay6ProductId}
	config, err := yaml.Marshal(map[string]any{
		"app_store_server_api_key_id": apple.ApiKeyId(), "issuer_id": apple.IssuerId(), "private_key": string(key),
		"app_store_notifications": map[string]any{
			"bundle_id": app.BundleId, "app_apple_id": app.AppAppleId, "product_ids": productIds, "environments": []string{app.Environment},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, restore := range []func(){
		server.Vault.PushSimpleResource("apple.yml", config),
		handlers.Testing_InstallAppleComputeVerifier(apple.RootCertificate(), app.BundleId, app.AppAppleId, app.Environment, productIds...),
		controller.Testing_UseAppleServerApi(t, apple.Url()),
	} {
		t.Cleanup(restore)
	}
	purchase, err := apple.Subscribe(&computetest.FakeApplePurchase{
		ProductId: userPay6ProductId, SubscriptionGroupId: "fixture-pro", AppAccountToken: person.PersonalNetworkId.String(),
		Payer: person.Name, Price: 9990,
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := apple.SignedTransaction(purchase.TransactionId)
	if err != nil {
		t.Fatal(err)
	}
	status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/subscription/verify-apple-transaction", person.PersonalRoot,
		&controller.VerifyAppleTransactionArgs{SignedTransaction: signed})
	report := &controller.VerifyStorePurchaseResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, report) != nil || report.Status != controller.VerifyPurchaseStatusCredited {
		t.Fatalf("report %s's App Store purchase (HTTP %d, status %q, %v)", person.Name, status, report.Status, err)
	}
	requireUserHomeDowngradeTier(ctx, t, person.PersonalNetworkId, model.NetworkTierPro)
	return &userTeam9AppStore{store: apple, purchase: purchase}
}

// While the store still renews it, the app says to cancel there first, and the Team stays as it was.
func (self *userTeam9AppStore) requireNamed(ctx context.Context, t testing.TB, world *computeLedgerStripeFixture, space *sdk.NetworkSpace,
	team *WorldTeam, owner *WorldTeamMember, funded *computemodel.ComputeAccount,
) string {
	t.Helper()
	seatTime := server.NowUtc()
	before := userLife4Footprint(ctx, t, team.NetworkId, seatTime)
	refused := deleteUserTeam9(ctx, t, space, team, owner)
	if refused.Error == nil || refused.Error.Message != "Cancel the Team's subscription in the App Store, then delete the Team." || refused.DeletedNetworkId != "" {
		t.Fatalf("the app did not say what still bills the Team in the App Store: %+v", refused.Error)
	}
	account, err := computemodel.ComputeAccountGet(world.env, ctx, team.NetworkId)
	if err != nil || account == nil || account.State != funded.State || account.SettledNanoUsd != funded.SettledNanoUsd {
		t.Fatalf("the refused deletion changed the Team's compute balance: %v", err)
	}
	if model.IsNetworkDeleted(ctx, team.NetworkId) || userLife4Footprint(ctx, t, team.NetworkId, seatTime) != before {
		t.Fatal("the refused deletion changed the Team")
	}
	userTeam9ReadCleanupTask(ctx, t, team.NetworkId, nil)
	t.Log("Ben's app named the App Store subscription that still bills the Team, and deleted nothing")
	return refused.Error.Message
}

// Opens the fixture person's ordinary signed personal account session.
func userTeam9PersonalSession(ctx context.Context, t testing.TB, person *WorldPerson) string {
	t.Helper()
	token, signIn, err := model.MintNetworkSignIn(ctx, person.UserId, person.PersonalNetworkId, "password", false)
	if err != nil || token == "" || signIn == nil || signIn.UserId != person.UserId || signIn.NetworkId != person.PersonalNetworkId || signIn.MemberId != nil {
		t.Fatalf("open %s's personal network session: %v", person.Name, err)
	}
	return "Bearer " + token
}

// Switches the real signed-in member through the API so the subsequent
// administration and departure use the credential from that membership.
func userTeam9NetworkSwitch(ctx context.Context, t testing.TB, api *sidecart3.T3Api, team *WorldTeam, member *WorldTeamMember) string {
	t.Helper()
	status, body, err := api.Call(ctx, http.MethodPost, "/auth/network-switch", member.PersonalRoot,
		&controller.NetworkSwitchArgs{NetworkId: team.NetworkId})
	var result controller.NetworkSwitchResult
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &result) != nil || result.Error != nil ||
		result.ByJwt == "" || result.NetworkId == nil || *result.NetworkId != team.NetworkId ||
		result.MemberId == nil || sidecar.Id(*result.MemberId) != member.MemberId {
		t.Fatalf("%s's sign-in did not bind the Team and membership: HTTP %d, %v", member.Name, status, err)
	}
	return "Bearer " + result.ByJwt
}

// Both of Ben's devices judge the three exact signed positions, including the co-Owner state before Ana's departure.
func userTeam9VerifyOwnership(t testing.TB, anaMemberId, benMemberId, anaId sidecar.Id, promoted, soleOwner, removed *bridge.AuthPin, devices ...*sidecart3.T3Device) {
	t.Helper()
	if promoted.GetVersion() >= soleOwner.GetVersion() || soleOwner.GetVersion() >= removed.GetVersion() {
		t.Fatal("the signed promotion, sole ownership and departure are out of order")
	}
	for _, device := range devices {
		state := device.Follower().Client().State()
		shared, err := state.StateAt(promoted)
		if err != nil || shared.Member(anaMemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER ||
			shared.Member(benMemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER {
			t.Fatalf("%s did not independently verify the co-Owner promotion: %v", device.Name, err)
		}
		successor, err := state.StateAt(soleOwner)
		if err != nil || successor.Member(anaMemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_MEMBER ||
			successor.Member(benMemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER {
			t.Fatalf("%s did not independently verify Ben's sole ownership: %v", device.Name, err)
		}
		departed, err := state.StateAt(removed)
		if err != nil || departed.Member(anaMemberId) != nil || departed.Member(benMemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER ||
			departed.SidecarRow(anaId).GetRevokedAt() != removed.GetVersion() {
			t.Fatalf("%s did not independently verify Ana's signed departure: %v", device.Name, err)
		}
	}
}

// The Team's record outlives the laptop that made it, though nobody named another admin of it: Ben's devices give it a key
// Ana's laptop never had, and delete and restore it.
func userTeam9VerifyRecord(ctx context.Context, t testing.TB, world *World, team *WorldTeam, anaGeneration uint64, devices ...*sidecart3.T3Device) {
	t.Helper()
	for _, device := range devices {
		if _, err := worldKeysAwaitGeneration(ctx, device, team.RecordId(), anaGeneration+1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("the Team's record keeps the key Ana's laptop holds: %v", err)
		}
	}
	requireState := func(when string, want protocol.EvsRepoState) {
		t.Helper()
		if state, err := worldEvsRepoState(ctx, world, team.RecordId()); err != nil || state != want {
			t.Fatalf("the Team's record is %s at evs once %s: %v", state, when, err)
		}
	}
	deleter, err := team.RecordRepo(devices[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := deleter.Delete(ctx, false); err != nil {
		t.Fatalf("Ben deletes the Team's record: %v", err)
	}
	requireState("Ben deleted it", protocol.EvsRepoState_EVS_REPO_DELETED)
	restorer, err := team.RecordRepo(devices[1])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := devices[1].Follower().Client().WaitFor(ctx, devices[0].Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	if err := restorer.Restore(ctx); err != nil {
		t.Fatalf("Ben restores the Team's record from his other laptop: %v", err)
	}
	requireState("Ben restored it", protocol.EvsRepoState_EVS_REPO_ACTIVE)
}

// The returning device creates a new signed version of Ana's file and the online device verifies the whole lineage.
func userTeam9VerifyReturningWriter(ctx context.Context, t testing.TB, world *World, onlineRepo, returningRepo *sidecar.EvsRepo, path, originalBody string,
	original *sidecar.EvsWriteResult, previousCommit uint64, anaId, returningId sidecar.Id,
) {
	t.Helper()
	const successorBody = "Ben's returning device adds the next shift's field notes.\n"
	updated := writeUserTeam9File(ctx, t, returningRepo, path, successorBody)
	if updated.Version <= previousCommit || updated.PathVersion <= original.PathVersion {
		t.Fatal("the returning device did not advance the existing Team file")
	}
	readUserTeam9File(ctx, t, onlineRepo, path, successorBody, updated, returningId)
	var oldBody bytes.Buffer
	previous, err := onlineRepo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: path, Version: original.PathVersion, Fresh: true}, &oldBody)
	if err != nil || previous == nil || oldBody.String() != originalBody || previous.SignerSidecarId != anaId ||
		previous.PushId != original.PushId || previous.Version != original.PathVersion || previous.CommitVersion != original.Version {
		t.Fatalf("Ben's online device did not verify Ana's retained signed version: %v", err)
	}
	history, err := onlineRepo.History(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true})
	if err != nil || history == nil || !history.Whole || len(history.Versions) != 2 {
		t.Fatalf("the Team file did not retain its two-version signed lineage after succession: %v", err)
	}
	pushes, err := readEvsRefPushes(ctx, world, onlineRepo.RepoId(), history.RefId)
	if err != nil {
		t.Fatalf("read the Team ref's pushes from the store: %v", err)
	}
	// the Team's names turn once after Ana left, beside a first write under the new key
	if err := checkEvsNewestWrite(pushes, updated, history.HeadVersion); err != nil {
		t.Fatalf("the Team ref after the returning device's write: %v", err)
	}
	signers := []sidecar.Id{returningId, anaId}
	for i, commit := range []*sidecar.EvsWriteResult{updated, original} {
		version := history.Versions[i]
		if version.PushId != commit.PushId || version.Version != commit.PathVersion || version.CommitVersion != commit.Version ||
			version.SignerSidecarId != signers[i] || version.Removed || version.Ignored {
			t.Fatalf("the Team file's history entry %d did not match its signed author and commit", i)
		}
	}
	t.Log("Ben's devices verified the new signed version from the returning device and Ana's retained original on the same path")
}

// Saves one version through the real hosted repo, keeping the signed commit's locator.
func writeUserTeam9File(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path, body string) *sidecar.EvsWriteResult {
	t.Helper()
	written, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(body), Size: int64(len(body))})
	if err != nil || written == nil || written.PushId == (sidecar.Id{}) {
		t.Fatalf("write the Team's hosted file: %v", err)
	}
	return written
}

// Independently checks the signed push and plaintext as an authorized reader.
func readUserTeam9File(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path, body string, written *sidecar.EvsWriteResult, signer sidecar.Id) {
	t.Helper()
	var out bytes.Buffer
	read, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &out)
	if err != nil || read == nil || out.String() != body || read.SignerSidecarId != signer ||
		read.PushId != written.PushId || read.CommitVersion != written.Version || read.Version != written.PathVersion {
		t.Fatalf("the reader did not open the exact signed Team file version: %v", err)
	}
}

// Files the encrypted socket key and ordinary private listen/dial ACL before
// Ben starts a live listener on the successor device. The saved ACL replaces
// the Team's, so a Team with grants of its own passes them along.
func openUserTeam9Socket(ctx context.Context, t testing.TB, world *World, team *WorldTeam, admin, host *sidecart3.T3Device, teamGrants ...string) *sidecar.SocketListener {
	t.Helper()
	writer := admin.Follower().Client().ConfirmedWriter()
	if writer == nil {
		t.Fatal("Ana's device did not have the verified Team config writer")
	}
	key := sidecar.NewSocketKeyFile()
	defer clear(key.GetCurrentKey())
	wire, err := sidecar.MarshalSocketKeyFile(key)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wire)
	pin, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
		return head.WithFile(sidecar.ConfigHeadSocketKeyPath, wire)
	})
	if err != nil {
		t.Fatalf("save the signed Team socket key: %v", err)
	}
	if err := team.Sync(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}
	policy := worldAclPolicy(append(slices.Clone(teamGrants), fmt.Sprintf(`{"src":["autogroup:member"],"dst":["sock:%s"],"allow":["listen","dial"]}`, userTeam9SocketName))...)
	if _, err := team.SaveAclPolicy(ctx, admin, policy); err != nil {
		t.Fatal(err)
	}
	if err := world.StartSockets(ctx, host); err != nil {
		t.Fatal(err)
	}
	listener, err := world.Listen(ctx, host, userTeam9SocketName, &sidecar.SocketListenSettings{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return listener
}

// Sends application bytes between two actual sidecars using the private listener.
func visitUserTeam9Socket(ctx context.Context, t testing.TB, device *sidecart3.T3Device, listener *sidecar.SocketListener) {
	t.Helper()
	visitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var client *sidecar.SocketConn
	userRecoveryWait(visitCtx, t, "the authorized private Team socket", func() (bool, error) {
		dialCtx, cancel := context.WithTimeout(visitCtx, 3*time.Second)
		defer cancel()
		var err error
		client, err = device.Sidecar().Dial(dialCtx, userTeam9SocketName, nil)
		return err == nil && client != nil, err
	})
	defer client.Close()
	accepted, err := listener.AcceptSocket(visitCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Close()
	deadline, _ := visitCtx.Deadline()
	if err := client.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := accepted.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	const message = "studio handoff confirmed"
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(client, message)
		written <- err
	}()
	received := make([]byte, len(message))
	_, readErr := io.ReadFull(accepted, received)
	if err := errors.Join(readErr, <-written); err != nil || string(received) != message {
		t.Fatalf("the Team listener did not receive the visitor's exact bytes: %v", err)
	}
}

// Requires a definitive loss of reach after the same hosted listener was healthy.
func refuseUserTeam9Socket(ctx context.Context, t testing.TB, device *sidecart3.T3Device) {
	t.Helper()
	userRecoveryWait(ctx, t, "the retired device's private socket refusal", func() (bool, error) {
		dialCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		conn, err := device.Sidecar().Dial(dialCtx, userTeam9SocketName, nil)
		if conn != nil {
			conn.Close()
			return false, errors.New("the retired device could still join the listener")
		}
		if dialCtx.Err() != nil {
			return false, dialCtx.Err()
		}
		return errors.Is(err, sidecar.ErrSocketDenied) || errors.Is(err, sidecar.ErrSocketNoListener) ||
			errors.Is(err, sidecar.ErrSocketUnavailable), err
	})
}

// Ben deletes the Team in the app. The account of record that owned it goes with it, and its compute balance is closed
// on forfeited, the part no card gets back.
func closeUserTeam9Network(ctx context.Context, t testing.TB, world *computeLedgerStripeFixture, space *sdk.NetworkSpace,
	team *WorldTeam, owner *WorldTeamMember, forfeited int64,
) (*model.DeletedNetwork, int64) {
	t.Helper()
	claims, err := session.ParseByJwt(ctx, strings.TrimPrefix(owner.Root, "Bearer "))
	if err != nil || claims == nil || claims.NetworkId != team.NetworkId || claims.UserId != owner.UserId ||
		claims.MemberId == nil || sidecar.Id(*claims.MemberId) != owner.MemberId || claims.ClientId != nil {
		t.Fatalf("the closure scenario lost Ben's signed-in membership: %v", err)
	}
	ownerSession := session.NewLocalClientSession(ctx, "", claims)
	defer ownerSession.Cancel()
	network := model.GetNetwork(ownerSession)
	if network == nil || network.AdminUserId == nil || *network.AdminUserId == owner.UserId {
		t.Fatal("the created Team did not retain its separate owner of record")
	}
	ownerOfRecord := *network.AdminUserId
	if row := model.GetNetworkUser(ctx, ownerOfRecord); row == nil || row.AuthType != string(model.AuthTypeTeamOwnerOfRecord) {
		t.Fatal("the Team closure target lacks its synthetic owner of record")
	}
	clients, active := userLife4ClientCounts(ctx, t, team.NetworkId)
	if clients < 2 || active != 2 {
		t.Fatalf("the Team should have two active successor devices before deletion, got %d of %d", active, clients)
	}
	removed := deleteUserTeam9(ctx, t, space, team, owner)
	if removed.Error != nil || model.GetNetwork(ownerSession) != nil || model.GetNetworkUser(ctx, ownerOfRecord) != nil ||
		model.GetNetworkMember(ctx, server.Id(owner.MemberId)) != nil || !model.IsNetworkDeleted(ctx, team.NetworkId) {
		t.Fatalf("Ben's deletion did not remove the Team and its membership: %+v", removed.Error)
	}
	account, err := computemodel.ComputeAccountGet(world.env, ctx, team.NetworkId)
	if err != nil || account == nil || account.State != computemodel.ComputeAccountStateClosed || account.SettledNanoUsd != forfeited {
		t.Fatalf("the deletion did not close the Team's compute balance: %+v, %v", account, err)
	}
	return &model.DeletedNetwork{NetworkId: team.NetworkId, UserIds: []server.Id{ownerOfRecord}}, clients
}

// Reads the specific deletion transaction's own credential-free job.
func userTeam9ReadCleanupTask(ctx context.Context, t testing.TB, networkId server.Id, expected *model.DeletedNetwork) *model.DeletedNetwork {
	t.Helper()
	target := task.NewTaskTargetWithPost(controller.RemoveDeletedNetworkData, controller.RemoveDeletedNetworkDataPost).TargetFunctionName()
	expectedArgs, err := json.Marshal(&controller.RemoveDeletedNetworkDataArgs{DeletedNetwork: expected})
	if err != nil {
		t.Fatalf("encode the expected cleanup scope: %v", err)
	}
	var queued *model.DeletedNetwork
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
			SELECT args_json::text,
				args_json::jsonb = $3::jsonb,
				client_by_jwt_json IS NULL AND client_address_hash IS NULL AND
				client_address IS NOT DISTINCT FROM '' AND client_address_port IS NOT DISTINCT FROM 0
			FROM pending_task
			WHERE function_name = $1 AND args_json::jsonb->'deleted_network'->>'network_id' = $2
		`, target, networkId.String(), string(expectedArgs))
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				if expected == nil {
					t.Fatal("a surviving account or Team received a deletion job")
				}
				var raw string
				var exactArgs, noSessionData bool
				server.Raise(rows.Scan(&raw, &exactArgs, &noSessionData))
				var args controller.RemoveDeletedNetworkDataArgs
				if err := json.Unmarshal([]byte(raw), &args); err != nil || !exactArgs || !noSessionData || queued != nil || args.DeletedNetwork == nil {
					t.Fatalf("the cleanup transaction did not queue one scoped job without session data: %v", err)
				}
				queued = args.DeletedNetwork
			}
		})
	})
	if expected != nil && queued == nil {
		t.Fatal("the closed Team's cleanup job was not queued")
	}
	return queued
}

// Executes the shipped relational cleanup before and after the client deadline.
func checkUserTeam9Retention(ctx context.Context, t testing.TB, deleted *model.DeletedNetwork, clients int64) {
	t.Helper()
	settings := model.DefaultDeletedNetworkCleanupSettings()
	now := server.NowUtc()
	first := model.RemoveDeletedNetworkData(ctx, deleted, now, settings)
	if count, active := userLife4ClientCounts(ctx, t, deleted.NetworkId); first.NetworkExists || first.Complete ||
		first.NextClientDueTime == nil || first.NextClientDueTime.Before(now) || count != clients || active != 0 {
		t.Fatalf("the retention pass did not keep only inactive clients until their due time: %+v", first)
	}
	due := *first.NextClientDueTime
	for _, at := range []time.Time{due.Add(-time.Millisecond), due} {
		waiting := model.RemoveDeletedNetworkData(ctx, deleted, at, settings)
		if count, active := userLife4ClientCounts(ctx, t, deleted.NetworkId); waiting.NetworkExists || waiting.Complete || waiting.More ||
			waiting.NextClientDueTime == nil || !waiting.NextClientDueTime.Equal(due) || count != clients || active != 0 {
			t.Fatalf("the authorized cleanup did not preserve the client rows at deadline offset %s: %+v", at.Sub(due), waiting)
		}
	}
	advanced := model.RemoveDeletedNetworkData(ctx, deleted, due.Add(time.Microsecond), settings)
	count, active := userLife4ClientCounts(ctx, t, deleted.NetworkId)
	if advanced.NetworkExists || advanced.More || count >= clients || active != 0 || advanced.Complete != (count == 0) ||
		(count > 0 && (advanced.NextClientDueTime == nil || !due.Before(*advanced.NextClientDueTime))) {
		t.Fatalf("the first due clients were not reaped one microsecond after their deadline: %+v", advanced)
	}
	later := model.RemoveDeletedNetworkData(ctx, deleted, now.Add(settings.ClientReapAfterDeactivate+time.Minute), settings)
	if count, _ := userLife4ClientCounts(ctx, t, deleted.NetworkId); count != 0 || later.NetworkExists || !model.IsNetworkDeleted(ctx, deleted.NetworkId) {
		t.Fatalf("the cleanup clock did not reap the Team's inactive clients: %+v", later)
	}
	if !later.Complete || later.More || later.NextClientDueTime != nil {
		t.Fatalf("the authorized cleanup did not complete after the retention deadline: %+v", later)
	}
	t.Log("the Team's queued cleanup kept its inactive clients through the deadline and completed afterward")
}
