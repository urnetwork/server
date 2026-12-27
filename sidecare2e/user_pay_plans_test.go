//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-6 follows the personal App Store plan and the shipped monthly Team
// Stripe plan, whose seats are bought up front and bound who can join.
// The standing-name grace and renewal exercise stays in
// TestE2eQuotaDowngradeAndRenewal, which owns the DNS and TLS stack.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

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

const (
	userPay6SeatsPrice    = "price_fixture_team_seats"
	userPay6SeatPrice     = "price_fixture_team_seat"
	userPay6StripeSession = "cs_fixture_team"
	userPay6Subscription  = "sub_fixture_team"
	userPay6FirstInvoice  = "in_fixture_team_first"
	userPay6IncludedSeats = 3
	userPay6BoughtSeats   = 5
	userPay6MonthlyCents  = 1000
	userPay6FreeStorage   = 1024 * 1024
	userPay6ProStorage    = 2 * userPay6FreeStorage
	// the plans' concurrent_clients: two for Community, one more for Sam's Pro, and enough for Ana's whole Team
	userPay6FreeDevices = 2
	userPay6ProDevices  = 3
	userPay6TeamDevices = 2000
	userPay6SeatsStage  = "five bought seats, one person waits, a freed seat lets them in"
)

// Sam crosses the live device and EVS limits after a signed purchase, then
// loses the paid allowances on refund. Ana buys a Team of five seats, fills
// them, has a sixth person wait and gives them the seat of one she removes.
func TestE2eUserPay6(t *testing.T) {
	requireUserHomeDowngradePrivateNetwork(t)
	runComputeLedgerStripeTest(t, nil, func(ctx context.Context, world *computeLedgerStripeFixture) {
		runUserPay6Plans(ctx, world, nil)
	})
}

func runUserPay6Plans(ctx context.Context, world *computeLedgerStripeFixture, companion *userPay6Companion) {
	defer model.Testing_SetSidecarLimits(model.NetworkTierFree, map[string]int64{
		"storage": userPay6FreeStorage, "config_bases_per_min": 6000,
	})()
	defer model.Testing_SetSidecarLimits(model.NetworkTierPro, map[string]int64{
		"storage": userPay6ProStorage, "config_bases_per_min": 6000,
	})()
	defer model.Testing_SetEnforceConcurrentClients(true)()
	defer model.Testing_SetConcurrentClientsLimit(userPay6FreeDevices, userPay6TeamDevices)()
	teamSettings := DefaultWorldTeamSettings()
	teamSettings.Name = "ana-plan"
	teamSettings.SidecarLimits["config_bases_per_min"] = 6000
	defer worldInstallTeamLimits(teamSettings.SidecarLimits)()
	defer model.Testing_SetTeamPrices(model.Testing_TeamPrices{
		BaseUsd: userPay6MonthlyCents / 100, SeatUsd: userPay6MonthlyCents / 100, IncludedSeats: userPay6IncludedSeats, SeatQuotas: []string{"data"},
	})()
	world.t.Log("PAY-6 Sam reaches the Community caps and buys Pro through the signed App Store route")
	func() {
		// a Team has Pro's number of devices, so Sam's small one is Pro's only while Sam's part runs
		defer model.Testing_SetConcurrentClientsLimit(userPay6FreeDevices, userPay6ProDevices)()
		checkUserPay6PersonalTier(ctx, world, companion)
	}()
	world.t.Log("PAY-6 Ana buys the monthly Team plan through the private Stripe Checkout")
	team := buyUserPay6Team(ctx, world, teamSettings)
	companion.stage("stripe invoice replay")
	world.t.Log("PAY-6 the bought seats bound who can join")
	checkUserPay6TeamSeats(ctx, world.t, team)
	companion.stage(userPay6SeatsStage)
}

