package controller

// GET /sn/head and the epoch earnings email find a network's head binding from
// the census of fleet bindings. Networks, keys and bindings are synthetic.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// snHeadBindingFixture is a deployment at snTopDbEpoch whose chain and census
// both know the bindings the test makes.
type snHeadBindingFixture struct {
	*snTopDbFixture
	holders   *model.SnUidHolders
	bindings  map[server.Id]*StFleetBindingState
	nextBlock uint64
}

// snHeadBindingClient answers bindingAt with the fixture's bindings.
type snHeadBindingClient struct {
	*stubStClient
	bindings map[server.Id]*StFleetBindingState
}

func (self *snHeadBindingClient) BindingAt(_ context.Context, clientId [16]byte, _ uint64) (*StFleetBindingState, error) {
	if binding, ok := self.bindings[server.Id(clientId)]; ok {
		return binding, nil
	}
	return &StFleetBindingState{}, nil
}

func newSnHeadBindingFixture(t testing.TB, ctx context.Context) *snHeadBindingFixture {
	self := &snHeadBindingFixture{
		snTopDbFixture: newSnTopDbFixture(t, ctx),
		holders:        &model.SnUidHolders{Holders: map[uint16]model.SnUidHolder{}},
		bindings:       map[server.Id]*StFleetBindingState{},
		nextBlock:      1_000,
	}
	SetStClient(&snHeadBindingClient{stubStClient: self.client, bindings: self.bindings})
	holdersFn := snFleetAutoHoldersFn
	snFleetAutoHoldersFn = func(context.Context, model.StDeploymentKey) *model.SnUidHolders { return self.holders }
	t.Cleanup(func() { snFleetAutoHoldersFn = holdersFn })
	return self
}

// clients adds count clients to the network and returns the last.
func (self *snHeadBindingFixture) clients(networkId server.Id, count int) (clientId server.Id) {
	for range count {
		clientId = server.NewId()
		model.Testing_CreateDevice(self.ctx, networkId, server.NewId(), clientId, "snheadbound", "test")
	}
	return
}

// bind makes the client the one member of a fleet on the UID, valid through
// the epochs [from, to].
func (self *snHeadBindingFixture) bind(t testing.TB, clientId server.Id, uid uint16, from uint64, to uint64) (hotkey [32]byte) {
	hotkey = [32]byte{0xb1, byte(uid)}
	fleetId := [32]byte{0xf1, byte(uid)}
	data, err := json.Marshal(model.StFleetBoundEventData{
		ClientId:       "0x" + hex.EncodeToString(clientId[:]),
		FleetId:        "0x" + hex.EncodeToString(fleetId[:]),
		Hotkey:         "0x" + hex.EncodeToString(hotkey[:]),
		Uid:            fmt.Sprintf("%d", uid),
		Generation:     "1",
		ValidFromEpoch: fmt.Sprintf("%d", from),
		ValidToEpoch:   fmt.Sprintf("%d", to),
	})
	if err != nil {
		t.Fatal(err)
	}
	block := self.nextBlock
	self.nextBlock += 1
	blockHash := fmt.Sprintf("0x%064x", block)
	event := &model.StChainEvent{BlockNumber: block, BlockHash: blockHash, TxHash: fmt.Sprintf("0x%064x", block+1), Kind: model.StFleetBoundEventKind, DataJson: string(data)}
	checkpoint := model.SnFleetBindingCheckpoint{NextBlock: self.nextBlock, BlockHash: blockHash}
	if err := model.ApplySnFleetBindingRange(self.ctx, self.cfg.DeploymentKey(), []*model.StChainEvent{event}, checkpoint); err != nil {
		t.Fatal(err)
	}
	if from <= snTopDbEpoch && snTopDbEpoch <= to {
		self.bindings[clientId] = &StFleetBindingState{Active: true, Hotkey: hotkey, Uid: uid}
	}
	return
}

// GET /sn/head read the binding of eight clients at most, out of the first 256
// the database gave, so a network with more could hold a spot and be told it
// qualifies to claim one. The bound client is the network's newest here, and
// the number of its clients changes nothing.
func TestSnHeadFindsTheBindingOfAnyClientDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fixture := newSnHeadBindingFixture(t, ctx)
		cases := []struct {
			clientCount int
			uid         uint16
			hotkey      [32]byte
			session     *session.ClientSession
		}{
			{clientCount: 1, uid: 41},
			{clientCount: 9, uid: 42},
			{clientCount: 300, uid: 43},
		}
		rows := []*model.SnTopNetworkProjection{}
		for i := range cases {
			c := &cases[i]
			var networkId server.Id
			networkId, c.session = fixture.network(t, "n")
			c.hotkey = fixture.bind(t, fixture.clients(networkId, c.clientCount), c.uid, snTopDbEpoch, snTopDbEpoch+4)
			// the board's snapshot is older than the binding
			rows = append(rows, &model.SnTopNetworkProjection{NetworkId: networkId, Position: i + 1, ProjectedScore: float64(10 - i), Label: model.SnTopLabelEstimate, Measurable: true, VerifyEligible: true, ClaimPrompt: true})
		}
		snHeadDbBoard(t, ctx, rows)
		for i, c := range cases {
			head, err := SnHead(c.session)
			if err != nil {
				t.Fatal(err)
			}
			if !head.Bound || head.Uid != uint64(c.uid) || head.Hotkey != snHotkeySs58(c.hotkey) || head.Rank != i+1 {
				t.Errorf("%d clients: bound = %v, uid = %d, rank = %d, want UID %d at rank %d", c.clientCount, head.Bound, head.Uid, head.Rank, c.uid, i+1)
			}
		}
	})
}

