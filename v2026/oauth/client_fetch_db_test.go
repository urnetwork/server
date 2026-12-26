package oauth

// Against the database, through the token endpoint: the address a client id
// metadata document is fetched from is checked when the connection is made,
// so a host whose name answers a public address to one lookup and a private
// one to the next (dns rebinding) is never reached at the private address.

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A dns server that answers every A question with the next of its answers,
// the last one repeating, and every other question with no records: one host
// name whose address changes between lookups, as a rebinding attacker's
// server answers with a zero ttl.
type testRebindingDns struct {
	conn    net.PacketConn
	answers []netip.Addr

	stateLock sync.Mutex
	aQueries  int
}

func newTestRebindingDns(t testing.TB, answers ...netip.Addr) *testRebindingDns {
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	connect.AssertEqual(t, err, nil)
	self := &testRebindingDns{
		conn:    conn,
		answers: answers,
	}
	go self.serve()
	return self
}

func (self *testRebindingDns) serve() {
	buffer := make([]byte, 1500)
	for {
		n, from, err := self.conn.ReadFrom(buffer)
		if err != nil {
			return
		}
		var parser dnsmessage.Parser
		header, err := parser.Start(buffer[:n])
		if err != nil {
			continue
		}
		question, err := parser.Question()
		if err != nil {
			continue
		}
		response := dnsmessage.Message{
			Header: dnsmessage.Header{
				ID:                 header.ID,
				Response:           true,
				Authoritative:      true,
				RecursionDesired:   header.RecursionDesired,
				RecursionAvailable: true,
			},
			Questions: []dnsmessage.Question{question},
		}
		if question.Type == dnsmessage.TypeA {
			self.stateLock.Lock()
			answer := self.answers[min(self.aQueries, len(self.answers)-1)]
			self.aQueries += 1
			self.stateLock.Unlock()
			response.Answers = []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{
					Name:  question.Name,
					Type:  dnsmessage.TypeA,
					Class: dnsmessage.ClassINET,
					TTL:   0,
				},
				Body: &dnsmessage.AResource{A: answer.As4()},
			}}
		}
		packed, err := response.Pack()
		if err != nil {
			continue
		}
		self.conn.WriteTo(packed, from)
	}
}

// A resolver that asks only this server.
func (self *testRebindingDns) resolver() *net.Resolver {
	address := self.conn.LocalAddr().String()
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network string, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "udp", address)
		},
	}
}

func (self *testRebindingDns) Close() {
	self.conn.Close()
}

// The fetch checked a host's addresses with one lookup and dialed the name
// with another, so a name that answered a public address first and a
// loopback address next passed the check and was fetched from loopback. The
// token endpoint must answer such a client id invalid_client without the
// document server seeing a request.
func TestTokenEndpointRefusesADocumentHostThatRebindsToAPrivateAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		var documentRequests atomic.Int64
		// the test certificate names example.com, which the test's own dns
		// server answers for
		documentServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			documentRequests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"client_id":     "https://" + r.Host + r.URL.Path,
				"client_name":   "Rebinding Probe",
				"redirect_uris": []string{testRedirectUri},
			})
		}))
		defer documentServer.Close()
		_, port, err := net.SplitHostPort(documentServer.Listener.Addr().String())
		connect.AssertEqual(t, err, nil)

		allowPrivateTargets, tlsClientConfig, resolver := cimdAllowPrivateTargets, cimdTlsClientConfig, cimdResolver
		defer func() {
			cimdAllowPrivateTargets, cimdTlsClientConfig, cimdResolver = allowPrivateTargets, tlsClientConfig, resolver
		}()
		cimdTlsClientConfig = documentServer.Client().Transport.(*http.Transport).TLSClientConfig

		token := func(clientId string) (int, oauthError) {
			form := url.Values{
				"grant_type":   {"authorization_code"},
				"code":         {"rebinding-code"},
				"redirect_uri": {testRedirectUri},
				"client_id":    {clientId},
			}
			r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			TokenHandler(w, r)
			var refusal oauthError
			json.Unmarshal(w.Body.Bytes(), &refusal)
			return w.Code, refusal
		}

		loopback := netip.MustParseAddr("127.0.0.1")
		// a documentation address stands in for a public host
		public := netip.MustParseAddr("203.0.113.7")

		// the test's dns server, certificate and document server work: with
		// private targets allowed, the name resolves to the document server,
		// the document is fetched, and the code is what is refused
		cimdAllowPrivateTargets = true
		reachable := newTestRebindingDns(t, loopback)
		defer reachable.Close()
		cimdResolver = reachable.resolver()
		status, refusal := token("https://example.com:" + port + "/reachable.json")
		if status != http.StatusBadRequest || refusal.Error != "invalid_grant" || documentRequests.Load() != 1 {
			t.Fatalf("token with a reachable document = %d %+v after %d document requests, want 400 invalid_grant after 1", status, refusal, documentRequests.Load())
		}

		// public to the first lookup, loopback to every one after
		cimdAllowPrivateTargets = false
		rebinding := newTestRebindingDns(t, public, loopback)
		defer rebinding.Close()
		cimdResolver = rebinding.resolver()
		status, refusal = token("https://example.com:" + port + "/rebinding.json")
		if status != http.StatusBadRequest || refusal.Error != "invalid_client" {
			t.Errorf("token with a rebinding document host = %d %+v, want 400 invalid_client", status, refusal)
		}
		if requests := documentRequests.Load(); requests != 1 {
			t.Errorf("the rebinding document host was fetched from loopback: %d document requests, want 1", requests)
		}
	})
}
