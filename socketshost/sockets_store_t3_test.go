// T3 for evs/store on server's host (D-SOCK-17, §9.8; storage-sockets-server): holders register evs/store with their
// mark and store_genesis on the real Redis store, and a Find naming a holder is one script, the group's pick, which
// takes the named holder's lease alone by its sidecar, with no backup, whatever the draws; a holder with no lease
// finds no listener.

package socketshost

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"maps"
	"net/http"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// A store Genesis hash of caller's own.
func t3StoreGenesis(caller *t3Sidecar) []byte {
	return bytes.Repeat(caller.clientId.Bytes()[:1], 32)
}

// caller's evs/store registration, marked mark, with storeGenesis under a claim its identity key signs.
func (self *t3World) storeRegistration(caller *t3Sidecar, mark string, storeGenesis []byte) *sidecar.SocketRegistration {
	self.t.Helper()
	listenId := connect.NewId()
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.SocketRegistrationClaim{
		NetworkId:    self.networkId.Bytes(),
		Name:         sidecar.SocketStoreName,
		ListenId:     listenId.Bytes(),
		Protocol:     sidecar.SocketStoreProtocol,
		AppMode:      mark,
		StoreGenesis: storeGenesis,
	})
	if err != nil {
		self.t.Fatal(err)
	}
	claim, err := proto.MarshalOptions{Deterministic: true}.Marshal(&bridge.Signed{
		Body:      body,
		Signature: ed25519.Sign(caller.device.Key, bridge.SignedBytes(sidecar.SocketRegistrationPurpose, bridge.SignedType_SIGNED_SOCKET_REGISTRATION, body)),
		Type:      uint32(bridge.SignedType_SIGNED_SOCKET_REGISTRATION),
	})
	if err != nil {
		self.t.Fatal(err)
	}
	return &sidecar.SocketRegistration{
		Name:         sidecar.SocketStoreName,
		ListenId:     &listenId,
		Protocol:     sidecar.SocketStoreProtocol,
		Version:      sidecar.SocketStoreProtocolVersion,
		AppMode:      mark,
		MaxStreams:   1024,
		Serving:      true,
		StoreGenesis: storeGenesis,
		Claim:        claim,
	}
}

// The sidecar id a caller's token names.
func (self *t3Sidecar) sidecarId() connect.Id {
	return connect.Id(self.device.SidecarId)
}

// One evs/store Find by caller naming holder: the answer.
func (self *t3World) storeFind(caller *t3Sidecar, holder connect.Id) *sidecar.SocketFindResult {
	self.t.Helper()
	networkId := self.networkId
	recorder := hostTestServe(self.host, http.MethodPost, "/socket/find", caller.token, &sidecar.SocketFindArgs{
		Name: sidecar.SocketStoreName, NetworkId: &networkId, Holder: &holder,
	}, "")
	result := &sidecar.SocketFindResult{}
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), result) != nil {
		self.t.Fatalf("an evs/store Find answered %d", recorder.Code)
	}
	return result
}

// What ran between two of the scripts' counts.
func t3ScriptsRan(before map[string]int, after map[string]int) map[string]int {
	ran := map[string]int{}
	for name, count := range after {
		if delta := count - before[name]; 0 < delta {
			ran[name] = delta
		}
	}
	return ran
}

// §22.5 for evs/store: a Find naming a holder is one script on its group, and takes that holder alone, with no backup.
func TestT3StoreFindIsOneScript(t *testing.T) {
	env := server.DefaultTestEnv()
	env.Run(t, func(t testing.TB) {
		world := newT3World(t)
		world.registerOk(world.listener, 1, world.storeRegistration(world.listener, sidecar.SocketStoreAppModeNetwork, t3StoreGenesis(world.listener)))
		world.registerOk(world.dialer, 1, world.storeRegistration(world.dialer, sidecar.SocketStoreAppModeIsland, t3StoreGenesis(world.dialer)))
		for _, holder := range []*t3Sidecar{world.listener, world.dialer} {
			for range 6 {
				before := world.scripts.seen()
				result := world.storeFind(world.dialer, holder.sidecarId())
				ran := t3ScriptsRan(before, world.scripts.seen())
				if !maps.Equal(ran, map[string]int{"pick": 1}) {
					t.Fatalf("an evs/store Find ran %v", ran)
				}
				if result.Error != nil || result.Primary == nil || result.Backup != nil {
					t.Fatalf("a named holder's Find: %+v %+v", result, result.Error)
				}
				ticket, err := sidecar.VerifySocketTicket(result.Primary.Ticket, t3TicketKeys(t, world), uint64(world.world.clock.Now().UnixMilli()))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(ticket.GetListenerClientId(), holder.clientId.Bytes()) || ticket.GetName() != sidecar.SocketStoreName {
					t.Fatal("the ticket names another holder")
				}
			}
		}
		if result := world.storeFind(world.dialer, connect.NewId()); result.Error == nil || result.Error.Code != sidecar.SocketErrorCodeNoListener {
			t.Fatalf("an unregistered holder's Find: %+v", result)
		}
	})
}

// The keys GET /socket/keys serves.
func t3TicketKeys(t testing.TB, world *t3World) []*sidecar.SocketTicketKey {
	t.Helper()
	verifyKeys := &sidecar.SocketKeysResult{}
	if recorder := hostTestServe(world.host, http.MethodGet, "/socket/keys", "", nil, ""); json.Unmarshal(recorder.Body.Bytes(), verifyKeys) != nil {
		t.Fatal("GET /socket/keys answered no keys")
	}
	return verifyKeys.Keys
}
