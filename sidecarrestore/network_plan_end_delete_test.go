//go:build sidecar_pending

// The deletion after a plan's end (owner decision 1504; model/network_plan_end_delete.go), on private Postgres and Redis
// and T2's fakes. It shares the grace's chain and shreds, so what is held here is what makes a network due, each
// "never" of it, and what stays. The world's clock judges the day, the plans and the credit.
package sidecarrestore

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

const planEndTestDay = 24 * time.Hour

// A world whose job takes the networks whose plan ended too.
func newPlanEndWorld(t testing.TB) *testGraceWorld {
	t.Helper()
	return newTestGraceWorld(t, t.Context(), true).takingPlanEnds()
}

func (self *testGraceWorld) takingPlanEnds() *testGraceWorld {
	self.planEnd = &PlanEndDeleteDeps{Host: self.host.ServiceHost(), Evs: evsservice.DefaultEvsSettings()}
	return self
}

func (self *testGraceWorld) exec(statement string, args ...any) {
	self.t.Helper()
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, statement, args...))
	})
}

// A hosted network whose day came dayBefore ago, every mail of it sent, the last a day before. The chain takes those of one
// cluster by their ids, so in the order they were made here, whatever their days.
func (self *testGraceWorld) planEnded(label string, dayBefore time.Duration, states ...protocol.EvsRepoState) *testGraceNetwork {
	self.t.Helper()
	network := self.hosted(label, states...)
	deleteTime := self.clock.Now().Add(-dayBefore)
	unpaidTime := deleteTime.Add(-90 * planEndTestDay)
	network.unpaidTime = &unpaidTime
	self.exec(`
		INSERT INTO network_quota_state (network_id, stored_byte_count, storage_over)
		VALUES ($1, 8192, false)
		ON CONFLICT (network_id) DO UPDATE SET stored_byte_count = EXCLUDED.stored_byte_count
	`, network.networkId)
	self.exec(`
		INSERT INTO network_plan_end (network_id, plan_end_time, chosen, unpaid_time) VALUES ($1, $2, false, $2)
	`, network.networkId, unpaidTime)
	self.exec(`
		INSERT INTO network_plan_end_deletion (network_id, unpaid_time, chosen, delete_time, byte_count, look_time, told_lead_days, told_time)
		VALUES ($1, $2, false, $3, 4096, $4, 1, $4)
	`, network.networkId, unpaidTime, deleteTime, deleteTime.Add(-planEndTestDay))
	return network
}

func (self *testGraceNetwork) planEndDue() *model.DowngradeGraceDue {
	self.world.t.Helper()
	due, err := model.PlanEndDeleteDue(self.world.ctx, self.networkId, self.world.clock.Now(), nil)
	if err != nil {
		self.world.t.Fatal(err)
	}
	return due
}

// What the network's row says of its deletion: when it began and ended, and its count of everything with us.
func (self *testGraceNetwork) planEndRow() (startTime *time.Time, deletedTime *time.Time, storedByteCount int64) {
	server.Db(self.world.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(self.world.ctx, `
			SELECT deletion.start_time, deletion.deleted_time, state.stored_byte_count
			FROM network_plan_end_deletion deletion
			INNER JOIN network_quota_state state ON state.network_id = deletion.network_id
			WHERE deletion.network_id = $1
		`, self.networkId).Scan(&startTime, &deletedTime, &storedByteCount))
	})
	return
}

// Whether the deletion after its plan's end has ended.
func (self *testGraceNetwork) planEndDeleted() bool {
	_, deletedTime, _ := self.planEndRow()
	return deletedTime != nil
}

func (self *testGraceNetwork) configRepoId() sidecar.Id {
	self.world.t.Helper()
	named, err := model.ReadNetworkPlanEndRepos(self.world.ctx, self.world.deps().Sequencer, self.networkId, self.head())
	if err != nil {
		self.world.t.Fatal(err)
	}
	return named.Config
}

// Places the network's config repo on clusterId, by a create that has written no repo/ there.
func (self *testGraceNetwork) placeConfigAlone(clusterId string) sidecar.Id {
	world := self.world
	world.t.Helper()
	config := self.configRepoId()
	place, err := (&sidecar.EvsRepoPlace{ClusterId: clusterId, CreatorSidecarId: self.log.world.OwnerSidecarId()}).Marshal()
	if err != nil {
		world.t.Fatal(err)
	}
	if _, err := world.first.PutIfNoneMatch(world.ctx, sidecar.EvsPlaceKey(config), place, nil); err != nil {
		world.t.Fatal(err)
	}
	return config
}

// Places the network's config repo on the first cluster, active.
func (self *testGraceNetwork) placeConfig() sidecar.Id {
	world := self.world
	world.t.Helper()
	config := self.placeConfigAlone(world.first.ClusterId())
	object, err := sidecar.MarshalEvsRepoObject(&protocol.EvsRepoObject{
		RepoId: config.Bytes(), NetworkId: self.networkId.Bytes(), State: protocol.EvsRepoState_EVS_REPO_ACTIVE,
		Format: sidecar.EvsRepoFormat1, Kind: protocol.RepoKind_REPO_KIND_CONFIG,
	})
	if err != nil {
		world.t.Fatal(err)
	}
	if _, err := world.first.PutIfNoneMatch(world.ctx, sidecar.EvsRepoObjectKey(config), object, nil); err != nil {
		world.t.Fatal(err)
	}
	return config
}

// Writes a pack of a repo, whose bytes the host counts, and answers its key.
func (self *testGraceWorld) putPack(repoId sidecar.Id, body []byte) string {
	self.t.Helper()
	segments, err := self.host.Blobs.SegmentCluster()
	if err != nil {
		self.t.Fatal(err)
	}
	key := evsservice.PackKey(repoId, sidecar.NewId())
	if _, err := segments.PutIfNoneMatch(self.ctx, key, body, nil); err != nil {
		self.t.Fatal(err)
	}
	return key
}

