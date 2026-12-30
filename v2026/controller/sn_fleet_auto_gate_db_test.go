package controller

// What stands behind a claim before anyone pays for it, and what happens when it goes away
// in the middle: a device, a key, an account or the time before an epoch. Against a real
// database. Run through dbtest.sh.

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/urfoundation/sn/v2026/miner/onchain"
	sdkprotocol "github.com/urnetwork/sdk/v2026/sn/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

func (self *testingFleetAuto) check(byJwt *session.ByJwt, args *SnFleetDeviceArgs) *SnFleetDeviceResult {
	self.t.Helper()
	result, err := GetSnFleetDevice(args, self.session(byJwt))
	if err != nil {
		self.t.Fatal(err)
	}
	return result
}

func (self *testingFleetAuto) claim() *SnFleetClaimResult {
	self.t.Helper()
	claim, err := GetSnFleetClaim(self.session(self.f.owner))
	if err != nil {
		self.t.Fatal(err)
	}
	return claim
}

func (self *testingFleetAuto) exec(sql string, args ...any) {
	self.t.Helper()
	server.Tx(self.ctx(), func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx(), sql, args...))
	})
}

func (self *testingFleetAuto) topUp() *SnFleetTopUpResult {
	self.t.Helper()
	result, err := SnFleetTopUp(self.session(self.f.owner))
	if err != nil {
		self.t.Fatal(err)
	}
	return result
}

// The device signs its open binding, as its sdk does.
func (self *testingFleetAuto) sign(byJwt *session.ByJwt, seed []byte) {
	self.t.Helper()
	binding, err := snFleetAutoBindingFromJson(self.check(byJwt, &SnFleetDeviceArgs{}).BindingJson)
	if err != nil {
		self.t.Fatal(err)
	}
	digest, err := binding.Digest()
	if err != nil {
		self.t.Fatal(err)
	}
	result, err := SnFleetDeviceSignature(&SnFleetDeviceSignatureArgs{
		Digest:          "0x" + hex.EncodeToString(digest[:]),
		ClientSignature: "0x" + hex.EncodeToString(ed25519.Sign(ed25519.NewKeyFromSeed(seed), digest[:])),
	}, self.session(byJwt))
	if err != nil || !result.Accepted {
		self.t.Fatalf("%+v %v", result, err)
	}
}

// A claim up to its queued bind: one device, chosen, signed by both and mirrored.
func (self *testingFleetAuto) queueBind(hotkeySeed [32]byte, uid uint16) (seed []byte, bind *model.SnFleetAutoRelay) {
	self.t.Helper()
	self.consent()
	self.authorize(hotkeySeed)
	self.register(self.hotkey(hotkeySeed), uid)
	seed = self.device(self.f.provider, 1, 1)
	self.check(self.f.provider, &SnFleetDeviceArgs{})
	self.settle()
	SnFleetAutoStep(self.ctx())
	if accepted := self.hotkeySign(hotkeySeed); accepted != 1 {
		self.t.Fatalf("accepted %d", accepted)
	}
	self.sign(self.f.provider, seed)
	generation := model.GetSnFleetAutoNewestGeneration(self.ctx(), self.deploymentKey(), self.f.owner.NetworkId)
	self.chain.mirroredHash, self.chain.mirroredBlock = generation.CommitmentHash, 600
	SnFleetAutoStep(self.ctx())
	rows := self.relayRows()
	if len(rows) != 1 || rows[0].Kind != model.SnFleetAutoRelayBind {
		self.t.Fatalf("rows %+v", rows)
	}
	return seed, rows[0]
}

// The claim says how many devices could be chosen now, and that's what the app pays on: a
// device that didn't ask lately, left, or couldn't be measured isn't one. Before, the claim
// said nothing of it, and a spot nobody could fill was paid for.
func TestSnFleetAutoClaimCountsDevicesThatCouldFillASpotDb(t *testing.T) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		provider, sibling := env.f.provider, env.f.sibling
		env.consent()
		env.device(provider, 1, 1)
		env.device(sibling, 2, 2)
		if claim := env.claim(); claim.Counts.Checked != 0 || claim.NoDevice {
			t.Fatalf("before an authorization: %+v", claim)
		}
		env.authorize([32]byte{0xb1})
		// not said at once: the devices haven't had their turn to ask
		if claim := env.claim(); claim.Counts.Checked != 0 || claim.NoDevice {
			t.Fatalf("just authorized: %+v", claim)
		}
		env.exec(`UPDATE sn_fleet_auto_authorization SET update_time = update_time - interval '9 hours'`)
		if claim := env.claim(); claim.Counts.Checked != 0 || !claim.NoDevice {
			t.Fatalf("nine hours with no device: %+v", claim)
		}

		env.check(provider, &SnFleetDeviceArgs{})
		if claim := env.claim(); claim.Counts.Checked != 1 || claim.NoDevice {
			t.Fatalf("one device: %+v", claim)
		}
		env.check(sibling, &SnFleetDeviceArgs{})
		if claim := env.claim(); claim.Counts.Checked != 2 {
			t.Fatalf("two devices: %+v", claim)
		}
		// one the validator can't measure isn't chosen, so it isn't counted
		env.evidence.Eligible[*sibling.ClientId] = false
		if claim := env.claim(); claim.Counts.Checked != 1 {
			t.Fatalf("one can't be measured: %+v", claim)
		}
		env.evidence.Eligible[*sibling.ClientId] = true
		// nor one bound to someone else's fleet
		env.bound(*sibling.ClientId, 3, [32]byte{0xee}, [32]byte{0xef}, 9, 8, 19, 1000)
		if claim := env.claim(); claim.Counts.Checked != 1 {
			t.Fatalf("one is in another fleet: %+v", claim)
		}
		// 11 hours ago is too long: it would be gone from the list by the time one is made
		env.exec(`UPDATE sn_fleet_auto_device SET last_check_time = last_check_time - interval '11 hours'`)
		env.exec(`UPDATE sn_fleet_auto_authorization SET update_time = update_time - interval '11 hours'`)
		if claim := env.claim(); claim.Counts.Checked != 0 || !claim.NoDevice {
			t.Fatalf("not lately: %+v", claim)
		}
		env.check(provider, &SnFleetDeviceArgs{})
		if left, err := SnFleetDeviceLeave(&SnFleetDeviceLeaveArgs{}, env.session(provider)); err != nil || !left.Left {
			t.Fatalf("%+v %v", left, err)
		}
		if claim := env.claim(); claim.Counts.Checked != 0 || !claim.NoDevice {
			t.Fatalf("it left: %+v", claim)
		}
	})
}

