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
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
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
// lifts it, Pro bought in the App Store lets both through, and its third is refused in turn. He cancels, and has Pro to
// the end of the month he paid for. Then the newer record and name stand for 14 days, are withheld, and return when he
// subscribes again, with no case against his network.
func TestE2eUserPay6Names(t *testing.T) {
	requireLoopbackOnly(t, "the PAY-6 names")
	qualification := readTierQualification(t, "PAY-6", "default", 1)
	closing := newTierClose(t, "PAY-6", false)
	e2eTestEnv().Run(t, func(t testing.TB) {
		// Team's limits are what a full Pro plan is offered
		defer worldInstallTeamLimits(DefaultWorldTeamSidecarLimits())()
		names := newQuotaDowngradeNames(t, "sam-names", 2, closing)
		defer names.close()
		ctx, world, networkId := names.ctx, names.world, names.network.NetworkId
		closing.tierNote(ctx, t, names.network)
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
			store.cancel(ctx, purchase, func() { requireRecordRefused("third", 2) })
			return requireUserHomeDowngradeExit(ctx, t, networkId, model.NetworkTierPro)
		}, func() { store.subscribe(ctx) })
		if model.NetworkHasOpenAbuseCase(ctx, networkId) {
			t.Fatal("reaching his limits, or his plan's end, opened a case against Sam")
		}
		closing.finish(ctx, t)
	})
	qualification.finish(t)
}

// Community sends to one recipient a day. Sam's second message waits for the next UTC day, and one he writes after he
// buys Pro goes out at once.
func TestE2eUserPay6Sends(t *testing.T) {
	requireLoopbackOnly(t, "the PAY-6 sends")
	qualification := readTierQualification(t, "PAY-6", "default", 1)
	runUserMailDailyQuotaWith(t, newCaseClose(t, "PAY-6", nil), func(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, name string) {
		restartPayEvs(t, world, qualification)
		openUserPay6AppStore(t, world, network, name).subscribe(ctx)
	}, nil)
	qualification.finish(t)
}

// Asks for a public publish of host for lasting from Sam's laptop as `ur bridge public-tls` asks it, has him approve it
// on his phone, the network's second device, and spends the approval, which files the grant. Answers why the grant did
// not activate, nil once it has. The laptop's own server is to end the visitors' TLS.
func publishUserPay6Host(ctx context.Context, t testing.TB, network *WorldNetwork, grants *sidecar.AclGrantFiler, host string, lasting time.Duration) error {
	t.Helper()
	return publishUserPay6HostAs(ctx, t, network, grants, host, lasting, protocol.AclAppMode_ACL_APP_MODE_RAW)
}

