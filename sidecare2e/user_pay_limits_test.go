//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-6's limits past the devices and storage of TestE2eUserPay6: Sam's records, publishes and sends, which Community
// refuses at the DNS API, the config log and the SMTP edge, and which his App Store plan lifts. Limits here are one on
// Community and two on Pro, so each is met by a person's second use and not by thousands.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Community holds one record and one published name. Sam's second of each is refused with the number he has and what
// lifts it, Pro bought in the App Store lets both through, and its third is refused in turn. Once Apple refunds him the
// newer record and name stand for 14 days, are then withheld, and return when he subscribes again, with no case
// against his network.
func TestE2eUserPay6Names(t *testing.T) {
	requireLoopbackOnly(t, "the PAY-6 names")
	qualification := readTierQualification(t, "PAY-6", "default", 1)
	e2eTestEnv().Run(t, func(t testing.TB) {
		// Team's limits are what a full Pro plan is offered
		defer worldInstallTeamLimits(DefaultWorldTeamSidecarLimits())()
		names := newQuotaDowngradeNames(t, "sam-names", 2)
		defer names.close()
		ctx, world, networkId := names.ctx, names.world, names.network.NetworkId
		// api installs this at its start. Without it every network counts as in its first week, which holds one published
		// name on any plan, a cap that no purchase lifts (§21.7); Sam's is a month old.
		world.T3().OnClose(itBridgeInstallAbuseStanding(world.T3().Context()))
		store := openUserPay6AppStore(t, world, names.network, "sam-names")
		names.savePolicy(`,"requests":[{"src":["autogroup:member"],"dst":["dns:alpha","sock:tls/443/alpha",` +
			`"dns:zeta","sock:tls/443/zeta","dns:third","sock:tls/443/third"],` +
			`"allow":["publish","listen"],"maxExpiry":"1h","approver":["autogroup:self"],"evidence":["device"]}]`)
		names.installGate()
		grants := sidecar.NewAclGrantFiler(names.device.Sidecar(), names.device.Follower().AclEngine())
		defer names.device.Sidecar().RegisterEffectLookup(sidecar.SidecarActionPublish, grants.Lookup)()
		requireRecordRefused := func(host string, limit int64) {
			t.Helper()
			err := names.setRecord(host)
			var refusal *sidecar.DnsApiError
			want := sidecar.QuotaRefusal{LimitKey: model.DnsEntriesLimitKey, Limit: limit, Used: limit, Upgrade: true}
			if !errors.As(err, &refusal) || refusal.Status != http.StatusPaymentRequired || refusal.Refusal == nil || *refusal.Refusal != want {
				t.Fatalf("a record past %d was answered %v, want %+v", limit, err, want)
			}
		}
		requirePublishRefused := func(host string, limit int64) {
			t.Helper()
			err := publishUserPay6Host(ctx, t, names.network, grants, host, time.Hour)
			var refusal *sidecar.SidecarApiError
			want := sidecar.QuotaRefusal{LimitKey: sidecar.AclTlsEndpointsLimitKey, Limit: limit, Used: limit, Upgrade: true}
			if !errors.As(err, &refusal) || refusal.Status != http.StatusPaymentRequired || refusal.QuotaRefusal == nil || *refusal.QuotaRefusal != want {
				t.Fatalf("a publish past %d was answered %v, want %+v", limit, err, want)
			}
		}
		if err := names.setRecord(quotaDowngradeKeepHost); err != nil {
			t.Fatalf("Sam's first record on Community: %v", err)
		}
		// a standing publish needs Pro (§8.5), so Community's one name is a short one
		if err := publishUserPay6Host(ctx, t, names.network, grants, quotaDowngradeKeepHost, time.Hour); err != nil {
			t.Fatalf("Sam's first publish on Community: %v", err)
		}
		requireRecordRefused(quotaDowngradeOverHost, 1)
		requirePublishRefused(quotaDowngradeOverHost, 1)

		restartPayEvs(t, world, qualification)
		purchase := store.subscribe(ctx)
		if err := names.setRecord(quotaDowngradeOverHost); err != nil {
			t.Fatalf("Sam's second record on Pro: %v", err)
		}
		if err := publishUserPay6Host(ctx, t, names.network, grants, quotaDowngradeOverHost, time.Hour); err != nil {
			t.Fatalf("Sam's second publish on Pro: %v", err)
		}
		requireRecordRefused("third", 2)
		requirePublishRefused("third", 2)

		names.publish()
		names.checkSuspension(func() time.Time {
			store.refund(ctx, purchase)
			return requireUserHomeDowngradeExit(ctx, t, networkId, model.NetworkTierPro)
		}, func() { store.subscribe(ctx) })
		if model.NetworkHasOpenAbuseCase(ctx, networkId) {
			t.Fatal("reaching his limits, or his plan's end, opened a case against Sam")
		}
	})
	qualification.finish(t)
}

