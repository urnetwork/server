package nginx

// The on-demand start of a network's MCP enclave at its own name (owner,
// 2026-12-18: "every network has mcp.<you>.ur.network preconfigured, and
// sending an request to mcp.<you>.ur.network with ech will do x402 to start
// the enclave on demand. the enclave does not have to be running to answer
// the first request, which will be the x402 payment"; on who answers it:
// "Front answers, payment only").
//
// Every network's mcp.<net>.<root> and its ECH config exist from the
// network's creation, before any enclave. While no MCP enclave runs for the
// network, a split connection for that name is not forwarded: the front
// ends TLS for it itself, on the inner hello the split step rebuilt, under a
// bootstrap certificate the front holds for the name. Go's server accepts
// the inner hello with no ECH keys and writes the acceptance confirmation,
// so the client's ECH dial succeeds as it will at the enclave. The front
// then answers only:
//
//   - 402 with the x402 offer for the smallest covering purchase: a Team
//     month first for a network without one, then compute credit;
//   - after a payment that settles, 202 "starting" with Retry-After; any
//     later request while the enclave starts, 503 "starting" with
//     Retry-After.
//
// It never serves an MCP tool and never reads MCP work: a request body is
// not read, and nothing of a request but its payment header reaches the
// bootstrap. Once the enclave is up, the front stops ending TLS for the
// name: the next connection is forwarded in split mode, TLS ending in the
// enclave under the enclave's own key, and a connection still open on the
// front gets 421 so the client reconnects.
//
// The bootstrap certificate is the front's, not the enclave's: a separate
// key, made in the front process, for the same name. A plain MCP client
// trusts only the WebPKI certificate, so it can't tell the two apart; that
// adds no trust it didn't already extend, since URnetwork controls
// ur.network's DNS. `ur mcp --enclave` sends nothing but the payment until
// it has checked the enclave's attestation, and pins the attested key.
//
// Behind gate G-ECH-enclave, and off without a bootstrap and its
// certificates: then a connection for a name whose enclave is not running
// is forwarded to tlsedge as any other, which refuses it.

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The states the bootstrap answers with.
const (
	McpBootstrapStateStarting = "starting"
	McpBootstrapStateRunning  = "running"
	McpBootstrapStateNone     = "none"
)

// A network's MCP enclave start, as the bootstrap reports it.
type McpBootstrapStatus struct {
	State      string
	RetryAfter time.Duration
}

// What the front's bootstrap asks of the api: whether a network's MCP
// enclave is up, its x402 offer, a payment's settlement and the start it
// pays for. Keyed by the network's label in mcp.<label>.<root>.
// Implementations must be safe for concurrent use and must keep nothing of
// a request but what they are given.
type McpEnclaveBootstrap interface {
	// whether the enclave takes split connections now
	Running(ctx context.Context, label string) (bool, error)
	// the start's state: none, starting or running
	Status(ctx context.Context, label string) (*McpBootstrapStatus, error)
	// the x402 PaymentRequired for the smallest covering purchase, as JSON:
	// a Team month first for a network without one, then compute credit in
	// $5 steps
	PaymentRequired(ctx context.Context, label string) ([]byte, error)
	// settles an x402 payment, unique by its settlement, and starts the
	// enclave it pays for
	Pay(ctx context.Context, label string, payment string) (*McpBootstrapStatus, error)
}

// The front's bootstrap certificates, by name. The key is the front's own,
// never the enclave's.
type McpBootstrapCertificates interface {
	Certificate(ctx context.Context, name string) (*tls.Certificate, error)
}

// The x402 payment headers a request may carry: v2's and v1's.
var mcpBootstrapPaymentHeaders = []string{"PAYMENT-SIGNATURE", "X-PAYMENT"}

// The bootstrap's routing: the route asks it, per connection, whether to end
// TLS at the front.
type mcpBootstrapFront struct {
	bootstrap    McpEnclaveBootstrap
	certificates McpBootstrapCertificates
	roots        []string
}

// One connection the front ends itself: a pipe whose far end serves the
// bootstrap. The split writes the PROXY header and the inner hello into it
// as it would to tlsedge.
func (self *mcpBootstrapFront) dial(ctx context.Context, label string) net.Conn {
	near, far := net.Pipe()
	go server.HandleError(func() {
		self.serve(far, label)
	})
	return near
}