// A binding counts from its first epoch through its last, for its own network,
// and until another hotkey holds its UID.
func TestSnHeadBoundFollowsTheCensusDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fixture := newSnHeadBindingFixture(t, ctx)
		cases := []struct {
			name   string
			uid    uint16
			from   uint64
			to     uint64
			holder [32]byte
			bound  bool
		}{
			{name: "active, holder not read", uid: 50, from: snTopDbEpoch, to: snTopDbEpoch, bound: true},
			{name: "active, holder read", uid: 51, from: snTopDbEpoch - 1, to: snTopDbEpoch + 1, holder: [32]byte{0xb1, 51}, bound: true},
			{name: "UID lost", uid: 52, from: snTopDbEpoch, to: snTopDbEpoch, holder: [32]byte{0xcc}},
			{name: "ended", uid: 53, from: snTopDbEpoch - 2, to: snTopDbEpoch - 1},
			{name: "from the next epoch", uid: 54, from: snTopDbEpoch + 1, to: snTopDbEpoch + 2},
		}
		for _, c := range cases {
			networkId, _ := fixture.network(t, "c")
			fixture.bind(t, fixture.clients(networkId, 1), c.uid, c.from, c.to)
			if c.holder != ([32]byte{}) {
				fixture.holders.Holders[c.uid] = model.SnUidHolder{Hotkey: c.holder}
			}
			if bound := snHeadBoundState(ctx, networkId, snTopDbEpoch); bound.bound != c.bound || (c.bound && bound.uid != uint64(c.uid)) {
				t.Errorf("%s: %+v, want bound = %v", c.name, bound, c.bound)
			}
		}
		otherId, _ := fixture.network(t, "o")
		fixture.clients(otherId, 1)
		if bound := snHeadBoundState(ctx, otherId, snTopDbEpoch); bound.bound {
			t.Errorf("a network with no binding is bound: %+v", bound)
		}
	})
}

// The epoch email looked only in the registry of an earlier contract, so a
// network that holds a spot was told that it qualifies, with a button to claim
// one.
func TestStEpochEarningsTop200ReadsTheFleetBindingDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fixture := newSnHeadBindingFixture(t, ctx)
		boundId, _ := fixture.network(t, "b")
		openId, _ := fixture.network(t, "u")
		fixture.bind(t, fixture.clients(boundId, 1), 42, snTopDbEpoch, snTopDbEpoch+4)
		fixture.clients(openId, 1)
		snHeadDbBoard(t, ctx, []*model.SnTopNetworkProjection{
			{NetworkId: boundId, Position: 1, ProjectedScore: 2, Label: model.SnTopLabelEstimate, Measurable: true, VerifyEligible: true, ClaimPrompt: true},
			{NetworkId: openId, Position: 2, ProjectedScore: 1, Label: model.SnTopLabelEstimate, Measurable: true, VerifyEligible: true, ClaimPrompt: true},
		})
		key := fixture.cfg.DeploymentKey()
		model.SetStPayoutLeaves(ctx, key, snTopDbEpoch, fixture.cfg.NoId, []*model.StPayoutLeaf{
			{Epoch: snTopDbEpoch, NoId: fixture.cfg.NoId, NetworkId: boundId, Coldkey: ledgerV2Coldkey(1), ShareBps: 5000, LeafIndex: 0},
			{Epoch: snTopDbEpoch, NoId: fixture.cfg.NoId, NetworkId: openId, Coldkey: ledgerV2Coldkey(2), ShareBps: 5000, LeafIndex: 1},
		})
		templates := stEpochEarningsTemplates(ctx, key, snTopDbEpoch, &model.StEpoch{Epoch: snTopDbEpoch, Status: model.StEpochStatusFinalized})
		for _, c := range []struct {
			networkId server.Id
			text      string
		}{
			{networkId: boundId, text: "Top 200 · UID 42 · rank #1"},
			{networkId: openId, text: "Top 200 · you qualify"},
		} {
			template := templates[c.networkId]
			if template == nil {
				t.Fatalf("no email for %q", c.text)
			}
			if text := template.Top200Text(); text != c.text {
				t.Errorf("Top 200 line = %q, want %q", text, c.text)
			}
		}
	})
}
