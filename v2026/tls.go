package server

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"math/big"
	"net"

	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/tls"

	// "crypto/elliptic"
	// "crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	// "crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"

	"github.com/urnetwork/glog/v2026"
)

// read tls host names from config
// load keys for the host names
//
// What is kept is by certificate, not by server name: one config per
// certificate, shared by every name it serves, and the names the vault has a
// directory for, so a name without one is answered from memory.
// A pair is read when the first of its names is asked for and kept until the
// process ends, so a renewed certificate takes a restart.
//
// The TLS that services terminate themselves, without the lb_alt front: the
// proxy service's https proxy and proxy api, and connect's own QUIC
// listeners. Every config takes TLS 1.3 only by default: a client that offers
// nothing newer than TLS 1.2 is refused with a protocol_version alert, as on
// the front. QUIC is TLS 1.3 whatever the floor. The proxy service keeps TLS
// 1.2 for now (DefaultProxyTransportTlsSettings).

func DefaultTransportTlsSettings() *TransportTlsSettings {
	return &TransportTlsSettings{
		EnableSelfSign: false,
		MinVersion:     tls.VersionTLS13,
	}
}

// The proxy service's settings: its https proxy and proxy api keep TLS 1.2
// as well as TLS 1.3 for now, while the hosted proxies' TLS 1.2 clients are
// found and told (owner, 2026-12-07: "1.3 where nothing breaks; keep 1.2 on
// api + proxy for now"; urnetwork_proxy_tls_requests_total showed about 17K
// TLS 1.2 requests in 5 hours on the https proxy and a few on the api). To
// make the proxy TLS 1.3 only, the proxy takes DefaultTransportTlsSettings.
func DefaultProxyTransportTlsSettings() *TransportTlsSettings {
	settings := DefaultTransportTlsSettings()
	settings.MinVersion = tls.VersionTLS12
	return settings
}

type TransportTlsSettings struct {
	EnableSelfSign  bool
	DefaultHostName string
	// the oldest version a client may negotiate: TLS 1.3. Zero means Go's
	// server default, which is TLS 1.2
	MinVersion uint16
}

// The most bytes a dns name has as text, without its last dot (RFC 1035
// 2.3.4). A longer server name is no host's.
const maxServerNameByteCount = 253

// The least time between two reads of the vault's tls names. A name without a
// pair causes one, so a pair that arrives later serves without a restart.
const tlsResourceNamesMinReadInterval = 1 * time.Minute

type TransportTls struct {
	allowedHosts map[string]bool

	settings *TransportTlsSettings

	// time.Now, or a test's clock
	now func() time.Time

	stateLock sync.Mutex

	// by the vault's name of the pair: a server name, or star.<its base> for
	// every name under it. nil for one of resourceNames without a complete pair
	resourceTlsConfigs map[string]*tls.Config
	// what the vault had a directory for under tls, with a complete pair or
	// not, at any read up to resourceNamesReadTime. A name stays when its
	// directory goes, so a certificate in use doesn't depend on a later read
	resourceNames         map[string]bool
	resourceNamesReadTime time.Time
	// by server name, which a self-signed certificate holds. Only with
	// EnableSelfSign, which no service sets
	selfSignedTlsConfigs map[string]*tls.Config
}

func NewTransportTlsFromConfigWithDefaults() (*TransportTls, error) {
	return NewTransportTlsFromConfig(DefaultTransportTlsSettings())
}

func NewTransportTlsFromConfig(settings *TransportTlsSettings) (*TransportTls, error) {
	r, err := Config.SimpleResource("tls.yml")
	if err != nil {
		return nil, err
	}

	c := r.Parse()
	allowedHostsAny := c["allowed_hosts"].([]any)
	allowedHosts := map[string]bool{}
	for _, allowedHostAny := range allowedHostsAny {
		allowedHosts[allowedHostAny.(string)] = true
	}

	return NewTransportTls(allowedHosts, settings), nil
}

func NewTransportTls(allowedHosts map[string]bool, settings *TransportTlsSettings) *TransportTls {
	return &TransportTls{
		allowedHosts:         allowedHosts,
		settings:             settings,
		now:                  time.Now,
		resourceTlsConfigs:   map[string]*tls.Config{},
		resourceNames:        map[string]bool{},
		selfSignedTlsConfigs: map[string]*tls.Config{},
	}
}

