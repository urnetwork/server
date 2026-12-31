package perfvar

import (
	"crypto/tls"
	"encoding/binary"
	"net"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk/v2026"
)

const (
	// A voice call sends a packet of this size each 20 ms.
	callBesideUploadsPacketByteCount = 240
	callBesideUploadsPacketTime      = 20 * time.Millisecond
	// Long enough that the uploads use up their exit's first contract meanwhile, on the
	// slow link too.
	callBesideUploadsTime = 40 * time.Second
	// how long after its last packet the call waits for those on their way
	callBesideUploadsEndTime = 10 * time.Second
	// What a call may lose, and the longest that all but one in twenty of its packets may
	// take from the app to the other end. The upload fills the line, so each packet waits
	// for the line's own queue, on this slow link for about half a second at worst. One
	// that also waited behind the upload in the phone would take seconds.
	callBesideUploadsLostShare = 0.01
	callBesideUploadsDelayTime = 700 * time.Millisecond
)

// One packet of the call as the other end got it.
type callPacketArrival struct {
	number int
	time   time.Time
}

// The other end of a call. It keeps when each packet came until its connection closes.
func receiveCall(connection net.PacketConn, arrivals chan<- []callPacketArrival) {
	received := []callPacketArrival{}
	defer func() { arrivals <- received }()
	packet := make([]byte, 2048)
	for {
		n, _, err := connection.ReadFrom(packet)
		if err != nil {
			return
		}
		if n == callBesideUploadsPacketByteCount {
			received = append(received, callPacketArrival{number: int(binary.BigEndian.Uint64(packet)), time: time.Now()})
		}
	}
}

// A call while uploads fill the phone's slow link, through the change of the exit's first
// contract. What the test holds: the call loses at most callBesideUploadsLostShare of its
// packets, and all but one in twenty arrive within callBesideUploadsDelayTime.
func TestFullTunH1Sdk32CallBesideAnUpload(t *testing.T) {
	runBesideUploads(t, sdk.TransportModeH1, 1, func(t testing.TB, fixture *syntheticFastNativeFixture, _ *tls.Config) {
		other, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		closeOther := sync.OnceFunc(func() { other.Close() })
		defer closeOther()
		arrivals := make(chan []callPacketArrival, 1)
		go receiveCall(other, arrivals)
		fixture.stateLock.Lock()
		fixture.callPort = other.LocalAddr().(*net.UDPAddr).Port
		fixture.stateLock.Unlock()

		call, err := fixture.appTun.DialContext(fixture.ctx, "udp", net.JoinHostPort("203.0.113.10", strconv.Itoa(syntheticFastCallPort)))
		if err != nil {
			t.Fatal(err)
		}
		defer call.Close()
		sendTimes := []time.Time{}
		packet := make([]byte, callBesideUploadsPacketByteCount)
		ticker := time.NewTicker(callBesideUploadsPacketTime)
		defer ticker.Stop()
		for startTime := time.Now(); time.Since(startTime) < callBesideUploadsTime; {
			select {
			case <-fixture.ctx.Done():
				t.Fatal(fixture.ctx.Err())
			case <-ticker.C:
			}
			binary.BigEndian.PutUint64(packet, uint64(len(sendTimes)))
			sendTimes = append(sendTimes, time.Now())
			if _, err := call.Write(packet); err != nil {
				t.Fatalf("the call ended: %v", err)
			}
		}
		select {
		case <-fixture.ctx.Done():
			t.Fatal(fixture.ctx.Err())
		case <-time.After(callBesideUploadsEndTime):
		}
		closeOther()

		delays := make([]time.Duration, len(sendTimes))
		highest, outOfOrder := -1, 0
		for _, arrival := range <-arrivals {
			if len(sendTimes) <= arrival.number || delays[arrival.number] != 0 {
				t.Errorf("packet %d of %d came twice, or was never sent", arrival.number, len(sendTimes))
				continue
			}
			delays[arrival.number] = max(1, arrival.time.Sub(sendTimes[arrival.number]))
			if arrival.number < highest {
				outOfOrder++
			}
			highest = max(highest, arrival.number)
		}
		// the packets that never came, and the most in a row
		lost, inARow, mostInARow, firstOfMost := 0, 0, 0, 0
		arrived := []time.Duration{}
		for number, delay := range delays {
			if delay != 0 {
				inARow = 0
				arrived = append(arrived, delay)
				continue
			}
			lost++
			inARow++
			if mostInARow < inARow {
				mostInARow, firstOfMost = inARow, number+1-inARow
			}
		}
		if len(arrived) == 0 {
			t.Fatalf("none of the call's %d packets came", len(delays))
		}
		slices.Sort(arrived)
		late := arrived[len(arrived)*95/100]
		t.Logf("the call sent %d packets: %d lost, %d in a row at most from %v on, %d out of order; they took %v in the median, %v for 95 %%, %v at most, %d over 200 ms",
			len(delays), lost, mostInARow, (time.Duration(firstOfMost) * callBesideUploadsPacketTime).Round(time.Second), outOfOrder,
			arrived[len(arrived)/2].Round(time.Millisecond), late.Round(time.Millisecond), arrived[len(arrived)-1].Round(time.Millisecond),
			len(arrived)-delaysWithin(arrived, 200*time.Millisecond))
		if callBesideUploadsLostShare*float64(len(delays)) < float64(lost) {
			t.Errorf("the call lost %d of %d packets, want %.0f %% at most", lost, len(delays), 100*callBesideUploadsLostShare)
		}
		if callBesideUploadsDelayTime < late {
			t.Errorf("the call's packets came late: 95 %% took up to %v, want %v at most", late, callBesideUploadsDelayTime)
		}
	})
}

// How many of the sorted delays are at most limit.
func delaysWithin(delays []time.Duration, limit time.Duration) int {
	index, _ := slices.BinarySearch(delays, limit+1)
	return index
}
