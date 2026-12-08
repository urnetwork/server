// TLS from an edge block toward URnetwork's own services (§6.9; owner decision 821's answer 4; D-PROTO-29;
// sig-kem-edges): TLS 1.3, the groups of sidecar.DefaultServiceKeyExchangeSettings (X25519MLKEM768 alone), and a
// certificate chain whose every key is RSA of 2,048 bits or more, or ECDSA P-384 or P-521, so a host or a middlebox
// without the group, or a chain with a weaker key (a P-256 certificate authority's among them), gets no connection.
// A refusal is sidecar.ErrServiceTlsUnavailable, UNAVAILABLE with the reason wrapped. There is no off switch.
//
// What holds it: every call an edge block (tlsedge, mxedge's two roles, smtpedge) makes to api or sockets over HTTP,
// PlatformClientSource's asks and the Find and registration transports it hands out, the internal quota surface
// (quotahost.NewHttpQuotaApi's own client, which every block's quota surface takes, a service's as an edge's, as
// D-PROTO-29 has it), the platform listener's notice gate and report-key route, smtpedge's send authorization
// source, and the dns edge's feed and route probes to the dns API (dnshost's edge role, connect's dnsedge among
// them). The edges' connect sessions with sidecars hold the same group through sidecar.ApplySidecarClientSettings
// (C24, in sidecar.EdgeClientPool). Not here: the TLS of those clients' platform transports, which the pool's
// ServiceKeyExchange switch sets as a sidecar's (sidecar's service_tls_connect.go; sig-kem-clients): connect's
// Chrome hello by default, and in post-quantum mode, the owner's answer to question sig-plan-chrome-hello, this same
// rule. Hosts that are not URnetwork's, smtpedge's MXs and DoH, a visitor's TLS through tlsedge or a sender's through
// mxedge, never pass through here and keep their own rules.
//
// The sidecar holds the same rule in its service_tls.go, unexported, so the server keeps this copy over the sidecar's
// exported groups and error: the group list stays one list, and the two checks below stay in step with the sidecar's.

package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"

	"github.com/urnetwork/sidecar"
)

// The smallest RSA key a service's chain may hold (§6.9): a cryptographic floor with no off switch, a constant as the
// sidecar's is, not a tunable.
const serviceTlsMinRsaBitCount = 2048

// base (nil: a fresh config) held to §6.9: TLS 1.3 only, the sidecar's service groups alone, and a connection whose
// agreed group or certificate chain falls short refused after base's own VerifyConnection passes. A clone, so base's
// session cache is shared and base itself is untouched.
func serviceTlsConfig(base *tls.Config) *tls.Config {
	var config *tls.Config
	if base == nil {
		config = &tls.Config{}
	} else {
		config = base.Clone()
	}
	groups := slices.Clone(sidecar.DefaultServiceKeyExchangeSettings().Groups)
	config.MinVersion = tls.VersionTLS13
	config.MaxVersion = tls.VersionTLS13
	config.CurvePreferences = groups
	baseVerify := config.VerifyConnection
	config.VerifyConnection = func(state tls.ConnectionState) error {
		if baseVerify != nil {
			if err := baseVerify(state); err != nil {
				return err
			}
		}
		return checkServiceTlsState(state, groups)
	}
	return config
}

// §6.9's check of an established handshake: TLS 1.3, one of groups agreed, and a chain of strong keys.
func checkServiceTlsState(state tls.ConnectionState, groups []tls.CurveID) error {
	if state.Version != tls.VersionTLS13 {
		return fmt.Errorf("%w: TLS version 0x%04x", sidecar.ErrServiceTlsUnavailable, state.Version)
	}
	if !slices.Contains(groups, state.CurveID) {
		return fmt.Errorf("%w: key exchange %s", sidecar.ErrServiceTlsUnavailable, state.CurveID)
	}
	return checkServiceCertificateChains(state)
}

