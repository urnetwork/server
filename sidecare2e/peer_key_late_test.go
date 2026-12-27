//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A device calls a peer whose key the server doesn't hold yet, and still verifies the peer within that call.

package sidecare2e

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A device that calls a peer before server holds the peer's key, as a desk calls an enclave that is still joining, gets a
// contract that carries none, and still verifies the peer within that call once server holds the key.
func TestSidecarVerifiesAPeerWhoseKeyCameLate(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "latekey", 2, nil)
		if err != nil {
			world.FailProgress(t, "the two enrolled devices", err, nil)
		}
		caller, peer := network.Clients[0].Sidecar(), network.Clients[1].Sidecar()
		callerId, peerId := caller.Identity().ClientId, peer.Identity().ClientId
		rpc := &net6Rpc{dispatcher: make(chan *sidecar.Subprotocol, 1)}
		remove, err := caller.AddComponent(rpc)
		if err != nil {
			t.Fatal(err)
		}
		defer remove()
		var link *sidecar.Subprotocol
		select {
		case link = <-rpc.dispatcher:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if count := peerContractCount(ctx, callerId, peerId); count != 0 {
			t.Fatalf("the devices held %d contracts before the first call", count)
		}

		publicKey, err := model.GetClientPublicKey(ctx, server.Id(peerId))
		if err != nil || len(publicKey) == 0 {
			t.Fatalf("server holds no key for the peer: %v", err)
		}
		model.SetClientPublicKey(ctx, server.Id(peerId), nil)
		called := make(chan error, 1)
		go func() {
			called <- link.EnsureHello(ctx, peerId)
		}()
		look := time.NewTicker(20 * time.Millisecond)
		defer look.Stop()
		for peerContractCount(ctx, callerId, peerId) == 0 {
			select {
			case <-look.C:
			case err := <-called:
				t.Fatalf("the call ended with no contract to the peer: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		if _, met := link.PeerIdentity(peerId); met {
			t.Fatal("the device verified a peer whose key server does not hold")
		}
		model.SetClientPublicKey(ctx, server.Id(peerId), publicKey)

		if err := <-called; err != nil {
			t.Fatalf("a call that began before the peer's key arrived: %v%s", err, loggedOfPeer(world.T3(), network.Clients[0].T3Sidecar, peerId))
		}
		if met, ok := link.PeerIdentity(peerId); !ok || met.SidecarId != peer.Identity().SidecarId {
			t.Fatalf("the call verified %+v", met)
		}
	})
}

// How many contracts the controller signed from one client to another.
func peerContractCount(ctx context.Context, sourceId, destinationId sidecar.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT count(*) FROM transfer_contract WHERE source_id = $1 AND destination_id = $2`,
			server.Id(sourceId), server.Id(destinationId))
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&count))
			}
		})
	})
	return count
}
