// Package speedtest asks a provider for the app's speed test, through a tunnel
// to that provider: tcp to the benchmarking range 198.18.0.0/15 (RFC 2544),
// which the provider's NAT answers itself from an in-memory server (connect
// ip_synthetic_speed.go). The app's speed check (sdk
// device_local_speed_download.go) calls a provider whose connection is not
// answered within its connect timeout, or is refused, "speed test not
// supported"; this package tells those cases apart and asks a second time with
// more patience, so a slow answer is not taken for a missing server.
//
// The figure is an ability and a rough speed, never a rank: a provider
// recognizes the range, so it could serve it better than it serves the
// internet.
package speedtest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// How the provider answered the speed test.
type Outcome string

const (
	// connected within the connect timeout, and /ping was answered
	OutcomeServed Outcome = "served"
	// the first connection was not answered in time, the second one, which
	// waits longer, was: a provider the app would call "not supported"
	OutcomeLate Outcome = "late"
	// the connection was refused: the provider, or something behind it, has
	// no server there
	OutcomeRefused Outcome = "refused"
	// neither connection was answered
	OutcomeNoAnswer Outcome = "no_answer"
	// connected, and what answered is not the speed server, or it stopped
	OutcomeBroken Outcome = "broken"
	// nothing about the provider: its path was gone, or the caller's time
	// was over
	OutcomeNotTested Outcome = "not_tested"
)

// Every outcome, in the order of the constants.
func Outcomes() []Outcome {
	return []Outcome{OutcomeServed, OutcomeLate, OutcomeRefused, OutcomeNoAnswer, OutcomeBroken, OutcomeNotTested}
}

// Whether the provider has the speed server.
func (self Outcome) Supported() bool {
	return self == OutcomeServed || self == OutcomeLate
}

// A dial error that wraps ErrPathGone says the tunnel has no path to the
// provider, so the dial says nothing about the speed test.
var ErrPathGone = errors.New("speedtest: no path to the provider")

// Dials one tcp address through the tunnel to the provider.
type Dial func(ctx context.Context, address string) (net.Conn, error)

type Settings struct {
	// The port dialed, the app's.
	Port int
	// How long the first connection may take, the app's.
	ConnectTimeout time.Duration
	// How long the second connection may take, made only when the first was
	// not answered. Non-positive makes none.
	RetryConnectTimeout time.Duration
	// How long /ping's answer may take on a connection that was answered.
	PingTimeout time.Duration
	// The bytes a download asks for, and how long it may take. The body is
	// read for at most ReadDuration.
	ByteCount       int64
	DownloadTimeout time.Duration
	ReadDuration    time.Duration
	// The fewest bytes after the first read that make a speed.
	MinByteCount int64
}

func DefaultSettings() Settings {
	return Settings{
		Port:                8080,
		ConnectTimeout:      3 * time.Second,
		RetryConnectTimeout: 10 * time.Second,
		PingTimeout:         5 * time.Second,
		ByteCount:           1024 * 1024,
		DownloadTimeout:     8 * time.Second,
		ReadDuration:        3 * time.Second,
		MinByteCount:        64 * 1024,
	}
}

// The longest an Ask takes.
func (self Settings) AskBudget() time.Duration {
	return self.ConnectTimeout + max(0, self.RetryConnectTimeout) + self.PingTimeout
}

// The speed test's address at index: 198.18.1.1 and on, the addresses the app
// gives the exits of its window.
func Address(index int) netip.Addr {
	index = ((index % (254 * 254)) + 254*254) % (254 * 254)
	return netip.AddrFrom4([4]byte{198, 18, byte(1 + index/254), byte(1 + index%254)})
}

// Whether addr is one a provider answers itself.
func InRange(addr netip.Addr) bool {
	return netip.PrefixFrom(netip.AddrFrom4([4]byte{198, 18, 0, 0}), 15).Contains(addr.Unmap())
}

// What an Ask found.
type Answer struct {
	Outcome Outcome
	// the time the answered connection took, and the time from its request
	// to the last byte of /ping's answer; 0 without
	Connect time.Duration
	Ping    time.Duration
	// why the outcome is not served; nil when it is
	Err error
}

// Asks the provider for one /ping of the speed test, by the app's rule first
// and with more patience when that was not answered.
func Ask(ctx context.Context, dial Dial, address netip.Addr, settings Settings) Answer {
	answer := askOnce(ctx, dial, address, settings, settings.ConnectTimeout)
	if answer.Outcome != OutcomeNoAnswer || settings.RetryConnectTimeout <= 0 {
		return answer
	}
	retry := askOnce(ctx, dial, address, settings, settings.RetryConnectTimeout)
	if retry.Outcome == OutcomeServed {
		retry.Outcome = OutcomeLate
		retry.Err = answer.Err
	}
	return retry
}

func askOnce(ctx context.Context, dial Dial, address netip.Addr, settings Settings, connectTimeout time.Duration) Answer {
	startTime := time.Now()
	conn, err := dialWithin(ctx, dial, address, settings.Port, connectTimeout)
	if err != nil {
		return Answer{Outcome: dialOutcome(ctx, err), Err: err}
	}
	defer conn.Close()
	answer := Answer{Outcome: OutcomeServed, Connect: time.Since(startTime)}
	stop := closeWith(ctx, conn)
	defer stop()
	pingTime := time.Now()
	_ = conn.SetDeadline(pingTime.Add(settings.PingTimeout))
	if err := ping(conn); err != nil {
		answer.Err = err
		answer.Outcome = OutcomeBroken
		if ctx.Err() != nil {
			answer.Outcome = OutcomeNotTested
		}
		return answer
	}
	answer.Ping = time.Since(pingTime)
	return answer
}