// No device that can sign, no money. A network with no provider, and one whose providers
// all run a release that doesn't sign by itself: such a provider never asks for work. The
// claim says so while registering is open, so the devices are all that holds it: the app
// is given nothing to sign, no top-up is queued, and nothing is relayed, not even once the
// hotkey was registered by hand. When one provider updates and asks, the claim goes on.
func TestSnFleetAutoNoReadyDeviceNoMoneyDb(t *testing.T) {
	for _, providers := range []int64{0, 2} {
		snWalletProviderScopeRun(t, func(t testing.TB) {
			env := newTestingFleetAuto(t)
			ctx := env.ctx()
			key := env.deploymentKey()
			hotkeySeed := [32]byte{0xb1}
			if 0 < providers {
				handlerId := model.CreateNetworkClientHandler(ctx)
				for i, byJwt := range []*session.ByJwt{env.f.provider, env.f.sibling} {
					if _, _, _, _, err := model.ConnectNetworkClient(ctx, *byJwt.ClientId, "192.0.2.1:4000", handlerId); err != nil {
						t.Fatal(err)
					}
					model.SetProvide(ctx, *byJwt.ClientId, map[model.ProvideMode][]byte{model.ProvideModePublic: make([]byte, 32)})
					// measured and eligible in every other way
					env.device(byJwt, byte(i+1), byte(i+1))
				}
			}
			requireNothing := func(when string) {
				t.Helper()
				SnFleetAutoStep(ctx)
				SnFleetAutoRelayStep(ctx)
				claim := env.claim()
				if !claim.BindingOpen || claim.Counts.Checked != 0 || !claim.NoDevice || claim.Counts.StillToUpdate != providers {
					t.Fatalf("%s: %+v", when, claim)
				}
				if claim.Manifest != nil || len(claim.HotkeyWork) != 0 {
					t.Fatalf("%s: asked for a signature: %+v", when, claim)
				}
				if result := env.topUp(); result.Error == nil || result.Error.Message == "" || result.AmountRao != 0 {
					t.Fatalf("%s: a top-up: %+v", when, result)
				}
				if topUp := model.GetSnFleetAutoTopUp(ctx, key, env.f.owner.NetworkId); topUp != nil || len(env.relayRows()) != 0 || len(env.relayer.sent) != 0 {
					t.Fatalf("%s: top-up %+v, queued %d, sent %d", when, topUp, len(env.relayRows()), len(env.relayer.sent))
				}
			}
			env.consent()
			env.authorize(hotkeySeed)
			env.settle()
			if claim := env.claim(); claim.CurrentBlock < claim.RegisterAfterBlock || claim.RegisterBeforeBlock < claim.CurrentBlock {
				t.Fatalf("registering isn't open, so this shows nothing: %+v", claim)
			}
			requireNothing("registering is open")
			env.register(env.hotkey(hotkeySeed), 42)
			requireNothing("registered by hand")
			delete(env.holders.Holders, 42)

			if providers == 0 {
				return
			}
			env.check(env.f.provider, &SnFleetDeviceArgs{})
			if claim := env.claim(); claim.Counts.Checked != 1 || claim.NoDevice || claim.Counts.StillToUpdate != providers-1 {
				t.Fatalf("one provider updated: %+v", claim)
			}
			if result := env.topUp(); result.Error != nil {
				t.Fatalf("one provider updated: %+v", result.Error)
			}
		})
	}
}

