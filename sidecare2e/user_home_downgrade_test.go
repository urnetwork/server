//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// HOME-8 exercises hosted retention and storage quota at a paid-tier exit.
// The personal exit uses a signed App Store preference and refund. The Team
// exit and renewal use the isolated paid-window fixture and the real grant
// writer. The NAS accepts sealed objects through a fixture for the pending
// Community storage protocol. The storage deadlines and lapse mail remain open.
//
// Sam's hosted log and files stay with every function they had after the plan
// ends (owner decision 1188). Hosted storage refuses new bytes only once Sam
// moved the log home, which this test records in place of the move itself.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Sam's independent phone reads the same signed hosted file after Pro ends.
// A second device opens the sealed copy after the approved NAS reopens its disk.
func TestE2eUserHome8HostedProDowngrade(t *testing.T) {
	requireUserHomeDowngradePrivateNetwork(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		defer worldInstallTeamData(1024 * 1024 * 1024)()
		settings := userHomeDowngradeWorldSettings()
		settings.Blocks = append(settings.Blocks, WorldBlockSockets)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		network, err := world.AddNetwork(ctx, "sam-downgrade", 3, nil)
		if err != nil {
			world.FailProgress(t, "open Sam's personal network", err, nil)
		}
		requireUserHomeDowngradeTier(ctx, t, network.NetworkId, model.NetworkTierFree)
		storeSettings := computetest.DefaultFakeStoresSettings()
		stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Settings: storeSettings, Seed: t.Name(), Clock: sidecar.RealClock{}})
		if err != nil {
			t.Fatal(err)
		}
		defer stores.Close()
		appStore, appSettings := stores.AppStore, storeSettings.AppStore
		const productId = "supporter_monthly_26"
		defer handlers.Testing_InstallAppleComputeVerifier(appStore.RootCertificate(), appSettings.BundleId, appSettings.AppAppleId, appSettings.Environment, productId)()
		purchase, err := appStore.Subscribe(&computetest.FakeApplePurchase{
			ProductId: productId, SubscriptionGroupId: "fixture-pro", AppAccountToken: network.NetworkId.String(), Payer: "Sam fixture buyer", Price: 9990,
		})
		if err != nil {
			t.Fatal(err)
		}
		signed, err := appStore.SignedTransaction(purchase.TransactionId)
		if err != nil {
			t.Fatal(err)
		}
		api := world.T3().Api()
		root := "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, "sam-downgrade", false, false).Testing_Sign()
		status, body, err := api.Call(ctx, http.MethodPost, "/subscription/verify-apple-transaction", root, &controller.VerifyAppleTransactionArgs{SignedTransaction: signed})
		report := &controller.VerifyStorePurchaseResult{}
		if err != nil || status != http.StatusOK || json.Unmarshal(body, report) != nil || report.Status != controller.VerifyPurchaseStatusCredited {
			t.Fatalf("verify Sam's signed Pro subscription: HTTP %d, status %q, %v", status, report.Status, err)
		}
		requireUserHomeDowngradeTier(ctx, t, network.NetworkId, model.NetworkTierPro)

		laptop, phone, nas := network.Clients[0], network.Clients[1], network.Clients[2]
		material := configureUserHomeStore(ctx, t, world, network, laptop, phone, nas)
		laptopId := laptop.Sidecar().Identity().SidecarId
		originalPin := phone.Follower().VerifiedState().Pin()
		laptopRepo := userHomeDowngradeRepo(t, laptop, material.repoId)
		phoneRepo := userHomeDowngradeRepo(t, phone, material.repoId)
		const path = "sam/planner.txt"
		content := strings.Repeat("Sam's hosted notebook is ready to take home.\n", 1600)
		ack := requireUserHomeDowngradeWrite(ctx, t, laptopRepo, path, content)
		requireUserHomeDowngradeRead(ctx, t, phoneRepo, path, content, ack, laptopId)
		stored := reconcileUserHomeDowngradeStoredBytes(ctx, t, world, network.NetworkId)

		if err := appStore.Downgrade(purchase.OriginalTransactionId, "community-fixture"); err != nil {
			t.Fatal(err)
		}
		notifications := appStore.Notifications()
		postUserHomeDowngradeAppleEvent(ctx, t, world, notifications.Last("DID_CHANGE_RENEWAL_PREF/DOWNGRADE"))
		requireUserHomeDowngradeTier(ctx, t, network.NetworkId, model.NetworkTierPro)
		// FakeAppStore exposes a signed refund as the supported way to end
		// a paid window. The preference event by itself leaves Pro active.
		if err := appStore.Refund(purchase.TransactionId); err != nil {
			t.Fatal(err)
		}
		postUserHomeDowngradeAppleEvent(ctx, t, world, notifications.Last("REFUND"))
		requireUserHomeDowngradeTier(ctx, t, network.NetworkId, model.NetworkTierFree)
		requireUserHomeDowngradeExit(ctx, t, network.NetworkId, model.NetworkTierPro)
		applyUserHomeDowngradeQuota(ctx, t, world)
		requireUserHomeDowngradeStays(ctx, t, world, network.NetworkId, phone)
		const stayingPath, staying = "sam/after-the-plan.txt", "Sam's hosted notebook goes on after the plan."
		later := requireUserHomeDowngradeWrite(ctx, t, laptopRepo, stayingPath, staying)
		requireUserHomeDowngradeRead(ctx, t, phoneRepo, stayingPath, staying, later, laptopId)

		defer moveUserHomeDowngradeLogHome(ctx, network.NetworkId)()
		requireUserHomeDowngradeLimits(ctx, t, world, phone, model.NetworkTierFree)
		applyUserHomeDowngradeQuota(ctx, t, world)
		const blockedPath = "sam/uncommitted.txt"
		requireUserHomeDowngradeWriteRefusal(ctx, t, network.NetworkId, laptopRepo, phoneRepo, blockedPath, stored)

		resource := api.ServiceOrigin("evs")
		readScopes := []string{requireUserHomeDowngradeReadScope(ctx, t, phone, resource, material.repoId)}
		token, scopes, err := nas.Sidecar().GrantedServiceToken(ctx, resource, readScopes)
		var denial *sidecar.SidecarApiError
		if token != "" || slices.Contains(scopes, readScopes[0]) || !errors.As(err, &denial) || denial.Status != http.StatusBadRequest || denial.Code != "invalid_scope" {
			t.Fatalf("the NAS's sealed-object role unexpectedly acquired hosted read access: %v", err)
		}
		verified := requireUserHomeDowngradeRead(ctx, t, phoneRepo, path, content, ack, laptopId)
		if state := phone.Follower().VerifiedState(); !state.OnChain(originalPin) {
			t.Fatal("the phone lost its original signed config chain after the plan ended")
		}

		// Copy the bytes read back from hosted EVS into the existing fixture
		// holder, using each device's independently delivered repo key.
		ticketKeys := userHomeStoreTicketKeys(ctx, t, world)
		nasRoot := t.TempDir()
		holder := startUserHomeStoreHolder(ctx, t, world, nas, laptop, phone, ticketKeys, material.repoId, nasRoot)
		defer holder.close(t)
		uploader := newUserHomeStoreClient(phone.Sidecar(), nas.Sidecar().Identity())
		defer uploader.CloseIdleConnections()
		reader := newUserHomeStoreClient(laptop.Sidecar(), nas.Sidecar().Identity())
		defer reader.CloseIdleConnections()
		object := sealUserHomeStoreObject(t, material.phoneKey, verified)
		requireUserHomeStorePut(ctx, t, uploader, object, http.StatusCreated)
		requireUserHomeStoreDisk(ctx, t, holder.store, object)
		holder.close(t)
		reopened := startUserHomeStoreHolder(ctx, t, world, nas, laptop, phone, ticketKeys, material.repoId, nasRoot)
		defer reopened.close(t)
		requireUserHomeStoreContent(t, material.laptopKey, object, requireUserHomeStoreGet(ctx, t, reader, object), content)
		requireUserHomeDowngradeRead(ctx, t, phoneRepo, path, content, ack, laptopId)
		t.Log("The signed refund ended Pro. Hosted EVS took new bytes until the log had moved home, then refused them and retained the acknowledged file. An independent device opened the sealed copy after the NAS reopened its disk.")
	})
}

