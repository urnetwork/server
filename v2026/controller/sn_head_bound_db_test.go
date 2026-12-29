package controller

// GET /sn/head and the epoch earnings email find a network's head binding from
// the census of fleet bindings. Networks, keys and bindings are synthetic.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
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
	return self.bindGeneration(t, clientId, uid, 1, from, to)
}

func (self *snHeadBindingFixture) bindGeneration(t testing.TB, clientId server.Id, uid uint16, generation uint64, from uint64, to uint64) (hotkey [32]byte) {
	hotkey = [32]byte{0xb1, byte(uid)}
	fleetId := [32]byte{0xf1, byte(uid)}
	data, err := json.Marshal(model.StFleetBoundEventData{
		ClientId:       "0x" + hex.EncodeToString(clientId[:]),
		FleetId:        "0x" + hex.EncodeToString(fleetId[:]),
		Hotkey:         "0x" + hex.EncodeToString(hotkey[:]),
		Uid:            fmt.Sprintf("%d", uid),
		Generation:     fmt.Sprintf("%d", generation),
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
			if head.ClaimPrompt {
				t.Errorf("%d clients: a bound network is prompted to claim", c.clientCount)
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
			name      string
			uid       uint16
			from      uint64
			to        uint64
			holder    [32]byte
			bound     bool
			fromEpoch uint64
		}{
			{name: "active, holder not read", uid: 50, from: snTopDbEpoch, to: snTopDbEpoch, bound: true},
			{name: "active, holder read", uid: 51, from: snTopDbEpoch - 1, to: snTopDbEpoch + 1, holder: [32]byte{0xb1, 51}, bound: true},
			{name: "UID lost", uid: 52, from: snTopDbEpoch, to: snTopDbEpoch, holder: [32]byte{0xcc}},
			{name: "ended", uid: 53, from: snTopDbEpoch - 2, to: snTopDbEpoch - 1},
			{name: "from the next epoch", uid: 54, from: snTopDbEpoch + 1, to: snTopDbEpoch + 2, fromEpoch: snTopDbEpoch + 1},
			{name: "from a far epoch", uid: 55, from: snTopDbEpoch + 9_000, to: snTopDbEpoch + 9_001, fromEpoch: snTopDbEpoch + 9_000},
			{name: "from the next epoch, UID lost", uid: 56, from: snTopDbEpoch + 1, to: snTopDbEpoch + 2, holder: [32]byte{0xcc}},
		}
		for _, c := range cases {
			networkId, _ := fixture.network(t, "c")
			fixture.bind(t, fixture.clients(networkId, 1), c.uid, c.from, c.to)
			if c.holder != ([32]byte{}) {
				fixture.holders.Holders[c.uid] = model.SnUidHolder{Hotkey: c.holder}
			}
			if bound := snHeadBoundState(ctx, networkId, snTopDbEpoch); bound.bound != c.bound || (c.bound && bound.uid != uint64(c.uid)) || bound.fromEpoch != c.fromEpoch {
				t.Errorf("%s: %+v, want bound = %v from epoch %d", c.name, bound, c.bound, c.fromEpoch)
			}
		}
		// a renewal signed early follows the binding that counts now
		renewedId, _ := fixture.network(t, "r")
		renewed := fixture.clients(renewedId, 1)
		fixture.bind(t, renewed, 57, snTopDbEpoch, snTopDbEpoch+1)
		fixture.bindGeneration(t, renewed, 57, 2, snTopDbEpoch+2, snTopDbEpoch+3)
		if bound := snHeadBoundState(ctx, renewedId, snTopDbEpoch); !bound.bound || bound.uid != 57 || bound.fromEpoch != 0 {
			t.Errorf("renewed early: %+v, want bound to UID 57", bound)
		}
		otherId, _ := fixture.network(t, "o")
		fixture.clients(otherId, 1)
		if bound := snHeadBoundState(ctx, otherId, snTopDbEpoch); bound.bound {
			t.Errorf("a network with no binding is bound: %+v", bound)
		}
	})
}