func dialWithin(ctx context.Context, dial Dial, address netip.Addr, port int, timeout time.Duration) (net.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return dial(dialCtx, net.JoinHostPort(address.String(), strconv.Itoa(port)))
}

// Closes conn when ctx ends, until the returned stop.
func closeWith(ctx context.Context, conn net.Conn) func() bool {
	return context.AfterFunc(ctx, func() { _ = conn.Close() })
}

// What a dial's error says. ctx is the caller's, not the dial's own.
func dialOutcome(ctx context.Context, err error) Outcome {
	switch {
	case ctx.Err() != nil || errors.Is(err, ErrPathGone):
		return OutcomeNotTested
	case refused(err):
		return OutcomeRefused
	case timedOut(err):
		return OutcomeNoAnswer
	default:
		// a local fault, such as a stack that is closed
		return OutcomeNotTested
	}
}

// A reset or an unreachable that came back for the connection. The tunnel's
// stack reports them as text alone (connect Tun.dialTcp).
func refused(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return true
	}
	return errorHas(err, "connection was refused", "connection reset by peer", "host is unreachable", "network is unreachable", "no route to host")
}

func timedOut(err error) bool {
	var timeout interface{ Timeout() bool }
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) || errorHas(err, "operation timed out")
}

func errorHas(err error, texts ...string) bool {
	message := err.Error()
	for _, text := range texts {
		if strings.Contains(message, text) {
			return true
		}
	}
	return false
}

// The speed server's answer to /ping: 200 with the one byte "p".
func ping(conn net.Conn) error {
	reader, length, err := request(conn, "/ping")
	if err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(reader, 16))
	if err != nil && len(body) == 0 {
		return fmt.Errorf("ping body: %w", err)
	}
	if string(body) != "p" {
		return fmt.Errorf("ping answered %d bytes (length %d), not the speed server's", len(body), length)
	}
	return nil
}

// Sends a GET and reads the answer's head: the body's reader and its declared
// length, -1 for none.
func request(conn net.Conn, path string) (*bufio.Reader, int64, error) {
	if _, err := io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: speed\r\nConnection: close\r\n\r\n"); err != nil {
		return nil, 0, err
	}
	reader := bufio.NewReader(conn)
	status, err := reader.ReadString('\n')
	if err != nil {
		return nil, 0, err
	}
	if fields := strings.Fields(status); len(fields) < 2 || fields[1] != "200" {
		return nil, 0, errors.New("the answer is not a 200")
	}
	length := int64(-1)
	for lineCount := 0; ; lineCount += 1 {
		if 64 < lineCount {
			return nil, 0, errors.New("the answer's head is too long")
		}
		line, err := reader.ReadString('\n')
		if err != nil {
			return nil, 0, err
		}
		if strings.TrimSpace(line) == "" {
			return reader, length, nil
		}
		if name, value, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(name), "content-length") {
			if parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
				length = parsed
			}
		}
	}
}

// A download's figure.
type Sample struct {
	// over the time from the body's first read to its last, as the app counts
	BytesPerSecond float64
	// every byte of the body read, the first read's too
	ByteCount int64
	// from the dial to the body's first read
	FirstByte time.Duration
}

var ErrTooLittle = errors.New("speedtest: too little to measure")

// Downloads settings.ByteCount bytes of the speed test in one stream. The
// sample's ByteCount is what was read whether or not a speed came of it.
func Download(ctx context.Context, dial Dial, address netip.Addr, settings Settings) (Sample, error) {
	ctx, cancel := context.WithTimeout(ctx, settings.DownloadTimeout)
	defer cancel()
	startTime := time.Now()
	conn, err := dialWithin(ctx, dial, address, settings.Port, settings.DownloadTimeout)
	if err != nil {
		return Sample{}, err
	}
	defer conn.Close()
	stop := closeWith(ctx, conn)
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	reader, _, err := request(conn, "/download/"+strconv.FormatInt(settings.ByteCount, 10))
	if err != nil {
		return Sample{}, err
	}
	return ReadBody(reader, startTime, settings.ByteCount, settings.ReadDuration, settings.MinByteCount)
}

// Reads at most byteCount bytes of body, for at most readDuration from its
// first read, and returns its speed. startTime is when its request's
// connection was dialed.
func ReadBody(body io.Reader, startTime time.Time, byteCount int64, readDuration time.Duration, minByteCount int64) (Sample, error) {
	sample := Sample{}
	buffer := make([]byte, 32*1024)
	var firstTime, lastTime time.Time
	// the first read's bytes arrived before the clock started
	timedByteCount := int64(0)
	var readErr error
	for sample.ByteCount < byteCount {
		var n int
		n, readErr = body.Read(buffer[:min(int64(len(buffer)), byteCount-sample.ByteCount)])
		if 0 < n {
			lastTime = time.Now()
			sample.ByteCount += int64(n)
			if firstTime.IsZero() {
				firstTime = lastTime
				sample.FirstByte = firstTime.Sub(startTime)
			} else {
				timedByteCount += int64(n)
			}
			if 0 < readDuration && readDuration <= lastTime.Sub(firstTime) {
				break
			}
		}
		if readErr != nil {
			break
		}
	}
	elapsed := lastTime.Sub(firstTime)
	if timedByteCount < max(1, minByteCount) || elapsed <= 0 {
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return sample, fmt.Errorf("%w: %w", ErrTooLittle, readErr)
		}
		return sample, ErrTooLittle
	}
	sample.BytesPerSecond = float64(timedByteCount) / elapsed.Seconds()
	return sample, nil
}