// An isolated Team grant expires and is renewed through the grant writer.
// Ana and a signed Member retain their roles and read the same repository.
func TestE2eUserHome8HostedTeamLapse(t *testing.T) {
	requireUserHomeDowngradePrivateNetwork(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := NewWorld(t, userHomeDowngradeWorldSettings())
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "acme-lapse"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			world.FailProgress(t, "open Acme's Team", err, nil)
		}
		ana := team.Owner.Devices()[0]
		member, reader := enrollUserTeam4Member(ctx, t, world, team, ana, "home-lapse-reader", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		ownerRepo, err := team.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		grantPin, err := team.Grant(ctx, ana, ownerRepo.RepoId(), member.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
		if err != nil || grantPin == nil {
			t.Fatalf("sign the Member's repository read grant: %v", err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, reader, ownerRepo.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("wait for the Member's admitted device to receive the repository key: %v", err)
		}
		readerRepo := userHomeDowngradeRepo(t, reader, ownerRepo.RepoId())
		anaId := ana.Sidecar().Identity().SidecarId
		const path = "acme/handbook.txt"
		content := strings.Repeat("Acme's original hosted handbook.\n", 2000)
		ack := requireUserHomeDowngradeWrite(ctx, t, ownerRepo, path, content)
		requireUserHomeDowngradeRead(ctx, t, readerRepo, path, content, ack, anaId)
		requireUserHomeDowngradeTeamRoles(ctx, t, team, member, reader, grantPin)
		requireUserHomeDowngradeTier(ctx, t, team.NetworkId, model.NetworkTierTeam)
		teamLimits := requireUserHomeDowngradeLimits(ctx, t, world, reader, model.NetworkTierTeam)
		teamLimit := model.NetworkStorageLimitByteCount(ctx, team.NetworkId)
		stored := reconcileUserHomeDowngradeStoredBytes(ctx, t, world, team.NetworkId)
		if teamLimit <= stored || teamLimits.Limits["storage"] <= 0 {
			t.Fatalf("Team hosted allowance %d must exceed its measured storage %d", teamLimit, stored)
		}

		// The Team entitlement is this network's single pro=true balance.
		// Run the real downgrade worker in its normal early lapse window.
		lapse := server.NowUtc().Add(-time.Hour).Truncate(time.Second)
		if err := worldEndQuotaProBalance(ctx, team.NetworkId, lapse); err != nil {
			t.Fatal(err)
		}
		model.UpdateProNetwork(ctx, team.NetworkId)
		requireUserHomeDowngradeTier(ctx, t, team.NetworkId, model.NetworkTierFree)
		if at := requireUserHomeDowngradeExit(ctx, t, team.NetworkId, model.NetworkTierTeam); !at.Equal(lapse) {
			t.Fatalf("the Team entitlement ended at %s, want %s", at, lapse)
		}
		requireUserHomeDowngradeLimits(ctx, t, world, reader, model.NetworkTierFree)
		applyUserHomeDowngradeQuota(ctx, t, world)
		const growthPath, growth = "acme/renewal.txt", "Acme can write new hosted files when the Team window returns."
		requireUserHomeDowngradeWriteRefusal(ctx, t, team.NetworkId, ownerRepo, readerRepo, growthPath, stored)
		requireUserHomeDowngradeReadScope(ctx, t, reader, world.T3().Api().ServiceOrigin("evs"), ownerRepo.RepoId())
		requireUserHomeDowngradeRead(ctx, t, readerRepo, path, content, ack, anaId)
		requireUserHomeDowngradeTeamRoles(ctx, t, team, member, reader, grantPin)

		if err := worldGrantTeamTier(ctx, team.NetworkId, teamSettings.GrantPeriod); err != nil {
			t.Fatal(err)
		}
		requireUserHomeDowngradeTier(ctx, t, team.NetworkId, model.NetworkTierTeam)
		if _, _, ok := model.NetworkDowngradeTime(ctx, team.NetworkId); ok {
			t.Fatal("the renewed Team still has an active downgrade time")
		}
		if limit := model.NetworkStorageLimitByteCount(ctx, team.NetworkId); limit != teamLimit {
			t.Fatalf("Team storage allowance after renewal is %d, want %d", limit, teamLimit)
		}
		if renewed := requireUserHomeDowngradeLimits(ctx, t, world, reader, model.NetworkTierTeam); !maps.Equal(renewed.Limits, teamLimits.Limits) {
			t.Fatal("renewal did not restore the Team limit values returned to its Member")
		}
		applyUserHomeDowngradeQuota(ctx, t, world)
		if refusal, err := worldStorageOverLimit(ctx, team.NetworkId); err != nil || refusal != nil {
			t.Fatalf("the quota service kept a storage refusal after Team renewal: %v, %v", refusal, err)
		}
		grown := requireUserHomeDowngradeWrite(ctx, t, ownerRepo, growthPath, growth)
		requireUserHomeDowngradeRead(ctx, t, readerRepo, growthPath, growth, grown, anaId)
		requireUserHomeDowngradeRead(ctx, t, readerRepo, path, content, ack, anaId)
		requireUserHomeDowngradeTeamRoles(ctx, t, team, member, reader, grantPin)
		t.Log("The expired Team window preserved signed membership and existing hosted bytes. A renewed Team grant restored its storage limit and the Owner's ability to write new data.")
	})
}

func requireUserHomeDowngradePrivateNetwork(t *testing.T) {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatalf("the downgrade fixture requires a namespace with only loopback up: %v", err)
	}
}