// publishUserPay6Host in an app mode of the caller's.
func publishUserPay6HostAs(ctx context.Context, t testing.TB, network *WorldNetwork, grants *sidecar.AclGrantFiler, host string, lasting time.Duration, appMode protocol.AclAppMode) error {
	t.Helper()
	running := network.Owner().Sidecar()
	now := time.Now()
	stored, err := grants.Action(ctx, &protocol.CanonicalAction{
		Kind: uint32(sidecar.SidecarActionPublish), Version: 1, Host: host, Port: 443,
		Audience: uint32(protocol.AclAudience_ACL_AUDIENCE_PUBLIC), AppMode: uint32(appMode),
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
	outcome, err := authorize(approveUserPay6Publish(ctx, t, network, pending.ApprovalId, host, protocol.AclAudience_ACL_AUDIENCE_PUBLIC, "public"))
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

// Sam reads the laptop's request to publish host for audience, called word, in his phone's app and approves it there.
// Answers what the phone signed, once the laptop holds the log it was signed on: the laptop judges the approval on its
// own copy, and refuses one signed on a later copy (§16.6).
func approveUserPay6Publish(ctx context.Context, t testing.TB, network *WorldNetwork, approvalId sidecar.Id, host string, audience protocol.AclAudience, word string) *bridge.Signed {
	t.Helper()
	laptop, phone := network.Owner(), network.Clients[1]
	ledger, err := laptop.Sidecar().ApprovalLedger()
	if err != nil {
		t.Fatal(err)
	}
	state, err := ledger.State(approvalId)
	if err != nil || state.Request == nil {
		t.Fatalf("read the publish's request: %v", err)
	}
	request, err := sidecar.ParseStoredApprovalRequest(state.Request)
	if err != nil {
		t.Fatal(err)
	}
	carried := &userPay6ApprovalLog{waiting: &sidecar.RecordPendingApproval{
		LogId: sidecar.NewId(), EntryId: sidecar.NewId(), Request: request, WriterSidecarId: laptop.Sidecar().Identity().SidecarId,
	}}
	defer phone.Sidecar().InstallApproverLog(carried)()
	approvals := sdk.NewSidecarApprovalsForTest(t, phone.Sidecar())
	card := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId)
	if card.Kind != sdk.SidecarApprovalKindRequest || card.Action != "publish" || card.Refused != "" || card.Uses != 1 || card.Channel != "device" ||
		!card.Decisions.Contains(sdk.SidecarDecisionApprove) || !strings.Contains(card.Text, "host: "+host+"\n") || !strings.Contains(card.Text, fmt.Sprintf("audience: %d (%s)", audience, word)) {
		t.Fatalf("Sam's phone does not show the publish of %s for his answer: %+v", host, card)
	}
	s12SdkResult(ctx, t, "approve the publish on the phone", func(callback sdk.SidecarResultCallback) {
		decideShownApproval(approvals, card, sdk.SidecarDecisionApprove, callback)
	})
	decision := &bridge.Signed{}
	if signed := carried.answer(); signed == nil || proto.Unmarshal(signed, decision) != nil {
		t.Fatalf("Sam's phone filed no decision on the publish of %s", host)
	}
	version := phone.Follower().Client().Pin().GetVersion()
	if _, err := laptop.Follower().Client().WaitFor(ctx, version); err != nil {
		t.Fatalf("Sam's laptop did not follow the log to his phone's %d: %v", version, err)
	}
	return decision
}

// One request of the laptop's as Sam's phone reads it, and the decision his phone files. The store his devices share
// carries both between them (§48.11). This world runs the hosted store alone, which takes no record from a Pro network
// without a compute plan, so the test carries them. The embedded interface supplies ApproverLog's unexported log
// listing, which a cancel alone calls.
type userPay6ApprovalLog struct {
	sidecar.ApproverLog
	waiting *sidecar.RecordPendingApproval

	stateLock sync.Mutex
	decision  []byte
}

// The request, until it is decided.
func (self *userPay6ApprovalLog) Pending(ctx context.Context) ([]*sidecar.RecordPendingApproval, error) {
	if self.answer() != nil {
		return []*sidecar.RecordPendingApproval{}, nil
	}
	return []*sidecar.RecordPendingApproval{self.waiting}, nil
}

// Keeps the one decision the phone signs.
func (self *userPay6ApprovalLog) FileDecision(ctx context.Context, logId sidecar.Id, storedSigned []byte, runId *sidecar.Id) (*sidecar.RecordEntryRef, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.decision != nil || logId != self.waiting.LogId {
		return nil, errors.New("the phone decided the publish twice, or another request")
	}
	self.decision = bytes.Clone(storedSigned)
	return &sidecar.RecordEntryRef{LogId: logId, EntryId: sidecar.NewId()}, nil
}

// The decision's signed bytes, nil before there is one.
func (self *userPay6ApprovalLog) answer() []byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.decision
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

// The store where the network's owner buys in the app.
func openUserPay6AppStore(t testing.TB, world *World, network *WorldNetwork, name string) *userPay6AppStore {
	t.Helper()
	return &userPay6AppStore{
		t: t, world: world, network: network, store: openUserPay6FakeAppStore(t, name),
		root: "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, name, false, false).Testing_Sign(),
	}
}

// A synthetic App Store whose signed answers api takes, for the buyer name.
func openUserPay6FakeAppStore(t testing.TB, name string) *computetest.FakeAppStore {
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
	return stores.AppStore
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

// Sam turns renewal off in the App Store, which tells the API. He keeps Pro, as check reads it, to the last minute of
// the month he paid for. He is on Community once the day's grace the server gives a store period is over too. The API
// reads Pro on the wall clock, so its rows move and not the clock. Apple's EXPIRED notice is not posted: the API refuses
// one signed ahead of its clock, and TIER-8 posts it on a clock of its own.
func (self *userPay6AppStore) cancel(ctx context.Context, purchase *computetest.FakeAppleTransaction, check func()) {
	t, networkId := self.t, self.network.NetworkId
	t.Helper()
	if err := self.store.TurnOffRenewal(purchase.OriginalTransactionId); err != nil {
		t.Fatal(err)
	}
	postUserHomeDowngradeAppleEvent(ctx, t, self.world, self.store.Notifications().Last("DID_CHANGE_RENEWAL_STATUS/AUTO_RENEW_DISABLED"))
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierPro)
	const left = time.Minute
	for _, step := range []struct {
		age  time.Duration
		tier model.NetworkTier
	}{
		{age: purchase.ExpiresDate.Add(-left).Sub(server.NowUtc()), tier: model.NetworkTierPro},
		{age: left + controller.SubscriptionGracePeriod + time.Hour, tier: model.NetworkTierFree},
	} {
		if err := worldAgeProRows(ctx, networkId, step.age); err != nil {
			t.Fatal(err)
		}
		requireUserHomeDowngradeTier(ctx, t, networkId, step.tier)
		if step.tier == model.NetworkTierPro {
			check()
		}
	}
}