// Resolves both leaves independently, then intersects their ordered results by
// directory so a partial rotation cannot combine two generations. Common
// directories have the same relative resolver order, so certificate order
// selects the highest-precedence complete pair.
func tlsResourcePairPaths(resourceName string) (certPath string, keyPath string, ok bool) {
	certPaths, err := Vault.ResourcePaths(fmt.Sprintf("tls/%s/%s.crt", resourceName, resourceName))
	if err != nil {
		return
	}
	keyPaths, err := Vault.ResourcePaths(fmt.Sprintf("tls/%s/%s.key", resourceName, resourceName))
	if err != nil {
		return
	}
	directoryKeyPaths := map[string]string{}
	for _, candidateKeyPath := range keyPaths {
		directory := filepath.Dir(candidateKeyPath)
		if _, exists := directoryKeyPaths[directory]; !exists {
			directoryKeyPaths[directory] = candidateKeyPath
		}
	}
	for _, candidateCertPath := range certPaths {
		if candidateKeyPath, exists := directoryKeyPaths[filepath.Dir(candidateCertPath)]; exists {
			return candidateCertPath, candidateKeyPath, true
		}
	}
	return
}

var errTlsConfigForClientFailed = errors.New("a failure ended the handshake")

// Wraps a server's tls.Config.GetConfigForClient so that a failure in it is its own
// handshake's error. crypto/tls runs a quic handshake on a goroutine of its own, where
// nothing else contains it.
func ContainTlsConfigForClient(
	getConfigForClient func(*tls.ClientHelloInfo) (*tls.Config, error),
) func(*tls.ClientHelloInfo) (*tls.Config, error) {
	return func(clientHello *tls.ClientHelloInfo) (*tls.Config, error) {
		return HandleError2(func() (*tls.Config, error) {
			return getConfigForClient(clientHello)
		}, func() (*tls.Config, error) {
			return nil, errTlsConfigForClientFailed
		})
	}
}

func (self *TransportTls) GetTlsConfigForClient(clientHello *tls.ClientHelloInfo) (*tls.Config, error) {
	return ContainTlsConfigForClient(self.tlsConfigForClient)(clientHello)
}

func (self *TransportTls) tlsConfigForClient(clientHello *tls.ClientHelloInfo) (*tls.Config, error) {
	hostName := clientHello.ServerName
	if hostName == "" {
		hostName = self.settings.DefaultHostName
	}
	return self.GetTlsConfig(hostName)
}

func (self *TransportTls) GetTlsConfig(hostName string) (*tls.Config, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	// hostName is the client's SNI, so neither a log line nor a returned error
	// holds it: net/http writes a failed handshake's error to its ErrorLog, and
	// service output holds no client details (owner 2026-12-01: no logs, full
	// stop)
	glog.V(1).Infof("[tls]try\n")

	if maxServerNameByteCount < len(hostName) {
		return nil, fmt.Errorf("Server name not allowed.")
	}
	if tlsConfig, ok := self.selfSignedTlsConfigs[hostName]; ok {
		return tlsConfig.Clone(), nil
	}

	selfSigned := func() (*tls.Config, error) {
		glog.Infof("[tls]creating self-signed cert\n")

		organizationName := hostName
		// back-dated against clock skew, and valid for the same period ahead
		validFrom := 180 * 24 * time.Hour
		validFor := 180 * 24 * time.Hour
		certPemBytes, keyPemBytes, err := selfSign(
			[]string{hostName},
			organizationName,
			validFrom,
			validFor,
		)
		if err != nil {
			return nil, err
		}
		// X509KeyPair
		cert, err := tls.X509KeyPair(certPemBytes, keyPemBytes)

		tlsConfig := &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   self.settings.MinVersion,
		}

		self.selfSignedTlsConfigs[hostName] = tlsConfig
		return tlsConfig.Clone(), nil
	}

	if !self.allowedHosts[hostName] {
		allowed := false
		if baseName, ok := baseName(hostName); ok {
			allowed = self.allowedHosts["*."+baseName]
			for suffix := baseName; !allowed && ok; _, suffix, ok = strings.Cut(suffix, ".") {
				// a lookup runs for each server name a client sends, so the
				// trace is V(2), as the resolver's is
				glog.V(2).Infof("[tls]check wildcard suffix\n")
				allowed = self.allowedHosts["**."+suffix]
			}
		}
		if !allowed {
			if self.settings.EnableSelfSign {
				return selfSigned()
			} else {
				return nil, fmt.Errorf("Server name not allowed.")
			}
		}
	}

	tlsConfig, err := self.vaultTlsConfigWithLock(hostName)
	if err != nil {
		return nil, err
	}
	if tlsConfig == nil {
		if self.settings.EnableSelfSign {
			return selfSigned()
		} else {
			glog.Errorf("[tls]did not find tls config for the server name\n")
			return nil, fmt.Errorf("Missing lookup key for server name.")
		}
	}

	glog.V(1).Infof("[tls]found tls config\n")

	return tlsConfig.Clone(), nil
}

