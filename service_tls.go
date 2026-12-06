// TLS from an edge block toward URnetwork's own services (§6.9; owner decision 821's answer 4; D-PROTO-29;
// sig-kem-edges). tlsedge's, mxedge's and smtpedge's calls to api (the edge client route, the internal quota
// gate) and to sockets (Find, platform registrations) hold the client rule sig-kem-clients gave a sidecar: TLS 1.3,
// the groups of sidecar.DefaultServiceKeyExchangeSettings (X25519MLKEM768 alone), and a chain whose every key is RSA
// of 2,048 bits or more, or ECDSA P-384 or P-521. A refusal is sidecar.ErrServiceTlsUnavailable with the reason.
// There is no off switch. The edges' connect clients get the same groups through sidecar.ApplySidecarClientSettings
// in sidecar.EdgeClientPool. Hosts that are not URnetwork's (smtpedge's MXs, a client's TLS through tlsedge) never
// pass through here.
//
// The sidecar's own config (service_tls.go there) is unexported, so the server holds the same rule here, over the
// sidecar's exported groups and error, so the group list stays one list.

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

// The smallest RSA key a service's chain may hold (§6.9).
const serviceTlsMinRsaBitCount = 2048

// The groups an edge's TLS to our services offers and accepts: the sidecar's default.
func ServiceKeyExchangeGroups() []tls.CurveID {
	return slices.Clone(sidecar.DefaultServiceKeyExchangeSettings().Groups)
}

// base (nil: a fresh config) held to §6.9: TLS 1.3 only, the service groups alone, and a connection whose agreed
// group or certificate chain falls short refused after base's own VerifyConnection passes. A clone; base untouched.
func ServiceTlsConfig(base *tls.Config) *tls.Config {
	var config *tls.Config
	if base == nil {
		config = &tls.Config{}
	} else {
		config = base.Clone()
	}
	groups := ServiceKeyExchangeGroups()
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

func checkServiceTlsState(state tls.ConnectionState, groups []tls.CurveID) error {
	if state.Version != tls.VersionTLS13 {
		return fmt.Errorf("%w: TLS version 0x%04x", sidecar.ErrServiceTlsUnavailable, state.Version)
	}
	if !slices.Contains(groups, state.CurveID) {
		return fmt.Errorf("%w: key exchange %s", sidecar.ErrServiceTlsUnavailable, state.CurveID)
	}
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

// err as sidecar.ErrServiceTlsUnavailable where TLS refused the connection, the server's alert for a group it
// lacks among them; err itself otherwise.
func ServiceTlsError(err error) error {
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

// An http.RoundTripper whose refusals are ServiceTlsError's.
type serviceTlsTransport struct {
	transport *http.Transport
}

func (self *serviceTlsTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := self.transport.RoundTrip(request)
	if err != nil {
		return nil, ServiceTlsError(err)
	}
	return response, nil
}

func (self *serviceTlsTransport) CloseIdleConnections() {
	self.transport.CloseIdleConnections()
}

// A transport of its own toward one of our services, held to §6.9. tlsConfig (nil: the system roots) is the base,
// such as a test's roots.
func NewServiceHttpTransport(tlsConfig *tls.Config) http.RoundTripper {
	return &serviceTlsTransport{transport: &http.Transport{
		Proxy:             nil,
		ForceAttemptHTTP2: true,
		TLSClientConfig:   ServiceTlsConfig(tlsConfig),
	}}
}

// An http.Client on NewServiceHttpTransport(nil).
func NewServiceHttpClient() *http.Client {
	return &http.Client{Transport: NewServiceHttpTransport(nil)}
}