// A top-up pays for a registration that can be made now: not before the window opens, when
// the burn may be another by then, and not one that waited in the queue past its end. The
// app asks as the window opens, so a host whose read of the chain is a little older pays.
func TestSnFleetAutoTopUpWaitsUntilRegisteringIsOpenDb(t *testing.T) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		ctx := env.ctx()
		key := env.deploymentKey()
		env.consent()
		env.authorize([32]byte{0xb1})
		env.device(env.f.provider, 1, 1)
		env.check(env.f.provider, &SnFleetDeviceArgs{})
		at := func(head uint64) {
			env.epoch = &StEpochState{Epoch: 10, EpochStartBlock: 500_000, TEpochBlocks: 50_400, HeadBlock: head}
		}
		const opens, closes = 550_400 - snFleetAutoImmunityBlocks, 550_400 - snFleetAutoRegisterRunwayBlocks
		at(opens - snFleetAutoTopUpLeadBlocks - 1)
		if result := env.topUp(); result.Error == nil || len(env.relayRows()) != 0 {
			t.Fatalf("before registering opens: %+v", result)
		}
		at(opens - snFleetAutoTopUpLeadBlocks)
		if result := env.topUp(); result.Error != nil || len(env.relayRows()) != 1 {
			t.Fatalf("as registering opens: %+v", result)
		}
		at(closes + 1)
		SnFleetAutoRelayStep(ctx)
		if topUp := model.GetSnFleetAutoTopUp(ctx, key, env.f.owner.NetworkId); len(env.relayer.sent) != 0 || !topUp.Unpaid() {
			t.Fatalf("after registering closed: sent %d, %+v", len(env.relayer.sent), topUp)
		}
	})
}

// Before the first window a claim only authorizes, which is free: the server says that
// registering opens later, and pays no top-up, for a network that has everything else, in
// an epoch whose own window is open. As that window opens it does.
func TestSnFleetAutoNothingIsPaidBeforeTheFirstWindowDb(t *testing.T) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		ctx := env.ctx()
		previous := snFleetAutoConfig
		snFleetAutoConfig = defaultSnFleetAutoSettings()
		snFleetAutoConfig.FirstEpochs = map[uint64]uint64{stConfig().ChainId: 13}
		t.Cleanup(func() { snFleetAutoConfig = previous })
		const opens = 500_000 + 3*50_400 - snFleetAutoImmunityBlocks
		env.consent()
		env.authorize([32]byte{0xb1})
		env.device(env.f.provider, 1, 1)
		for _, c := range []struct {
			epoch uint64
			head  uint64
			open  bool
		}{{epoch: 10, head: 530_000}, {epoch: 11, head: 580_000}, {epoch: 12, head: opens - snFleetAutoTopUpLeadBlocks - 1}, {epoch: 12, head: opens, open: true}} {
			env.epoch = &StEpochState{Epoch: c.epoch, EpochStartBlock: 500_000 + (c.epoch-10)*50_400, TEpochBlocks: 50_400, HeadBlock: c.head}
			env.check(env.f.provider, &SnFleetDeviceArgs{})
			claim := env.claim()
			if claim.AuthorizationMessage == "" || claim.Counts.Checked != 1 || claim.RegisterAfterBlock != opens || claim.CurrentBlock != c.head {
				t.Fatalf("epoch %d, block %d: %+v", c.epoch, c.head, claim)
			}
			result := env.topUp()
			SnFleetAutoStep(ctx)
			SnFleetAutoRelayStep(ctx)
			if (result.Error == nil) != c.open || (0 < len(env.relayer.sent)) != c.open {
				t.Fatalf("epoch %d, block %d: %+v, sent %d", c.epoch, c.head, result, len(env.relayer.sent))
			}
		}
	})
}

// A hotkey registered by hand doesn't get around the first epoch: until the epoch before it
// no list is built, nobody is asked for a signature and no binding is paid for. Then the
// network's list is for the first epoch.
func TestSnFleetAutoNothingIsBoundBeforeTheFirstEpochDb(t *testing.T) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		ctx := env.ctx()
		key := env.deploymentKey()
		previous := snFleetAutoConfig
		snFleetAutoConfig = defaultSnFleetAutoSettings()
		snFleetAutoConfig.FirstEpochs = map[uint64]uint64{stConfig().ChainId: 13}
		t.Cleanup(func() { snFleetAutoConfig = previous })
		hotkeySeed := [32]byte{0xb1}
		env.consent()
		env.authorize(hotkeySeed)
		env.register(env.hotkey(hotkeySeed), 42)
		env.device(env.f.provider, 1, 1)
		env.settle()
		for epoch := uint64(10); epoch <= 12; epoch += 1 {
			start := 500_000 + (epoch-10)*50_400
			env.epoch = &StEpochState{Epoch: epoch, EpochStartBlock: start, TEpochBlocks: 50_400, HeadBlock: start + 30_000}
			env.check(env.f.provider, &SnFleetDeviceArgs{})
			SnFleetAutoStep(ctx)
			SnFleetAutoRelayStep(ctx)
			generation := model.GetSnFleetAutoNewestGeneration(ctx, key, env.f.owner.NetworkId)
			claim := env.claim()
			if epoch < 12 {
				if generation != nil || claim.Manifest != nil || len(claim.HotkeyWork) != 0 || len(env.relayRows()) != 0 || len(env.relayer.sent) != 0 {
					t.Fatalf("epoch %d: %+v, %+v, sent %d", epoch, generation, claim, len(env.relayer.sent))
				}
				continue
			}
			if generation == nil || claim.Manifest == nil {
				t.Fatalf("epoch %d: %+v, %+v", epoch, generation, claim)
			}
			members := model.GetSnFleetAutoMembers(ctx, key, env.f.owner.NetworkId, generation.Generation)
			if len(members) != 1 || members[0].ValidFromEpoch != 13 {
				t.Fatalf("members %+v", members)
			}
		}
	})
}

