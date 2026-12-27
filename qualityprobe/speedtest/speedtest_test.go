package speedtest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Short waits, so a test of an unanswered connection does not wait seconds.
func testSettings() Settings {
	settings := DefaultSettings()
	settings.ConnectTimeout = 50 * time.Millisecond
	settings.RetryConnectTimeout = 100 * time.Millisecond
	settings.PingTimeout = 2 * time.Second
	return settings
}

// Answers one request on conn as the provider's speed server does.
func serveSpeed(conn net.Conn) {
	defer conn.Close()
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return
	}
	target := strings.Fields(line)[1]
	if target == "/ping" {
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\nConnection: close\r\n\r\np")
		return
	}
	var byteCount int
	_, _ = fmt.Sscanf(target, "/download/%d", &byteCount)
	_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", byteCount)
	_, _ = conn.Write(make([]byte, byteCount))
}

// A dial whose far end is serve.
func dialServed(serve func(net.Conn)) Dial {
	return func(ctx context.Context, address string) (net.Conn, error) {
		near, far := net.Pipe()
		go serve(far)
		return near, nil
	}
}

// A dial nothing answers: it ends with its context, as the tunnel's stack ends
// one whose syn is never answered.
func dialUnanswered(ctx context.Context, address string) (net.Conn, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestAskOutcomes(t *testing.T) {
	// the tunnel's stack reports a reset as text alone
	reset := &net.OpError{Op: "connect", Net: "tcp", Err: errors.New("connection was refused")}
	for _, c := range []struct {
		name  string
		dial  Dial
		want  Outcome
		dials int32
	}{
		{name: "served", dial: dialServed(serveSpeed), want: OutcomeServed, dials: 1},
		{name: "refused", dial: func(context.Context, string) (net.Conn, error) { return nil, reset }, want: OutcomeRefused, dials: 1},
		{name: "no answer", dial: dialUnanswered, want: OutcomeNoAnswer, dials: 2},
		{name: "no path", dial: func(context.Context, string) (net.Conn, error) {
			return nil, fmt.Errorf("%w: %w", ErrPathGone, context.DeadlineExceeded)
		}, want: OutcomeNotTested, dials: 1},
		{name: "local fault", dial: func(context.Context, string) (net.Conn, error) { return nil, net.ErrClosed }, want: OutcomeNotTested, dials: 1},
		{name: "another server", dial: dialServed(func(conn net.Conn) {
			defer conn.Close()
			_, _ = bufio.NewReader(conn).ReadString('\n')
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nhello")
		}), want: OutcomeBroken, dials: 1},
		{name: "closed after connecting", dial: dialServed(func(conn net.Conn) { conn.Close() }), want: OutcomeBroken, dials: 1},
	} {
		var dials atomic.Int32
		answer := Ask(context.Background(), func(ctx context.Context, address string) (net.Conn, error) {
			dials.Add(1)
			if address != "198.18.1.1:8080" {
				t.Errorf("%s: dialed %s", c.name, address)
			}
			return c.dial(ctx, address)
		}, Address(0), testSettings())
		if answer.Outcome != c.want || dials.Load() != c.dials {
			t.Errorf("%s: outcome %s after %d dials, want %s after %d (%v)", c.name, answer.Outcome, dials.Load(), c.want, c.dials, answer.Err)
		}
		if (answer.Err == nil) != (c.want == OutcomeServed) {
			t.Errorf("%s: error %v", c.name, answer.Err)
		}
	}
}

// A provider whose first connection is not answered in the app's time, and
// whose second is, has the speed test: it is late, not missing.
func TestAskTellsALateAnswerFromNone(t *testing.T) {
	var dials atomic.Int32
	answer := Ask(context.Background(), func(ctx context.Context, address string) (net.Conn, error) {
		if dials.Add(1) == 1 {
			return dialUnanswered(ctx, address)
		}
		return dialServed(serveSpeed)(ctx, address)
	}, Address(0), testSettings())
	if answer.Outcome != OutcomeLate || !answer.Outcome.Supported() {
		t.Fatalf("outcome %s (%v), want late", answer.Outcome, answer.Err)
	}
}

// The caller's own end is never the provider's silence.
func TestAskEndedByTheCallerIsNotTested(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	answer := Ask(ctx, func(dialCtx context.Context, address string) (net.Conn, error) {
		cancel()
		return dialUnanswered(dialCtx, address)
	}, Address(0), testSettings())
	if answer.Outcome != OutcomeNotTested {
		t.Fatalf("outcome %s, want not_tested", answer.Outcome)
	}

	ctx, cancel = context.WithCancel(context.Background())
	answer = Ask(ctx, dialServed(func(conn net.Conn) {
		_, _ = bufio.NewReader(conn).ReadString('\n')
		cancel()
	}), Address(0), testSettings())
	if answer.Outcome != OutcomeNotTested {
		t.Fatalf("outcome %s after connecting, want not_tested", answer.Outcome)
	}
}

func TestDownload(t *testing.T) {
	settings := testSettings()
	sample, err := Download(context.Background(), dialServed(serveSpeed), Address(0), settings)
	if err != nil || sample.ByteCount != settings.ByteCount || sample.BytesPerSecond <= 0 || sample.FirstByte <= 0 {
		t.Fatalf("sample %+v, %v", sample, err)
	}
	// one that stops early has no speed, and says what it read
	sample, err = Download(context.Background(), dialServed(func(conn net.Conn) {
		defer conn.Close()
		_, _ = bufio.NewReader(conn).ReadString('\n')
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 1048576\r\n\r\n")
		_, _ = conn.Write(make([]byte, 1000))
	}), Address(0), settings)
	if !errors.Is(err, ErrTooLittle) || sample.ByteCount != 1000 || sample.BytesPerSecond != 0 {
		t.Fatalf("cut off: sample %+v, %v", sample, err)
	}
	if _, err := Download(context.Background(), func(context.Context, string) (net.Conn, error) { return nil, net.ErrClosed }, Address(0), settings); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("dial error %v", err)
	}
}

func TestAddressesAreInRange(t *testing.T) {
	for _, index := range []int{0, 1, 253, 254, 254*254 - 1, 254 * 254, -1} {
		if address := Address(index); !InRange(address) {
			t.Errorf("Address(%d) = %s", index, address)
		}
	}
	if Address(0) != netip.MustParseAddr("198.18.1.1") || Address(254) != netip.MustParseAddr("198.18.2.1") {
		t.Errorf("addresses %s %s", Address(0), Address(254))
	}
	for _, outside := range []string{"198.17.255.255", "198.20.0.0", "1.1.1.1", "2001:2::1"} {
		if InRange(netip.MustParseAddr(outside)) {
			t.Errorf("%s is in range", outside)
		}
	}
}