// Sam's two existing devices share access. The next enrollment and EVS write
// cross actual tier gates before the purchase, after it, and after the refund.
func checkUserPay6PersonalTier(ctx context.Context, world *computeLedgerStripeFixture, companion *userPay6Companion) {
	t := world.t
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	signingStore := world.markets.AppStore
	appSettings := computetest.DefaultFakeStoresSettings().AppStore
	const productId = "supporter_monthly_26"
	defer handlers.Testing_InstallAppleComputeVerifier(signingStore.RootCertificate(), appSettings.BundleId,
		appSettings.AppAppleId, appSettings.Environment, productId)()
	sam, err := world.AddNetwork(ctx, "sam-plan", userPay6FreeDevices, nil)
	if err != nil {
		t.Fatal(err)
	}
	laptop, phone := sam.Clients[0], sam.Clients[1]
	requireUserPay6Limits(ctx, t, world.World, laptop, model.NetworkTierFree, userPay6FreeDevices, userPay6FreeStorage)
	repoId, err := sam.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	writer := userHomeDowngradeRepo(t, laptop, repoId)
	reader := userHomeDowngradeRepo(t, phone, repoId)
	requireUserPay6DeviceRefusal(ctx, t, sam, userPay6FreeDevices, true)
	// Feed the real quota writer the exact hosted-byte watermark so the
	// fixture can cross a tier without materializing a whole storage plan.
	fullStorage := &sidecar.QuotaRefusal{LimitKey: "storage", Limit: userPay6FreeStorage, Used: userPay6FreeStorage, Upgrade: true}
	refreshUserPay6Storage(ctx, t, world.World, sam.NetworkId, fullStorage)
	const path, contents = "paid-plan.txt", "Sam's shared synthetic plan notebook."
	requireUserPay6StorageRefusal(ctx, t, writer, reader, path, fullStorage)
	t.Log("PAY-6 Community refused another device and an EVS write with upgrade terms")
	companion.stage("community device and storage refusal")

	purchase, err := signingStore.Subscribe(&computetest.FakeApplePurchase{
		ProductId: productId, SubscriptionGroupId: "fixture-pro", AppAccountToken: sam.NetworkId.String(),
		Payer: "Sam fixture buyer", Price: 9990,
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := signingStore.SignedTransaction(purchase.TransactionId)
	if err != nil {
		t.Fatal(err)
	}
	root := "Bearer " + session.NewByJwt(sam.NetworkId, sam.OwnerUserId, "sam-plan", false, false).Testing_Sign()
	for attempt, want := range []string{controller.VerifyPurchaseStatusCredited, controller.VerifyPurchaseStatusAlreadyCredited} {
		if companion != nil && attempt == 0 {
			requireUserPay6SdkCredit(ctx, world, root, signed, want)
			continue
		}
		status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/subscription/verify-apple-transaction", root,
			&controller.VerifyAppleTransactionArgs{SignedTransaction: signed})
		report := &controller.VerifyStorePurchaseResult{}
		if err != nil || status != http.StatusOK || json.Unmarshal(body, report) != nil || report.Status != want {
			t.Fatalf("report Sam's Pro purchase (HTTP %d, status %q, want %q, %v)", status, report.Status, want, err)
		}
	}
	requireUserPay6Limits(ctx, t, world.World, phone, model.NetworkTierPro, userPay6ProDevices, userPay6ProStorage)
	devices, err := sam.AddSidecars(ctx, 1, nil)
	if err != nil || len(devices) != 1 {
		t.Fatalf("Pro did not admit a third device (%v)", err)
	}
	if err := sam.Admit(ctx, devices); err != nil {
		t.Fatal(err)
	}
	requireUserPay6DeviceRefusal(ctx, t, sam, userPay6ProDevices, false)
	refreshUserPay6Storage(ctx, t, world.World, sam.NetworkId, nil)
	written := requireUserHomeDowngradeWrite(ctx, t, writer, path, contents)
	requireUserHomeDowngradeRead(ctx, t, reader, path, contents, written, laptop.Sidecar().Identity().SidecarId)
	t.Log("PAY-6 the signed Pro purchase lifted both Community limits")
	companion.stage(userPay6PaidWrite)
	companion.checkpointAt(ctx, world, userPay6PaidWrite, phone, laptop, reader, path, contents, written, model.NetworkTierPro)

	if err := signingStore.Downgrade(purchase.OriginalTransactionId, "community-fixture"); err != nil {
		t.Fatal(err)
	}
	postUserHomeDowngradeAppleEvent(ctx, t, world.World, signingStore.Notifications().Last("DID_CHANGE_RENEWAL_PREF/DOWNGRADE"))
	requireUserHomeDowngradeTier(ctx, t, sam.NetworkId, model.NetworkTierPro)
	companion.stage(userPay6PendingDowngrade)
	companion.checkpointAt(ctx, world, userPay6PendingDowngrade, phone, laptop, reader, path, contents, written, model.NetworkTierPro)
	if err := signingStore.Refund(purchase.TransactionId); err != nil {
		t.Fatal(err)
	}
	refund := signingStore.Notifications().Last("REFUND")
	for range 2 {
		postUserHomeDowngradeAppleEvent(ctx, t, world.World, refund)
		requireUserPay6Limits(ctx, t, world.World, phone, model.NetworkTierFree, userPay6FreeDevices, userPay6FreeStorage)
	}
	requireUserHomeDowngradeExit(ctx, t, sam.NetworkId, model.NetworkTierPro)
	refreshUserPay6Storage(ctx, t, world.World, sam.NetworkId, fullStorage)
	requireUserPay6StorageRefusal(ctx, t, writer, reader, "after-refund.txt", fullStorage)
	requireUserHomeDowngradeRead(ctx, t, reader, path, contents, written, laptop.Sidecar().Identity().SidecarId)
	if model.NetworkHasOpenAbuseCase(ctx, sam.NetworkId) {
		t.Fatal("normal quota exhaustion or the signed refund opened an abuse case")
	}
	companion.stage(userPay6RefundRead)
	companion.checkpointAt(ctx, world, userPay6RefundRead, phone, laptop, reader, path, contents, written, model.NetworkTierFree)
}

// Drains stored-byte deltas before setting the fixture count, then starts
// EVS with the independently checked quota snapshot for the effective tier.
func refreshUserPay6Storage(ctx context.Context, t testing.TB, world *World, networkId server.Id, want *sidecar.QuotaRefusal) {
	t.Helper()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	if err := model.SetNetworkStoredByteCount(ctx, networkId, userPay6FreeStorage); err != nil {
		t.Fatal(err)
	}
	refusal, err := worldStorageOverLimit(ctx, networkId)
	if err != nil || (refusal == nil) != (want == nil) || (refusal != nil && *refusal != *want) {
		t.Fatalf("storage quota after EVS drained was %+v, want %+v (%v)", refusal, want, err)
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
}

// Requires the 402 refusal to carry the checked server quota fields.
func requireUserPay6StorageRefusal(ctx context.Context, t testing.TB, writer, reader *sidecar.EvsRepo, path string, want *sidecar.QuotaRefusal) {
	t.Helper()
	const text = "This new fixture file would increase hosted storage."
	written, err := writer.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(text), Size: int64(len(text))})
	refused, ok := sidecar.EvsErrorOf(err)
	if written != nil || !ok || refused.Status != http.StatusPaymentRequired || refused.Code != protocol.EvsRefusalCode_EVS_REFUSAL_QUOTA_PAYMENT ||
		refused.Quota == nil {
		t.Fatalf("the Community write did not return a typed upgradeable storage refusal (acknowledged %t, %v)", written != nil, err)
	}
	quota := refused.Quota
	details := sidecar.QuotaRefusal{
		LimitKey: quota.GetLimitKey(), Limit: quota.GetLimit(), Used: quota.GetUsed(),
		Upgrade: quota.GetUpgrade(), RetryAfterMs: quota.GetRetryAfterMs(),
	}
	if details != *want || refused.RetryAfter != 0 {
		t.Fatalf("EVS storage quota was %+v with retry %s, want %+v", details, refused.RetryAfter, *want)
	}
	assertUserHomeUpgradeAbsent(ctx, t, reader, path)
}