// Community sends to one recipient a day. Sam's second message waits for the next UTC day, and one he writes after he
// buys Pro goes out at once.
func TestE2eUserPay6Sends(t *testing.T) {
	requireLoopbackOnly(t, "the PAY-6 sends")
	qualification := readTierQualification(t, "PAY-6", "default", 1)
	runUserMailDailyQuota(t, func(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, name string) {
		restartPayEvs(t, world, qualification)
		openUserPay6AppStore(t, world, network, name).subscribe(ctx)
	})
	qualification.finish(t)
}

// Asks for a public publish of host for lasting from Sam's laptop as `ur bridge public-tls` asks it, approves it on his
// phone, the network's second device, and spends the approval, which files the grant. Answers why the grant did not
// activate, nil once it has.
func publishUserPay6Host(ctx context.Context, t testing.TB, network *WorldNetwork, grants *sidecar.AclGrantFiler, host string, lasting time.Duration) error {
	t.Helper()
	running := network.Owner().Sidecar()
	now := time.Now()
	stored, err := grants.Action(ctx, &protocol.CanonicalAction{
		Kind: uint32(sidecar.SidecarActionPublish), Version: 1, Host: host, Port: 443,
		Audience: uint32(protocol.AclAudience_ACL_AUDIENCE_PUBLIC), AppMode: uint32(protocol.AclAppMode_ACL_APP_MODE_RAW),
	}, &sidecar.AclGrantRequest{
		Subject: running.Identity().SidecarId, GrantDst: []string{"dns:" + host, "sock:tls/443/" + host},
		GrantAllow: []string{"publish", "listen"}, ExpiresMs: now.Add(lasting).UnixMilli(),
	}, now)
	if err != nil {
		t.Fatalf("the publish of %s: %v", host, err)
	}
	authorize := func(decision *bridge.Signed) (*sidecar.SidecarOutcome, error) {
		action, err := sidecar.NewSidecarAction(stored, sidecar.SidecarRiskNormal, sidecar.SidecarRiskNormal, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		action.Effect = grants.Effect(stored)
		err = running.Authorize(ctx, action, decision)
		return action.Outcome, err
	}
	var pending *sidecar.ApprovalPendingError
	if _, err := authorize(nil); !errors.As(err, &pending) {
		t.Fatalf("the publish of %s did not wait for Sam: %v", host, err)
	}
	outcome, err := authorize(approveUserPay6Publish(ctx, t, network, host, pending.ApprovalId))
	switch {
	case err != nil:
		return err
	case outcome == nil:
		t.Fatalf("the spent approval of %s had no outcome", host)
	case outcome.State != sidecar.ApprovalOutcomeDone:
		return errors.Join(outcome.Err, errors.New("the publish's grant did not activate"))
	}
	// the grant is the log's new head, which the laptop must hold for its next save or approval to be judged against
	if err := network.Owner().Follower().Client().CatchUp(ctx); err != nil {
		t.Fatalf("Sam's laptop did not follow the grant of %s it filed: %v", host, err)
	}
	return nil
}

// Sam's yes on his phone, the network's second device, to the publish of host his laptop asks as approvalId: what the
// phone's approval sheet signs once he confirms it.
func approveUserPay6Publish(ctx context.Context, t testing.TB, network *WorldNetwork, host string, approvalId sidecar.Id) *bridge.Signed {
	t.Helper()
	phone := network.Clients[1]
	ledger, err := network.Owner().Sidecar().ApprovalLedger()
	if err != nil {
		t.Fatal(err)
	}
	approval, err := ledger.State(approvalId)
	if err != nil || approval.Request == nil {
		t.Fatalf("read the publish's request: %v", err)
	}
	request, err := sidecar.ParseStoredApprovalRequest(approval.Request)
	if err != nil {
		t.Fatal(err)
	}
	pin := phone.Follower().Client().Pin()
	// the laptop judges the approval on its own copy of the log, and refuses one signed on a later copy (§16.6)
	if _, err := network.Owner().Follower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
		t.Fatalf("Sam's laptop did not follow the log to his phone's %d: %v", pin.GetVersion(), err)
	}
	requestSha256, payloadSha256 := request.Sha256(), request.Action.PayloadSha256()
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.ApprovalDecision{
		ApprovalId: bytes.Clone(request.Request.GetApprovalId()), RequestSha256: requestSha256[:], PayloadSha256: payloadSha256[:],
		Decision: uint32(protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE), Uses: 1, NotAfterMillis: request.Request.GetNotAfterMillis(),
		ApproverMemberId: phone.MemberId.Bytes(), Channel: uint32(protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE),
		RequesterSidecarId: bytes.Clone(request.Request.GetRequesterSidecarId()),
		AuthPin:            &bridge.AuthPin{Version: pin.GetVersion(), Chain: bytes.Clone(pin.GetChain())}, Version: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	decision, err := phone.Sidecar().Sign(sidecar.ApprovalPurpose, bridge.SignedType_SIGNED_APPROVAL_DECISION, body, nil)
	if err != nil {
		t.Fatalf("sign Sam's approval on his phone: %v", err)
	}
	return decision
}

// Sam's App Store account and the purchase routes his app reports it by.
type userPay6AppStore struct {
	t       testing.TB
	world   *World
	network *WorldNetwork
	root    string
	store   *computetest.FakeAppStore
}

const userPay6ProductId = "supporter_monthly_26"

func openUserPay6AppStore(t testing.TB, world *World, network *WorldNetwork, name string) *userPay6AppStore {
	t.Helper()
	settings := computetest.DefaultFakeStoresSettings()
	// the seed numbers the transactions, and Apple gives no two accounts one number
	stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Settings: settings, Seed: t.Name() + " " + name, Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stores.Close)
	t.Cleanup(handlers.Testing_InstallAppleComputeVerifier(stores.AppStore.RootCertificate(), settings.AppStore.BundleId,
		settings.AppStore.AppAppleId, settings.AppStore.Environment, userPay6ProductId))
	return &userPay6AppStore{
		t: t, world: world, network: network, store: stores.AppStore,
		root: "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, name, false, false).Testing_Sign(),
	}
}

