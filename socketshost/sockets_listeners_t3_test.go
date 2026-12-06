// FS-149's T3 half (§9.6's listeners list; D-SOCK-21, D-SOCK-22; owner decision 816's answer 23): POST
// /socket/listeners on server's host over the real Redis store's ListListenerPage. Every page is held to its oracle
// twin, the network's live registrations as the store's ListListeners reads them; a blinded name lists by the token
// path alone, evs/store by its plaintext name with each lease's mark and store_genesis; a lease lapsed or unlistened
// leaves the list; another network's caller sees nothing of N's; a ur/ name is refused; and after a Redis failover
// (the test Redis emptied, as sockets_redis_loss_test.go stands for one) a name lists nothing it no longer holds and,
// within one interval of heartbeats, every live listener again. Time moves on the Net's clock; nothing sleeps.

package socketshost

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// Every page of one list by caller, from the first: its entries, or the refusal's code; a non-200 answer is its code.
func (self *t3World) listenersAll(token string, args *sidecar.SocketListenersArgs) ([]*sidecar.SocketListenersEntry, sidecar.SocketErrorCode, int) {
	self.t.Helper()
	entries := []*sidecar.SocketListenersEntry{}
	cursor := ""
	for pageCount := 0; ; pageCount += 1 {
		if 1000 < pageCount {
			self.t.Fatal("the list never ended")
		}
		page := *args
		page.Cursor = cursor
		recorder := hostTestServe(self.host, http.MethodPost, "/socket/listeners", token, &page, "")
		if recorder.Code != http.StatusOK {
			return nil, "", recorder.Code
		}
		result := &sidecar.SocketListenersResult{}
		if err := json.Unmarshal(recorder.Body.Bytes(), result); err != nil {
			self.t.Fatal(err)
		}
		if result.Error != nil {
			return nil, result.Error.Code, http.StatusOK
		}
		entries = append(entries, result.Listeners...)
		if result.Cursor == "" {
			return entries, "", http.StatusOK
		}
		cursor = result.Cursor
	}
}

// The oracle twin: the list equals the group's live registrations as the store holds them, each field the list
// shows, and nothing that only routes.
func (self *t3World) checkListenersOracle(entries []*sidecar.SocketListenersEntry, nameKey []byte) {
	self.t.Helper()
	oracle, err := self.store.ListListeners(self.ctx, self.networkId, nameKey)
	if err != nil {
		self.t.Fatal(err)
	}
	if len(entries) != len(oracle) {
		self.t.Fatalf("%d listed for %d live leases", len(entries), len(oracle))
	}
	byClient := map[connect.Id]*sidecar.SocketListenersEntry{}
	for _, entry := range entries {
		if entry.ListenerClientId == nil || byClient[*entry.ListenerClientId] != nil {
			self.t.Fatal("an entry with no client id, or one twice")
		}
		byClient[*entry.ListenerClientId] = entry
	}
	for _, listener := range oracle {
		entry := byClient[listener.Candidate.ListenerClientId]
		registration := listener.Registration
		if entry == nil || entry.SidecarId == nil || listener.SidecarId == nil || *entry.SidecarId != *listener.SidecarId ||
			entry.ListenId == nil || *entry.ListenId != *registration.ListenId || entry.Protocol != registration.Protocol ||
			entry.Version != registration.Version || entry.AppMode != registration.AppMode ||
			!bytes.Equal(entry.StoreGenesis, registration.StoreGenesis) || entry.Serving != registration.Serving ||
			entry.Draining != registration.Draining || !bytes.Equal(entry.Claim, registration.Claim) ||
			!slices.Equal(entry.Alpn, registration.Alpn) {
			self.t.Fatalf("an entry differs from its lease: %+v", entry)
		}
	}
}

// The client ids an answer lists.
func t3ListedClients(entries []*sidecar.SocketListenersEntry) []connect.Id {
	clientIds := []connect.Id{}
	for _, entry := range entries {
		clientIds = append(clientIds, *entry.ListenerClientId)
	}
	slices.SortFunc(clientIds, connect.Id.Cmp)
	return clientIds
}

// Both callers' client ids, sorted.
func (self *t3World) bothClients() []connect.Id {
	clientIds := []connect.Id{self.listener.clientId, self.dialer.clientId}
	slices.SortFunc(clientIds, connect.Id.Cmp)
	return clientIds
}

