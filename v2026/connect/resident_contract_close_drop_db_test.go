// A contract the resident's own client closes over in-band control stops the
// pair at the next packet, through the real controller, model and Redis.
package connect

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	clientconnect "github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The pair's last contract closes on this process while its 30 s allowance is
// fresh: the next packet re-reads the lease and is refused.
func TestResidentControlCloseStopsNextPacket(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		exchange := newResidentConstructionExchange(ctx)
		defer exchange.Close()
		exchange.residentProfileForTest = func(context.Context, server.Id) (server.Id, bool, model.NetworkPeerCategory, *model.NetworkPeer, bool) {
			return server.Id{}, false, model.NetworkPeerCategory(0), nil, false
		}
		sourceNetworkId, source := server.NewId(), server.NewId()
		destinationNetworkId, destination := server.NewId(), server.NewId()
		model.Testing_CreateDevice(ctx, sourceNetworkId, server.NewId(), source, "", "")
		model.Testing_CreateDevice(ctx, destinationNetworkId, server.NewId(), destination, "", "")
		// the real create publishes the pair's member in Redis
		contractId, err := model.CreateContractNoEscrow(ctx, sourceNetworkId, source, destinationNetworkId, destination, model.ByteCount(1024))
		if err != nil {
			t.Fatal(err)
		}

		resident := NewResident(ctx, exchange, source, server.NewId(), server.NewId())
		defer func() {
			if err := resident.CloseAndWait(ctx); err != nil {
				t.Error(err)
			}
		}()
		func() {
			exchange.stateLock.Lock()
			defer exchange.stateLock.Unlock()
			exchange.residents[source] = resident
		}()
		var reads atomic.Int32
		read := resident.residentContractManager.readContract
		resident.residentContractManager.readContract = func(ctx context.Context, source, destination server.Id) residentContractAllowance {
			reads.Add(1)
			return read(ctx, source, destination)
		}
		if !resident.residentContractManager.HasActiveContract(source, destination) ||
			!resident.residentContractManager.HasActiveContract(source, destination) || reads.Load() != 1 {
			t.Fatal("the open pair was not admitted from one lease read")
		}

		frame := clientconnect.RequireToFrameWithDefaultProtocolVersion(&protocol.CloseContract{
			ContractId: contractId.Bytes(), AckedByteCount: 0,
		})
		defer clientconnect.MessagePoolReturn(frame.MessageBytes)
		if err := resident.residentController.HandleControlFrames([]*protocol.Frame{frame}); err != nil {
			t.Fatal(err)
		}
		if resident.residentContractManager.HasActiveContract(source, destination) {
			t.Fatal("the next packet after the client's close forwarded on the cached allowance")
		}
		if got := reads.Load(); got != 2 {
			t.Fatalf("lease reads=%d, want the next packet to re-read at once", got)
		}
	})
}