// Puts a repo into state now, active or one of a move's, as evs would leave it, on the cluster place/ names.
func (self *testGraceWorld) setRepoState(repoId sidecar.Id, state protocol.EvsRepoState) {
	self.t.Helper()
	place, err := sidecar.ReadEvsRepoPlace(self.ctx, self.first, repoId)
	if err != nil {
		self.t.Fatal(err)
	}
	cluster, err := self.host.Blobs.Cluster(place.ClusterId)
	if err != nil {
		self.t.Fatal(err)
	}
	object, etag := self.repoObject(repoId)
	object.State, object.StateMs, object.MigrationId, object.MigrationSourceGenesis = state, self.clock.Now().UnixMilli(), nil, nil
	if state != protocol.EvsRepoState_EVS_REPO_ACTIVE {
		object.MigrationId = sidecar.NewId().Bytes()
	}
	if state != protocol.EvsRepoState_EVS_REPO_MOVING && state != protocol.EvsRepoState_EVS_REPO_MOVED {
		// only a repo that leaves names where to
		object.MovedTo = protocol.EvsStoreMode_EVS_STORE_MODE_UNSPECIFIED
	}
	if sidecar.EvsRepoMergeArrival(state) {
		object.MigrationSourceGenesis = bytes.Repeat([]byte{5}, 32)
	}
	objectBytes, err := sidecar.MarshalEvsRepoObject(object)
	if err != nil {
		self.t.Fatal(err)
	}
	if _, err := cluster.PutIfMatch(self.ctx, sidecar.EvsRepoObjectKey(repoId), etag, objectBytes, nil); err != nil {
		self.t.Fatal(err)
	}
}

// The network's first repo in state.
func (self *testGraceNetwork) repoIn(state protocol.EvsRepoState) sidecar.Id {
	self.world.t.Helper()
	for index, repoState := range self.states() {
		if repoState == state {
			return self.repoIds[index]
		}
	}
	self.world.t.Fatalf("no repo is %s: %v", state, self.states())
	return sidecar.Id{}
}

// How many of the network's repos were taken.
func (self *testGraceNetwork) takenCount() (count int) {
	self.world.t.Helper()
	for _, state := range self.states() {
		if state == protocol.EvsRepoState_EVS_REPO_SHREDDING || state == protocol.EvsRepoState_EVS_REPO_SHREDDED {
			count += 1
		}
	}
	return
}

// Brings the shreds under way to their tombstones, then runs the chain's look after them.
func (self *testGraceWorld) settle() {
	self.t.Helper()
	self.clock.Advance(20 * time.Second)
	self.runDue()
	self.clock.Advance(10 * time.Minute)
	self.runDue()
	self.nextLook()
}

func (self *testGraceNetwork) assertPlanEndDeleted(remaining int64) {
	self.world.t.Helper()
	for _, state := range self.states() {
		connect.AssertEqual(self.world.t, state, protocol.EvsRepoState_EVS_REPO_SHREDDED)
	}
	startTime, deletedTime, storedByteCount := self.planEndRow()
	if startTime == nil || deletedTime == nil || storedByteCount != remaining {
		self.world.t.Fatalf("begun %v, ended %v, %d bytes stay, want %d", startTime, deletedTime, storedByteCount, remaining)
	}
	connect.AssertEqual(self.world.t, self.head() != nil && self.objectsPending() == nil, true)
}