func TestT3ListenersListsLiveLeasesByTheirOracle(t *testing.T) {
	env := server.DefaultTestEnv()
	env.Run(t, func(t testing.TB) {
		world := newT3World(t)
		nameToken, err := world.keys.TokenPath("app/db")
		if err != nil {
			t.Fatal(err)
		}
		for _, caller := range []*t3Sidecar{world.listener, world.dialer} {
			mark := sidecar.SocketStoreAppModeIsland
			if caller == world.listener {
				mark = sidecar.SocketStoreAppModeNetwork
			}
			world.registerOk(caller, 1, world.registration(caller, "app/db"), world.storeRegistration(caller, mark, t3StoreGenesis(caller)))
		}

		blinded := &sidecar.SocketListenersArgs{NameToken: nameToken}
		store := &sidecar.SocketListenersArgs{Name: sidecar.SocketStoreName}
		for _, args := range []*sidecar.SocketListenersArgs{blinded, store} {
			entries, code, status := world.listenersAll(world.dialer.token, args)
			if status != http.StatusOK || code != "" {
				t.Fatalf("a list answered %d %s", status, code)
			}
			if !slices.Equal(t3ListedClients(entries), world.bothClients()) {
				t.Fatal("the list is not the network's two listeners")
			}
			nameKey := nameToken
			if args == store {
				nameKey = []byte(sidecar.SocketStoreName)
			}
			world.checkListenersOracle(entries, nameKey)
		}
		entries, _, _ := world.listenersAll(world.dialer.token, store)
		for _, entry := range entries {
			want := sidecar.SocketStoreAppModeIsland
			caller := world.dialer
			if *entry.ListenerClientId == world.listener.clientId {
				want, caller = sidecar.SocketStoreAppModeNetwork, world.listener
			}
			if entry.AppMode != want || !bytes.Equal(entry.StoreGenesis, t3StoreGenesis(caller)) || *entry.SidecarId != caller.sidecarId() {
				t.Fatalf("an evs/store entry: %+v", entry)
			}
		}

		// another network's caller lists nothing of N's
		otherToken, _ := world.world.sidecarToken(connect.NewId())
		if entries, _, _ := world.listenersAll(otherToken, store); 0 < len(entries) {
			t.Fatal("another network's caller listed N's holders")
		}
		// a ur/ name is another network's, refused
		if _, _, status := world.listenersAll(world.dialer.token, &sidecar.SocketListenersArgs{Name: "ur/x"}); status != http.StatusBadRequest {
			t.Fatalf("a ur/ name answered %d", status)
		}

		// an unlisten leaves at once
		world.registerOk(world.dialer, 2)
		entries, _, _ = world.listenersAll(world.listener.token, blinded)
		if !slices.Equal(t3ListedClients(entries), []connect.Id{world.listener.clientId}) {
			t.Fatal("an unlistened lease still listed")
		}
		world.checkListenersOracle(entries, nameToken)
		// a killed listener leaves once its lease lapses
		world.world.clock.Advance(46 * time.Second)
		for _, args := range []*sidecar.SocketListenersArgs{blinded, store} {
			if entries, _, _ := world.listenersAll(world.listener.token, args); len(entries) != 0 {
				t.Fatalf("%d listed past their leases", len(entries))
			}
		}
	})
}

// After a Redis failover the list shows nothing the store lost, and once each listener's next heartbeat lands, within
// one interval, every live listener again, as its oracle twin reads them.
func TestT3ListenersAfterARedisFailover(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		world := newT3World(t)
		pages := map[*t3Sidecar][]*sidecar.SocketRegistration{}
		for _, caller := range []*t3Sidecar{world.listener, world.dialer} {
			pages[caller] = []*sidecar.SocketRegistration{world.storeRegistration(caller, sidecar.SocketStoreAppModeIsland, t3StoreGenesis(caller))}
			world.registerOk(caller, 1, pages[caller]...)
		}
		store := &sidecar.SocketListenersArgs{Name: sidecar.SocketStoreName}
		if entries, _, _ := world.listenersAll(world.listener.token, store); len(entries) != 2 {
			t.Fatalf("%d listed before the failover", len(entries))
		}

		t3EmptyRedis(t, world)
		if entries, code, status := world.listenersAll(world.listener.token, store); status != http.StatusOK || code != "" || len(entries) != 0 {
			t.Fatalf("after the failover: %d listed, %d %s", len(entries), status, code)
		}

		world.world.clock.Advance(15 * time.Second)
		world.registerOk(world.listener, 2, pages[world.listener]...)
		entries, _, _ := world.listenersAll(world.dialer.token, store)
		if !slices.Equal(t3ListedClients(entries), []connect.Id{world.listener.clientId}) {
			t.Fatal("one heartbeat in, the list is not its one listener")
		}
		world.registerOk(world.dialer, 2, pages[world.dialer]...)
		entries, _, _ = world.listenersAll(world.dialer.token, store)
		if !slices.Equal(t3ListedClients(entries), world.bothClients()) {
			t.Fatal("within one interval the list lacks a live listener")
		}
		world.checkListenersOracle(entries, []byte(sidecar.SocketStoreName))
	})
}
