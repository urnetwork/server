package nginx

// TLS policy for the fronted names (owner: s-tls). The defaults pin what the
// lb image's nginx negotiates (warp/warpctl/config.go, its SSL settings:
// `ssl_protocols TLSv1.3`, `ssl_ciphers EECDH+AESGCM:EDH+AESGCM`,
// `ssl_ecdh_curve X25519MLKEM768:X25519:prime256v1:secp384r1`, the hybrid
// first since warp 18c1ca1 on an OpenSSL 3.5 lb image; X25519MLKEM768 first
// was a parity difference LBALT-IMPL.md §4 accepted before that), with the
// difference §4 still accepts: TLS 1.2, where a name still allows it (the
// TLS 1.2 names, Tls12Paths), keeps only the ECDHE AES-GCM suites, since Go
// has no finite-field DHE. Since go1.27.5 Go also orders the classical groups
// P-384 first where nginx puts X25519 first; the front keeps Go's order
// (CurvePreferences). Session tickets are Go's per-process default (D6c)
// unless SessionTicketSecrets sets keys every front shares (tls_ticket.go).
// Each answer of a service name names the group its connection used in
// Sidecar-Tls-Group (response_headers.go).
//
// TLS 1.3 only: a client that offers nothing newer than TLS 1.2 is refused
// with a protocol_version alert, before any request, and counted as connect's
// front_http_server_errors_total reason version. The version is chosen from
// the ClientHello, before a request names its path, so a sender that can't
// speak TLS 1.3 needs a name of its own: the api's env name,
// <env>-<api service>.<domain>, keeps TLS 1.2 while Tls12Paths lists the
// paths such senders post to, and a connection of TLS 1.2 is answered for
// those paths alone. warp gives every service's env name a certificate and
// DNS, so the carve-out needs no new name. Until then (ApiTakesTls12),
// every api name keeps TLS 1.2 for every path. The warp lb's nginx keeps
// TLS 1.2 on the same names (warpctl, the api's server blocks).

import (
	"crypto/tls"
	"net/http"
	"net/netip"
)

// The front's TLS policy. Read-only once the front is built.
type TlsSettings struct {
	// the oldest version a client may negotiate on every name but the TLS 1.2
	// names (ApiTakesTls12, Tls12Paths): TLS 1.3, as nginx's `ssl_protocols
	// TLSv1.3`. Zero means Go's server default, which is TLS 1.2.
	MinVersion uint16
	// whether every name of the api service, its redirect aliases included,
	// still takes TLS 1.2 as well as TLS 1.3, for every path. The api keeps
	// TLS 1.2 while its TLS 1.2 clients are found and told; then this goes
	// false and only Tls12Paths' carve-out keeps it. False, the default,
	// leaves TLS 1.2 to the carve-out alone. The warp lb's nginx follows the
	// same switch (warpctl's lbApiTakesTls12).
	ApiTakesTls12 bool
	// the carve-out once the api is TLS 1.3 only (ApiTakesTls12 false):
	// exact request paths that senders without TLS 1.3 post to, such as the
	// partners' notifications. While it lists any, the api service's env
	// names, <env>-<api service>.<domain> in each of the route table's
	// domains, still take TLS 1.2 (tls12NamesOf), and a request over a
	// connection older than MinVersion, which only those names take, is
	// answered only when its path is one of these, with 421 otherwise, on
	// whichever name it asks for. Each starts with /. While ApiTakesTls12 is
	// true, every api name takes TLS 1.2 for every path, and these are not
	// looked at. Empty, the default, leaves the carve-out out.
	Tls12Paths []string
	// the TLS 1.2 suites of the TLS 1.2 names: ECDHE with AES-GCM, as
	// nginx's `EECDH+AESGCM`. Go orders them itself, and TLS 1.3 suites are
	// not configurable. Empty means Go's defaults, which add the ChaCha20 and
	// ECDHE CBC suites nginx doesn't offer.
	CipherSuites []uint16
	// the key exchange groups a client may use: X25519MLKEM768 and nginx's
	// X25519, P-256 and P-384. Go ignores the order. In TLS 1.3 it takes the
	// hybrid whenever offered, and otherwise prefers a group the client sent a
	// share for. Among those, or for a retry when there are none, its own order
	// decides: P-384, X25519, P-256, since go1.27.5 demoted the 256-bit curves
	// (tlsdemote256ecc), where nginx lists X25519 first. TLS 1.2 takes the
	// client's order (LBALT-IMPL.md §4, tls12-group-choice). Empty means Go's defaults, which add the other ML-KEM
	// hybrids and P-521.
	CurvePreferences []tls.CurveID
	// the secrets of the session ticket keys every front that holds them
	// shares, by UTC day (LBALTOPT2 R22 (a); tls_ticket.go): at most
	// TlsTicketSecretMaxCount, each of at least TlsTicketSecretMinBytes, the
	// first deriving the key that encrypts new tickets and the others keys
	// that only decrypt. Empty, the default, keeps Go's automatic
	// per-process keys (D6c). Secret: never logged or labeled.
	SessionTicketSecrets [][]byte
	// the front's ECH keys and their public names' certificates (ech.go,
	// connect/ECH.md), from the vault's ech/ech.yml. Nil, the default and
	// a vault without the file, serves no ECH: every handshake is what it
	// was before. Secret: never logged or labeled.
	Ech *EchKeySet
	// the ECH enclave set for split mode (ech_split.go; sidecar
	// DESIGN-MCP.md §51.10), from the vault's ech/enclave.yml. Here only for
	// the retry configs of its public names' TCP configs: the split step,
	// ahead of TLS, opens the hellos. Nil, the default, adds nothing (gate
	// G-ECH-enclave). Secret: never logged or labeled.
	EchSplit *EchSplitKeySet
	// given the first request each client connection makes of the api, how the
	// connection arrived (server.KeyExchangeTransport...) and its address, for
	// what is counted once a connection, such as its key exchange
	// (api_connection.go). It must be quick and safe for concurrent use, and
	// must not keep r. Nil observes nothing.
	ApiConnectionObserver func(r *http.Request, transport string, clientAddr netip.Addr)
	// the platform's post-quantum proof (platform_auth.go, connect
	// PLATFORM-AUTH.md): given a request that asks for one, the proof of the
	// request's connection for the name class it is for (api or connect), as
	// the value of PlatformAuthProofHeader, or "" for none; the transport
	// labels the request (PlatformAuthTransport...). The front calls it at
	// most once a connection that gets a proof. It must be safe for
	// concurrent use and must not keep r. Nil proves nothing.
	PlatformAuthProof func(r *http.Request, nameClass NameClass, transport string) string
	// counts the report a proof request carries (PlatformAuthReportHeader).
	// Nil counts none.
	PlatformAuthReport func(r *http.Request)
	// exact request paths that urnetwork_front_tls_requests_total names in
	// its path label, of whichever service the request is for, such as the
	// paths partners post their notifications to, so the TLS version each
	// sender negotiates shows on its own. Every other path is counted as
	// other. Each starts with / and none starts with a hidden route prefix.
	// Empty, the default, counts every path as other.
	VersionCountPaths []string
}

// A new instance on every call, with nginx's policy.
func DefaultTlsSettings() *TlsSettings {
	return &TlsSettings{
		MinVersion: tls.VersionTLS13,
		CipherSuites: []uint16{
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		},
		CurvePreferences: []tls.CurveID{
			tls.X25519MLKEM768,
			tls.X25519,
			tls.CurveP256,
			tls.CurveP384,
		},
	}
}
