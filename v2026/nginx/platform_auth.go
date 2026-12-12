package nginx

// The platform's post-quantum proof on the front (connect PLATFORM-AUTH.md;
// server platformauth). A client with post quantum on asks for it with
// PlatformAuthRequestHeader, and the front signs the TLS exporter of the
// request's connection with its server key, at most once a connection:
//   - the api: the first answer of each connection whose request asks
//     carries the proof in PlatformAuthProofHeader;
//   - GET PlatformAuthPath on an api or connect name: the front answers itself,
//     200 with the proof, or 503 without one, so a client can check a new
//     connection before it sends a credential;
//   - connect's own upgrade reads the same connection state
//     (PlatformAuthConnectionOf) for its 101.
// Clients without post quantum never ask, and nothing is signed for them.

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
)

// The headers and path of the proof (connect platform_auth.go's).
const (
	PlatformAuthRequestHeader = "X-UR-Platform-Auth"
	PlatformAuthProofHeader   = "X-UR-Platform-Auth-Proof"
	PlatformAuthReportHeader  = "X-UR-Platform-Auth-Report"
	PlatformAuthPath          = "/platform-auth"
)

// The proof transports, as the proofs counter labels them.
const (
	PlatformAuthTransportApi          = "api"
	PlatformAuthTransportPlatformAuth = "platform_auth"
)

// One client connection's proof state: whether an api answer carried its
// proof, and the proof's header value, kept once signed. Safe for concurrent
// use.
type PlatformAuthConnection struct {
	sent atomic.Bool

	stateLock   sync.Mutex
	proofHeader string
}

// The connection's state, which ConfigureServer and connect's h3 api servers
// put on each connection's context; nil for a request on a connection the
// front did not mark.
func PlatformAuthConnectionOf(ctx context.Context) *PlatformAuthConnection {
	connection, ok := ctx.Value(observedConnectionContextKey{}).(*observedConnection)
	if !ok {
		return nil
	}
	return &connection.platformAuth
}

// The connection's proof header value: the kept one, or prove's, kept when it
// is not "". Requests of one connection wait for each other's signature, so a
// connection is signed for once.
func (self *PlatformAuthConnection) ProofHeader(prove func() string) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.proofHeader != "" {
		return self.proofHeader
	}
	self.proofHeader = prove()
	return self.proofHeader
}

// Whether r asks for the proof.
func platformAuthAsked(r *http.Request) bool {
	return r.Header.Get(PlatformAuthRequestHeader) != ""
}

// The proof of an api answer: the connection's, on its first answer whose
// request asks; "" otherwise.
func (self *Front) platformAuthApiProof(r *http.Request) string {
	prove := self.settings.Tls.PlatformAuthProof
	if prove == nil || !platformAuthAsked(r) {
		return ""
	}
	connection := PlatformAuthConnectionOf(r.Context())
	if connection == nil || !connection.sent.CompareAndSwap(false, true) {
		return ""
	}
	return connection.ProofHeader(func() string {
		return prove(r, NameClassApi, PlatformAuthTransportApi)
	})
}

// Answers GET PlatformAuthPath on an api or connect name: 200 with the
// connection's proof, or 503 without one (no key, too busy, or a connection
// the front did not mark), and counts the report the request carries. Any
// other method is a 405, as a status route's.
func (self *routeHttpExchange) respondPlatformAuth(r *http.Request, nameClass NameClass) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		self.respondError(http.StatusMethodNotAllowed)
		return
	}
	if report := self.front.settings.Tls.PlatformAuthReport; report != nil {
		report(r)
	}
	proofHeader := ""
	if prove := self.front.settings.Tls.PlatformAuthProof; prove != nil {
		if connection := PlatformAuthConnectionOf(r.Context()); connection != nil {
			proofHeader = connection.ProofHeader(func() string {
				return prove(r, nameClass, PlatformAuthTransportPlatformAuth)
			})
		}
	}
	self.boundUnreadBody()
	writer := self.writer()
	header := writer.Header()
	header.Set("Content-Length", "0")
	header.Set("Cache-Control", "no-store")
	if proofHeader == "" {
		header.Set("Retry-After", strconv.Itoa(60))
		writer.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	header.Set(PlatformAuthProofHeader, proofHeader)
	writer.WriteHeader(http.StatusOK)
}