// A payout key or hotkey changed in the middle. A device signs only for the keys it
// pinned, so one that pinned others isn't counted or chosen, and it gets the authorization
// to see that for itself. What devices asked before the change says nothing after it.
func TestSnFleetAutoDevicePinnedToAnotherKeyIsNotCountedDb(t *testing.T) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		ctx := env.ctx()
		key := env.deploymentKey()
		owner, provider := env.f.owner, env.f.provider
		coldkey, hotkey := env.coldkey.Public().Encode(), env.hotkey([32]byte{0xb1})
		pin := func(value [32]byte) string {
			return "0x" + hex.EncodeToString(value[:])
		}
		env.consent()
		env.authorize([32]byte{0xb1})
		env.device(provider, 1, 1)

		env.check(provider, &SnFleetDeviceArgs{Coldkey: pin(coldkey), Hotkey: pin(hotkey)})
		if claim := env.claim(); claim.Counts.Checked != 1 {
			t.Fatalf("the network's own keys: %+v", claim)
		}
		for name, args := range map[string]*SnFleetDeviceArgs{
			"another coldkey": {Coldkey: pin([32]byte{0x01}), Hotkey: pin(hotkey)},
			"another hotkey":  {Coldkey: pin(coldkey), Hotkey: pin([32]byte{0x02})},
		} {
			work := env.check(provider, args)
			if work.Authorization == nil || work.BindingJson != "" || work.HotkeySignature != "" {
				t.Fatalf("%s: %+v", name, work)
			}
			if claim := env.claim(); claim.Counts.Checked != 0 {
				t.Fatalf("%s: %+v", name, claim)
			}
			env.check(provider, &SnFleetDeviceArgs{Coldkey: pin(coldkey)})
		}
		if _, err := GetSnFleetDevice(&SnFleetDeviceArgs{Coldkey: "0x01"}, env.session(provider)); err == nil {
			t.Fatal("a short key was taken")
		}

		// signing the same keys again leaves what the devices said
		env.authorize([32]byte{0xb1})
		if claim := env.claim(); claim.Counts.Checked != 1 {
			t.Fatalf("the same authorization again: %+v", claim)
		}
		// another hotkey: the device said nothing about this one yet
		env.authorize([32]byte{0xb2})
		if claim := env.claim(); claim.Counts.Checked != 0 {
			t.Fatalf("asked before the change: %+v", claim)
		}
		env.check(provider, &SnFleetDeviceArgs{Coldkey: pin(coldkey), Hotkey: pin(hotkey)})
		env.settle()
		env.register(env.hotkey([32]byte{0xb2}), 42)
		SnFleetAutoStep(ctx)
		if generation := model.GetSnFleetAutoNewestGeneration(ctx, key, owner.NetworkId); generation != nil {
			t.Fatalf("a list of devices that would all refuse: %+v", generation)
		}
	})
}

// A network whose one device refused, and which a person then let join again. The refusal
// was looked up in the newest list, and with no other device there was never a newer one,
// so the device stayed out for good.
func TestSnFleetAutoSoleDeviceJoinsAgainAfterARefusalDb(t *testing.T) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		ctx := env.ctx()
		key := env.deploymentKey()
		owner, provider := env.f.owner, env.f.provider
		hotkeySeed := [32]byte{0xb1}
		env.consent()
		env.authorize(hotkeySeed)
		env.register(env.hotkey(hotkeySeed), 42)
		env.device(provider, 1, 1)
		env.check(provider, &SnFleetDeviceArgs{})
		env.settle()
		SnFleetAutoStep(ctx)
		env.hotkeySign(hotkeySeed)
		refuse := func() {
			if result, err := SnFleetDeviceSignature(&SnFleetDeviceSignatureArgs{Refusal: sdkprotocol.FleetRefusalColdkeyChanged}, env.session(provider)); err != nil || !result.Accepted {
				t.Fatalf("%+v %v", result, err)
			}
			if work := env.check(provider, &SnFleetDeviceArgs{}); work.BindingJson != "" {
				t.Fatalf("offered after a refusal: %+v", work)
			}
		}
		refuse()
		// reset in the same epoch: its open binding is offered again
		if work := env.check(provider, &SnFleetDeviceArgs{NeedConsent: true}); work.BindingJson == "" || work.Consent == nil {
			t.Fatalf("not offered after a reset: %+v", work)
		}

		// refused again and not reset: left out of the next epoch's list, and not for good
		refuse()
		for _, c := range []struct {
			epoch  uint64
			chosen bool
		}{{epoch: 11}, {epoch: 12, chosen: true}} {
			env.epoch = &StEpochState{Epoch: c.epoch, EpochStartBlock: c.epoch * 50_400, TEpochBlocks: 50_400, HeadBlock: c.epoch*50_400 + 30_000}
			env.check(provider, &SnFleetDeviceArgs{})
			SnFleetAutoStep(ctx)
			if chosen := model.GetSnFleetAutoNewestGeneration(ctx, key, owner.NetworkId).BuiltEpoch == c.epoch; chosen != c.chosen {
				t.Fatalf("epoch %d: chosen %t", c.epoch, chosen)
			}
		}
	})
}