func userHomeDowngradeWorldSettings() *WorldSettings {
	settings := DefaultWorldSettings()
	settings.NetworkCount = 0
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	settings.T3 = sidecart3.DefaultT3WorldSettings()
	settings.T3.SidecarLimits.Enforce = true
	settings.T3.SidecarLimits.LimitKeyValues["storage"] = 0
	settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	settings.ProSidecarLimits["config_bases_per_min"] = 6000
	settings.KeyResyncInterval = time.Second
	return settings
}

func postUserHomeDowngradeAppleEvent(ctx context.Context, t testing.TB, world *World, notification *computetest.FakeStoreNotification) {
	t.Helper()
	if notification == nil {
		t.Fatal("FakeAppStore did not queue the signed notification")
	}
	status, _, err := world.T3().Api().Call(ctx, http.MethodPost, "/apple/notification", "", json.RawMessage(notification.Body))
	if err != nil || status != http.StatusOK {
		t.Fatalf("send App Store notification %q to the actual webhook: HTTP %d, %v", notification.Type, status, err)
	}
}

func requireUserHomeDowngradeTier(ctx context.Context, t testing.TB, networkId server.Id, want model.NetworkTier) {
	t.Helper()
	if actual := model.NetworkTierOfFresh(ctx, networkId); actual != want {
		t.Fatalf("network tier is %s, want %s", actual, want)
	}
}