// Sam subscribes to Pro and his app reports the signed transaction.
func (self *userPay6AppStore) subscribe(ctx context.Context) *computetest.FakeAppleTransaction {
	t := self.t
	t.Helper()
	purchase, err := self.store.Subscribe(&computetest.FakeApplePurchase{
		ProductId: userPay6ProductId, SubscriptionGroupId: "fixture-pro", AppAccountToken: self.network.NetworkId.String(),
		Payer: "Sam fixture buyer", Price: 9990,
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := self.store.SignedTransaction(purchase.TransactionId)
	if err != nil {
		t.Fatal(err)
	}
	status, body, err := self.world.T3().Api().Call(ctx, http.MethodPost, "/subscription/verify-apple-transaction", self.root,
		&controller.VerifyAppleTransactionArgs{SignedTransaction: signed})
	report := &controller.VerifyStorePurchaseResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, report) != nil || report.Status != controller.VerifyPurchaseStatusCredited {
		t.Fatalf("report Sam's App Store purchase (HTTP %d, status %q, %v)", status, report.Status, err)
	}
	requireUserHomeDowngradeTier(ctx, t, self.network.NetworkId, model.NetworkTierPro)
	return purchase
}

// Apple refunds the purchase and tells the API, which ends the plan at once.
func (self *userPay6AppStore) refund(ctx context.Context, purchase *computetest.FakeAppleTransaction) {
	self.t.Helper()
	if err := self.store.Refund(purchase.TransactionId); err != nil {
		self.t.Fatal(err)
	}
	postUserHomeDowngradeAppleEvent(ctx, self.t, self.world, self.store.Notifications().Last("REFUND"))
	requireUserHomeDowngradeTier(ctx, self.t, self.network.NetworkId, model.NetworkTierFree)
}
