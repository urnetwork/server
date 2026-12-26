package controller

// The pure part of the Top 200 claim's server side: which devices are chosen, and what
// a top-up pays. No database, no chain.

import (
	"encoding/hex"
	"math/big"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

var (
	testingFleetAutoFleetId = [32]byte{0xf1}
	testingFleetAutoHotkey  = [32]byte{0xb1}
	testingFleetAutoNow     = time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
)

// A candidate that asked at the base time: id n, prefix p, its own key.
func testingFleetAutoCandidate(n byte, prefix byte) *snFleetAutoCandidate {
	return &snFleetAutoCandidate{
		ClientId:  server.Id{0xc0, n},
		ClientKey: [32]byte{0xa0, n},
		Prefix:    [32]byte{0xd0, prefix},
		LastCheck: testingFleetAutoNow,
	}
}

func testingFleetAutoPlanIds(plan []*snFleetAutoPlanMember) map[server.Id]*snFleetAutoPlanMember {
	out := map[server.Id]*snFleetAutoPlanMember{}
	for _, member := range plan {
		out[member.Candidate.ClientId] = member
	}
	return out
}

// A second device on a prefix adds nothing and would lose its pool share.
func TestSnFleetAutoPlanOnePerPrefix(t *testing.T) {
	plan := snFleetAutoPlan([]*snFleetAutoCandidate{
		testingFleetAutoCandidate(1, 1),
		testingFleetAutoCandidate(2, 1),
		testingFleetAutoCandidate(3, 2),
	}, 7, 10, testingFleetAutoFleetId, testingFleetAutoHotkey)
	if len(plan) != 2 {
		t.Fatalf("chose %d", len(plan))
	}
	prefixes := map[[32]byte]bool{}
	for _, member := range plan {
		if prefixes[member.Candidate.Prefix] {
			t.Fatal("two devices on one prefix")
		}
		prefixes[member.Candidate.Prefix] = true
		if !member.Bind || member.ValidFrom != 11 || member.ValidTo != 22 {
			t.Fatalf("window %+v", member)
		}
	}
}

// No more than the per-fleet share, however many prefixes the network shows.
func TestSnFleetAutoPlanStopsAtTheLimit(t *testing.T) {
	candidates := []*snFleetAutoCandidate{}
	for i := byte(1); i <= 12; i += 1 {
		candidates = append(candidates, testingFleetAutoCandidate(i, i))
	}
	if plan := snFleetAutoPlan(candidates, 7, 10, testingFleetAutoFleetId, testingFleetAutoHotkey); len(plan) != 7 {
		t.Fatalf("chose %d", len(plan))
	}
	if plan := snFleetAutoPlan(candidates, 3, 10, testingFleetAutoFleetId, testingFleetAutoHotkey); len(plan) != 3 {
		t.Fatalf("chose %d", len(plan))
	}
}

// Slots on one host share a key, and a manifest can't name a key twice.
func TestSnFleetAutoPlanOnePerClientKey(t *testing.T) {
	a := testingFleetAutoCandidate(1, 1)
	b := testingFleetAutoCandidate(2, 2)
	b.ClientKey = a.ClientKey
	c := testingFleetAutoCandidate(3, 3)
	plan := snFleetAutoPlan([]*snFleetAutoCandidate{a, b, c}, 7, 10, testingFleetAutoFleetId, testingFleetAutoHotkey)
	ids := testingFleetAutoPlanIds(plan)
	if len(plan) != 2 || ids[c.ClientId] == nil || (ids[a.ClientId] == nil) == (ids[b.ClientId] == nil) {
		t.Fatalf("chose %v", ids)
	}
}

// For one prefix: a bound device first, then one the validator measures, then the
// freshest. The answer doesn't depend on the order they come in.
func TestSnFleetAutoPlanPrefersBoundThenMeasuredThenFresh(t *testing.T) {
	fresh := testingFleetAutoCandidate(1, 1)
	fresh.LastCheck = testingFleetAutoNow.Add(time.Hour)
	measured := testingFleetAutoCandidate(2, 1)
	measured.Measured = true
	bound := testingFleetAutoCandidate(3, 1)
	bound.Binding = &model.SnFleetBindingVersion{ClientId: bound.ClientId, FleetId: testingFleetAutoFleetId, Hotkey: testingFleetAutoHotkey, Generation: 2, ValidFromEpoch: 5, ValidToEpoch: 16}
	for _, order := range [][]*snFleetAutoCandidate{{fresh, measured, bound}, {bound, measured, fresh}, {measured, bound, fresh}} {
		plan := snFleetAutoPlan(order, 7, 10, testingFleetAutoFleetId, testingFleetAutoHotkey)
		if len(plan) != 1 || plan[0].Candidate != bound || plan[0].Bind {
			t.Fatalf("chose %+v", plan[0])
		}
		plan = snFleetAutoPlan(order[:0:0], 7, 10, testingFleetAutoFleetId, testingFleetAutoHotkey)
		if len(plan) != 0 {
			t.Fatal("chose from nothing")
		}
	}
	for _, order := range [][]*snFleetAutoCandidate{{fresh, measured}, {measured, fresh}} {
		if plan := snFleetAutoPlan(order, 7, 10, testingFleetAutoFleetId, testingFleetAutoHotkey); plan[0].Candidate != measured {
			t.Fatalf("chose %+v", plan[0].Candidate)
		}
	}
	older := testingFleetAutoCandidate(4, 1)
	for _, order := range [][]*snFleetAutoCandidate{{fresh, older}, {older, fresh}} {
		if plan := snFleetAutoPlan(order, 7, 10, testingFleetAutoFleetId, testingFleetAutoHotkey); plan[0].Candidate != fresh {
			t.Fatalf("chose %+v", plan[0].Candidate)
		}
	}
}

// The coordinator refuses a binding that overlaps the client's last. A device in
// someone's own fleet is left alone until that ends, and its operators' devices never
// sign anything here.
func TestSnFleetAutoPlanLeavesAnotherFleetsDevice(t *testing.T) {
	other := testingFleetAutoCandidate(1, 1)
	other.Binding = &model.SnFleetBindingVersion{ClientId: other.ClientId, FleetId: [32]byte{0xee}, Hotkey: [32]byte{0xef}, Generation: 2, ValidFromEpoch: 5, ValidToEpoch: 16}
	if plan := snFleetAutoPlan([]*snFleetAutoCandidate{other}, 7, 10, testingFleetAutoFleetId, testingFleetAutoHotkey); len(plan) != 0 {
		t.Fatalf("chose a device of another fleet: %+v", plan[0])
	}
	// in its last epoch: a binding can start right after
	if plan := snFleetAutoPlan([]*snFleetAutoCandidate{other}, 7, 16, testingFleetAutoFleetId, testingFleetAutoHotkey); len(plan) != 1 || plan[0].ValidFrom != 17 {
		t.Fatalf("plan %+v", plan)
	}
}

// Renewing starts where the old binding ends, with no gap, and only when it's near.
func TestSnFleetAutoPlanRenews(t *testing.T) {
	bound := testingFleetAutoCandidate(1, 1)
	bound.Binding = &model.SnFleetBindingVersion{ClientId: bound.ClientId, FleetId: testingFleetAutoFleetId, Hotkey: testingFleetAutoHotkey, Generation: 2, ValidFromEpoch: 5, ValidToEpoch: 16}
	for epoch, want := range map[uint64]bool{10: false, 14: false, 15: true, 16: true} {
		plan := snFleetAutoPlan([]*snFleetAutoCandidate{bound}, 7, epoch, testingFleetAutoFleetId, testingFleetAutoHotkey)
		if len(plan) != 1 || plan[0].Bind != want {
			t.Fatalf("epoch %d: %+v", epoch, plan)
		}
		if want && (plan[0].ValidFrom != 17 || plan[0].ValidTo != 28) {
			t.Fatalf("epoch %d: window %d to %d", epoch, plan[0].ValidFrom, plan[0].ValidTo)
		}
	}
}

// The coordinator requires each client's generation to go up, so a new one is past the
// fleet's and past anything a member ever bound, in any fleet.
func TestSnFleetAutoNextGeneration(t *testing.T) {
	if got := snFleetAutoNextGeneration(nil, nil); got != 1 {
		t.Fatalf("%d", got)
	}
	if got := snFleetAutoNextGeneration(&model.SnFleetAutoGeneration{Generation: 4}, nil); got != 5 {
		t.Fatalf("%d", got)
	}
	versions := []*model.SnFleetBindingVersion{{Generation: 9}, {Generation: 3}}
	if got := snFleetAutoNextGeneration(&model.SnFleetAutoGeneration{Generation: 4}, versions); got != 10 {
		t.Fatalf("%d", got)
	}
}

// The cap is the live burn plus its fee, with the account's deposit it can't spend, and
// only what the key is short of. Never into a burn spike, and never when it isn't needed.
func TestSnFleetTopUpAmount(t *testing.T) {
	for name, c := range map[string]struct {
		burn, fee, free, want uint64
		owed                  bool
	}{
		"an empty key":         {500_000, 1_065_869, 0, 1_566_369, true},
		"short of it":          {500_000, 1_065_869, 1_000_000, 566_369, true},
		"short by very little": {500_000, 1_065_869, 1_566_368, 100_000, true},
		"covered":              {500_000, 1_065_869, 1_566_369, 0, false},
		"a spike":              {5_000_001, 1_065_869, 0, 0, false},
		"at the ceiling":       {5_000_000, 0, 0, 5_000_500, true},
	} {
		amount, owed := snFleetTopUpAmount(c.burn, c.fee, c.free)
		if amount != c.want || owed != c.owed {
			t.Errorf("%s: %d %t", name, amount, owed)
		}
	}
}

func TestSnFleetTopUpCalldata(t *testing.T) {
	calldata, err := snFleetTopUpCalldata([32]byte{0xab})
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(calldata[:4]) != "cd6f4eb1" || len(calldata) != 36 || calldata[4] != 0xab {
		t.Fatalf("%x", calldata)
	}
	if _, err := snFleetTopUpCalldata([32]byte{}); err == nil {
		t.Fatal("a top-up to nobody")
	}
}

// A reply read from mainnet for register_limit: ref_time, proof_size, class, fee.
func TestSnFleetParseFeeQuote(t *testing.T) {
	reply, err := hex.DecodeString("07181118200d96d23800008d43100000000000")
	if err != nil {
		t.Fatal(err)
	}
	fee, err := snFleetParseFeeQuote(reply)
	if err != nil || fee != 1_065_869 {
		t.Fatalf("%d %v", fee, err)
	}
	over := append([]byte{1, 1, 0}, 0, 0, 0, 0, 0, 0, 0, 1)
	if _, err := snFleetParseFeeQuote(over); err == nil {
		t.Fatal("believed a fee over the limit")
	}
	if _, err := snFleetParseFeeQuote([]byte{1}); err == nil {
		t.Fatal("read a short reply")
	}
}

// A key counts as funded only if it holds enough and gas isn't over the ceiling, and a
// read that failed is not funded.
func TestSnFleetRelayKeyUsable(t *testing.T) {
	settings := defaultSnFleetRelaySettings()
	balance := new(big.Int).Set(settings.MinBalanceWei)
	price := new(big.Int).Set(settings.MaxGasPriceWei)
	if !settings.keyUsable(balance, price) {
		t.Fatal("at the limits")
	}
	if settings.keyUsable(new(big.Int).Sub(balance, big.NewInt(1)), price) {
		t.Fatal("an unfunded key")
	}
	if settings.keyUsable(balance, new(big.Int).Add(price, big.NewInt(1))) {
		t.Fatal("gas over the ceiling")
	}
	if settings.keyUsable(nil, price) || settings.keyUsable(balance, nil) {
		t.Fatal("a failed read")
	}
	// the defaults the constants had: 0.016 TAO and 20 gwei
	if settings.MinBalanceWei.Cmp(testingBigInt(16_000_000_000_000_000)) != 0 || settings.MaxGasPriceWei.Cmp(testingBigInt(20_000_000_000)) != 0 {
		t.Fatalf("defaults %v wei, %v wei", settings.MinBalanceWei, settings.MaxGasPriceWei)
	}
}

// A registration near the epoch's start has its UID still immune when its binding starts,
// and one that's too late for this epoch waits for the next window.
func TestSnFleetAutoRegisterWindow(t *testing.T) {
	const epochBlocks = 50_400
	state := &StEpochState{Epoch: 4, EpochStartBlock: 1_000_000, TEpochBlocks: epochBlocks}
	nextStart := uint64(1_050_400)

	state.HeadBlock = 1_000_100
	after, before, start := snFleetAutoRegisterWindow(state, state.HeadBlock, false, 0)
	if start != nextStart || after != nextStart-snFleetAutoImmunityBlocks || before != nextStart-snFleetAutoRegisterRunwayBlocks {
		t.Fatalf("%d %d %d", after, before, start)
	}
	state.HeadBlock = before
	if after2, before2, _ := snFleetAutoRegisterWindow(state, state.HeadBlock, false, 0); after2 != after || before2 != before {
		t.Fatal("the last block of the window moved it")
	}
	state.HeadBlock = before + 1
	after2, before2, _ := snFleetAutoRegisterWindow(state, state.HeadBlock, false, 0)
	if after2 != after+epochBlocks || before2 != before+epochBlocks {
		t.Fatalf("too late for this epoch: %d %d", after2, before2)
	}
}

// Registering is open in the last hours before an epoch only if the network's devices can
// still be chosen, sign and be bound before it starts. Before, a claim begun then paid for
// a UID that stayed empty for a week, past the end of its immunity. The same when the
// epoch's one list was made before the UID was bought.
func TestSnFleetAutoRegisterWindowLeavesTimeToBind(t *testing.T) {
	const epochBlocks = 50_400
	state := &StEpochState{Epoch: 4, EpochStartBlock: 1_000_000, TEpochBlocks: epochBlocks, HeadBlock: 1_040_000}
	const nextStart = uint64(1_050_400)
	last := nextStart - snFleetAutoConfig.BindRunwayBlocks
	for _, c := range []struct {
		name      string
		choose    uint64
		listBuilt bool
		later     bool
	}{
		{name: "devices to choose now", choose: state.HeadBlock},
		{name: "devices to choose just in time", choose: last},
		{name: "devices to choose a block late", choose: last + 1, later: true},
		{name: "this epoch's list is made", choose: state.HeadBlock, listBuilt: true, later: true},
	} {
		_, before, _ := snFleetAutoRegisterWindow(state, c.choose, c.listBuilt, 0)
		if later := nextStart < before; later != c.later {
			t.Errorf("%s: register by block %d for the epoch at %d", c.name, before, nextStart)
		}
	}

	cfg := &StConfig{BlockSeconds: 12}
	authorization := &model.SnFleetAutoAuthorization{UpdateTime: testingFleetAutoNow}
	for _, c := range []struct {
		name          string
		authorization *model.SnFleetAutoAuthorization
		now           time.Time
		want          uint64
	}{
		{name: "nothing authorized yet", now: testingFleetAutoNow, want: state.HeadBlock + uint64(snFleetAutoSettle/(12*time.Second))},
		{name: "authorized now", authorization: authorization, now: testingFleetAutoNow, want: state.HeadBlock + uint64(snFleetAutoSettle/(12*time.Second))},
		{name: "an hour before the devices have asked", authorization: authorization, now: testingFleetAutoNow.Add(snFleetAutoSettle - time.Hour), want: state.HeadBlock + 300},
		{name: "long ago", authorization: authorization, now: testingFleetAutoNow.Add(10 * snFleetAutoSettle), want: state.HeadBlock},
	} {
		if got := snFleetAutoChooseFromBlock(cfg, state, c.authorization, c.now); got != c.want {
			t.Errorf("%s: block %d, want %d", c.name, got, c.want)
		}
	}
}

// On mainnet the first window is epoch 13's, whichever epoch someone claims in: the chain's
// own window for epoch 12 is open while the releases that sign by themselves go out. From
// epoch 12 on it changes nothing. A chain not named, a testnet among them, has none.
func TestSnFleetAutoRegisterWindowWaitsForTheFirstEpoch(t *testing.T) {
	const epochBlocks, epoch11Start = 50_400, 9_751_228
	firstEpoch := defaultSnFleetAutoSettings().FirstEpochs[964]
	const wantAfter, wantBefore = epoch11Start + 2*epochBlocks - snFleetAutoImmunityBlocks, epoch11Start + 2*epochBlocks - snFleetAutoRegisterRunwayBlocks
	for _, c := range []struct {
		name  string
		epoch uint64
		head  uint64
		want  uint64
	}{
		{name: "epoch 11, before its own window", epoch: 11, head: epoch11Start + 100, want: wantAfter},
		{name: "epoch 11, inside its own window", epoch: 11, head: epoch11Start + epochBlocks - snFleetAutoImmunityBlocks + 100, want: wantAfter},
		{name: "epoch 11, past its own window", epoch: 11, head: epoch11Start + epochBlocks - 100, want: wantAfter},
		{name: "epoch 12", epoch: 12, head: epoch11Start + epochBlocks + 100, want: wantAfter},
		{name: "epoch 12, past the window", epoch: 12, head: wantBefore + 1, want: wantAfter + epochBlocks},
		{name: "epoch 13", epoch: 13, head: epoch11Start + 2*epochBlocks + 100, want: wantAfter + epochBlocks},
	} {
		state := &StEpochState{Epoch: c.epoch, EpochStartBlock: epoch11Start + (c.epoch-11)*epochBlocks, TEpochBlocks: epochBlocks, HeadBlock: c.head}
		after, before, start := snFleetAutoRegisterWindow(state, state.HeadBlock, false, firstEpoch)
		if after != c.want || before != after+wantBefore-wantAfter || start != state.EpochStartBlock+epochBlocks {
			t.Errorf("%s: register from %d to %d, epoch at %d, want from %d", c.name, after, before, start, c.want)
		}
	}
	if first := defaultSnFleetAutoSettings().FirstEpochs[945]; first != 0 {
		t.Fatalf("the testnet waits for epoch %d", first)
	}
}

// How long a device stays countable follows from how often it asks: every online device
// has asked within DeviceReady, and one counted now is still fresh when a list is made for
// a UID bought now.
func TestSnFleetAutoSettingsFitTheChecks(t *testing.T) {
	settings := defaultSnFleetAutoSettings()
	slowest := snFleetAutoCheckOpen + snFleetAutoCheckOpen/4
	if settings.NoDeviceAfter < slowest || settings.DeviceReady < slowest {
		t.Fatalf("a device asks within %s, and is missed after %s and %s", slowest, settings.NoDeviceAfter, settings.DeviceReady)
	}
	if snFleetAutoDeviceFresh < settings.DeviceReady+90*time.Minute {
		t.Fatalf("a device counted at %s may be too old for a list made a census later (%s)", settings.DeviceReady, snFleetAutoDeviceFresh)
	}
}

// Which networks count as an empty spot: only a hotkey that held its UID in time for this
// epoch, and that no device's live binding names. Someone who just authorized or just
// registered has nothing due yet.
func TestSnFleetAutoEmptyNetworks(t *testing.T) {
	state := &StEpochState{Epoch: 10, EpochStartBlock: 500_000, TEpochBlocks: 50_400, HeadBlock: 530_000}
	// now, and before the last whole epoch: 80,400 blocks back
	now := testingFleetAutoNow
	longAgo := now.Add(-81_000 * 12 * time.Second)
	authorization := func(n byte, updateTime time.Time) *model.SnFleetAutoAuthorization {
		return &model.SnFleetAutoAuthorization{NetworkId: server.Id{n}, FleetId: [32]byte{0xf0, n}, Hotkey: [32]byte{0xb0, n}, UpdateTime: updateTime}
	}
	version := func(n byte, uid uint16) *model.SnFleetBindingVersion {
		return &model.SnFleetBindingVersion{ClientId: server.Id{0xc0, n}, FleetId: [32]byte{0xf0, n}, Hotkey: [32]byte{0xb0, n}, Uid: uid, Generation: 1, ValidFromEpoch: 9, ValidToEpoch: 20, BoundBlock: 1000}
	}
	holder := func(n byte, block uint64) model.SnUidHolder {
		return model.SnUidHolder{Hotkey: [32]byte{0xb0, n}, BlockAtRegistration: block}
	}
	const inTime, tooLate = 400_000, 499_000
	for _, c := range []struct {
		name          string
		authorization *model.SnFleetAutoAuthorization
		versions      []*model.SnFleetBindingVersion
		holders       map[uint16]model.SnUidHolder
		want          snFleetAutoEmpty
	}{
		{name: "a bound device", authorization: authorization(1, longAgo), versions: []*model.SnFleetBindingVersion{version(1, 42)}, holders: map[uint16]model.SnUidHolder{42: holder(1, inTime)}},
		{name: "registered in time and nothing bound", authorization: authorization(1, longAgo), holders: map[uint16]model.SnUidHolder{42: holder(1, inTime)}, want: snFleetAutoEmpty{Registered: 1}},
		{name: "only another network's device", authorization: authorization(1, longAgo), versions: []*model.SnFleetBindingVersion{version(2, 43)}, holders: map[uint16]model.SnUidHolder{42: holder(1, inTime), 43: holder(2, inTime)}, want: snFleetAutoEmpty{Registered: 1}},
		{name: "registered too late for this epoch", authorization: authorization(1, longAgo), holders: map[uint16]model.SnUidHolder{42: holder(1, tooLate)}},
		{name: "bound to a UID it lost", authorization: authorization(1, longAgo), versions: []*model.SnFleetBindingVersion{version(1, 42)}, holders: map[uint16]model.SnUidHolder{42: holder(9, inTime), 57: holder(1, inTime)}, want: snFleetAutoEmpty{Registered: 1}},
		{name: "authorized long ago and not registered", authorization: authorization(1, longAgo), want: snFleetAutoEmpty{Unregistered: 1}},
		{name: "authorized yesterday and not registered", authorization: authorization(1, now.Add(-24*time.Hour))},
	} {
		got := snFleetAutoEmptyNetworks([]*model.SnFleetAutoAuthorization{c.authorization}, c.versions, &model.SnUidHolders{Holders: c.holders}, state, 12*time.Second, now)
		if got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

func testingBigInt(value int64) *big.Int {
	return big.NewInt(value)
}