func requireUserHomeDowngradeLimits(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device, want model.NetworkTier) *sidecar.QuotaLimits {
	t.Helper()
	status, body, err := world.T3().Api().Call(ctx, http.MethodGet, "/sidecar/limits", device.Bearer(), nil)
	limits := &sidecar.QuotaLimits{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, limits) != nil || limits.Tier != string(want) || !limits.Enforced || len(limits.Limits) == 0 {
		t.Fatalf("read the enforced %s quota as the admitted device: HTTP %d, tier %q, %v", want, status, limits.Tier, err)
	}
	storage, exists := limits.Limits["storage"]
	if !exists || want == model.NetworkTierFree && storage != 0 {
		t.Fatalf("the %s hosted storage limit is %d (present %t)", want, storage, exists)
	}
	return limits
}

func requireUserHomeDowngradeReadScope(ctx context.Context, t testing.TB, device *sidecart3.T3Device, resource string, repoId sidecar.Id) string {
	t.Helper()
	scope := "repo:" + repoId.String() + ":r"
	scopes := []string{scope}
	device.Sidecar().ForgetServiceToken(resource, scopes)
	if token, granted, err := device.Sidecar().GrantedServiceToken(ctx, resource, scopes); err != nil || token == "" || !slices.Contains(granted, scope) {
		t.Fatalf("the authenticated device lost its signed hosted read grant: %v", err)
	}
	return scope
}