// A second top-up. One that certainly paid nothing can be asked for again after an hour,
// at most three signed ones, and never while one may still land. Before, a failed one was
// the network's only one, and the claim waited for it for good.
func TestSnFleetAutoTopUpThatPaidNothingIsTriedAgainDb(t *testing.T) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		ctx := env.ctx()
		key := env.deploymentKey()
		networkId := env.f.owner.NetworkId
		env.consent()
		env.authorize([32]byte{0xb1})
		env.device(env.f.provider, 1, 1)
		env.check(env.f.provider, &SnFleetDeviceArgs{})
		current := func() *model.SnFleetAutoTopUp {
			return model.GetSnFleetAutoTopUp(ctx, key, networkId)
		}
		requireAgain := func(name string) {
			t.Helper()
			if claim := env.claim(); !claim.TopUp.Used || claim.TopUp.Available || claim.TopUp.Landed {
				t.Fatalf("%s, within the hour: %+v", name, claim.TopUp)
			}
			if result := env.topUp(); result.Error == nil {
				t.Fatalf("%s: a second one within the hour", name)
			}
			env.exec(`UPDATE sn_fleet_auto_relay SET update_time = update_time - interval '61 minutes'`)
			if claim := env.claim(); claim.TopUp.Used || !claim.TopUp.Available {
				t.Fatalf("%s, after the hour: %+v", name, claim.TopUp)
			}
			previous := current().RelayId
			if result := env.topUp(); result.Error != nil {
				t.Fatalf("%s: %+v", name, result.Error)
			}
			if current().RelayId == previous || current().Status != model.SnFleetAutoRelayQueued {
				t.Fatalf("%s: %+v", name, current())
			}
		}

		if result := env.topUp(); result.Error != nil {
			t.Fatalf("%+v", result.Error)
		}
		// refused before it was signed: free, and no row is left of it
		model.SetSnFleetAutoRelaySettled(ctx, current().RelayId, model.SnFleetAutoRelayFailed, "preflight eth_call failed")
		requireAgain("never signed")
		if try := current().Try; try != 1 {
			t.Fatalf("try %d", try)
		}
		for try := 2; try <= 3; try += 1 {
			if !model.SetSnFleetAutoRelaySent(ctx, current().RelayId, "0xabc", uint64(try), "0xdef", []byte{9}) {
				t.Fatal("the queued row couldn't be marked as sent")
			}
			if claim := env.claim(); !claim.TopUp.Used || claim.TopUp.Available {
				t.Fatalf("one that may still land: %+v", claim.TopUp)
			}
			model.SetSnFleetAutoRelaySettled(ctx, current().RelayId, model.SnFleetAutoRelayFailed, model.SnFleetAutoRelayReverted)
			requireAgain("reverted")
			if current().Try != try {
				t.Fatalf("try %d, want %d", current().Try, try)
			}
		}
		// the third signed one is the last: the person funds the registration instead
		model.SetSnFleetAutoRelaySent(ctx, current().RelayId, "0xabc", 9, "0xdef", []byte{9})
		model.SetSnFleetAutoRelaySettled(ctx, current().RelayId, model.SnFleetAutoRelayFailed, model.SnFleetAutoRelayNonceTaken)
		env.exec(`UPDATE sn_fleet_auto_relay SET update_time = update_time - interval '61 minutes'`)
		if claim := env.claim(); claim.TopUp.Used || claim.TopUp.Available {
			t.Fatalf("after three: %+v", claim.TopUp)
		}
		if result := env.topUp(); result.Error == nil {
			t.Fatal("a fourth")
		}
	})
}

// A top-up can wait days for the key's funds. What it was queued for is checked again
// before it is signed: here its one device left meanwhile. A read that fails keeps it.
func TestSnFleetAutoTopUpIsCheckedAgainBeforeItIsSentDb(t *testing.T) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		ctx := env.ctx()
		key := env.deploymentKey()
		env.consent()
		env.authorize([32]byte{0xb1})
		env.device(env.f.provider, 1, 1)
		env.check(env.f.provider, &SnFleetDeviceArgs{})
		if result := env.topUp(); result.Error != nil {
			t.Fatalf("%+v", result.Error)
		}
		state := env.epoch
		env.epoch = nil
		SnFleetAutoRelayStep(ctx)
		if len(env.relayer.sent) != 0 || len(env.relayRows()) != 1 {
			t.Fatalf("with no epoch: sent %d, open %d", len(env.relayer.sent), len(env.relayRows()))
		}
		env.epoch = state
		if left, err := SnFleetDeviceLeave(&SnFleetDeviceLeaveArgs{}, env.session(env.f.provider)); err != nil || !left.Left {
			t.Fatalf("%+v %v", left, err)
		}
		SnFleetAutoRelayStep(ctx)
		if len(env.relayer.sent) != 0 {
			t.Fatal("the top-up was sent to a network with no device")
		}
		if topUp := model.GetSnFleetAutoTopUp(ctx, key, env.f.owner.NetworkId); topUp.Status != model.SnFleetAutoRelayFailed || topUp.Signed || !topUp.Unpaid() {
			t.Fatalf("%+v", topUp)
		}
	})
}