// Serves one connection: the PROXY header is read and dropped, then TLS for
// the inner name under the bootstrap certificate, then HTTP/1.1 answers
// until the client goes.
func (self *mcpBootstrapFront) serve(conn net.Conn, label string) {
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	reader := bufio.NewReader(conn)
	if err := discardProxyV2Header(reader); err != nil {
		return
	}
	conn.SetReadDeadline(time.Time{})
	tlsConn := tls.Server(&bufferedConn{Conn: conn, reader: reader}, &tls.Config{
		MinVersion: tls.VersionTLS13,
		NextProtos: []string{tlsNextProtoHttp1},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name, ok := normalizeHost(hello.ServerName)
			if !ok || McpEnclaveNetworkLabel(name, self.roots) != label {
				return nil, errors.New("not this network's name")
			}
			return self.certificates.Certificate(hello.Context(), name)
		},
	})
	server := &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { self.answer(w, r, label) }),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		// net/http logs with the client's address; the front logs nothing
		ErrorLog: log.New(io.Discard, "", 0),
	}
	server.SetKeepAlivesEnabled(true)
	listener := newOneConnListener(tlsConn)
	server.Serve(listener)
}

// The bootstrap's answers: payment only.
func (self *mcpBootstrapFront) answer(w http.ResponseWriter, r *http.Request, label string) {
	ctx := r.Context()
	header := w.Header()
	header.Set("Cache-Control", "no-store")
	writeStatus := func(code int, status *McpBootstrapStatus, message string) {
		header.Set("Content-Type", "application/json")
		if status != nil && 0 < status.RetryAfter {
			header.Set("Retry-After", strconv.Itoa(int((status.RetryAfter+time.Second-1)/time.Second)))
		}
		state := McpBootstrapStateNone
		if status != nil {
			state = status.State
		}
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"state": state, "message": message})
	}
	if running, err := self.bootstrap.Running(ctx, label); err == nil && running {
		writeStatus(http.StatusMisdirectedRequest, &McpBootstrapStatus{State: McpBootstrapStateRunning}, "The network's MCP enclave is running: reconnect, and the connection goes to the enclave.")
		return
	}
	for _, name := range mcpBootstrapPaymentHeaders {
		payment := r.Header.Get(name)
		if payment == "" {
			continue
		}
		status, err := self.bootstrap.Pay(ctx, label, payment)
		if err != nil {
			self.paymentRequired(w, label, "the payment was not accepted, so nothing was charged; sign a new payment for these terms")
			return
		}
		writeStatus(http.StatusAccepted, status, "Paid. The network's MCP enclave is starting; retry after the time given, and the connection goes to the enclave.")
		return
	}
	if status, err := self.bootstrap.Status(ctx, label); err == nil && status != nil && status.State == McpBootstrapStateStarting {
		writeStatus(http.StatusServiceUnavailable, status, "The network's MCP enclave is starting; retry after the time given.")
		return
	}
	self.paymentRequired(w, label, "")
}

func (self *mcpBootstrapFront) paymentRequired(w http.ResponseWriter, label string, reason string) {
	terms, err := self.bootstrap.PaymentRequired(context.Background(), label)
	if err != nil {
		http.Error(w, "the payment terms are unavailable; try again later", http.StatusServiceUnavailable)
		return
	}
	header := w.Header()
	header.Set("Content-Type", "application/json")
	// x402 v2 carries the terms in a header too
	header.Set("PAYMENT-REQUIRED", base64.StdEncoding.EncodeToString(terms))
	if reason != "" {
		header.Set("X-UR-Payment-Reason", reason)
	}
	w.WriteHeader(http.StatusPaymentRequired)
	w.Write(terms)
}