func requireUserHomeDowngradeExit(ctx context.Context, t testing.TB, networkId server.Id, want model.NetworkTier) time.Time {
	t.Helper()
	at, from, ok := model.NetworkDowngradeTime(ctx, networkId)
	if !ok || from != want || at.IsZero() || at.After(server.NowUtc()) {
		t.Fatalf("recorded paid-tier exit is (%s, %s, %t), want an ended %s window", at, from, ok, want)
	}
	return at
}

// Read the actual store with the production nightly pass and publish its
// measured count through the nightly quota writer.
func reconcileUserHomeDowngradeStoredBytes(ctx context.Context, t testing.TB, world *World, networkId server.Id) int64 {
	t.Helper()
	nightly, err := newWorldNightlyCount(world)
	if err != nil {
		t.Fatal(err)
	}
	defer nightly.close()
	stored, err := nightly.storedByteCount(ctx, networkId)
	if err != nil || stored <= 0 {
		t.Fatalf("count the real EVS objects for the retained data: %d, %v", stored, err)
	}
	if err := model.SetNetworkStoredByteCount(ctx, networkId, stored); err != nil {
		t.Fatal(err)
	}
	if refusal, err := worldStorageOverLimit(ctx, networkId); err != nil || refusal != nil {
		t.Fatalf("the paid storage unexpectedly appears over limit before lapse: %v, %v", refusal, err)
	}
	return stored
}

func applyUserHomeDowngradeQuota(ctx context.Context, t testing.TB, world *World) {
	t.Helper()
	pass, err := model.ApplyNetworkDowngrades(ctx, server.NowUtc(), nil)
	if err != nil || pass.LookedCount == 0 || pass.ErrorCount != 0 {
		t.Fatalf("apply the production downgrade pass: %+v, %v", pass, err)
	}
	if err := world.Restart(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
}

// After the plan ended and before the move, no limit and no grace holds the
// hosted store, and the device reads that its storage stays where it is.
func requireUserHomeDowngradeStays(ctx context.Context, t testing.TB, world *World, networkId server.Id, device *sidecart3.T3Device) {
	t.Helper()
	status, body, err := world.T3().Api().Call(ctx, http.MethodGet, "/sidecar/limits", device.Bearer(), nil)
	limits := &sidecar.QuotaLimits{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, limits) != nil || limits.Tier != string(model.NetworkTierFree) ||
		limits.StorageRule != sidecar.QuotaStorageRuleStays || limits.StorageHosted == nil || !*limits.StorageHosted || limits.Limits["storage"] != -1 {
		t.Fatalf("read where the storage is after the plan: HTTP %d, %s, %v", status, body, err)
	}
	if refusal, err := worldStorageOverLimit(ctx, networkId); err != nil || refusal != nil {
		t.Fatalf("a hosted log that stays is over its limit after the plan: %v, %v", refusal, err)
	}
}

// Records that the person moved the hosted log home and turns the move on for
// the test, returning a restore function.
func moveUserHomeDowngradeLogHome(ctx context.Context, networkId server.Id) func() {
	restore := model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})
	server.Tx(ctx, func(tx server.PgTx) {
		model.Testing_SetNetworkLogMovedInTx(ctx, tx, networkId, server.NowUtc())
	})
	return restore
}

