package nginx

// TLS policy for the fronted names (owner: s-tls). The defaults pin what the
// lb image's nginx negotiates (warp/warpctl/config.go, its SSL settings:
// `ssl_protocols TLSv1.3`, `ssl_ciphers EECDH+AESGCM:EDH+AESGCM`,
// `ssl_ecdh_curve X25519MLKEM768:X25519:prime256v1:secp384r1`, the hybrid
// first since warp 18c1ca1 on an OpenSSL 3.5 lb image; X25519MLKEM768 first
// was a parity difference LBALT-IMPL.md §4 accepted before that), with the
// difference §4 still accepts: TLS 1.2, where a name still allows it
// (Tls12Names), keeps only the ECDHE AES-GCM suites, since Go has no
// finite-field DHE. Session tickets are Go's per-process default (D6c)
// unless SessionTicketSecrets sets keys every front shares (tls_ticket.go).
//
// TLS 1.3 only: a client that offers nothing newer than TLS 1.2 is refused
// with a protocol_version alert, before any request, and counted as connect's
// front_http_server_errors_total reason version. The version is chosen from
// the ClientHello, before a request names its path, so a sender that can't
// speak TLS 1.3 needs a served name of its own, listed in Tls12Names, and
// that name is the only one where TLS 1.2 still works.

import (
	"crypto/tls"
	"net/http"
	"net/netip"
)

// The front's TLS policy. Read-only once the front is built.
type TlsSettings struct {
	// the oldest version a client may negotiate on every name but
	// Tls12Names': TLS 1.3, as nginx's `ssl_protocols TLSv1.3`. Zero means
	// Go's server default, which is TLS 1.2.
	MinVersion uint16
	// served names, exactly as the route table lists them, on which a client
	// may still negotiate TLS 1.2: each is a name given only to a sender that
	// can't speak TLS 1.3, such as a partner's notifications. A name the route
	// table doesn't serve stops the front from being built. Empty, the
	// default, leaves TLS 1.2 nowhere.
	Tls12Names []string
	// the TLS 1.2 suites of Tls12Names: ECDHE with AES-GCM, as nginx's
	// `EECDH+AESGCM`. Go orders them itself, and TLS 1.3 suites are not
	// configurable. Empty means Go's defaults, which add the ChaCha20 and
	// ECDHE CBC suites nginx doesn't offer.
	CipherSuites []uint16
	// the key exchange groups a client may use: X25519MLKEM768 and nginx's
	// X25519, P-256 and P-384. Go ignores the order and prefers them in its
	// own, which is the order listed. Empty means Go's defaults, which add the
	// other ML-KEM hybrids and P-521.
	CurvePreferences []tls.CurveID
	// the secrets of the session ticket keys every front that holds them
	// shares, by UTC day (LBALTOPT2 R22 (a); tls_ticket.go): at most
	// TlsTicketSecretMaxCount, each of at least TlsTicketSecretMinBytes, the
	// first deriving the key that encrypts new tickets and the others keys
	// that only decrypt. Empty, the default, keeps Go's automatic
	// per-process keys (D6c). Secret: never logged or labeled.
	SessionTicketSecrets [][]byte
	// given the first request each client connection makes of the api, how the
	// connection arrived (server.KeyExchangeTransport...) and its address, for
	// what is counted once a connection, such as its key exchange
	// (api_connection.go). It must be quick and safe for concurrent use, and
	// must not keep r. Nil observes nothing.
	ApiConnectionObserver func(r *http.Request, transport string, clientAddr netip.Addr)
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
