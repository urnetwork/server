//go:build sidecar_pending

package sidecarrestore

// What a half written log leaves on our servers once its move ended (deleted_network_storage.go's arrival stage): it
// goes, and only then does the move's row let another log come. A log that is being written, that is ours, or whose move
// ended with nothing written stays whatever a request says, and so does one that the move never wrote.

import (
	"crypto/sha256"
	"io"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The digest of the Genesis of the network's log on the first cluster.
func (self *testDeletedWorld) genesisSha256(networkId server.Id) [sha256.Size]byte {
	self.t.Helper()
	genesis, err := self.first.Get(self.ctx, sidecar.ConfigEntryKey(sidecar.Id(networkId), 0))
	if err != nil {
		self.t.Fatal(err)
	}
	defer genesis.Body.Close()
	signedGenesis, err := io.ReadAll(genesis.Body)
	if err != nil {
		self.t.Fatal(err)
	}
	return sha256.Sum256(signedGenesis)
}

func TestDeletedNetworkStorageClearsOnlyAnEndedMovesLog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDeletedWorld(t, t.Context())
		other := self.account("other")
		untouched := other.snapshot()

		networkId, ownerId, moveId := server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(self.ctx, networkId, "arrival"+networkId.String()[:8], ownerId)
		log := newTestLogWorld(t, self.ctx, self.first, networkId, ownerId)
		arrival := &model.NetworkLogArrival{NetworkId: networkId, MoveId: moveId, State: model.NetworkLogArrivalEnded, Tip: log.tip, StateTime: self.clock.Now()}
		put := func(state model.NetworkLogArrivalState, written bool) {
			var version *int64
			var chain []byte
			if written {
				count := int64(log.tip.GetVersion())
				version, chain = &count, log.tip.GetChain()
			}
			genesisSha256 := self.genesisSha256(networkId)
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(self.ctx, `
					INSERT INTO network_log_arrival (network_id, move_id, state, sidecar_id, genesis_sha256, version, chain, state_time)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
					ON CONFLICT (network_id) DO UPDATE SET state = EXCLUDED.state, genesis_sha256 = EXCLUDED.genesis_sha256, version = EXCLUDED.version, chain = EXCLUDED.chain
				`, networkId, moveId, int16(state), server.NewId(), genesisSha256[:], version, chain, arrival.StateTime))
			})
		}
		tip := func() uint64 {
			t.Helper()
			pin, err := self.storageDeps().Sequencer.Tip(self.ctx, networkId)
			if err != nil {
				t.Fatal(err)
			}
			return pin.GetVersion()
		}
		request := model.NetworkLogArrivalClearRequest(arrival)
		run := func() {
			t.Helper()
			connect.AssertEqual(t, self.host.Tasks.Schedule(self.ctx, request), nil)
			self.clock.AdvanceTo(request.RunAt.Add(time.Second))
			self.run()
		}

		for _, state := range []model.NetworkLogArrivalState{model.NetworkLogArrivalReserved, model.NetworkLogArrivalWriting, model.NetworkLogArrivalAdopted} {
			put(state, true)
			run()
			connect.AssertEqual(t, tip(), log.tip.GetVersion())
		}
		put(model.NetworkLogArrivalEnded, false)
		run()
		connect.AssertEqual(t, tip(), log.tip.GetVersion())

		put(model.NetworkLogArrivalEnded, true)
		run()
		connect.AssertEqual(t, tip(), uint64(0))
		after, err := model.GetNetworkLogArrival(self.ctx, networkId)
		if err != nil || after.State != model.NetworkLogArrivalEnded || after.MoveId != moveId || after.Clearing() {
			t.Errorf("the ended move after its log went: %+v %v", after, err)
		}
		if err := model.NetworkLogMoveStands(self.ctx, networkId); err != nil {
			t.Errorf("another log may not come: %v", err)
		}
		connect.AssertEqual(t, len(self.host.Tasks.Pending()), 0)

		// a run that died before it said so, and a new log since: the row alone still reads as before, and the next run
		// deletes nothing and sets the row right
		log = newTestLogWorld(t, self.ctx, self.first, networkId, ownerId)
		if _, err := model.AdvanceNetworkAclHead(self.ctx, networkId, log.tip.GetVersion(), log.tip.GetChain(), false); err != nil {
			t.Fatal(err)
		}
		put(model.NetworkLogArrivalEnded, true)
		run()
		connect.AssertEqual(t, tip(), log.tip.GetVersion())
		if after, err = model.GetNetworkLogArrival(self.ctx, networkId); err != nil || after.Clearing() {
			t.Errorf("the ended move beside a living log: %+v %v", after, err)
		}
		other.assertUnchanged(untouched)
	})
}

// Postgres came back from before our servers had the log, and nothing there says that they hold it: what lies in the
// store went on past the ended move's tip, or is another log. It is the network's only one, and stays.
func TestDeletedNetworkStorageKeepsALogThatTheEndedMoveNeverWrote(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDeletedWorld(t, t.Context())
		networkId, ownerId, moveId := server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(self.ctx, networkId, "arrival"+networkId.String()[:8], ownerId)
		log := newTestLogWorld(t, self.ctx, self.first, networkId, ownerId)
		moved := log.tip
		log.admit()
		own, another := self.genesisSha256(networkId), sha256.Sum256([]byte("another genesis"))
		for _, c := range []struct {
			what          string
			tip           *bridge.AuthPin
			genesisSha256 [sha256.Size]byte
		}{
			{"a log that went on", moved, own},
			{"another log", log.tip, another},
		} {
			arrival := &model.NetworkLogArrival{NetworkId: networkId, MoveId: moveId, State: model.NetworkLogArrivalEnded, Tip: c.tip, StateTime: self.clock.Now()}
			server.Tx(self.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(self.ctx, `
					INSERT INTO network_log_arrival (network_id, move_id, state, sidecar_id, genesis_sha256, version, chain, state_time)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
					ON CONFLICT (network_id) DO UPDATE SET genesis_sha256 = EXCLUDED.genesis_sha256, version = EXCLUDED.version, chain = EXCLUDED.chain
				`, networkId, moveId, int16(arrival.State), server.NewId(), c.genesisSha256[:], int64(c.tip.GetVersion()), c.tip.GetChain(), arrival.StateTime))
			})
			request := model.NetworkLogArrivalClearRequest(arrival)
			connect.AssertEqual(t, self.host.Tasks.Schedule(self.ctx, request), nil)
			self.clock.AdvanceTo(request.RunAt.Add(time.Second))
			self.run()
			pin, err := self.storageDeps().Sequencer.Tip(self.ctx, networkId)
			if err != nil || pin.GetVersion() != log.tip.GetVersion() {
				t.Errorf("%s: %+v %v", c.what, pin, err)
			}
			after, err := model.GetNetworkLogArrival(self.ctx, networkId)
			if err != nil || !after.Clearing() {
				t.Errorf("%s: its move's row %+v %v", c.what, after, err)
			}
			// it looks again, and lets no other log in meanwhile
			connect.AssertEqual(t, len(self.host.Tasks.Pending()), 1)
			if err := model.ClaimNetworkLogHosted(self.ctx, networkId); err == nil {
				t.Errorf("%s: another log may come over it", c.what)
			}
		}
	})
}