// The network authorizes another hotkey while binds for the first one wait. Bound to the
// old one its devices couldn't be bound to the new one until those bindings end, up to
// twelve epochs. Nothing more is signed or sent for the old one.
func TestSnFleetAutoAnotherHotkeyStopsTheOldOnesBindsDb(t *testing.T) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		ctx := env.ctx()
		_, bind := env.queueBind([32]byte{0xb1}, 42)
		env.authorize([32]byte{0xb2})
		if stored := model.GetSnFleetAutoRelay(ctx, bind.RelayId); stored.Status != model.SnFleetAutoRelayFailed || stored.TxHash != "" {
			t.Fatalf("stored %+v", stored)
		}
		if model.SetSnFleetAutoRelaySent(ctx, bind.RelayId, "0xabc", 7, "0xdef", []byte{9}) {
			t.Fatal("the relay may still send it")
		}
		// and an hour later it isn't tried again, nor queued anew
		env.exec(`UPDATE sn_fleet_auto_relay SET update_time = update_time - interval '61 minutes'`)
		env.exec(`UPDATE sn_fleet_auto_member SET relay_id = NULL`)
		SnFleetAutoStep(ctx)
		SnFleetAutoRelayStep(ctx)
		if len(env.relayer.sent) != 0 || len(env.relayRows()) != 0 {
			t.Fatalf("sent %d, open %d", len(env.relayer.sent), len(env.relayRows()))
		}
		// the key holder isn't asked to sign for a hotkey it replaced, nor the device
		env.exec(`UPDATE sn_fleet_auto_member SET hotkey_signature = NULL, client_signature = NULL`)
		if claim := env.claim(); len(claim.HotkeyWork) != 0 {
			t.Fatalf("work %+v", claim.HotkeyWork)
		}
		env.exec(`UPDATE sn_fleet_auto_member SET hotkey_signature = $1`, make([]byte, 64))
		if work := env.check(env.f.provider, &SnFleetDeviceArgs{}); work.BindingJson != "" {
			t.Fatalf("offered %+v", work)
		}
		// this epoch's list is made, so a UID bought before the next one would stay empty
		claim := env.claim()
		if claim.RegisterBeforeBlock < claim.NextEpochStartBlock {
			t.Fatalf("register by %d for the epoch at %d", claim.RegisterBeforeBlock, claim.NextEpochStartBlock)
		}
	})
}

// A device leaves while its bind waits: nothing is on chain to revoke, so the bind has to
// stop too. When the bind was already sent, or a revocation came too late for its epoch,
// the device is told to leave again, once per epoch.
func TestSnFleetAutoLeaveStopsAQueuedBindDb(t *testing.T) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		ctx := env.ctx()
		provider := env.f.provider
		hotkey := env.hotkey([32]byte{0xb1})
		seed, bind := env.queueBind([32]byte{0xb1}, 42)
		if left, err := SnFleetDeviceLeave(&SnFleetDeviceLeaveArgs{}, env.session(provider)); err != nil || !left.Left {
			t.Fatalf("%+v %v", left, err)
		}
		SnFleetAutoRelayStep(ctx)
		if len(env.relayer.sent) != 0 || model.GetSnFleetAutoRelay(ctx, bind.RelayId).Status != model.SnFleetAutoRelayFailed {
			t.Fatalf("a device that left was bound: %+v", env.relayer.sent)
		}
		if work := env.check(provider, &SnFleetDeviceArgs{}); work.LeaveAgain || work.BindingJson != "" {
			t.Fatalf("nothing is on chain: %+v", work)
		}

		// as if the relay had sent it just before: it lands after the leave
		env.bound(*provider.ClientId, 1, snFleetAutoFleetId(env.f.owner.NetworkId, hotkey), hotkey, 42, 11, 22, 1000)
		if work := env.check(provider, &SnFleetDeviceArgs{}); !work.LeaveAgain {
			t.Fatalf("bound after it left: %+v", work)
		}
		device := env.sdkDevice(provider, seed, &testingFleetAutoStore{})
		if outcome, err := device.LeaveSync(ctx); err != nil || !outcome.Left || outcome.EffectiveEpoch != 11 {
			t.Fatalf("%+v %v", outcome, err)
		}
		if work := env.check(provider, &SnFleetDeviceArgs{}); work.LeaveAgain {
			t.Fatalf("its revocation is queued: %+v", work)
		}
		// the epoch began before the revocation got there, and the coordinator refused it
		rows := env.relayRows()
		model.SetSnFleetAutoRelaySettled(ctx, rows[0].RelayId, model.SnFleetAutoRelayFailed, "preflight eth_call failed")
		env.epoch = &StEpochState{Epoch: 11, EpochStartBlock: 550_400, TEpochBlocks: 50_400, HeadBlock: 550_500}
		if work := env.check(provider, &SnFleetDeviceArgs{}); !work.LeaveAgain {
			t.Fatalf("still bound to epoch 22: %+v", work)
		}
	})
}