// Accepts when some verified chain (or, where nothing verified a chain, the peer's certificates as sent) holds only
// keys §6.9 admits, the leaf included, so a P-256 authority vouches for nothing.
func checkServiceCertificateChains(state tls.ConnectionState) error {
	chains := state.VerifiedChains
	if len(chains) == 0 {
		chains = [][]*x509.Certificate{state.PeerCertificates}
	}
	var refusal error
	for _, chain := range chains {
		err := checkServiceCertificateChain(chain)
		if err == nil {
			return nil
		}
		if refusal == nil {
			refusal = err
		}
	}
	return refusal
}

func checkServiceCertificateChain(chain []*x509.Certificate) error {
	if len(chain) == 0 {
		return fmt.Errorf("%w: no certificate", sidecar.ErrServiceTlsUnavailable)
	}
	for _, certificate := range chain {
		if err := checkServiceCertificateKey(certificate.PublicKey); err != nil {
			return fmt.Errorf("%w (%q)", err, certificate.Subject.CommonName)
		}
	}
	return nil
}

// RSA of 2,048 bits or more, or ECDSA P-384 or P-521.
func checkServiceCertificateKey(publicKey any) error {
	switch key := publicKey.(type) {
	case *rsa.PublicKey:
		if key.N.BitLen() < serviceTlsMinRsaBitCount {
			return fmt.Errorf("%w: an RSA key of %d bits in the chain", sidecar.ErrServiceTlsUnavailable, key.N.BitLen())
		}
		return nil
	case *ecdsa.PublicKey:
		if key.Curve == elliptic.P384() || key.Curve == elliptic.P521() {
			return nil
		}
		return fmt.Errorf("%w: an ECDSA %s key in the chain", sidecar.ErrServiceTlsUnavailable, key.Curve.Params().Name)
	default:
		return fmt.Errorf("%w: a %T key in the chain", sidecar.ErrServiceTlsUnavailable, publicKey)
	}
}

// err as sidecar.ErrServiceTlsUnavailable where TLS refused the connection, the server's alert for a group or a
// version it lacks among them; err itself otherwise, a refused dial or an ended context among them.
func serviceTlsError(err error) error {
	if err == nil || errors.Is(err, sidecar.ErrServiceTlsUnavailable) {
		return err
	}
	var alert tls.AlertError
	var certificateErr *tls.CertificateVerificationError
	var recordErr tls.RecordHeaderError
	// a peer's alert reaches a TCP connection as crypto/tls's "remote error", whose alert type is unexported
	var opErr *net.OpError
	remoteAlert := errors.As(err, &opErr) && opErr.Op == "remote error"
	if remoteAlert || errors.As(err, &alert) || errors.As(err, &certificateErr) || errors.As(err, &recordErr) {
		return fmt.Errorf("%w: %w", sidecar.ErrServiceTlsUnavailable, err)
	}
	return err
}

// An http.RoundTripper whose TLS refusals are serviceTlsError's. Safe for concurrent use, as its transport is.
type serviceTlsTransport struct {
	transport *http.Transport
}

func (self *serviceTlsTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := self.transport.RoundTrip(request)
	if err != nil {
		return nil, serviceTlsError(err)
	}
	return response, nil
}

// Drops the idle connections of the transport below, as http.Client's own CloseIdleConnections asks of it.
func (self *serviceTlsTransport) CloseIdleConnections() {
	self.transport.CloseIdleConnections()
}

// A transport of its own toward one of our services, held to §6.9, with no proxy from the environment. tlsConfig
// (nil: the system's roots) is the base, such as a test's roots; it is cloned, never changed.
func NewServiceHttpTransport(tlsConfig *tls.Config) http.RoundTripper {
	return &serviceTlsTransport{transport: &http.Transport{
		Proxy:             nil,
		ForceAttemptHTTP2: true,
		TLSClientConfig:   serviceTlsConfig(tlsConfig),
	}}
}

// An http.Client on NewServiceHttpTransport(nil), following redirects by net/http's own rule. A caller whose bearer
// must reach the service's own url alone sets CheckRedirect.
func NewServiceHttpClient() *http.Client {
	return &http.Client{Transport: NewServiceHttpTransport(nil)}
}