// Reads the actual tier's enforced caps with the enrolled device credential, and that the network's connected devices
// are counted.
func requireUserPay6Limits(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device, tier model.NetworkTier, devices, storage int64) {
	t.Helper()
	status, body, err := world.T3().Api().Call(ctx, http.MethodGet, "/sidecar/limits", device.Bearer(), nil)
	limits := &sidecar.QuotaLimits{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, limits) != nil || !limits.Enforced || limits.Tier != string(tier) ||
		limits.Limits[sidecar.QuotaLimitKeyConcurrentClients] != devices || limits.Limits["storage"] != storage {
		t.Fatalf("read %s plan limits (HTTP %d, tier %q, enforced %t, devices %d, storage %d, %v)", tier, status, limits.Tier,
			limits.Enforced, limits.Limits[sidecar.QuotaLimitKeyConcurrentClients], limits.Limits["storage"], err)
	}
	if limits.DevicesConnected == nil || *limits.DevicesConnected < 1 {
		t.Fatalf("read %s plan limits with no connected device counted, though %s is", tier, device.Name)
	}
}

// The refusal of one more device than the plan allows at once: 402 where Pro allows more, as from Community, and 429
// where no plan does, as at Pro's own number, which a Team has too.
func requireUserPay6DeviceRefusal(ctx context.Context, t testing.TB, network *WorldNetwork, limit int64, upgrade bool) {
	t.Helper()
	wantStatus := http.StatusTooManyRequests
	if upgrade {
		wantStatus = http.StatusPaymentRequired
	}
	added, err := network.AddSidecars(ctx, 1, nil)
	var refusal *sidecar.SidecarApiError
	if len(added) != 0 || !errors.As(err, &refusal) || refusal.Status != wantStatus || refusal.QuotaRefusal == nil {
		t.Fatalf("enrollment at the %d-device cap did not return a quota refusal with HTTP %d (added %d, %v)", limit, wantStatus, len(added), err)
	}
	want := sidecar.QuotaRefusal{LimitKey: sidecar.QuotaLimitKeyConcurrentClients, Limit: limit, Used: limit, Upgrade: upgrade}
	if *refusal.QuotaRefusal != want || refusal.RetryAfterMs != 0 {
		t.Fatalf("enrollment quota was %+v with retry %d ms, want %+v", *refusal.QuotaRefusal, refusal.RetryAfterMs, want)
	}
}