func userHomeDowngradeRepo(t testing.TB, device *sidecart3.T3Device, repoId sidecar.Id) *sidecar.EvsRepo {
	t.Helper()
	client, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	return client.Repo(repoId)
}

func requireUserHomeDowngradeWrite(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string, text string) *sidecar.EvsWriteResult {
	t.Helper()
	ack, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(text), Size: int64(len(text))})
	if err != nil || ack == nil {
		t.Fatalf("write the real hosted file %q: %v", path, err)
	}
	return ack
}

func requireUserHomeDowngradeRead(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string, want string, ack *sidecar.EvsWriteResult, signer sidecar.Id) string {
	t.Helper()
	var body bytes.Buffer
	file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
	if err != nil || file == nil || file.CommitVersion != ack.Version || file.Version != ack.PathVersion ||
		file.PushId != ack.PushId || file.SignerSidecarId != signer || body.String() != want {
		t.Fatalf("fresh signed readback of %q at commit %d: %v", path, ack.Version, err)
	}
	return body.String()
}

func requireUserHomeDowngradeWriteRefusal(ctx context.Context, t testing.TB, networkId server.Id, writer, reader *sidecar.EvsRepo, path string, stored int64) {
	t.Helper()
	refusal, err := worldStorageOverLimit(ctx, networkId)
	if err != nil || refusal == nil || refusal.LimitKey != "storage" || refusal.Limit != 0 || refusal.Used < stored ||
		!refusal.Upgrade || refusal.RetryAfterMs != 0 {
		t.Fatalf("the quota service did not restrict the measured hosted bytes at the Community limit: %v, %v", refusal, err)
	}
	const content = "A new file would increase hosted storage."
	ack, err := writer.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(content), Size: int64(len(content))})
	evsError, ok := sidecar.EvsErrorOf(err)
	if ack != nil || !ok || evsError.Status != http.StatusPaymentRequired || evsError.Code != protocol.EvsRefusalCode_EVS_REFUSAL_QUOTA_PAYMENT ||
		evsError.Quota == nil || evsError.Quota.GetLimitKey() != refusal.LimitKey || evsError.Quota.GetLimit() != refusal.Limit ||
		evsError.Quota.GetUsed() < stored || !evsError.Quota.GetUpgrade() || evsError.Quota.GetRetryAfterMs() != 0 {
		t.Fatalf("hosted EVS did not refuse growth at its actual storage limit: %v", err)
	}
	assertUserHomeUpgradeAbsent(ctx, t, reader, path)
}

func requireUserHomeDowngradeTeamRoles(ctx context.Context, t testing.TB, team *WorldTeam, member *WorldTeamMember, reader *sidecart3.T3Device, grantPin *bridge.AuthPin) {
	t.Helper()
	state := reader.Follower().VerifiedState()
	if state == nil || !state.OnChain(grantPin) || state.Member(team.Owner.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER ||
		state.Member(member.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_MEMBER {
		t.Fatal("the independent device lost a verified Team role or signed repo grant")
	}
	admission := state.Sidecar(reader.Sidecar().Identity().SidecarId)
	if admission == nil || admission.MemberId != member.MemberId || admission.Row.GetRevokedAt() != 0 {
		t.Fatal("the independent device lost its active signed admission")
	}
	ownerRow := model.GetNetworkMember(ctx, server.Id(team.Owner.MemberId))
	memberRow := model.GetNetworkMember(ctx, server.Id(member.MemberId))
	if ownerRow == nil || ownerRow.Pending || ownerRow.Role != model.NetworkMemberRoleOwner ||
		memberRow == nil || memberRow.Pending || memberRow.Role != model.NetworkMemberRoleMember ||
		ownerRow.NetworkId != team.NetworkId || memberRow.NetworkId != team.NetworkId {
		t.Fatal("the service lost or changed an admitted Team membership")
	}
}
