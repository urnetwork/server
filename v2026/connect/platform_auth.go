package connect

// The platform's post-quantum proof on connect's connections (G2; connect
// PLATFORM-AUTH.md, server platformauth). Connect ends the platform's TLS:
// the lb_alt front's TCP 443 for the api and connect, and the QUIC listeners,
// the front's and connect's own, h3 and DNS-carried. A client with post
// quantum on asks each connection to prove itself, and the process's signer
// signs the connection's TLS exporter with this host's server key:
//   - the api and GET /platform-auth through the front (nginx platform_auth.go,
//     whose hooks are the handler's platformAuthProof and platformAuthReport);
//   - connect's WebSocket and H1+ upgrade: the 101 carries the proof;
//   - QUIC: the client opens a stream with its request, and the proof goes
//     back on a stream of the server's.
// Each connection is signed for once. Nothing is signed for a client that does
// not ask, or by a process without a signer.

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/nginx"
	"github.com/urnetwork/server/v2026/platformauth"
	"github.com/urnetwork/server/v2026/session"
)

// The proof transports of connect's own carriers, as the proofs counter
// labels them.
const (
	platformAuthTransportUpgrade = "upgrade"
	platformAuthTransportH3      = "h3"
	platformAuthTransportDns     = "dns"
)

// How long a QUIC connection's proof request may take to come, from its
// handshake: a client opens it beside its auth stream, so a connection without
// one by then has a client that does not ask.
const platformAuthQuicRequestTimeout = 15 * time.Second

// The process's signer for this host's server keys: its inventory name from
// the vault's services.yml (WARP_HOST, as the inventory names it), else
// WARP_HOST itself. Nil without WARP_HOST.
func newPlatformAuthSignerFromEnv(ctx context.Context) *platformauth.Signer {
	warpHost, err := server.Host()
	if err != nil || warpHost == "" {
		return nil
	}
	host := warpHost
	server.HandleError(func() {
		resource, err := server.Vault.SimpleResource("services.yml")
		if err != nil {
			return
		}
		servicesYamlBytes, err := resource.BytesE()
		if err != nil {
			return
		}
		if inventoryHost, ok := platformauth.InventoryHostOf(servicesYamlBytes, warpHost); ok {
			host = inventoryHost
		}
	})
	glog.Infof("[platformauth]signing for %s\n", host)
	return platformauth.NewSigner(ctx, host, platformauth.DefaultSignerSettings())
}

// Makes signer the process's; nil stops signing.
func (self *ConnectHandler) setPlatformAuthSigner(signer *platformauth.Signer) {
	self.platformAuthSigner.Store(signer)
}

// The service a name class is for, as a certificate names it.
func platformAuthService(nameClass nginx.NameClass) string {
	if nameClass == nginx.NameClassConnect {
		return protocol.PlatformServiceConnect
	}
	return protocol.PlatformServiceApi
}

// The proof of r's connection for its name class, as the value of the proof
// header, or "" for none; counted by transport and result. See
// nginx.TlsSettings.PlatformAuthProof.
func (self *ConnectHandler) platformAuthProof(r *http.Request, nameClass nginx.NameClass, transport string) string {
	signer := self.platformAuthSigner.Load()
	if signer == nil {
		return ""
	}
	asks, held := connect.ParsePlatformAuthRequestHeader(r.Header.Get(connect.PlatformAuthRequestHeader))
	if !asks {
		return ""
	}
	proof, result := signer.ProveState(r.TLS, platformAuthService(nameClass), held)
	platformauth.CountProof(transport, result)
	if proof == nil {
		return ""
	}
	return base64.RawStdEncoding.EncodeToString(proof)
}

// Counts the report r carries. See nginx.TlsSettings.PlatformAuthReport.
func (self *ConnectHandler) platformAuthReport(r *http.Request) {
	platformauth.CountClientReport(
		r.Header.Get(connect.PlatformAuthReportHeader),
		session.ClientInfoFromHeader(r.Header),
		time.Now(),
	)
}