// The shared config of an allowed name's pair in the vault, or nil when the
// vault has none, with stateLock held.
func (self *TransportTls) vaultTlsConfigWithLock(hostName string) (*tls.Config, error) {
	tlsConfig, err := self.knownTlsConfigWithLock(hostName)
	if err != nil || tlsConfig != nil {
		return tlsConfig, err
	}
	now := self.now()
	if now.Before(self.resourceNamesReadTime.Add(tlsResourceNamesMinReadInterval)) {
		return nil, nil
	}
	maps.Copy(self.resourceNames, Vault.resourceDirectoryNames("tls"))
	self.resourceNamesReadTime = now
	// a pair that was incomplete is looked for again
	maps.DeleteFunc(self.resourceTlsConfigs, func(_ string, tlsConfig *tls.Config) bool {
		return tlsConfig == nil
	})
	return self.knownTlsConfigWithLock(hostName)
}

// The shared config of hostName's own pair, or else of its wildcard's, or nil
// when resourceNames has neither, with stateLock held.
func (self *TransportTls) knownTlsConfigWithLock(hostName string) (*tls.Config, error) {
	resourceNames := []string{hostName}
	if baseName, ok := baseName(hostName); ok {
		resourceNames = append(resourceNames, "star."+baseName)
	}
	for _, resourceName := range resourceNames {
		if !self.resourceNames[resourceName] {
			continue
		}
		tlsConfig, ok := self.resourceTlsConfigs[resourceName]
		if !ok {
			var err error
			tlsConfig, err = self.readTlsConfig(resourceName)
			if err != nil {
				return nil, err
			}
			self.resourceTlsConfigs[resourceName] = tlsConfig
		}
		if tlsConfig != nil {
			return tlsConfig, nil
		}
	}
	return nil, nil
}

// The config of a pair in the vault, or nil when the vault has no complete one.
func (self *TransportTls) readTlsConfig(resourceName string) (*tls.Config, error) {
	certPath, keyPath, ok := tlsResourcePairPaths(resourceName)
	if !ok {
		return nil, nil
	}
	certPemBytes, err := os.ReadFile(certPath)
	if err != nil {
		return nil, err
	}
	keyPemBytes, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}

	cert, err := tls.X509KeyPair(certPemBytes, keyPemBytes)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   self.settings.MinVersion,
	}, nil
}

func selfSign(
	hosts []string,
	organization string,
	validFrom time.Duration,
	validFor time.Duration,
) (
	certPemBytes []byte,
	keyPemBytes []byte,
	returnErr error,
) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	// priv, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		returnErr = err
		return
	}

	publicKey := func() any {
		switch k := any(privateKey).(type) {
		case *rsa.PrivateKey:
			return &k.PublicKey
		case *ecdsa.PrivateKey:
			return &k.PublicKey
		case ed25519.PrivateKey:
			return k.Public().(ed25519.PublicKey)
		default:
			return nil
		}
	}()

	// ECDSA, ED25519 and RSA subject keys should have the DigitalSignature
	// KeyUsage bits set in the x509.Certificate template
	keyUsage := x509.KeyUsageDigitalSignature
	// Only RSA subject keys should have the KeyEncipherment KeyUsage bits set. In
	// the context of TLS this KeyUsage is particular to RSA key exchange and
	// authentication.
	if _, isRSA := any(privateKey).(*rsa.PrivateKey); isRSA {
		keyUsage |= x509.KeyUsageKeyEncipherment
	}

	// validFrom back-dates the start against clock skew and validFor is how
	// long the certificate stays valid from now. Measuring validFor from
	// notBefore instead would let the back-dating consume the whole window:
	// equal values produced a certificate that had already expired when it
	// was created.
	notBefore := time.Now().Add(-validFrom)
	notAfter := time.Now().Add(validFor)

	serialNumberLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNumber, err := rand.Int(rand.Reader, serialNumberLimit)
	if err != nil {
		// log.Fatalf("Failed to generate serial number: %v", err)
		returnErr = err
		return
	}

	template := x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			Organization: []string{organization},
		},
		NotBefore: notBefore,
		NotAfter:  notAfter,

		KeyUsage:              keyUsage,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}

	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			template.IPAddresses = append(template.IPAddresses, ip)
		} else {
			template.DNSNames = append(template.DNSNames, h)
		}
	}

	// we hope the client is using tls1.3 which hides the self signed cert
	template.IsCA = true
	template.KeyUsage |= x509.KeyUsageCertSign

	derBytes, err := x509.CreateCertificate(rand.Reader, &template, &template, publicKey, privateKey)
	if err != nil {
		returnErr = err
		return
	}
	certPemBytes = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})

	privBytes, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		returnErr = err
		return
	}
	keyPemBytes = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privBytes})

	return
}

func baseName(hostName string) (string, bool) {
	glog.V(2).Infof("[tls]base name\n")
	if net.ParseIP(hostName) != nil {
		return "", false
	}
	parts := strings.SplitN(hostName, ".", 2)
	if len(parts) < 2 {
		return "", false
	}
	return parts[1], true
}
