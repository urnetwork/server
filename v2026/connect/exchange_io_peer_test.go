package connect

import (
	"context"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	clientconnect "github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The sum of the series of collector whose labels include every one of labels,
// read through a registry of its own as a scrape reads it. A label the
// collector does not have matches no series.
func gatherExchangeIOSeries(t testing.TB, collector prometheus.Collector, labels map[string]string) float64 {
	t.Helper()
	registry := prometheus.NewRegistry()
	if err := registry.Register(collector); err != nil {
		t.Fatal(err)
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	total := 0.0
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			pairs := map[string]string{}
			for _, label := range metric.GetLabel() {
				pairs[label.GetName()] = label.GetValue()
			}
			matches := true
			for name, value := range labels {
				if got, ok := pairs[name]; !ok || got != value {
					matches = false
					break
				}
			}
			if matches {
				total += metric.GetCounter().GetValue()
			}
		}
	}
	return total
}

type exchangeIOPeerSnapshot map[string]exchangeIOMetricSnapshot

// The frames and bytes of op, direction and kind under each peer label.
func snapshotExchangeIOByPeer(t testing.TB, op string, direction string, kind string) exchangeIOPeerSnapshot {
	t.Helper()
	snapshot := exchangeIOPeerSnapshot{}
	for _, peer := range []string{"accepted", "same_host", "other_host"} {
		labels := map[string]string{"op": op, "direction": direction, "kind": kind, "peer": peer}
		snapshot[peer] = exchangeIOMetricSnapshot{
			frames: gatherExchangeIOSeries(t, exchangeIOFramesCounter, labels),
			bytes:  gatherExchangeIOSeries(t, exchangeIOBytesCounter, labels),
		}
	}
	return snapshot
}

func requireExchangeIOPeerDelta(
	t testing.TB,
	what string,
	before exchangeIOPeerSnapshot,
	after exchangeIOPeerSnapshot,
	want map[string]exchangeIOMetricSnapshot,
) {
	t.Helper()
	for _, peer := range []string{"accepted", "same_host", "other_host"} {
		frames := after[peer].frames - before[peer].frames
		bytes := after[peer].bytes - before[peer].bytes
		if frames != want[peer].frames || bytes != want[peer].bytes {
			t.Errorf("%s peer=%s: %v frames and %v bytes, want %v and %v", what, peer, frames, bytes, want[peer].frames, want[peer].bytes)
		}
	}
}