// The upgrade's 101 headers with the connection's proof added, when the
// client asks and the connection's tls ended here (the front marks it); the
// report the upgrade carries is counted. header is never written: a header to
// add to is a copy.
func (self *ConnectHandler) platformAuthUpgradeHeader(r *http.Request, header http.Header) http.Header {
	if r.Header.Get(connect.PlatformAuthRequestHeader) == "" {
		return header
	}
	self.platformAuthReport(r)
	connection := nginx.PlatformAuthConnectionOf(r.Context())
	if connection == nil || self.platformAuthSigner.Load() == nil {
		return header
	}
	proofHeader := connection.ProofHeader(func() string {
		return self.platformAuthProof(r, nginx.NameClassConnect, platformAuthTransportUpgrade)
	})
	if proofHeader == "" {
		return header
	}
	withProof := header.Clone()
	if withProof == nil {
		withProof = http.Header{}
	}
	withProof.Set(connect.PlatformAuthProofHeader, proofHeader)
	return withProof
}

// Serves a QUIC connection's proof request, beside its auth: the client's
// stream, read whole, and the answer on a stream of the server's. A client
// that does not ask opens no stream, and the wait ends with
// platformAuthQuicRequestTimeout or the connection. Nothing runs without a
// signer.
func (self *ConnectHandler) servePlatformAuthQuic(conn *quic.Conn, carrier ResidentCarrier) {
	signer := self.platformAuthSigner.Load()
	if signer == nil {
		return
	}
	transport := platformAuthTransportH3
	if carrier == ResidentCarrierH3Dns {
		transport = platformAuthTransportDns
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				glog.Errorf("[platformauth]quic proof: %v\n", r)
			}
		}()
		ctx, cancel := context.WithTimeout(conn.Context(), platformAuthQuicRequestTimeout)
		defer cancel()
		requestStream, err := conn.AcceptUniStream(ctx)
		if err != nil {
			return
		}
		if deadline, ok := ctx.Deadline(); ok {
			requestStream.SetReadDeadline(deadline)
		}
		encodedRequest, err := io.ReadAll(io.LimitReader(requestStream, protocol.PlatformAuthRequestMaxSize+1))
		if err != nil {
			return
		}
		request, err := protocol.ParsePlatformAuthRequest(encodedRequest)
		if err != nil {
			platformauth.CountProof(transport, platformauth.ProofResultError)
			return
		}
		platformauth.CountClientReportCounts(
			request.Report,
			session.ParseClientInfo(string(request.ClientInfo), ""),
			time.Now(),
		)
		state := conn.ConnectionState().TLS
		proof, result := signer.ProveState(&state, protocol.PlatformServiceConnect, request.HeldCertificateHashPrefixes)
		platformauth.CountProof(transport, result)
		status := protocol.PlatformAuthResponseStatusNoKey
		switch result {
		case platformauth.ProofResultSigned, platformauth.ProofResultCached:
			status = protocol.PlatformAuthResponseStatusProof
		case platformauth.ProofResultBusy:
			status = protocol.PlatformAuthResponseStatusBusy
		}
		answerStream, err := conn.OpenUniStream()
		if err != nil {
			return
		}
		if deadline, ok := ctx.Deadline(); ok {
			answerStream.SetWriteDeadline(deadline)
		}
		answerStream.Write(protocol.EncodePlatformAuthResponse(status, proof))
		answerStream.Close()
	}()
}

// What the front needs of a connect handler for the platform's proof.
// *ConnectHandler satisfies it; a test's connect fake does not, and its front
// proves nothing.
type frontPlatformAuth interface {
	platformAuthProof(r *http.Request, nameClass nginx.NameClass, transport string) string
	platformAuthReport(r *http.Request)
}

var _ frontPlatformAuth = (*ConnectHandler)(nil)