// Buys Team on a network the published Team creation route has just created.
// The first invoice must grant the tier before Ana can bootstrap her devices.
func buyUserPay6Team(ctx context.Context, world *computeLedgerStripeFixture, settings *WorldTeamSettings) *WorldTeam {
	t := world.t
	t.Helper()
	defer model.Testing_SetEscrowDrawOrder(true)()
	ownerPerson, err := world.NewPerson(ctx, settings.Name)
	if err != nil {
		t.Fatal(err)
	}
	status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/team-create", ownerPerson.PersonalRoot,
		&model.CreateNetworkTeamArgs{NetworkName: worldTeamNetworkName(settings.Name)})
	created := &model.CreateNetworkTeamResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, created) != nil || created.Error != nil ||
		created.NetworkId == nil || created.MemberId == nil {
		t.Fatalf("create Ana's Team network (HTTP %d, %v)", status, err)
	}
	networkId := *created.NetworkId
	owner := &WorldTeamMember{
		WorldPerson: ownerPerson, MemberId: sidecar.Id(*created.MemberId), Role: bridge.MemberRole_MEMBER_ROLE_OWNER,
		Root: worldTeamCredential(networkId, created.NetworkName, ownerPerson.UserId, *created.MemberId),
	}
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierFree)
	payUserPay6TeamInvoice(ctx, world, networkId, owner.Root)
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierTeam)
	network, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
		Name: settings.Name, NetworkId: networkId, OwnerUserId: owner.UserId, OwnerMemberId: owner.MemberId, Root: owner.Root,
	})
	if err != nil {
		t.Fatal(err)
	}
	clients, err := network.AddSidecars(ctx, settings.OwnerDeviceCount, nil)
	if err != nil || len(clients) != settings.OwnerDeviceCount {
		t.Fatalf("enroll Ana's phone and laptop after the Team invoice (%v)", err)
	}
	if err := network.Bootstrap(ctx, clients[0]); err != nil {
		t.Fatal(err)
	}
	if err := network.Admit(ctx, clients[1:]); err != nil {
		t.Fatal(err)
	}
	owner.devices = clients
	team := &WorldTeam{
		WorldNetwork: &WorldNetwork{T3Network: network, Clients: clients}, settings: settings, world: world.World,
		Owner: owner, networkName: created.NetworkName, members: []*WorldTeamMember{owner},
	}
	requireUserPay6Limits(ctx, t, world.World, team.Owner.Devices()[0], model.NetworkTierTeam,
		userPay6TeamDevices, settings.SidecarLimits["storage"])
	return team
}

