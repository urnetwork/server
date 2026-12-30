// The server's H3 receive windows are quic-go's own.
package connect

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"testing"
	"time"
)

// A connection's receive windows, initial and largest, are quic-go's defaults,
// and quic-go grants every increase up to them.
func TestConnectQuicConfigKeepsTheDefaultReceiveWindows(t *testing.T) {
	config := newConnectQuicConfig(DefaultConnectHandlerSettings())
	if config.MaxStreamReceiveWindow != 0 || config.MaxConnectionReceiveWindow != 0 {
		t.Fatalf(
			"largest stream/connection window=%d/%d want 0/0",
			config.MaxStreamReceiveWindow,
			config.MaxConnectionReceiveWindow,
		)
	}
	if config.InitialStreamReceiveWindow != 0 || config.InitialConnectionReceiveWindow != 0 {
		t.Fatalf(
			"initial stream/connection window=%d/%d want 0/0",
			config.InitialStreamReceiveWindow,
			config.InitialConnectionReceiveWindow,
		)
	}
	if config.AllowConnectionWindowIncrease != nil {
		t.Fatal("the configuration decides window increases itself")
	}
}

func newConnectQuicWindowTlsConfigs() (*tls.Config, *tls.Config, error) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "h3window.invalid"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"h3window.invalid"},
	}
	certificateBytes, err := x509.CreateCertificate(
		rand.Reader,
		template,
		template,
		&privateKey.PublicKey,
		privateKey,
	)
	if err != nil {
		return nil, nil, err
	}
	certificate := tls.Certificate{
		Certificate: [][]byte{certificateBytes},
		PrivateKey:  privateKey,
	}
	serverConfig := &tls.Config{
		Certificates: []tls.Certificate{certificate},
		NextProtos:   []string{"h3-window-test"},
		MinVersion:   tls.VersionTLS13,
	}
	clientConfig := &tls.Config{
		InsecureSkipVerify: true,
		ServerName:         "h3window.invalid",
		NextProtos:         []string{"h3-window-test"},
		MinVersion:         tls.VersionTLS13,
	}
	return serverConfig, clientConfig, nil
}