// The chain shreds every content repo once, and never the config repo, an object of the log, the head, the network's
// ended plan, or its Redis and gkm keys. The count falls to what the settings take, and a run that comes again does nothing.
func TestPlanEndDeleteKeepsLogSettingsAndPlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newPlanEndWorld(t)
		network := world.planEnded("plan-end", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED)
		ctx, id := world.ctx, network.networkId
		world.exec(`
			INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
			VALUES ($1, $2, $3, $4, $5, $5, $6, $5)
		`, id, int16(sidecarmodel.ComputeTierLevelMini), int16(sidecarmodel.ComputeMarketStripe), "sub_synthetic_"+id.String(),
			*network.unpaidTime, int16(sidecarmodel.ComputeTierStateEnded))
		head, entries := network.head(), network.logEntryCount()
		config := network.placeConfig()
		_, configTag := world.repoObject(config)
		body := []byte("synthetic retained contents")
		packKey := world.putPack(config, body)
		readerKey := gkmservice.GkmReaderKeyKey(network.log.world.OwnerSidecarId())
		if _, err := world.first.PutIfNoneMatch(ctx, readerKey, []byte("retained"), nil); err != nil {
			t.Fatal(err)
		}
		for _, key := range model.NetworkLogKeys(id) {
			server.Redis(ctx, func(r server.RedisClient) { server.Raise(r.Set(ctx, key, "1", time.Hour).Err()) })
		}

		world.start()
		world.runDue()
		for _, repoId := range network.repoIds {
			network.assertMovedUnderItsDeletion(repoId)
			object, _ := world.repoObject(repoId)
			connect.AssertEqual(t, object.GetState(), protocol.EvsRepoState_EVS_REPO_SHREDDING)
		}
		startTime, deletedTime, storedByteCount := network.planEndRow()
		connect.AssertEqual(t, startTime != nil && deletedTime == nil && storedByteCount == 8192, true)
		world.settle()
		network.assertPlanEndDeleted(int64(len(body)))
		connect.AssertEqual(t, network.planEndDue() == nil, true)

		runs := world.shredRuns[network.repoIds[0]] + world.shredRuns[network.repoIds[1]]
		world.start()
		world.runDue()
		world.nextLook()
		connect.AssertEqual(t, len(world.shredRuns), 2)
		connect.AssertEqual(t, world.shredRuns[network.repoIds[0]]+world.shredRuns[network.repoIds[1]], runs)
		_, afterTag := world.repoObject(config)
		connect.AssertEqual(t, afterTag, configTag)
		segments, err := world.host.Blobs.SegmentCluster()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := segments.Head(ctx, packKey); err != nil {
			t.Fatal(err)
		}
		if _, err := world.first.Head(ctx, readerKey); err != nil {
			t.Fatal(err)
		}
		for _, key := range model.NetworkLogKeys(id) {
			server.Redis(ctx, func(r server.RedisClient) {
				value, err := r.Get(ctx, key).Result()
				server.Raise(err)
				connect.AssertEqual(t, value, "1")
			})
		}
		connect.AssertEqual(t, network.head(), head)
		connect.AssertEqual(t, network.logEntryCount(), entries)
		tiers := 0
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM compute_tier WHERE network_id = $1 AND state = $2`, id, int16(sidecarmodel.ComputeTierStateEnded)).Scan(&tiers))
		})
		connect.AssertEqual(t, tiers, 1)
		world.assertArgsFixedPerOnceKey()
	})
}

// One reason for which nothing is deleted: how it comes, and how it goes.
type planEndRefusal struct {
	name string
	// the network's rows alone say it, so the transactions that begin and end the deletion refuse too
	rows   bool
	refuse func(network *testGraceNetwork)
	allow  func(network *testGraceNetwork)
}

// Every "never" of the deletion.
func planEndRefusals(world *testGraceWorld) []*planEndRefusal {
	t := world.t
	update := func(set string) func(network *testGraceNetwork) {
		return func(network *testGraceNetwork) {
			world.exec(`UPDATE network_plan_end_deletion SET `+set+` WHERE network_id = $1`, network.networkId)
		}
	}
	deleteOf := func(table string) func(network *testGraceNetwork) {
		return func(network *testGraceNetwork) {
			world.exec(`DELETE FROM `+table+` WHERE network_id = $1`, network.networkId)
		}
	}
	account := func(network *testGraceNetwork, state sidecarmodel.ComputeAccountState, settledNanoUsd int64) {
		// out for longer than any grace, its last warning sent
		stateTime := world.clock.Now().Add(-200 * planEndTestDay)
		world.exec(`
			INSERT INTO compute_account (network_id, settled_nano_usd, state, negative_floor_nano_usd, version, update_time,
				state_time, storage_warned_lead_days, storage_warned_time)
			VALUES ($1, $2, $3, 0, 1, $4, $4, 1, $5)
			ON CONFLICT (network_id) DO UPDATE SET settled_nano_usd = EXCLUDED.settled_nano_usd, state = EXCLUDED.state
		`, network.networkId, settledNanoUsd, int16(state), stateTime, stateTime.Add(29*planEndTestDay))
	}
	computePlan := func(network *testGraceNetwork, state sidecarmodel.ComputeTierState) {
		now := world.clock.Now()
		world.exec(`
			INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $5)
			ON CONFLICT (network_id) DO UPDATE SET state = EXCLUDED.state
		`, network.networkId, int16(sidecarmodel.ComputeTierLevelMini), int16(sidecarmodel.ComputeMarketStripe), "sub_synthetic_"+network.networkId.String(),
			now.AddDate(0, 0, -1), now.AddDate(0, 1, 0), int16(state))
	}
	arrival := func(state model.NetworkLogArrivalState, version *int64) func(network *testGraceNetwork) {
		return func(network *testGraceNetwork) {
			world.exec(`
				INSERT INTO network_log_arrival (network_id, move_id, state, version, state_time) VALUES ($1, $2, $3, $4, $5)
			`, network.networkId, server.NewId(), int16(state), version, world.clock.Now())
		}
	}
	mode := func(mode server.SidecarDowngradeGraceMode) func(network *testGraceNetwork) {
		return func(network *testGraceNetwork) { world.mode = mode }
	}
	contentRepo := func(state protocol.EvsRepoState) *planEndRefusal {
		return &planEndRefusal{
			name: "one of its repos is " + state.String(),
			refuse: func(network *testGraceNetwork) {
				world.setRepoState(network.repoIn(protocol.EvsRepoState_EVS_REPO_ACTIVE), state)
			},
			allow: func(network *testGraceNetwork) {
				world.setRepoState(network.repoIn(state), protocol.EvsRepoState_EVS_REPO_ACTIVE)
			},
		}
	}
	configRepo := func(state protocol.EvsRepoState) *planEndRefusal {
		return &planEndRefusal{
			name:   "its config repo is " + state.String(),
			refuse: func(network *testGraceNetwork) { world.setRepoState(network.configRepoId(), state) },
			allow: func(network *testGraceNetwork) {
				world.setRepoState(network.configRepoId(), protocol.EvsRepoState_EVS_REPO_ACTIVE)
			},
		}
	}
	// a coin's transfer that no plan or credit counts yet, to an invoice whose time is over
	transfer := func(state string) *planEndRefusal {
		return &planEndRefusal{
			name: "a coin's transfer to it is " + state, rows: true,
			refuse: func(network *testGraceNetwork) {
				intentId, now := server.NewId(), world.clock.Now()
				world.exec(`
					INSERT INTO crypto_payment_intent (intent_id, status_token_hash, asset, delivery, network_id, item,
						price_usd_nano_cents, regular_price_usd_nano_cents, address, amount_atomic, rate_usd, quoted_at, expires_at)
					VALUES ($1, '\x01', 'BTC', $2, $3, 'pro_month', 1, 1, $4, 1000, 1, $5, $5)
				`, intentId, model.CryptoDeliveryAccount, network.networkId, "synthetic-"+intentId.String(), now.Add(-time.Hour))
				world.exec(`
					INSERT INTO crypto_payment_receipt (asset, tx_id, output_key, intent_id, amount_atomic, first_seen_at, state, update_time)
					VALUES ('BTC', $1, '0', $2, 1000, $3, $4, $3)
				`, "synthetic-"+intentId.String(), intentId, now, state)
			},
			allow: func(network *testGraceNetwork) {
				world.exec(`
					UPDATE crypto_payment_receipt SET state = $2
					WHERE intent_id IN (SELECT intent_id FROM crypto_payment_intent WHERE network_id = $1)
				`, network.networkId, model.CryptoReceiptStateReturned)
			},
		}
	}
	arrivalVersion := int64(3)
	var head *model.NetworkAclHead
	var moveHomeBack func()

	refusals := []*planEndRefusal{
		{name: "Pro or a Team runs again", rows: true, refuse: func(network *testGraceNetwork) {
			now := world.clock.Now()
			model.AddTransferBalance(world.ctx, &model.TransferBalance{
				NetworkId: network.networkId, StartTime: now.Add(-time.Minute), EndTime: now.AddDate(0, 1, 0),
				StartBalanceByteCount: 1024 * 1024 * 1024, BalanceByteCount: 1024 * 1024 * 1024, NetRevenue: model.UsdToNanoCents(5), Pro: true,
			})
		}, allow: func(network *testGraceNetwork) {
			world.exec(`DELETE FROM transfer_balance WHERE network_id = $1 AND start_time <= $2`, network.networkId, world.clock.Now())
		}},
		// owner decision 1203
		{name: "a compute plan runs whose credit is out for long", rows: true, refuse: func(network *testGraceNetwork) {
			account(network, sidecarmodel.ComputeAccountStateSuspended, 0)
			computePlan(network, sidecarmodel.ComputeTierStateActive)
		}, allow: func(network *testGraceNetwork) {
			computePlan(network, sidecarmodel.ComputeTierStateEnded)
		}},
		{name: "credit pays", rows: true, refuse: func(network *testGraceNetwork) {
			account(network, sidecarmodel.ComputeAccountStateActive, 1_000_000_000)
		}, allow: func(network *testGraceNetwork) {
			account(network, sidecarmodel.ComputeAccountStateSuspended, 0)
		}},
		{name: "an operator set what it may store", rows: true, refuse: func(network *testGraceNetwork) {
			connect.AssertEqual(t, model.SetNetworkSidecarLimit(world.ctx, network.networkId, "storage", -1, "ops: change 1236"), nil)
		}, allow: deleteOf("network_sidecar_limit")},
		{name: "its last mail was not sent", rows: true, refuse: update(`told_lead_days = 7`), allow: update(`told_lead_days = 1`)},
		{name: "no mail was sent", rows: true, refuse: update(`told_lead_days = NULL, told_time = NULL`), allow: update(`told_lead_days = 1, told_time = delete_time - interval '1 day'`)},
		{name: "its last mail had less than its day", rows: true, refuse: func(network *testGraceNetwork) {
			world.exec(`UPDATE network_plan_end_deletion SET told_time = $2 WHERE network_id = $1`, network.networkId, world.clock.Now().Add(-time.Hour))
		}, allow: update(`told_time = delete_time - interval '1 day'`)},
		{name: "its day is to come", rows: true, refuse: update(`delete_time = delete_time + interval '10 days'`), allow: update(`delete_time = delete_time - interval '10 days'`)},
		{name: "a device brings the storage home", rows: true, refuse: func(network *testGraceNetwork) {
			world.exec(`
				INSERT INTO network_storage_move (network_id, sidecar_id, client_id, move_id, state, waits_for, repo_count, moved_repo_count, byte_count, moved_byte_count, heard_time)
				VALUES ($1, $2, $3, $4, 'moving', '', 2, 0, 4096, 0, $5)
			`, network.networkId, server.NewId(), server.NewId(), server.NewId(), world.clock.Now())
		}, allow: deleteOf("network_storage_move")},
		{name: "its storage is announced here", rows: true, refuse: arrival(model.NetworkLogArrivalReserved, nil), allow: deleteOf("network_log_arrival")},
		{name: "its storage is arriving here", rows: true, refuse: arrival(model.NetworkLogArrivalWriting, nil), allow: deleteOf("network_log_arrival")},
		{name: "a part of its storage arrived here", rows: true, refuse: arrival(model.NetworkLogArrivalEnded, &arrivalVersion), allow: deleteOf("network_log_arrival")},
		{name: "its log is home", rows: true, refuse: func(network *testGraceNetwork) {
			server.Tx(world.ctx, func(tx server.PgTx) {
				model.Testing_SetNetworkLogMovedInTx(world.ctx, tx, network.networkId, world.clock.Now())
			})
		}, allow: deleteOf("network_log_hosted")},
		{name: "its log is off its head", rows: true, refuse: func(network *testGraceNetwork) {
			world.exec(`UPDATE network_acl_head SET version = version + 1 WHERE network_id = $1`, network.networkId)
		}, allow: func(network *testGraceNetwork) {
			world.exec(`UPDATE network_acl_head SET version = version - 1 WHERE network_id = $1`, network.networkId)
		}},
		{name: "its log has no head", rows: true, refuse: func(network *testGraceNetwork) {
			head = network.head()
			deleteOf("network_acl_head")(network)
		}, allow: func(network *testGraceNetwork) {
			if _, err := model.AdvanceNetworkAclHead(world.ctx, network.networkId, head.Version, head.Chain, false); err != nil {
				t.Fatal(err)
			}
		}},
		transfer(model.CryptoReceiptStateSeen), transfer(model.CryptoReceiptStateConfirmed),
		transfer(model.CryptoReceiptStateReview), transfer(model.CryptoReceiptStateOrphaned),
		{name: "an invoice is open", rows: true, refuse: func(network *testGraceNetwork) {
			world.exec(`
				INSERT INTO solana_payment_intent (payment_reference, network_id, expires_at) VALUES ($1, $2, $3)
			`, "synthetic-"+network.networkId.String(), network.networkId, world.clock.Now().Add(planEndTestDay))
		}, allow: deleteOf("solana_payment_intent")},
		{name: "a transfer waits for an operator", rows: true, refuse: func(network *testGraceNetwork) {
			world.exec(`
				INSERT INTO solana_unfulfilled_payment (tx_signature, reason, token_amount_usd, network_id) VALUES ($1, 'underpaid', 1, $2)
			`, "synthetic-"+network.networkId.String(), network.networkId)
		}, allow: deleteOf("solana_unfulfilled_payment")},
		{name: "a bank debit is on its way", rows: true, refuse: func(network *testGraceNetwork) {
			connect.AssertEqual(t, model.AddNetworkCheckoutUnpaid(world.ctx, network.networkId, "cs_synthetic", world.clock.Now()), nil)
		}, allow: func(network *testGraceNetwork) {
			connect.AssertEqual(t, model.EndNetworkCheckoutUnpaid(world.ctx, network.networkId, "cs_synthetic", false, world.clock.Now()), nil)
		}},
		{name: "nobody can bring storage home", rows: true, refuse: func(network *testGraceNetwork) {
			moveHomeBack = model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{})
		}, allow: func(network *testGraceNetwork) { moveHomeBack() }},
		{name: "the mode is observe", refuse: mode(server.SidecarDowngradeGraceObserve), allow: mode("")},
		{name: "the mode is warn", refuse: mode(server.SidecarDowngradeGraceWarn), allow: mode("")},
		{name: "the mode is no known word", refuse: mode("delete"), allow: mode("")},
		{name: "a restore is under way", refuse: func(network *testGraceNetwork) { world.paused = true }, allow: func(network *testGraceNetwork) { world.paused = false }},
		{name: "the host isn't sure of its clock", refuse: func(network *testGraceNetwork) { world.host.ClockCheck.SetUnknown() }, allow: func(network *testGraceNetwork) { world.host.ClockCheck.SetOffset(0) }},
		contentRepo(protocol.EvsRepoState_EVS_REPO_MOVING),
		contentRepo(protocol.EvsRepoState_EVS_REPO_ARRIVING),
		contentRepo(protocol.EvsRepoState_EVS_REPO_MERGE_ARRIVING),
		configRepo(protocol.EvsRepoState_EVS_REPO_MOVING),
		configRepo(protocol.EvsRepoState_EVS_REPO_ARRIVING),
	}
	for _, reason := range model.NetworkPlanEndHeldReasons {
		refusals = append(refusals, &planEndRefusal{
			name: "it is held for " + reason, rows: true, refuse: update(`held_reason = '` + reason + `'`), allow: update(`held_reason = NULL`),
		})
	}
	return refusals
}

// Each reason keeps every repo of a network whose day has come, and refuses the transactions that begin and end its
// deletion; once it is gone the same network's files go, so nothing else had kept them.
func TestPlanEndDeleteNever(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newPlanEndWorld(t)
		for _, refusal := range planEndRefusals(world) {
			network := world.planEnded("never", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_ACTIVE)
			network.placeConfig()
			due := network.planEndDue()
			if due == nil {
				t.Fatalf("%s: the network isn't due without it", refusal.name)
			}
			refusal.refuse(network)
			world.start()
			world.runDue()
			world.nextLook()
			startTime, deletedTime, storedByteCount := network.planEndRow()
			if network.takenCount() != 0 || startTime != nil || deletedTime != nil || storedByteCount != 8192 {
				t.Fatalf("%s: states %v, begun %v, ended %v, %d bytes", refusal.name, network.states(), startTime, deletedTime, storedByteCount)
			}
			if refusal.rows {
				if started, err := model.StartPlanEndDelete(world.ctx, due, world.clock.Now(), nil); started || err != nil {
					t.Fatalf("%s: the deletion began: %v", refusal.name, err)
				}
				if finished, err := model.FinishPlanEndDelete(world.ctx, due, 0, world.clock.Now(), nil); finished || err != nil {
					t.Fatalf("%s: the deletion ended: %v", refusal.name, err)
				}
			}
			refusal.allow(network)
			world.start()
			world.runDue()
			if network.takenCount() != 2 {
				t.Fatalf("%s: once it is gone the states are %v", refusal.name, network.states())
			}
			world.settle()
			network.assertPlanEndDeleted(0)
		}
	})
}

// Each reason that comes between two repos keeps the second, and the deletion doesn't end while it stands.
func TestPlanEndDeleteStopsBetweenRepos(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newPlanEndWorld(t)
		for _, refusal := range planEndRefusals(world) {
			network := world.planEnded("between", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_ACTIVE)
			network.placeConfig()
			due := network.planEndDue()
			came := false
			world.wrap = func(blobs sidecar.BlobStore) sidecar.BlobStore {
				return &testHookBlobs{BlobStore: blobs, afterPut: func(key string) {
					if !came && strings.HasPrefix(key, sidecar.EvsRepoObjectKeyPrefix) {
						came = true
						refusal.refuse(network)
					}
				}}
			}
			world.start()
			world.runDue()
			world.wrap = nil
			world.settle()
			if !came || network.takenCount() != 1 {
				t.Fatalf("%s: came %v, states %v", refusal.name, came, network.states())
			}
			if refusal.rows {
				if finished, err := model.FinishPlanEndDelete(world.ctx, due, 0, world.clock.Now(), nil); finished || err != nil {
					t.Fatalf("%s: the deletion ended: %v", refusal.name, err)
				}
			}
			_, deletedTime, storedByteCount := network.planEndRow()
			connect.AssertEqual(t, deletedTime == nil && storedByteCount == 8192, true)
			refusal.allow(network)
			world.start()
			world.runDue()
			world.settle()
			network.assertPlanEndDeleted(0)
		}
	})
}

// A network whose credit ran out long ago, and of which no plan ever ended, keeps everything (owner decision 1203): a
// compute account's suspension deletes nothing, whatever it warned.
func TestPlanEndDeleteNeedsAPlansEnd(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newPlanEndWorld(t)
		network := world.hosted("suspended", protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED)
		stateTime := world.clock.Now().Add(-200 * planEndTestDay)
		world.exec(`
			INSERT INTO compute_account (network_id, settled_nano_usd, state, negative_floor_nano_usd, version, update_time,
				state_time, storage_warned_lead_days, storage_warned_time)
			VALUES ($1, 0, $2, 0, 1, $3, $3, 1, $4)
		`, network.networkId, int16(sidecarmodel.ComputeAccountStateSuspended), stateTime, stateTime.Add(29*planEndTestDay))
		start := network.states()
		connect.AssertEqual(t, network.planEndDue() == nil, true)
		world.start()
		world.runDue()
		for range 3 {
			world.clock.Advance(100 * planEndTestDay)
			world.runDue()
		}
		connect.AssertEqual(t, network.states(), start)
		connect.AssertEqual(t, len(world.shredRuns), 0)
	})
}

// A day that passed long ago, behind a brake, is told again before anything goes; a deletion that had begun goes on.
func TestPlanEndDeleteTellsAPassedDayAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newPlanEndWorld(t)
		network := world.planEnded("passed", 20*planEndTestDay, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		world.start()
		world.runDue()
		connect.AssertEqual(t, network.takenCount(), 0)
		var deleteTime time.Time
		var toldLeadDays int
		server.Db(world.ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(world.ctx, `
				SELECT delete_time, told_lead_days FROM network_plan_end_deletion WHERE network_id = $1
			`, network.networkId).Scan(&deleteTime, &toldLeadDays))
		})
		// the mails 7 days and 1 day before are owed again
		if now := world.clock.Now(); deleteTime.Before(now.Add(7*planEndTestDay)) || !deleteTime.Before(now.Add(8*planEndTestDay)) || toldLeadDays != 14 {
			t.Fatalf("the new day is %v, told %d days before", deleteTime, toldLeadDays)
		}
		world.clock.Advance(10 * planEndTestDay)
		world.runDue()
		connect.AssertEqual(t, network.takenCount(), 0)

		begun := world.planEnded("begun", 20*planEndTestDay, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		world.exec(`UPDATE network_plan_end_deletion SET start_time = delete_time WHERE network_id = $1`, begun.networkId)
		world.start()
		world.runDue()
		connect.AssertEqual(t, begun.takenCount(), 1)
	})
}

// A kill at any write of a repo or read of the config repo's place, before the store took it or after, leaves a network
// that the next worker brings to the same end: each repo gone once, the settings and the log kept.
func TestPlanEndDeleteSurvivesAKillAnywhere(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newPlanEndWorld(t)
		// runs what is due, a worker that dies replaced by the next
		runKilled := func() {
			t.Helper()
			for {
				ended := make(chan bool, 1)
				go func() {
					done := false
					defer func() { ended <- done }()
					world.host.Tasks.RunDue(world.ctx)
					done = true
				}()
				if <-ended {
					break
				}
				connect.AssertEqual(t, world.host.Tasks.ReclaimRunning(), 1)
			}
			connect.AssertEqual(t, world.runErrors, []error(nil))
		}
		for _, kill := range []struct {
			op     string
			result sidecartest.FaultResult
		}{
			{op: sidecartest.FaultOpPut, result: sidecartest.CrashBeforeApply},
			{op: sidecartest.FaultOpPut, result: sidecartest.CrashAfterApply},
			{op: sidecartest.FaultOpGet, result: sidecartest.CrashBeforeApply},
		} {
			for nth := 1; ; nth++ {
				if 32 < nth {
					t.Fatalf("%s: a run without end", kill.op)
				}
				network := world.planEnded("kill", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED)
				config := network.placeConfig()
				keyPrefix := sidecar.EvsRepoObjectKeyPrefix
				if kill.op == sidecartest.FaultOpGet {
					keyPrefix = sidecar.EvsPlaceKey(config)
				}
				if _, err := world.faults.Add(&sidecartest.FaultPlan{Op: kill.op, KeyPrefix: keyPrefix, Nth: nth, Result: kill.result}); err != nil {
					t.Fatal(err)
				}
				world.start()
				runKilled()
				world.clock.Advance(20 * time.Second)
				runKilled()
				world.clock.Advance(10 * time.Minute)
				runKilled()
				world.clock.AdvanceTo(world.chain("").RunAt)
				runKilled()
				unfired := len(world.faults.Unfired())
				world.faults.Clear()
				network.assertPlanEndDeleted(0)
				for _, repoId := range network.repoIds {
					network.assertMovedUnderItsDeletion(repoId)
				}
				object, _ := world.repoObject(config)
				connect.AssertEqual(t, object.GetState(), protocol.EvsRepoState_EVS_REPO_ACTIVE)
				if unfired != 0 {
					// past the last one
					break
				}
			}
		}
	})
}

// The transaction that ends a deletion belongs to one count of days at one head: a run that comes again, or late from a
// round before, writes nothing.
func TestPlanEndDeleteEndsOneRoundOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newPlanEndWorld(t)
		network := world.planEnded("round", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		id, now := network.networkId, world.clock.Now()
		old := network.planEndDue()
		if old == nil || old.DeletionId == model.DowngradeGraceDeletionId(id, *network.unpaidTime) || old.DeletionId == model.PlanEndDeletionId(id, network.unpaidTime.Add(time.Microsecond)) {
			t.Fatalf("different deletions shared an id: %v", old)
		}
		// paid and fallen again since
		laterTime := network.unpaidTime.Add(time.Hour)
		world.exec(`UPDATE network_plan_end SET unpaid_time = $2 WHERE network_id = $1`, id, laterTime)
		world.exec(`UPDATE network_plan_end_deletion SET unpaid_time = $2 WHERE network_id = $1`, id, laterTime)
		current := network.planEndDue()
		if current == nil || old.SamePlanEndDelete(current) {
			t.Fatalf("the round was not replaced: %v", current)
		}
		finished, err := model.FinishPlanEndDelete(world.ctx, old, 0, now, nil)
		connect.AssertEqual(t, !finished && err == nil, true)
		if again := network.planEndDue(); !current.SamePlanEndDelete(again) {
			t.Fatalf("a late end of the round before ended this one: %v", again)
		}
		for _, want := range []bool{true, false} {
			finished, err := model.FinishPlanEndDelete(world.ctx, current, 7, now, nil)
			connect.AssertEqual(t, finished == want && err == nil, true)
		}
		_, _, storedByteCount := network.planEndRow()
		connect.AssertEqual(t, storedByteCount, int64(7))
	})
}

// With both kinds due, a grace's network goes first. The other one keeps its log, and neither takes the slot from the
// other.
func TestPlanEndDeleteSharesTheGraceSlot(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newPlanEndWorld(t)
		world.settings = DefaultDowngradeGraceDeleteSettings()
		world.settings.DuePageCount = 1
		networks := []*testGraceNetwork{
			world.planEnded("first", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE),
			world.planEnded("second", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE),
		}
		other := world.network("grace", 2*time.Hour, protocol.EvsRepoState_EVS_REPO_MOVED, protocol.EvsRepoState_EVS_REPO_SHREDDING)
		world.start()
		world.runDue()
		// its people deleted the second repo, whose own shred runs only now
		object, _ := world.repoObject(other.repoIds[1])
		if err := QueueRepoShred(world.ctx, world.host.Tasks, other.repoIds[1], sidecar.Id(object.GetDeletionId()), world.clock.Now()); err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, other.head() != nil, true)
		connect.AssertEqual(t, networks[0].takenCount()+networks[1].takenCount(), 0)
		world.settle()
		connect.AssertEqual(t, other.head() == nil, true)
		connect.AssertEqual(t, other.states()[1], protocol.EvsRepoState_EVS_REPO_SHREDDED)
		connect.AssertEqual(t, networks[0].takenCount()+networks[1].takenCount(), 1)
		world.settle()
		world.settle()
		for _, network := range networks {
			network.assertPlanEndDeleted(0)
		}
		world.assertArgsFixedPerOnceKey()
	})
}

// The repos with settings beside the config repo stay as they are and count as what the network stores from then on, since
// its log takes no second one of them. Nothing goes while one of them moves, and one that its people deleted, or that moved
// away before, holds nothing up.
func TestPlanEndDeleteKeepsTheReposWithSettings(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newPlanEndWorld(t)
		create := func(directory protocol.EvsRepoState) (network *testGraceNetwork, keptIds []sidecar.Id) {
			network = world.planEnded("settings", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
			// the directory is from when it was a Team, which alone makes one (§8.8)
			network.log.wasTeam = true
			for _, repo := range []struct {
				kind  protocol.RepoKind
				state protocol.EvsRepoState
			}{
				{kind: protocol.RepoKind_REPO_KIND_RECORD, state: protocol.EvsRepoState_EVS_REPO_ACTIVE},
				{kind: protocol.RepoKind_REPO_KIND_MAILCFG, state: protocol.EvsRepoState_EVS_REPO_ACTIVE},
				{kind: protocol.RepoKind_REPO_KIND_DIRECTORY, state: directory},
			} {
				repoId := network.log.placedRepoOf(world.host.Blobs, repo.kind, repo.state, world.clock.Now().Add(-time.Hour))
				if model.PlanEndContentKind(repo.kind) {
					network.repoIds = append(network.repoIds, repoId)
				} else {
					keptIds = append(keptIds, repoId)
				}
			}
			version := network.log.tip.GetVersion()
			if _, err := model.AdvanceNetworkAclHead(world.ctx, network.networkId, version, network.log.chainAt(version), false); err != nil {
				t.Fatal(err)
			}
			return
		}

		network, keptIds := create(protocol.EvsRepoState_EVS_REPO_ACTIVE)
		named, err := model.ReadNetworkPlanEndRepos(world.ctx, world.deps().Sequencer, network.networkId, network.head())
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, len(named.Content), 2)
		connect.AssertEqual(t, len(named.Kept), 2)
		remaining := int64(0)
		packKeys, etags := []string{}, []string{}
		for index, repoId := range append(keptIds, network.placeConfig()) {
			body := bytes.Repeat([]byte{1}, 100+index)
			remaining += int64(len(body))
			packKeys = append(packKeys, world.putPack(repoId, body))
			_, etag := world.repoObject(repoId)
			etags = append(etags, etag)
		}
		for _, repoId := range network.repoIds {
			world.putPack(repoId, []byte("content"))
		}
		deps := &NetworkContentDeps{Host: world.host.ServiceHost(), Evs: evsservice.DefaultEvsSettings(), Sequencer: world.deps().Sequencer}
		byteCount, err := NetworkContentBytes(world.ctx, deps, network.networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, byteCount, int64(2*len("content")))

		// the settings of the mail move: nothing goes until they stand here again
		world.setRepoState(keptIds[0], protocol.EvsRepoState_EVS_REPO_MOVING)
		world.start()
		world.runDue()
		world.nextLook()
		startTime, _, _ := network.planEndRow()
		connect.AssertEqual(t, network.takenCount() == 0 && startTime == nil, true)
		world.setRepoState(keptIds[0], protocol.EvsRepoState_EVS_REPO_ACTIVE)
		_, etags[0] = world.repoObject(keptIds[0])

		world.start()
		world.runDue()
		connect.AssertEqual(t, network.takenCount(), 2)
		world.settle()
		network.assertPlanEndDeleted(remaining)
		segments, err := world.host.Blobs.SegmentCluster()
		if err != nil {
			t.Fatal(err)
		}
		for index, repoId := range append(keptIds, network.configRepoId()) {
			object, etag := world.repoObject(repoId)
			if _, err := segments.Head(world.ctx, packKeys[index]); err != nil || etag != etags[index] || object.GetState() != protocol.EvsRepoState_EVS_REPO_ACTIVE {
				t.Fatalf("a repo that stays is %s, its pack: %v", object.GetState(), err)
			}
			connect.AssertEqual(t, world.shredRuns[repoId], 0)
		}

		for _, state := range []protocol.EvsRepoState{protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_MOVED} {
			network, _ := create(state)
			network.placeConfig()
			world.start()
			world.runDue()
			connect.AssertEqual(t, network.takenCount(), 2)
			world.settle()
			network.assertPlanEndDeleted(0)
		}
	})
}

// A config repo whose create never wrote it holds no bytes, so its network's deletion ends. One on a cluster that does
// not answer lets nothing of its network go, and one that does not count leaves the deletion open until it does. No
// other network waits for either, and no run fails.
func TestPlanEndDeleteWaitsForNoOtherConfigRepo(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newPlanEndWorld(t)
		ended := func(label string) *testGraceNetwork {
			return world.planEnded(label, time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE)
		}
		unwritten, unread, uncounted, later := ended("unwritten"), ended("unread"), ended("uncounted"), ended("later")
		unwritten.placeConfigAlone(world.first.ClusterId())
		unread.placeConfigAlone("synthetic-unknown-cluster")
		later.placeConfig()
		body := []byte("synthetic settings")
		packKey := world.putPack(uncounted.placeConfig(), body)
		if _, err := world.faults.Add(&sidecartest.FaultPlan{
			Op: sidecartest.FaultOpList, KeyPrefix: packKey[:strings.LastIndexByte(packKey, '/')+1], Result: sidecartest.FailBeforeApply, Repeat: -1,
		}); err != nil {
			t.Fatal(err)
		}

		world.start()
		world.runDue()
		// one network's shreds hold the cluster at a time
		for range 4 {
			world.settle()
		}
		unwritten.assertPlanEndDeleted(0)
		later.assertPlanEndDeleted(0)
		startTime, deletedTime, storedByteCount := unread.planEndRow()
		connect.AssertEqual(t, unread.takenCount() == 0 && startTime == nil && deletedTime == nil && storedByteCount == 8192, true)
		startTime, deletedTime, storedByteCount = uncounted.planEndRow()
		connect.AssertEqual(t, uncounted.takenCount() == 1 && startTime != nil && deletedTime == nil && storedByteCount == 8192, true)
		connect.AssertEqual(t, world.chain("").RunAt.Equal(world.clock.Now().Add(DefaultDowngradeGraceDeleteSettings().IdleInterval)), true)

		world.faults.Clear()
		world.nextLook()
		uncounted.assertPlanEndDeleted(int64(len(body)))
	})
}

// A preservation hold keeps the bytes once the keys are gone, and nothing of the log is queued for deletion.
func TestPlanEndDeletePreservesHeldContent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newPlanEndWorld(t)
		network := world.planEnded("held", time.Hour, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_DELETED)
		ctx := world.ctx
		id := sidecar.Id(network.networkId)
		record := &sidecar.HoldRecord{
			NetworkId: id, CaseId: sidecar.NewId(), Kind: sidecar.HoldKindPreserve2703f,
			Scope: sidecar.HoldScopeNetwork(), PlaceTime: world.clock.Now().Add(-24 * time.Hour),
			ExpireTime: world.clock.Now().Add(30 * 24 * time.Hour),
		}
		holdBytes, err := sidecar.EncodeHoldRecord(record)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.first.PutIfNoneMatch(ctx, sidecar.HoldObjectKey(id, record.CaseId), holdBytes, nil); err != nil {
			t.Fatal(err)
		}
		repoId := network.repoIds[0]
		slot := "slot/" + sidecar.EvsKeyId(repoId) + "/0"
		parcel := evsservice.ParcelKey(repoId, sidecar.NewId())
		for _, key := range []string{slot, parcel} {
			if _, err := world.first.PutIfNoneMatch(ctx, key, []byte("synthetic"), nil); err != nil {
				t.Fatal(err)
			}
		}
		world.start()
		world.runDue()
		world.clock.Advance(20 * time.Second)
		world.runDue()
		world.nextLook()
		if _, err := world.first.Head(ctx, parcel); err != nil {
			t.Fatal(err)
		}
		if _, err := world.first.Head(ctx, slot); !errors.Is(err, sidecar.ErrBlobNotFound) {
			t.Fatalf("missing proof of key removal %v", err)
		}
		connect.AssertEqual(t, network.states()[0], protocol.EvsRepoState_EVS_REPO_SHREDDING)
		connect.AssertEqual(t, network.head() != nil && network.objectsPending() == nil, true)
	})
}

// The mail's size counts what goes and never the settings that stay, nothing that is gone already, and a log that stands
// anywhere but at its head counts nothing at all.
func TestNetworkContentBytesCountsWhatGoes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newPlanEndWorld(t)
		network := world.hosted("content", protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_ACTIVE, protocol.EvsRepoState_EVS_REPO_SHREDDED, protocol.EvsRepoState_EVS_REPO_MOVED)
		deps := &NetworkContentDeps{Host: world.host.ServiceHost(), Evs: evsservice.DefaultEvsSettings(), Sequencer: world.deps().Sequencer}
		world.putPack(network.placeConfig(), []byte("settings"))
		for _, repoId := range network.repoIds {
			world.putPack(repoId, []byte("content"))
		}
		byteCount, err := NetworkContentBytes(world.ctx, deps, network.networkId)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, byteCount, int64(2*len("content")))

		world.exec(`UPDATE network_acl_head SET version = version + 1 WHERE network_id = $1`, network.networkId)
		if byteCount, err := NetworkContentBytes(world.ctx, deps, network.networkId); err == nil {
			t.Fatalf("a log off its head counted %d bytes", byteCount)
		}
	})
}