// A binding starts with the next epoch at the soonest, and until then nothing
// counted it: the network had paid for its registration, and every answer
// still told it to claim, which is a second one. Any later start ends the
// prompt everywhere, and so does a binding newer than the board's snapshot.
// The answers are read as a client reads them.
func TestSnBindingOnRecordEndsTheClaimPromptDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fixture := newSnHeadBindingFixture(t, ctx)
		cases := []struct {
			name      string
			uid       uint16
			from      uint64
			holder    [32]byte
			bound     bool
			fromEpoch uint64
			prompted  bool
			networkId server.Id
			session   *session.ClientSession
		}{
			{name: "no binding", prompted: true},
			{name: "bound since the snapshot", uid: 61, from: snTopDbEpoch, bound: true},
			// also a binding that counts already, while the epoch the server knows is one behind
			{name: "from the next epoch", uid: 62, from: snTopDbEpoch + 1, fromEpoch: snTopDbEpoch + 1},
			{name: "from a far epoch", uid: 63, from: snTopDbEpoch + 9_000, fromEpoch: snTopDbEpoch + 9_000},
			{name: "from the next epoch, UID lost", uid: 64, from: snTopDbEpoch + 1, holder: [32]byte{0xcc}, prompted: true},
		}
		rows := []*model.SnTopNetworkProjection{}
		leaves := []*model.StPayoutLeaf{}
		for i := range cases {
			c := &cases[i]
			c.networkId, c.session = fixture.network(t, "p")
			clientId := fixture.clients(c.networkId, 1)
			if c.from != 0 {
				fixture.bind(t, clientId, c.uid, c.from, c.from+4)
			}
			if c.holder != ([32]byte{}) {
				fixture.holders.Holders[c.uid] = model.SnUidHolder{Hotkey: c.holder}
			}
			rows = append(rows, &model.SnTopNetworkProjection{NetworkId: c.networkId, Position: i + 1, ProjectedScore: float64(10 - i), Label: model.SnTopLabelEstimate, Measurable: true, VerifyEligible: true, ClaimPrompt: true})
			leaves = append(leaves, &model.StPayoutLeaf{Epoch: snTopDbEpoch, NoId: fixture.cfg.NoId, NetworkId: c.networkId, Coldkey: ledgerV2Coldkey(byte(i + 1)), ShareBps: 100, LeafIndex: i})
		}
		snHeadDbBoard(t, ctx, rows)
		key := fixture.cfg.DeploymentKey()
		model.SetStPayoutLeaves(ctx, key, snTopDbEpoch, fixture.cfg.NoId, leaves)
		templates := stEpochEarningsTemplates(ctx, key, snTopDbEpoch, &model.StEpoch{Epoch: snTopDbEpoch, Status: model.StEpochStatusFinalized})

		fields := func(value any, err error, path ...string) map[string]any {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			valueJson, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			answer := map[string]any{}
			if err := json.Unmarshal(valueJson, &answer); err != nil {
				t.Fatal(err)
			}
			for _, name := range path {
				answer, _ = answer[name].(map[string]any)
			}
			return answer
		}
		for i, c := range cases {
			head, err := SnHead(c.session)
			answers := map[string]map[string]any{"/sn/head": fields(head, err)}
			board, err := GetSnTop(&SnTopArgs{}, c.session)
			answers["/sn/top me"] = fields(board, err, "me")
			answers["/sn/top row"] = fields(board.Rows[i], nil)
			me, err := GetSnTopMe(c.session)
			answers["/sn/top/me"] = fields(me, err, "me", "row")
			for name, answer := range answers {
				if answer["claim_prompt"] != c.prompted {
					t.Errorf("%s: %s claim_prompt = %v, want %v", c.name, name, answer["claim_prompt"], c.prompted)
				}
				if fromEpoch, _ := answer["bound_from_epoch"].(float64); uint64(fromEpoch) != c.fromEpoch {
					t.Errorf("%s: %s bound_from_epoch = %v, want %d", c.name, name, answer["bound_from_epoch"], c.fromEpoch)
				}
			}
			// a bound network qualifies too; one that waits for its epoch isn't invited
			if answer := answers["/sn/head"]; answer["bound"] != c.bound || answer["eligible"] != (c.fromEpoch == 0) {
				t.Errorf("%s: /sn/head bound = %v, eligible = %v, want %v, %v", c.name, answer["bound"], answer["eligible"], c.bound, c.fromEpoch == 0)
			}
			if prompted := snFleetAutoClaimPromptFn(ctx, c.networkId); prompted != c.prompted {
				t.Errorf("%s: the claim is prompted = %v, want %v", c.name, prompted, c.prompted)
			}
			text := ""
			if c.prompted {
				text = "Top 200 · you qualify"
			} else if c.bound {
				text = fmt.Sprintf("Top 200 · UID %d · rank #%d", c.uid, i+1)
			}
			if template := templates[c.networkId]; template == nil || template.Top200Text() != text {
				t.Errorf("%s: email %+v, want the Top 200 line %q", c.name, template, text)
			}
		}
		// the public board shows nobody else's binding
		board, err := GetSnTop(&SnTopArgs{}, cases[0].session)
		if err != nil {
			t.Fatal(err)
		}
		for i, row := range board.Rows {
			if answer := fields(row, nil); answer["bound_from_epoch"] != nil {
				t.Errorf("%s: another network reads bound_from_epoch = %v", cases[i].name, answer["bound_from_epoch"])
			}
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

// The answers named the first epoch of a binding that hasn't started, and no
// app can turn an epoch into a date. Now each answer to the network itself has
// the time it starts, and no other answer does.
func TestSnBindingOnRecordSaysWhenItStartsDb(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fixture := newSnHeadBindingFixture(t, ctx)
		nextStart := fixture.anchor.Add((snTopDbEpochStart + 50400 - snTopDbHead) * model.SnTopBlockTime)
		cases := []struct {
			name    string
			uid     uint16
			from    uint64
			start   time.Time
			session *session.ClientSession
		}{
			{name: "no binding"},
			{name: "bound", uid: 71, from: snTopDbEpoch},
			{name: "from the next epoch", uid: 72, from: snTopDbEpoch + 1, start: nextStart},
			// 9,000 weeks, and 27,000 weeks are more than a time.Duration holds
			{name: "from a far epoch", uid: 73, from: snTopDbEpoch + 9_001, start: nextStart.AddDate(0, 0, 7*9_000)},
			{name: "from a farther epoch", uid: 74, from: snTopDbEpoch + 27_001, start: nextStart.AddDate(0, 0, 7*27_000)},
			{name: "from an epoch no date names", uid: 75, from: 5_000_000},
			{name: "from an epoch past the signed integers", uid: 76, from: math.MaxInt64 + 1},
		}
		rows := []*model.SnTopNetworkProjection{}
		for i := range cases {
			c := &cases[i]
			var networkId server.Id
			networkId, c.session = fixture.network(t, "s")
			clientId := fixture.clients(networkId, 1)
			if c.from != 0 {
				fixture.bind(t, clientId, c.uid, c.from, c.from+4)
			}
			rows = append(rows, &model.SnTopNetworkProjection{NetworkId: networkId, Position: i + 1, ProjectedScore: float64(10 - i), Label: model.SnTopLabelEstimate, Measurable: true, VerifyEligible: true, ClaimPrompt: true})
		}
		snHeadDbBoard(t, ctx, rows)

		// each answer's epoch and time, as a client reads them
		type start struct {
			Epoch  int64      `json:"bound_from_epoch"`
			Time   *time.Time `json:"bound_from_time"`
			Prompt bool       `json:"claim_prompt"`
		}
		startOf := func(value any, err error) (out start) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			valueJson, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(valueJson, &out); err != nil {
				t.Fatal(err)
			}
			return
		}
		check := func(anchored bool) {
			t.Helper()
			for i, c := range cases {
				head, err := SnHead(c.session)
				answers := map[string]start{"/sn/head": startOf(head, err)}
				board, err := GetSnTop(&SnTopArgs{}, c.session)
				if err != nil {
					t.Fatal(err)
				}
				answers["/sn/top me"] = startOf(board.Me, nil)
				answers["/sn/top row"] = startOf(board.Rows[i], nil)
				me, err := GetSnTopMe(c.session)
				if err != nil {
					t.Fatal(err)
				}
				answers["/sn/top/me"] = startOf(me.Me.Row, nil)
				for name, answer := range answers {
					want := int64(0)
					if snTopDbEpoch < c.from && c.from <= math.MaxInt64 {
						want = int64(c.from)
					}
					if answer.Epoch != want {
						t.Errorf("%s: %s bound_from_epoch = %d, want %d", c.name, name, answer.Epoch, want)
					}
					if c.from != 0 && answer.Prompt {
						t.Errorf("%s: %s prompts to claim beside a binding on record", c.name, name)
					}
					if !anchored || c.start.IsZero() {
						if answer.Time != nil {
							t.Errorf("%s: %s bound_from_time = %v, want none", c.name, name, answer.Time)
						}
					} else if answer.Time == nil || !answer.Time.Equal(c.start) {
						t.Errorf("%s: %s bound_from_time = %v, want %v", c.name, name, answer.Time, c.start)
					}
				}
				for j, row := range board.Rows {
					if answer := startOf(row, nil); j != i && (answer.Epoch != 0 || answer.Time != nil) {
						t.Errorf("%s: reads the start of another network's binding: %+v", c.name, answer)
					}
				}
			}
		}
		// before the board's task first shared its anchor there is no time
		check(false)
		model.SetSnTopTempoAnchor(ctx, snTopTempoAnchor(ctx))
		check(true)
	})
}