// The coordinator's refusal costs nothing and can pass, a mirror a little behind among
// them. The bind is tried again hourly while its epoch hasn't begun, and not after.
func TestSnFleetAutoRefusedBindIsTriedAgainBeforeItsEpochDb(t *testing.T) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		ctx := env.ctx()
		_, bind := env.queueBind([32]byte{0xb1}, 42)
		refuse := func() {
			model.SetSnFleetAutoRelaySettled(ctx, bind.RelayId, model.SnFleetAutoRelayFailed, "preflight eth_call failed: revert StaleCommitment")
		}
		refuse()
		SnFleetAutoStep(ctx)
		if rows := env.relayRows(); len(rows) != 0 {
			t.Fatalf("tried again at once: %+v", rows)
		}
		env.exec(`UPDATE sn_fleet_auto_relay SET update_time = update_time - interval '61 minutes'`)
		SnFleetAutoStep(ctx)
		if rows := env.relayRows(); len(rows) != 1 || rows[0].RelayId != bind.RelayId {
			t.Fatalf("not tried again: %+v", rows)
		}
		refuse()
		env.exec(`UPDATE sn_fleet_auto_relay SET update_time = update_time - interval '61 minutes'`)
		env.epoch = &StEpochState{Epoch: 11, EpochStartBlock: 550_400, TEpochBlocks: 50_400, HeadBlock: 550_500}
		SnFleetAutoStep(ctx)
		if rows := env.relayRows(); len(rows) != 0 {
			t.Fatalf("tried after its epoch began: %+v", rows)
		}
	})
}

// A hotkey that lost its UID and registered again holds another one, and the bindings that
// name the old one count for nothing. Before, they were taken as running on, so the paid
// spot stayed empty for up to twelve epochs. They are cleaned up and the device bound anew.
func TestSnFleetAutoRegisteredAgainBindsAnewDb(t *testing.T) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		ctx := env.ctx()
		key := env.deploymentKey()
		owner, provider := env.f.owner, env.f.provider
		hotkeySeed := [32]byte{0xb1}
		hotkey := env.hotkey(hotkeySeed)
		env.consent()
		env.authorize(hotkeySeed)
		env.device(provider, 1, 1)
		env.check(provider, &SnFleetDeviceArgs{})
		env.settle()
		env.bound(*provider.ClientId, 3, snFleetAutoFleetId(owner.NetworkId, hotkey), hotkey, 42, 9, 20, 1000)
		env.register(hotkey, 42)
		SnFleetAutoStep(ctx)
		if generation := model.GetSnFleetAutoNewestGeneration(ctx, key, owner.NetworkId); generation != nil {
			t.Fatalf("a list for a binding that runs on: %+v", generation)
		}

		// someone else holds UID 42 now. The device could be bound again
		env.register([32]byte{0xc7}, 42)
		if claim := env.claim(); claim.Registered || claim.Counts.Checked != 1 {
			t.Fatalf("%+v", claim)
		}
		env.register(hotkey, 57)
		SnFleetAutoStep(ctx)
		generation := model.GetSnFleetAutoNewestGeneration(ctx, key, owner.NetworkId)
		if generation == nil || generation.Generation != 4 {
			t.Fatalf("generation %+v", generation)
		}
		members := model.GetSnFleetAutoMembers(ctx, key, owner.NetworkId, generation.Generation)
		if len(members) != 1 || members[0].BindingJson == "" || members[0].ValidFromEpoch != 11 {
			t.Fatalf("members %+v", members)
		}
		if claim := env.claim(); claim.Counts.Bound != 0 || claim.Counts.Ready != 0 {
			t.Fatalf("counted as bound: %+v", claim.Counts)
		}
		// the end of the old binding goes first, and it carries no value
		rows := env.relayRows()
		if len(rows) != 1 || rows[0].Kind != model.SnFleetAutoRelayCleanup || rows[0].FromKey != model.SnFleetAutoRelayKeyBinding || rows[0].ValueWei != "0" {
			t.Fatalf("rows %+v", rows)
		}
		if selector := crypto.Keccak256([]byte("cleanupFleetBinding(bytes16)"))[:4]; !strings.HasPrefix(string(rows[0].Calldata), string(selector)) {
			t.Fatalf("calldata %x", rows[0].Calldata)
		}
	})
}

// What the alerts read is set by every pass, with work or without: the keys' balances are
// asked for each time, so an empty key shows before someone waits for it.
func TestSnFleetAutoPassesSetWhatTheAlertsReadDb(t *testing.T) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		ctx := env.ctx()
		value := func(metric prometheus.Metric) float64 {
			return testingFleetAutoMetricValue(t, metric)
		}
		start := float64(server.NowUtc().Unix())
		SnFleetAutoRelayStep(ctx)
		if len(env.relayer.asked) != 2 || value(snFleetRelayWaiting.WithLabelValues(model.SnFleetAutoRelayKeyBinding)) != 0 || value(snFleetRelayLastPass) < start {
			t.Fatalf("with no work: asked for %v", env.relayer.asked)
		}
		// the live burn of 500,000 rao, its fee and the deposit, in TAO
		if payment := value(snFleetRelayPayment.WithLabelValues(model.SnFleetAutoRelayKeyTopUp)); payment < 0.00156 || 0.00157 < payment {
			t.Fatalf("a top-up costs %f TAO", payment)
		}

		env.queueBind([32]byte{0xb1}, 42)
		env.exec(`UPDATE sn_fleet_auto_relay SET update_time = update_time - interval '2 hours'`)
		env.relayer.sendErr = errors.New("no funds")
		SnFleetAutoRelayStep(ctx)
		if waiting := value(snFleetRelayWaiting.WithLabelValues(model.SnFleetAutoRelayKeyBinding)); waiting != 1 {
			t.Fatalf("waiting %f", waiting)
		}
		if oldest := value(snFleetRelayOldest.WithLabelValues(model.SnFleetAutoRelayKeyBinding)); oldest < 7200 || 7260 < oldest {
			t.Fatalf("waiting for %f seconds", oldest)
		}
		if value(snFleetRelayWaiting.WithLabelValues(model.SnFleetAutoRelayKeyTopUp)) != 0 {
			t.Fatal("the other key's queue")
		}

		SnFleetAutoStep(ctx)
		if value(snFleetAutoAuthorizedNetworks) != 1 || value(snFleetAutoEmptyNetworksGauge.WithLabelValues("yes")) != 1 || value(snFleetAutoStepLastPass) < start {
			t.Fatalf("authorized %f, empty %f", value(snFleetAutoAuthorizedNetworks), value(snFleetAutoEmptyNetworksGauge.WithLabelValues("yes")))
		}
	})
}

