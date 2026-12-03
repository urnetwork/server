package proxy

import (
	"bytes"
	"context"
	"errors"
	"net"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A strict device's traffic surface, as the device sees it: whether a new
// connection opens, whether an open one still reads and writes, and whether a
// WireGuard packet passes.
type testStrictSurface struct {
	device *ProxyDevice
	dials  int
	conn   *uniqueExitShareConn
}

func newTestStrictSurface(gate *uniqueExitGate, share *uniqueExitShare) *testStrictSurface {
	surface := &testStrictSurface{}
	surface.device = &ProxyDevice{
		ctx:             context.Background(),
		uniqueExitShare: share,
		uniqueExitGate:  gate,
		dialForTest: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			surface.dials += 1
			client, _ := net.Pipe()
			return client, nil
		},
	}
	surface.conn = &uniqueExitShareConn{Conn: &testCountingConn{}, ctx: context.Background(), share: share, gate: gate}
	return surface
}

// whether new connections open, open ones write, and packets pass
func (self *testStrictSurface) carries(t testing.TB) bool {
	conn, dialErr := self.device.DialContext(context.Background(), "tcp", "198.51.100.1:443")
	if conn != nil {
		conn.Close()
	}
	_, writeErr := self.conn.Write([]byte("x"))
	packet := self.device.policeUniqueExitPacket("client_to_destination", 1)
	if (dialErr == nil) != (writeErr == nil) || (dialErr == nil) != packet {
		t.Fatalf("the surface disagrees: dial %v, write %v, packet %v", dialErr, writeErr, packet)
	}
	if dialErr != nil && !errors.Is(dialErr, errUniqueExitGateClosed) {
		t.Fatalf("dial refused with %v, want the gate's refusal", dialErr)
	}
	return dialErr == nil
}

// The customer's ask, pinned: "keep the same IP for the whole session, and
// fail if that exit goes offline". A strict device carries nothing until its
// first confirm matches the pinned address; it closes the moment its exit is
// marked failing (offline here) or a confirm sees another address, so no
// request leaves through a different IP; while closed it confirms at every
// step, and the pinned address answering again reopens it. A device that is
// not strict has no gate and is never closed.
func TestStrictUniqueExitDeviceFailsClosedUntilItsPinnedAddressConfirms(t *testing.T) {
	defer model.Testing_SetUniqueExitKeySecret(bytes.Repeat([]byte{9}, 32))()
	ctx := context.Background()
	provider := server.NewId()
	device := newTestUniqueExitDevice(&provider, &model.ProxyExitForDevice{
		AssignmentId:     server.NewId(),
		ProviderClientId: provider,
		State:            "pending",
		ReplaceMode:      model.UniqueExitReplaceStrict,
	})
	gate := newUniqueExitGate()
	device.loop.gate = gate
	surface := newTestStrictSurface(gate, device.loop.share)

	// created closed: nothing leaves before the pinned address is confirmed
	connect.AssertEqual(t, surface.carries(t), false)
	connect.AssertEqual(t, surface.dials, 0)

	device.loop.step(ctx)
	connect.AssertEqual(t, len(device.source.confirms), 1)
	connect.AssertEqual(t, surface.carries(t), true)

	// the sweeper marks the exit offline: the gate closes at the next step,
	// before any confirm, and a failed echo keeps it closed
	device.source.exit.State = "active"
	device.source.exit.FailingReason = model.ProxyExitReasonOffline
	device.echoErr = errors.New("no route")
	device.loop.step(ctx)
	connect.AssertEqual(t, surface.carries(t), false)
	// closed, it confirms at every step without waiting out the interval
	confirmsBefore := len(device.source.confirms)
	device.echoErr = nil
	device.loop.step(ctx)
	connect.AssertEqual(t, len(device.source.confirms), confirmsBefore+1)
	// the provider is back with the pinned address: the confirm matches
	connect.AssertEqual(t, surface.carries(t), true)
	device.source.exit.FailingReason = ""

	// a confirm sees another address: closed, and stays closed while the
	// confirms keep seeing it
	device.clock.Advance(device.loop.settings.StrictConfirmInterval)
	device.source.outcome = model.ProxyExitConfirmChangedHeld
	device.loop.step(ctx)
	connect.AssertEqual(t, surface.carries(t), false)
	device.source.exit.State = "replacing"
	device.source.exit.FailingReason = model.ProxyExitReasonIpChanged
	device.source.outcome = model.ProxyExitConfirmStale
	device.loop.step(ctx)
	connect.AssertEqual(t, surface.carries(t), false)
	// the pinned address answers again and the model reactivates the exit
	device.source.outcome = ""
	device.loop.step(ctx)
	connect.AssertEqual(t, surface.carries(t), true)

	// a new exit (a rotate) carries nothing until it is confirmed
	device.source.outcome = model.ProxyExitConfirmStale
	second := server.NewId()
	device.source.exit = &model.ProxyExitForDevice{
		AssignmentId:     server.NewId(),
		ProviderClientId: second,
		State:            "pending",
		ReplaceMode:      model.UniqueExitReplaceStrict,
	}
	device.loop.step(ctx)
	connect.AssertEqual(t, surface.carries(t), false)
	device.source.outcome = ""
	device.loop.step(ctx)
	connect.AssertEqual(t, surface.carries(t), true)

	// a device that is not strict has no gate: a failing exit still carries
	// whatever its one window client can
	plain := newTestStrictSurface(nil, newUniqueExitShare(device.clock.Now))
	connect.AssertEqual(t, plain.carries(t), true)
}