// The Owner, an Admin and a Member hold three of the five seats, an Auditor none, and a Member with no device one.
// The two admins then invite two people at the same moment, for whom one seat is left.
func checkUserPay6TeamSeats(ctx context.Context, t testing.TB, team *WorldTeam) {
	t.Helper()
	defer worldRunConfigLogEffects(team.world.T3().Context())()
	ana := team.Owner.Devices()[0]
	requireUserPay6Seats(ctx, t, team, 1, 0)
	ben := addUserPay6Member(ctx, t, team, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
	if _, err := team.SetAdmins(ctx, ana, []*WorldTeamMember{ben}); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
	cleo := addUserPay6Member(ctx, t, team, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
	requireUserPay6Seats(ctx, t, team, 3, 0)
	auditor := addUserPay6Member(ctx, t, team, "auditor", bridge.MemberRole_MEMBER_ROLE_AUDITOR, 1)
	inactive := addUserPay6Member(ctx, t, team, "inactive", bridge.MemberRole_MEMBER_ROLE_MEMBER, 0)
	state := ana.Follower().VerifiedState()
	if state == nil || state.Member(auditor.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_AUDITOR ||
		state.Member(inactive.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_MEMBER {
		t.Fatal("the Owner's signed membership state did not carry the Auditor and inactive Member roles")
	}
	if err := team.AwaitServerRole(ctx, auditor, model.NetworkMemberRoleAuditor); err != nil {
		t.Fatalf("mirror the signed Auditor role (%v)", err)
	}
	now := server.NowUtc()
	requireUserPay6RecentClients(ctx, t, team.NetworkId, now, map[*WorldTeamMember]int64{
		team.Owner: 2, ben: 1, cleo: 1, auditor: 1, inactive: 0,
	})
	requireUserPay6Seats(ctx, t, team, 4, 0)
	t.Log("PAY-6 four seats are taken: the Auditor takes none, and a Member with no device does")
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	requireUserPay6NoSeatMeter(ctx, t, team.NetworkId, day)

	type joinAnswer struct {
		member *WorldTeamMember
		invite *WorldTeamInvite
		err    error
	}
	start := make(chan struct{})
	joins := make(chan joinAnswer, 2)
	for name, admin := range map[string]*WorldTeamMember{"dee": team.Owner, "eli": ben} {
		person, err := team.world.NewPerson(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			<-start
			invite, err := team.Invite(ctx, admin, admin.Devices()[0], person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
			if err != nil {
				joins <- joinAnswer{err: err}
				return
			}
			member, err := team.Accept(ctx, person, invite)
			joins <- joinAnswer{member: member, invite: invite, err: err}
		}()
	}
	close(start)
	var seated, waiting *joinAnswer
	for range 2 {
		select {
		case join := <-joins:
			if join.err != nil {
				t.Fatal(join.err)
			}
			held := &seated
			if model.GetNetworkMember(ctx, server.Id(join.member.MemberId)).Pending {
				held = &waiting
			}
			if *held != nil {
				t.Fatal("two people joined for the last seat, and not one of them waits")
			}
			*held = &join
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	requireUserPay6Seats(ctx, t, team, userPay6BoughtSeats, 1)
	admitUserPay6Member(ctx, t, team, seated.member, seated.invite, 1)
	if devices, err := team.EnrollMemberDevices(ctx, waiting.member, 1, ""); err == nil || len(devices) != 0 {
		t.Fatal("a person who waits for a seat enrolled a device")
	}
	t.Log("PAY-6 the sixth person waits and has no access")

	if _, err := team.RemoveMember(ctx, team.Owner, ana, inactive); err != nil {
		t.Fatal(err)
	}
	jobSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
	if result, err := controller.RefreshTeamSeats(&controller.RefreshTeamSeatsArgs{}, jobSession); err != nil || result.AdmittedCount != 1 {
		t.Fatalf("the freed seat went to nobody (%+v, %v)", result, err)
	}
	requireUserPay6Seats(ctx, t, team, userPay6BoughtSeats, 0)
	admitUserPay6Member(ctx, t, team, waiting.member, waiting.invite, 1)
	t.Log("PAY-6 the person who waited has the freed seat and a device")
}

// Creates and accepts a signed role invitation from the Team Owner's device.
func addUserPay6Member(ctx context.Context, t testing.TB, team *WorldTeam, name string, role bridge.MemberRole, deviceCount int) *WorldTeamMember {
	t.Helper()
	person, err := team.world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, team.Owner.Devices()[0], person.Email, role)
	if err != nil {
		t.Fatal(err)
	}
	return enrollUserPay6Member(ctx, t, team, person, invite, deviceCount)
}

// Files membership through the owner and enrolls the requested real clients.
func enrollUserPay6Member(ctx context.Context, t testing.TB, team *WorldTeam, person *WorldPerson, invite *WorldTeamInvite, deviceCount int) *WorldTeamMember {
	t.Helper()
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	admitUserPay6Member(ctx, t, team, member, invite, deviceCount)
	return member
}

func admitUserPay6Member(ctx context.Context, t testing.TB, team *WorldTeam, member *WorldTeamMember, invite *WorldTeamInvite, deviceCount int) {
	t.Helper()
	if _, err := team.AdmitMember(ctx, team.Owner.Devices()[0], member); err != nil {
		t.Fatal(err)
	}
	if _, err := team.AddMemberDevices(ctx, member, invite, deviceCount); err != nil {
		t.Fatal(err)
	}
}

// Witnesses each fixture person's recent clients independently of their role
// so a missing client cannot stand in for the Auditor's seat exclusion.
func requireUserPay6RecentClients(ctx context.Context, t testing.TB, networkId server.Id, at time.Time, wantCounts map[*WorldTeamMember]int64) {
	t.Helper()
	counts := map[server.Id]int64{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
			SELECT owner.member_id, COUNT(*)
			FROM network_client client
			JOIN network_client_owner owner ON owner.client_id = client.client_id
			WHERE client.network_id = $1 AND owner.member_id IS NOT NULL AND $2 < client.auth_time AND client.auth_time <= $3
			GROUP BY owner.member_id`, networkId, at.Add(-model.DefaultTeamUsageSettings().SeatActiveWindow), at)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var memberId server.Id
				var count int64
				server.Raise(rows.Scan(&memberId, &count))
				counts[memberId] = count
			}
		})
	})
	for member, want := range wantCounts {
		if got := counts[server.Id(member.MemberId)]; got != want {
			t.Fatalf("the Team has %d recent clients for %s, want %d", got, member.Name, want)
		}
	}
}

// The Team's five paid seats, how many are taken, and how many people wait.
func requireUserPay6Seats(ctx context.Context, t testing.TB, team *WorldTeam, used int64, waiting int64) {
	t.Helper()
	want := model.TeamSeats{Paid: userPay6BoughtSeats, Used: used, Waiting: waiting}
	if got := model.GetTeamSeats(ctx, team.NetworkId, server.NowUtc()); *got != want {
		roles, err := worldNetworkMemberRoles(ctx, team.NetworkId)
		if err != nil {
			t.Fatalf("the Team's seats are %+v, want %+v (read mirrored roles: %v)", *got, want, err)
		}
		memberRoles := map[string]string{}
		for _, member := range team.Members() {
			memberRoles[member.Name] = roles[server.Id(member.MemberId)]
		}
		t.Fatalf("the Team's seats are %+v, want %+v (mirrored fixture roles %v)", *got, want, memberRoles)
	}
}

// Runs and retries the real daily usage rollup at that day's simulated close: seats bought up front are reported to
// no meter.
func requireUserPay6NoSeatMeter(ctx context.Context, t testing.TB, networkId server.Id, day time.Time) {
	t.Helper()
	for range 2 {
		if _, err := model.RollupTeamServiceUsage(ctx, day, nil, 100, day.AddDate(0, 0, 1).Add(time.Minute)); err != nil {
			t.Fatalf("roll up the Team's usage for %s (%v)", day.Format(time.DateOnly), err)
		}
	}
	for _, report := range model.GetStripeMeterReports(ctx, networkId, day) {
		if report.Meter == model.TeamMeterSeats {
			t.Fatalf("the Stripe seat meter for %s has %d", day.Format(time.DateOnly), report.Value)
		}
	}
}

// Extends the private store with the recurring price and invoice shapes that
// FakeStripe's one-time Checkout does not serve. The webhook goes through
// the public verifier and the API's normal Team subscription writer.
func payUserPay6TeamInvoice(ctx context.Context, world *computeLedgerStripeFixture, networkId server.Id, root string) {
	t := world.t
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	defer server.Config.PushSimpleResource("stripe.yml", fmt.Appendf(nil, `compute:
  product_id: prod_integration
  success_url: https://billing.example/complete
  cancel_url: https://billing.example/cancel
checkout:
  success_url: https://billing.example/complete
  cancel_url: https://billing.example/cancel
team_prices:
  seats_month: %s
  seat_month: %s
`, userPay6SeatsPrice, userPay6SeatPrice))()
	checkout := make(chan url.Values, 1)
	invoices := make(chan map[string]any, 1)
	private := startUserPay6TeamStripe(world, networkId, checkout, invoices)
	defer private.Close()
	previousBackend := stripe.GetBackend(stripe.APIBackend)
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL: stripe.String(private.URL), HTTPClient: private.Client(), MaxNetworkRetries: stripe.Int64(0),
	}))
	defer stripe.SetBackend(stripe.APIBackend, previousBackend)
	restoreOrigin, err := controller.Testing_UseLoopbackStripeOrigin(private.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer restoreOrigin()
	started := server.NowUtc().Truncate(time.Second)
	status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/team-checkout", root, &controller.TeamCheckoutArgs{Seats: userPay6BoughtSeats})
	result := &controller.TeamCheckoutResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, result) != nil || result.Error != nil || result.UiMode != "hosted" ||
		result.SessionId != userPay6StripeSession || result.CheckoutUrl != "https://checkout.stripe.example/c/"+userPay6StripeSession {
		code := ""
		if result.Error != nil {
			code = result.Error.Code
		}
		t.Fatalf("start the hosted Team Checkout (HTTP %d, code %q, %v)", status, code, err)
	}
	var form url.Values
	select {
	case form = <-checkout:
	case <-ctx.Done():
		t.Fatalf("read the Stripe Checkout request (%v)", ctx.Err())
	}
	anchorUnix, err := strconv.ParseInt(form.Get("subscription_data[billing_cycle_anchor]"), 10, 64)
	anchor := time.Unix(anchorUnix, 0).UTC()
	customerId := form.Get("customer")
	if err != nil || !anchor.After(started) || anchor.Hour() != 0 || customerId == "" || form.Get("mode") != "subscription" ||
		form.Get("client_reference_id") != networkId.String() || form.Get("subscription_data[metadata][team]") != "1" ||
		form.Get("subscription_data[metadata][network_id]") != networkId.String() || form.Get("line_items[0][price]") != userPay6SeatsPrice ||
		form.Get("line_items[0][quantity]") != "1" || form.Get("line_items[1][price]") != userPay6SeatPrice ||
		form.Get("line_items[1][quantity]") != strconv.Itoa(userPay6BoughtSeats-userPay6IncludedSeats) || form.Has("line_items[2][price]") {
		t.Fatal("Stripe Checkout did not buy the first three seats together, two more and the correct network identity")
	}
	// The external invoice bills the checkout's short initial period once:
	// the first seats' price and one for each further seat.
	const monthlyCents = userPay6MonthlyCents * (1 + userPay6BoughtSeats - userPay6IncludedSeats)
	firstCents := max(1, int(monthlyCents*anchor.Sub(started)/anchor.AddDate(0, 1, 0).Sub(anchor)))
	invoices <- userPay6Invoice(networkId, customerId, started, anchor, firstCents)
	event := map[string]any{
		"id": "evt_fixture_team_first", "type": "invoice.paid", "created": started.Unix(),
		"data": map[string]any{"object": controller.StripeEventInvoiceObject{
			Id: userPay6FirstInvoice, Total: firstCents, Customer: customerId, Currency: "usd", BillingReason: "subscription_create",
		}},
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	var firstGrantId server.Id
	for attempt := range 2 {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, world.apiOrigin()+"/pay/stripe", bytes.NewReader(encoded))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Stripe-Signature", computetest.FakeStripeSignature(server.NowUtc(), encoded, world.stripe.WebhookSecret()))
		response, err := world.apiClient().Do(request)
		if err != nil {
			t.Fatalf("deliver the signed Team invoice, attempt %d (%v)", attempt+1, err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("deliver the signed Team invoice, attempt %d (HTTP %d)", attempt+1, response.StatusCode)
		}
		grantId := requireUserPay6TeamInvoiceCredit(ctx, t, networkId, customerId, started, anchor, firstCents)
		if attempt == 0 {
			firstGrantId = grantId
		} else if grantId != firstGrantId {
			t.Fatal("replaying the signed invoice replaced the active Team grant")
		}
		t.Logf("PAY-6 Team invoice delivery %d left one renewal and one active grant for %d gross cents", attempt+1, firstCents)
	}
}

// Checks the billed window, the active transfer allowance and the revenue
// recorded for the first invoice after each signed delivery.
func requireUserPay6TeamInvoiceCredit(ctx context.Context, t testing.TB, networkId server.Id, customerId string,
	start, anchor time.Time, grossCents int) server.Id {
	t.Helper()
	paidNetwork, ok := model.GetStripeInvoiceNetworkId(ctx, userPay6FirstInvoice)
	subscription := model.GetLiveTeamSubscription(ctx, networkId)
	renewal := model.GetLastSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeTeam, model.SubscriptionMarketStripe)
	if !ok || paidNetwork != networkId || subscription == nil || subscription.SubscriptionId != userPay6Subscription ||
		subscription.CustomerId != customerId || !subscription.AnchorTime.Equal(anchor) || !subscription.StartTime.Equal(start) ||
		renewal == nil || renewal.TransactionId != userPay6FirstInvoice || !renewal.StartTime.Equal(start) || !renewal.EndTime.Equal(anchor) ||
		len(model.GetTeamSubscriptions(ctx, networkId)) != 1 {
		t.Fatal("the signed invoice did not leave one Team contract for the paid billing window")
	}
	var grant *model.TransferBalance
	for _, balance := range model.GetActiveTransferBalances(ctx, networkId) {
		switch balance.GrantKind {
		case model.GrantKindTeamCredit:
			t.Fatal("the unpriced transfer overage opened a Team credit line")
		case model.GrantKindTeam:
			if grant != nil {
				t.Fatal("the Team invoice left multiple active transfer grants")
			}
			grant = balance
		}
	}
	if grant == nil {
		t.Fatal("the Team invoice left no active transfer grant")
	}
	// each bought seat adds Pro's month of data
	data := model.Pro().Pro.Data * userPay6BoughtSeats
	grantEnd := anchor.Add(model.ProGrantGrace)
	if !grant.Pro || grant.StartBalanceByteCount != data || grant.NetRevenue != 0 ||
		!grant.StartTime.Equal(start) || !grant.EndTime.Equal(grantEnd) {
		t.Fatalf("the active Team grant had %d bytes, pro=%t, direct revenue=%d and window %s to %s, want %d bytes, pro=true, zero direct revenue and %s to %s",
			grant.StartBalanceByteCount, grant.Pro, grant.NetRevenue, grant.StartTime, grant.EndTime, data, start, grantEnd)
	}

	// The active balance view does not read subsidy revenue. Check the
	// grant's subsidy and the renewal's billed revenue at their ledger rows.
	var subsidy, booked model.NanoCents
	var renewalCount int
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT subsidy_net_revenue_nano_cents FROM transfer_balance
			WHERE network_id = $1 AND balance_id = $2`, networkId, grant.BalanceId).Scan(&subsidy))
		server.Raise(conn.QueryRow(ctx, `
			SELECT COUNT(*), COALESCE(SUM(net_revenue_nano_cents), 0)::bigint FROM subscription_renewal
			WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND transaction_id = $4`,
			networkId, model.SubscriptionTypeTeam, model.SubscriptionMarketStripe, userPay6FirstInvoice).Scan(&renewalCount, &booked))
	})
	// A cent is 10 million of the ledger's units. Team keeps 70% of what
	// the seats cost after the same fees used for a paid subscription.
	wantRevenue := model.NanoCents(grossCents) * 7_000_000
	if renewalCount != 1 || booked != wantRevenue || subsidy != wantRevenue {
		t.Fatalf("the Team invoice recorded %d renewal rows, billed net %d and grant subsidy %d, want one renewal and %d in each revenue field",
			renewalCount, booked, subsidy, wantRevenue)
	}
	return grant.BalanceId
}

// Uses FakeStripe for customer creation and script answers for only the new
// recurring routes. Every request ends within two private HTTP listeners.
func startUserPay6TeamStripe(world *computeLedgerStripeFixture, networkId server.Id, checkout chan<- url.Values, invoices chan map[string]any) *httptest.Server {
	mux := http.NewServeMux()
	proxy := httputil.NewSingleHostReverseProxy(world.route.fake)
	proxy.Transport = world.route.local
	mux.Handle("POST /v1/customers", proxy)
	write := func(w http.ResponseWriter, value any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(value)
	}
	for _, route := range []string{"GET /v1/checkout/sessions", "GET /v1/subscriptions", "GET /v1/subscriptions/search"} {
		mux.HandleFunc(route, func(w http.ResponseWriter, _ *http.Request) {
			write(w, map[string]any{"object": "list", "data": []any{}, "has_more": false})
		})
	}
	for _, priceId := range []string{userPay6SeatsPrice, userPay6SeatPrice} {
		mux.HandleFunc("GET /v1/prices/"+priceId, func(w http.ResponseWriter, _ *http.Request) {
			price := map[string]any{
				"id": priceId, "object": "price", "active": true, "currency": "usd", "billing_scheme": "per_unit",
				"unit_amount_decimal": strconv.Itoa(userPay6MonthlyCents),
				"recurring":           map[string]any{"interval": "month", "interval_count": 1, "usage_type": "licensed"},
			}
			write(w, price)
		})
	}
	mux.HandleFunc("POST /v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid fixture Checkout form", http.StatusBadRequest)
			return
		}
		select {
		case checkout <- r.PostForm:
		default:
			http.Error(w, "the fixture has one Checkout", http.StatusConflict)
			return
		}
		write(w, map[string]any{
			"id": userPay6StripeSession, "object": "checkout.session", "status": "open", "mode": "subscription", "ui_mode": "hosted",
			"url": "https://checkout.stripe.example/c/" + userPay6StripeSession, "metadata": map[string]string{"team": "1"},
			"client_reference_id": networkId.String(),
		})
	})
	mux.HandleFunc("GET /v1/invoices/"+userPay6FirstInvoice, func(w http.ResponseWriter, r *http.Request) {
		select {
		case invoice := <-invoices:
			invoices <- invoice
			write(w, invoice)
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("GET /v1/subscriptions/"+userPay6Subscription, func(w http.ResponseWriter, _ *http.Request) {
		write(w, map[string]any{
			"id": userPay6Subscription, "object": "subscription", "status": "active",
			"metadata": map[string]string{"network_id": networkId.String(), "team": "1"},
			"items": map[string]any{"object": "list", "data": []map[string]any{
				{"id": "si_fixture_team_seats", "quantity": 1, "price": map[string]string{"id": userPay6SeatsPrice}},
				{"id": "si_fixture_team_seat", "quantity": userPay6BoughtSeats - userPay6IncludedSeats, "price": map[string]string{"id": userPay6SeatPrice}},
			}},
		})
	})
	return httptest.NewServer(mux)
}

// Supplies the provider's expanded short initial invoice, with a line for the
// first seats and one for the further. The event uses this fixture charge amount.
func userPay6Invoice(networkId server.Id, customerId string, start, end time.Time, cents int) map[string]any {
	const furtherSeats = userPay6BoughtSeats - userPay6IncludedSeats
	furtherCents := cents * furtherSeats / (1 + furtherSeats)
	line := func(id string, priceId string, quantity int, amount int) map[string]any {
		return map[string]any{
			"id": id, "type": "subscription", "subscription": userPay6Subscription, "amount": amount, "quantity": quantity,
			"currency": "usd", "price": map[string]string{"id": priceId},
			"period": map[string]int64{"start": start.Unix(), "end": end.Unix()},
		}
	}
	return map[string]any{
		"id": userPay6FirstInvoice, "object": "invoice", "status": "paid", "billing_reason": "subscription_create",
		"paid": true, "currency": "usd", "amount_paid": cents, "total": cents, "created": start.Unix(),
		"customer": map[string]any{"id": customerId, "object": "customer"},
		"subscription": map[string]any{
			"id": userPay6Subscription, "object": "subscription", "status": "active", "customer": customerId,
			"metadata": map[string]string{"network_id": networkId.String(), "team": "1"},
		},
		"lines": map[string]any{"object": "list", "data": []map[string]any{
			line("il_fixture_team_seats", userPay6SeatsPrice, 1, cents-furtherCents),
			line("il_fixture_team_seat", userPay6SeatPrice, furtherSeats, furtherCents),
		}},
	}
}