// Reads and drops the split's PROXY v2 header.
func discardProxyV2Header(reader *bufio.Reader) error {
	fixed := make([]byte, 16)
	if _, err := io.ReadFull(reader, fixed); err != nil {
		return err
	}
	if string(fixed[:12]) != string(proxyV2Signature) {
		return errors.New("no PROXY v2 header")
	}
	length := int(binary.BigEndian.Uint16(fixed[14:16]))
	_, err := io.CopyN(io.Discard, reader, int64(length))
	return err
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (self *bufferedConn) Read(p []byte) (int, error) {
	return self.reader.Read(p)
}

// A listener that accepts one connection, then waits for it to close.
type oneConnListener struct {
	conn   net.Conn
	once   sync.Once
	closed chan struct{}
}

func newOneConnListener(conn net.Conn) *oneConnListener {
	return &oneConnListener{conn: &closeNotifyConn{Conn: conn}, closed: make(chan struct{})}
}

type closeNotifyConn struct {
	net.Conn
	listener *oneConnListener
}

func (self *oneConnListener) Accept() (net.Conn, error) {
	var conn net.Conn
	self.once.Do(func() {
		notify := self.conn.(*closeNotifyConn)
		notify.listener = self
		conn = notify
	})
	if conn != nil {
		return conn, nil
	}
	<-self.closed
	return nil, net.ErrClosed
}

func (self *closeNotifyConn) Close() error {
	err := self.Conn.Close()
	if self.listener != nil {
		self.listener.Close()
	}
	return err
}

func (self *oneConnListener) Close() error {
	select {
	case <-self.closed:
	default:
		close(self.closed)
	}
	return nil
}

func (self *oneConnListener) Addr() net.Addr {
	return self.conn.LocalAddr()
}

// The route with the on-demand start: an MCP enclave name whose enclave is
// not running is answered by the front's bootstrap, payment only. Both
// bootstrap and certificates are needed; nil leaves the route as it was.
func (self *EchSplitTlsEdgeRoute) WithMcpBootstrap(bootstrap McpEnclaveBootstrap, certificates McpBootstrapCertificates) *EchSplitTlsEdgeRoute {
	if bootstrap == nil || certificates == nil {
		self.bootstrap = nil
		return self
	}
	self.bootstrap = &mcpBootstrapFront{bootstrap: bootstrap, certificates: certificates, roots: self.roots}
	return self
}

// An in-memory cache of the front's bootstrap certificates, by name. Each
// pair is issued on first use by issue (the certificate pipeline: a key the
// front makes, a CSR for the one name, DNS-01 on the user root, which
// URnetwork's DNS answers) and replaced once two thirds of its lifetime have
// passed, as tlsedge's and the extenders' renewals are. Pairs live in the
// process's memory only: never in a log, a file or a label. Safe for
// concurrent use.
type McpBootstrapCertificateCache struct {
	issue func(ctx context.Context, name string) (*tls.Certificate, error)
	now   func() time.Time
	lock  sync.Mutex
	pairs map[string]*tls.Certificate
	// names being issued, so concurrent first uses issue once
	issuing map[string]chan struct{}
	// the most names kept; the least recently issued goes first
	maxNames int
	order    []string
}

func NewMcpBootstrapCertificateCache(issue func(ctx context.Context, name string) (*tls.Certificate, error), now func() time.Time, maxNames int) *McpBootstrapCertificateCache {
	return &McpBootstrapCertificateCache{
		issue:    issue,
		now:      now,
		pairs:    map[string]*tls.Certificate{},
		issuing:  map[string]chan struct{}{},
		maxNames: maxNames,
	}
}

// Whether a pair is past two thirds of its lifetime, or lapsed.
func mcpBootstrapCertificateDue(pair *tls.Certificate, now time.Time) bool {
	leaf := pair.Leaf
	if leaf == nil {
		parsed, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			return true
		}
		leaf = parsed
	}
	lifetime := leaf.NotAfter.Sub(leaf.NotBefore)
	return !now.Before(leaf.NotBefore.Add(lifetime * 2 / 3))
}

func (self *McpBootstrapCertificateCache) Certificate(ctx context.Context, name string) (*tls.Certificate, error) {
	for {
		self.lock.Lock()
		pair, ok := self.pairs[name]
		if ok && !mcpBootstrapCertificateDue(pair, self.now()) {
			self.lock.Unlock()
			return pair, nil
		}
		if wait, issuing := self.issuing[name]; issuing {
			self.lock.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		self.issuing[name] = done
		self.lock.Unlock()

		issued, err := self.issue(ctx, name)

		self.lock.Lock()
		delete(self.issuing, name)
		close(done)
		if err != nil {
			self.lock.Unlock()
			if ok && self.now().Before(pairNotAfter(pair)) {
				// a renewal that failed keeps the valid pair
				return pair, nil
			}
			return nil, fmt.Errorf("no bootstrap certificate for the name: %w", err)
		}
		if _, had := self.pairs[name]; !had {
			self.order = append(self.order, name)
			for 0 < self.maxNames && self.maxNames < len(self.order) {
				delete(self.pairs, self.order[0])
				self.order = self.order[1:]
			}
		}
		self.pairs[name] = issued
		self.lock.Unlock()
		return issued, nil
	}
}

func pairNotAfter(pair *tls.Certificate) time.Time {
	if pair.Leaf != nil {
		return pair.Leaf.NotAfter
	}
	if leaf, err := x509.ParseCertificate(pair.Certificate[0]); err == nil {
		return leaf.NotAfter
	}
	return time.Time{}
}
