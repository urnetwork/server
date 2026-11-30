package searchsignerhost

// The host tests' world: a synthetic PKI (the signer's authority, which the broker pins, and the broker's, which the
// signer pins), the listener's and the keys' vault files as the block would hold them, a fake clock and fake metrics.
// Every name is .example and every key drawn for the test.

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/searchsigner"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The name the signer's certificate carries and a client asks for: synthetic.
const hostTestServerName = "searchsigner.example"

// One authority of the test's.
type hostTestCa struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
	pem         []byte
}

func newHostTestCa(t testing.TB, name string, now time.Time) *hostTestCa {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             now.Add(-30 * 24 * time.Hour),
		NotAfter:              now.Add(365 * 24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &hostTestCa{certificate: certificate, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// A leaf for usage, valid around now: its certificate and key, PEM.
func (self *hostTestCa) issue(t testing.TB, name string, usage x509.ExtKeyUsage, now time.Time) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	if usage == x509.ExtKeyUsageServerAuth {
		template.DNSNames = []string{name}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, self.certificate, &key.PublicKey, self.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDer, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDer})
}

// A YAML file of literal blocks, in order.
func hostTestLiteralFile(fields ...[2]string) []byte {
	var buffer bytes.Buffer
	for _, field := range fields {
		fmt.Fprintf(&buffer, "%s: |\n", field[0])
		for _, line := range strings.Split(strings.TrimSpace(field[1]), "\n") {
			fmt.Fprintf(&buffer, "  %s\n", line)
		}
	}
	return buffer.Bytes()
}

// The world.
type hostTestWorld struct {
	t        testing.TB
	clock    *sidecartest.FakeClock
	metrics  *sidecartest.FakeMetrics
	serverCa *hostTestCa
	brokerCa *hostTestCa
	// the broker's client certificate and key, PEM, and as a pair
	brokerCertificatePem []byte
	brokerKeyPem         []byte
	brokerClient         tls.Certificate
	// the block's files
	serverFile []byte
	keysFile   []byte
	// the keys
	payerKey  *secp256k1.PrivateKey
	signerKey hpke.PrivateKey
}

// Bytes drawn from a label.
func hostTestBytes(label string) []byte {
	hash := sha256.Sum256([]byte("searchsignerhost test " + label))
	return hash[:]
}

func newHostTestWorld(t testing.TB) *hostTestWorld {
	t.Helper()
	clock := sidecartest.NewFakeClock(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	now := clock.Now()
	self := &hostTestWorld{
		t:        t,
		clock:    clock,
		metrics:  sidecartest.NewFakeMetrics(nil),
		serverCa: newHostTestCa(t, "signer ca", now),
		brokerCa: newHostTestCa(t, "broker ca", now),
	}
	serverCertificate, serverKey := self.serverCa.issue(t, hostTestServerName, x509.ExtKeyUsageServerAuth, now)
	self.serverFile = hostTestLiteralFile([2]string{"certificate", string(serverCertificate)}, [2]string{"key", string(serverKey)}, [2]string{"ca", string(self.brokerCa.pem)})
	self.brokerCertificatePem, self.brokerKeyPem = self.brokerCa.issue(t, "broker", x509.ExtKeyUsageClientAuth, now)
	brokerClient, err := tls.X509KeyPair(self.brokerCertificatePem, self.brokerKeyPem)
	if err != nil {
		t.Fatal(err)
	}
	self.brokerClient = brokerClient
	self.payerKey = secp256k1.PrivKeyFromBytes(hostTestBytes("payer"))
	if self.signerKey, err = hpke.MLKEM768X25519().DeriveKeyPair(hostTestBytes("signer")); err != nil {
		t.Fatal(err)
	}
	signerBytes, err := self.signerKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	self.keysFile = []byte("payer_key: " + hex.EncodeToString(self.payerKey.Serialize()) + "\nsigner_key: " + hex.EncodeToString(signerBytes) + "\n")
	return self
}

// The block's own files, as its vault would hand them over.
func (self *hostTestWorld) secretFile(name string) ([]byte, error) {
	switch name {
	case HostKeysFileName:
		return bytes.Clone(self.keysFile), nil
	case HostServerFileName:
		return bytes.Clone(self.serverFile), nil
	}
	return nil, errors.New("no such file")
}

// A database that answers nothing, for a host that never starts its signer.
type hostTestNoDb struct{}

func (hostTestNoDb) Db(ctx context.Context, callback func(conn operator.DbConn) error, options ...operator.DbOption) error {
	return errors.New("no database in this test")
}

func (hostTestNoDb) Tx(ctx context.Context, callback func(tx operator.DbTx) error, options ...operator.DbOption) error {
	return errors.New("no database in this test")
}

// Deps over the world, each given so nothing reads the vault: no database, a fake Redis keeping nothing, no Base
// source, signing off; db and redis replace the first two where given.
func (self *hostTestWorld) deps(db operator.Db) *HostDeps {
	if db == nil {
		db = hostTestNoDb{}
	}
	redis := sidecartest.NewFakeRedis(context.Background(), self.clock, nil, nil, nil)
	self.t.Cleanup(redis.Close)
	return &HostDeps{
		Db:    db,
		Redis: redis,
		RedisPersistence: func(ctx context.Context) (*searchsigner.SearchSignerRedisPersistence, error) {
			return &searchsigner.SearchSignerRedisPersistence{}, nil
		},
		SecretFile:     self.secretFile,
		BaseSources:    []searchsigner.SearchBaseSource{},
		SchemaReady:    func(ctx context.Context) (bool, string, error) { return false, "a test's database", nil },
		SigningEnabled: func() bool { return false },
		Clock:          self.clock,
		Metrics:        self.metrics,
	}
}

// The broker's client of the signer at address, as computeservice's SearchSignerClient builds its transport from
// compute-searchsigner-client.yml: TLS 1.3, its certificate, the signer's authority pinned, at the world's clock.
func (self *hostTestWorld) brokerTlsConfig() *tls.Config {
	roots := x509.NewCertPool()
	roots.AddCert(self.serverCa.certificate)
	return &tls.Config{
		Certificates: []tls.Certificate{self.brokerClient},
		RootCAs:      roots,
		ServerName:   hostTestServerName,
		MinVersion:   tls.VersionTLS13,
		Time:         self.clock.Now,
	}
}