func testingFleetAutoMetricValue(t testing.TB, metric prometheus.Metric) float64 {
	t.Helper()
	written := &dto.Metric{}
	if err := metric.Write(written); err != nil {
		t.Fatal(err)
	}
	if written.Counter != nil {
		return written.Counter.GetValue()
	}
	return written.Gauge.GetValue()
}

// A deleted account's bind and top-up aren't sent, whenever its rows are removed. A leave
// is, and so is what was already signed.
func TestSnFleetAutoDeletedAccountIsNotPaidForDb(t *testing.T) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		ctx := env.ctx()
		key := env.deploymentKey()
		gone := server.NewId()
		enqueue := func(kind string, fromKey string) server.Id {
			relay := &model.SnFleetAutoRelay{RelayId: server.NewId(), NetworkId: gone, Kind: kind, Operation: kind + ":" + server.NewId().String(), FromKey: fromKey, ToAddress: "0x01", Calldata: []byte{1}}
			if !model.EnqueueSnFleetAutoRelay(ctx, key, relay) {
				t.Fatal("not queued")
			}
			return relay.RelayId
		}
		signed := enqueue(model.SnFleetAutoRelayBind, model.SnFleetAutoRelayKeyBinding)
		model.SetSnFleetAutoRelaySent(ctx, signed, "0xabc", 7, "0xdef", []byte{9})
		enqueue(model.SnFleetAutoRelayBind, model.SnFleetAutoRelayKeyBinding)
		enqueue(model.SnFleetAutoRelayTopUp, model.SnFleetAutoRelayKeyTopUp)
		revoke := enqueue(model.SnFleetAutoRelayRevoke, model.SnFleetAutoRelayKeyBinding)

		SnFleetAutoRelayStep(ctx)
		if len(env.relayer.settled) != 1 || env.relayer.settled[0].RelayId != signed || len(env.relayer.sent) != 1 || env.relayer.sent[0].RelayId != revoke {
			t.Fatalf("settled %+v, sent %+v", env.relayer.settled, env.relayer.sent)
		}
		if backlogs := model.GetSnFleetAutoRelayBacklogs(ctx, key); len(backlogs) != 0 {
			t.Fatalf("still counted as waiting: %+v", backlogs)
		}
		model.RemoveExpiredSnFleetAuto(ctx, key, server.NowUtc())
		var rows int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM sn_fleet_auto_relay WHERE network_id = $1 AND status = 'queued'`, gone).Scan(&rows))
		})
		if rows != 0 {
			t.Fatalf("%d rows are kept for nobody", rows)
		}
	})
}

// The relay signs a bind while the device leaves. The signed bytes are saved only while the
// row is still queued, and nothing goes out that isn't saved.
func TestSnFleetRelaySendsNothingForARowThatIsNoLongerQueuedDb(t *testing.T) {
	snWalletProviderScopeRun(t, func(t testing.TB) {
		env := newTestingFleetAuto(t)
		ctx := env.ctx()
		_, bind := env.queueBind([32]byte{0xb1}, 42)
		relayer := newSnFleetCoreRelayer(snFleetRelayTestKeysOf(t), defaultSnFleetRelaySettings())
		relayer.available = map[string]bool{model.SnFleetAutoRelayKeyBinding: true}
		relayer.expiry = server.NowUtc().Add(time.Hour)
		broadcast := false
		relayer.submit = func(ctx context.Context, params onchain.SubmitParams, hooks onchain.SubmitHooks) (*types.Receipt, error) {
			signed, err := types.SignNewTx(params.Key, types.LatestSignerForChainID(params.ChainID), &types.LegacyTx{Nonce: 3, To: &params.Contract, Gas: 300_000, GasPrice: params.Value, Value: params.Value, Data: params.Calldata})
			if err != nil {
				return nil, err
			}
			raw, err := signed.MarshalBinary()
			if err != nil {
				return nil, err
			}
			if left, err := SnFleetDeviceLeave(&SnFleetDeviceLeaveArgs{}, env.session(env.f.provider)); err != nil || !left.Left {
				t.Fatalf("%+v %v", left, err)
			}
			if err := hooks.Prepared(signed.Hash(), raw); err != nil {
				return nil, err
			}
			broadcast = true
			return &types.Receipt{Status: types.ReceiptStatusSuccessful}, nil
		}
		if _, _, err := relayer.Send(ctx, bind); err == nil || broadcast {
			t.Fatalf("sent for a device that left: %v", err)
		}
		if stored := model.GetSnFleetAutoRelay(ctx, bind.RelayId); stored.Status != model.SnFleetAutoRelayFailed || stored.TxHash != "" {
			t.Fatalf("stored %+v", stored)
		}
	})
}