// A forward dials the exchange its destination's resident record names. The
// socket's frames carry where that exchange runs: same_host when the record
// names this exchange's host, so the socket stays off the LAN, and other_host
// otherwise. The accepting end, which reads no host, counts the same frames as
// accepted. In-process delivery, the same block, is exchange_local_bytes_total.
func TestResidentForwardCountsSocketFramesByTheDestinationHost(t *testing.T) {
	warmForwardDemandPool()
	for _, c := range []struct {
		name         string
		residentHost string
		wantPeer     string
	}{
		{name: "same host", residentHost: "edge-a", wantPeer: "same_host"},
		{name: "other host", residentHost: "edge-b", wantPeer: "other_host"},
	} {
		synctest.Test(t, func(t *testing.T) {
			settings := DefaultExchangeSettingsWithBufferSize(4)
			settings.ForwardBufferSize = 4
			settings.ExchangePingTimeout = time.Hour
			settings.ExchangeReadTimeout = time.Hour
			settings.ExchangeReadHeaderTimeout = time.Minute
			settings.ExchangeWriteHeaderTimeout = time.Minute
			forward := NewResidentForward(context.Background(), &Exchange{settings: settings, host: "edge-a"}, server.NewId())

			const payload = "one forwarded packet"
			sentBefore := snapshotExchangeIOByPeer(t, "forward", "sent", "data")
			receivedBefore := snapshotExchangeIOByPeer(t, "forward", "received", "data")
			delivered := make(chan string, 1)
			acceptDone := make(chan struct{})
			settings.DialContext = func(context.Context, string, string) (net.Conn, error) {
				local, remote := net.Pipe()
				go func() {
					defer close(acceptDone)
					defer remote.Close()
					// the accepting end: a buffer that learns the op from the header
					buffer := NewDefaultExchangeBuffer(settings)
					header, err := buffer.ReadHeader(context.Background(), remote)
					if err != nil {
						t.Error(err)
						return
					}
					if err := buffer.WriteHeader(context.Background(), remote, header); err != nil {
						t.Error(err)
						return
					}
					message, err := buffer.ReadMessage(remote)
					if err != nil {
						t.Error(err)
						return
					}
					delivered <- string(message)
					clientconnect.MessagePoolReturn(message)
				}()
				return local, nil
			}
			forward.send.sendForTest(clientconnect.MessagePoolCopy([]byte(payload)))
			done := make(chan struct{})
			go func() {
				defer close(done)
				forward.runWithResidentLookup(func(context.Context, server.Id, time.Duration) *model.NetworkClientResident {
					return &model.NetworkClientResident{ResidentId: server.NewId(), ResidentHost: c.residentHost, ResidentInternalPorts: []int{1}}
				})
			}()
			select {
			case got := <-delivered:
				if got != payload {
					t.Fatalf("%s: payload changed: %q", c.name, got)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: the forwarded packet was not delivered", c.name)
			}
			<-acceptDone
			forward.Cancel()
			<-done
			synctest.Wait()

			frame := exchangeIOMetricSnapshot{frames: 1, bytes: float64(exchangeIOFrameHeaderByteCount + len(payload))}
			// the dialing end sent it, under where its peer runs
			requireExchangeIOPeerDelta(t, c.name+": dialing end sent", sentBefore, snapshotExchangeIOByPeer(t, "forward", "sent", "data"), map[string]exchangeIOMetricSnapshot{
				c.wantPeer: frame,
			})
			// the accepting end received it, under accepted
			requireExchangeIOPeerDelta(t, c.name+": accepting end received", receivedBefore, snapshotExchangeIOByPeer(t, "forward", "received", "data"), map[string]exchangeIOMetricSnapshot{
				"accepted": frame,
			})
		})
	}
}

// Both buffers of a dialed connection carry its peer from the handshake on, for
// either op: the header it sends and the echo it reads. The accepting end's
// frames stay accepted.
func TestExchangeConnectionLabelsTheHandshakeWithThePeerHost(t *testing.T) {
	for _, op := range []ExchangeOp{ExchangeOpTransport, ExchangeOpForward} {
		for _, c := range []struct {
			remoteHost string
			wantPeer   string
		}{
			{remoteHost: "edge-a", wantPeer: "same_host"},
			{remoteHost: "edge-b", wantPeer: "other_host"},
		} {
			opLabel := exchangeOpMetricLabel(op)
			name := opLabel + " " + c.wantPeer
			func() {
				sentBefore := snapshotExchangeIOByPeer(t, opLabel, "sent", "handshake")
				receivedBefore := snapshotExchangeIOByPeer(t, opLabel, "received", "handshake")
				clientConn, serverConn := net.Pipe()
				settings := DefaultExchangeSettings()
				settings.ExchangePingTimeout = time.Hour
				serverDone := make(chan error, 1)
				go func() {
					serverDone <- serveExchangeHeaderEcho(serverConn, settings)
				}()
				settings.DialContext = func(context.Context, string, string) (net.Conn, error) {
					return clientConn, nil
				}
				connection, err := newExchangeConnectionFrom(
					context.Background(),
					"edge-a",
					ExchangeHeader{
						Version:    1,
						ClientId:   server.NewId(),
						ResidentId: server.NewId(),
						Op:         op,
					},
					c.remoteHost,
					18443,
					nil,
					settings,
				)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				connection.Close()
				select {
				case serverErr := <-serverDone:
					if !isExpectedExchangeFixtureCloseError(serverErr) {
						t.Fatalf("%s: %v", name, serverErr)
					}
				case <-time.After(time.Second):
					t.Fatalf("%s: exchange fixture did not observe connection close", name)
				}
				sentAfter := snapshotExchangeIOByPeer(t, opLabel, "sent", "handshake")
				receivedAfter := snapshotExchangeIOByPeer(t, opLabel, "received", "handshake")
				headerBytes := sentAfter[c.wantPeer].bytes - sentBefore[c.wantPeer].bytes
				if headerBytes <= exchangeIOFrameHeaderByteCount {
					t.Fatalf("%s: dialed handshake bytes = %v, want a framed header", name, headerBytes)
				}
				handshake := exchangeIOMetricSnapshot{frames: 1, bytes: headerBytes}
				requireExchangeIOPeerDelta(t, name+": sent handshakes", sentBefore, sentAfter, map[string]exchangeIOMetricSnapshot{
					c.wantPeer: handshake,
					"accepted": handshake,
				})
				requireExchangeIOPeerDelta(t, name+": received handshakes", receivedBefore, receivedAfter, map[string]exchangeIOMetricSnapshot{
					c.wantPeer: handshake,
					"accepted": handshake,
				})
			}()
		}
	}
}

// The peer label is a closed set of three, bound once for every other label,
// so the hot path never looks a series up and a process exports at most three
// times the series it did.
func TestExchangeIOPeerLabelIsClosed(t *testing.T) {
	if got, want := exchangeIOPeerLabels, [exchangeIOPeerCount]string{"accepted", "same_host", "other_host"}; got != want {
		t.Fatalf("peer labels = %v, want %v", got, want)
	}
	if exchangeIOPeerOf("edge-a", "edge-a") != exchangeIOPeerSameHost || exchangeIOPeerOf("edge-a", "edge-b") != exchangeIOPeerOtherHost {
		t.Fatal("a dialing end names its peer by the host it dialed")
	}
	if (&ExchangeBuffer{}).ioPeer != exchangeIOPeerAccepted {
		t.Fatal("an accepted buffer, never told its peer, must count as accepted")
	}
	for peer := range exchangeIOCollectorsByLabel {
		for op := range exchangeIOCollectorsByLabel[peer] {
			for direction := range exchangeIOCollectorsByLabel[peer][op] {
				for kind, collectors := range exchangeIOCollectorsByLabel[peer][op][direction] {
					if collectors.frames == nil || collectors.bytes == nil {
						t.Fatalf("peer %d op %d direction %d kind %d is not bound", peer, op, direction, kind)
					}
				}
			}
		}
	}
	series := 0
	registry := prometheus.NewRegistry()
	if err := registry.Register(exchangeIOBytesCounter); err != nil {
		t.Fatal(err)
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		series += len(family.GetMetric())
	}
	if want := int(exchangeIOPeerCount) * int(exchangeIOOpCount) * int(exchangeIODirectionCount) * int(exchangeIOFrameKindCount); series != want {
		t.Fatalf("exchange_io_bytes_total exports %d series, want the bound %d", series, want)
	}
}
