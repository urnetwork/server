package nginx

// The front's encrypted client hello (ECH) keys (owner: s-tls;
// connect/ECH.md "Keys").
//
// The vault's ech/ech.yml holds the edge's keys and the public names they
// publish. A key is an hpke key pair and the ECHConfig clients encrypt their
// real ClientHello to; its public name is the outer name a censor sees in
// the clear:
//
//	public_names:
//	  - <every outer name a client may hold a config for>
//	keys:
//	  - config: <standard base64 of the marshalled ECHConfig>
//	    private_key: <standard base64 of the hpke private key>
//	    created: <RFC 3339 time>
//	    retry: <true: advertised; false: accepted only>
//
// Every key decrypts, so during a rotation's overlap the outgoing key and
// the new one are both accepted. Only the keys marked retry are advertised:
// as the retry configs of a rejection and in the config list header of the
// api names' responses (EchConfigListHeader). A rotation adds the new key
// unadvertised, deploys, advertises it in place of the old, deploys, and
// removes the old one after the overlap (`echctl`).
//
// Each public name needs a certificate: a client whose config the front
// can't open checks the rejection, and its retry configs, against the public
// name's certificate. It is ech/<name>.pem and ech/<name>.key beside the
// file when those are there, else the certificate the tls/ tree holds for the
// name by the fronted names' rule (findLatestTls), such as a wildcard over
// the public name's domain, read as the certificate store reads it. A file
// with no keys still serves those certificates, so the clients still holding
// a config are told, authenticated, that the edge has no ECH (a rejection
// with no retry configs), and dial without it. That is the rollback: empty
// the keys and keep the file.
//
// The ech/ files are outside the tls/ tree on purpose: nothing there is a
// fronted name's certificate, so no other lookup, the JWT signing key's
// included, can ever pick one up. A public name must not be a name the
// route table serves exactly (checkEchPublicNames), whose own certificate
// and protocols it would take over.
//
// Keys and certificates load once, at start, as the fronted names'
// certificates do (tls.go); a change takes effect on the next connect
// deploy. No error quotes the file's content.

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/connect/v2026"
)

// The vault resource of the front's ECH keys, and the directory of the
// public names' certificates.
const (
	EchKeyFileResource   = "ech/ech.yml"
	EchCertificateFolder = "ech"
)

// The bounds of ech.yml: a key file holds the keys of one rotation's
// overlap and a few spare.
const (
	echKeyFileMaxBytes    = 64 * 1024
	echKeyMaxCount        = 8
	echPublicNameMaxCount = 4
)

// The response header in which the front sends the api names' clients the
// configs it advertises (connect.EchConfigListHeader).
const EchConfigListHeader = connect.EchConfigListHeader

// One key of ech.yml as the file writes it.
type EchKeyFileKey struct {
	Config     string    `yaml:"config"`
	PrivateKey string    `yaml:"private_key"`
	Created    time.Time `yaml:"created"`
	Retry      bool      `yaml:"retry"`
}

// ech.yml as the file writes it (EchKeyFileResource).
type EchKeyFile struct {
	PublicNames []string        `yaml:"public_names"`
	Keys        []EchKeyFileKey `yaml:"keys"`
}

// One key of a checked file.
type EchKey struct {
	Config     *connect.EchConfig
	PrivateKey []byte
	Created    time.Time
	Retry      bool
}

// A checked ech.yml: every key's config is one a Go client can use, its
// private key is the config's, its public name is listed, and config ids are
// distinct. Read-only once parsed.
type EchKeyFileContents struct {
	PublicNames []string
	Keys        []*EchKey
}

// Parses and checks ech.yml's content. Errors name the field and the key's
// index, never a value.
func ParseEchKeyFile(raw []byte) (*EchKeyFileContents, error) {
	return parseEchKeyFile(raw, EchKeyFileResource)
}

// Parses and checks a key file in ech.yml's format, its errors naming
// resource.
func parseEchKeyFile(raw []byte, resource string) (*EchKeyFileContents, error) {
	if echKeyFileMaxBytes < len(raw) {
		return nil, fmt.Errorf("%s: over %d bytes", resource, echKeyFileMaxBytes)
	}
	var file EchKeyFile
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(&file); err != nil && err != io.EOF {
		// a yaml error can quote the content
		return nil, fmt.Errorf("%s: not the expected fields", resource)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("%s: more than one document", resource)
	}

	if len(file.PublicNames) == 0 {
		return nil, fmt.Errorf("%s: no public names", resource)
	}
	if echPublicNameMaxCount < len(file.PublicNames) {
		return nil, fmt.Errorf("%s: more than %d public names", resource, echPublicNameMaxCount)
	}
	contents := &EchKeyFileContents{}
	for i, publicName := range file.PublicNames {
		if !connect.EchPublicNameValid(publicName) || publicName != strings.ToLower(publicName) {
			return nil, fmt.Errorf("%s: public name %d is not a lowercase dotted dns name", resource, i)
		}
		if slices.Contains(contents.PublicNames, publicName) {
			return nil, fmt.Errorf("%s: public name %d is listed twice", resource, i)
		}
		contents.PublicNames = append(contents.PublicNames, publicName)
	}
	if echKeyMaxCount < len(file.Keys) {
		return nil, fmt.Errorf("%s: more than %d keys", resource, echKeyMaxCount)
	}
	configIds := []uint8{}
	for i, fileKey := range file.Keys {
		configBytes, err := base64.StdEncoding.DecodeString(fileKey.Config)
		if err != nil {
			return nil, fmt.Errorf("%s: key %d config is not standard base64", resource, i)
		}
		config, err := connect.ParseEchConfig(configBytes)
		if err != nil {
			return nil, fmt.Errorf("%s: key %d config: %w", resource, i, err)
		}
		if err := config.Usable(); err != nil {
			return nil, fmt.Errorf("%s: key %d config is not usable: %w", resource, i, err)
		}
		if !slices.Contains(contents.PublicNames, config.PublicName) {
			return nil, fmt.Errorf("%s: key %d config's public name is not listed", resource, i)
		}
		if slices.Contains(configIds, config.ConfigId) {
			return nil, fmt.Errorf("%s: key %d config id %d is another key's", resource, i, config.ConfigId)
		}
		configIds = append(configIds, config.ConfigId)
		privateKey, err := base64.StdEncoding.DecodeString(fileKey.PrivateKey)
		if err != nil {
			return nil, fmt.Errorf("%s: key %d private key is not standard base64", resource, i)
		}
		if err := connect.EchKeyMatchesConfig(config, privateKey); err != nil {
			return nil, fmt.Errorf("%s: key %d private key is not its config's", resource, i)
		}
		if fileKey.Created.IsZero() {
			return nil, fmt.Errorf("%s: key %d has no created time", resource, i)
		}
		contents.Keys = append(contents.Keys, &EchKey{
			Config:     config,
			PrivateKey: privateKey,
			Created:    fileKey.Created,
			Retry:      fileKey.Retry,
		})
	}
	return contents, nil
}

// The front's ECH keys and the certificates of their public names, ready to
// serve. Read-only once loaded, so safe for concurrent use.
type EchKeySet struct {
	// every key, for the base configs to decrypt with, the advertised ones
	// marked SendAsRetry
	keys []tls.EncryptedClientHelloKey
	// the public names' certificates, by name
	publicNameCertificates map[string]*tls.Certificate
	publicNames            []string
	// the config list of the advertised keys, nil for none, and its standard
	// base64 for the header
	configList        []byte
	encodedConfigList string
	retryKeyCount     int
	newestKeyTime     time.Time
	// the earliest NotAfter of the public names' certificates
	earliestCertificateExpiry time.Time
}

// Builds the key set of a checked file, with each public name's
// certificate and key in PEM. A certificate must match its key and cover its
// name.
func NewEchKeySet(contents *EchKeyFileContents, certificatePems map[string][]byte, keyPems map[string][]byte) (*EchKeySet, error) {
	keySet := &EchKeySet{
		publicNameCertificates: map[string]*tls.Certificate{},
		publicNames:            slices.Clone(contents.PublicNames),
	}
	for _, publicName := range contents.PublicNames {
		certificate, err := tls.X509KeyPair(certificatePems[publicName], keyPems[publicName])
		if err != nil {
			return nil, fmt.Errorf("ech certificate for public name %s: %w", publicName, err)
		}
		leaf, err := x509.ParseCertificate(certificate.Certificate[0])
		if err != nil {
			return nil, fmt.Errorf("ech certificate for public name %s: %w", publicName, err)
		}
		if err := leaf.VerifyHostname(publicName); err != nil {
			return nil, fmt.Errorf("ech certificate for public name %s doesn't cover it (it lists %s)", publicName, strings.Join(leaf.DNSNames, ", "))
		}
		certificate.Leaf = leaf
		keySet.publicNameCertificates[publicName] = &certificate
		if keySet.earliestCertificateExpiry.IsZero() || leaf.NotAfter.Before(keySet.earliestCertificateExpiry) {
			keySet.earliestCertificateExpiry = leaf.NotAfter
		}
	}
	retryConfigs := [][]byte{}
	for _, key := range contents.Keys {
		keySet.keys = append(keySet.keys, tls.EncryptedClientHelloKey{
			Config:      slices.Clone(key.Config.Raw),
			PrivateKey:  slices.Clone(key.PrivateKey),
			SendAsRetry: key.Retry,
		})
		if key.Retry {
			retryConfigs = append(retryConfigs, key.Config.Raw)
			keySet.retryKeyCount += 1
		}
		if key.Created.After(keySet.newestKeyTime) {
			keySet.newestKeyTime = key.Created
		}
	}
	if 0 < len(retryConfigs) {
		configList, err := connect.MarshalEchConfigList(retryConfigs)
		if err != nil {
			return nil, err
		}
		keySet.configList = configList
		keySet.encodedConfigList = connect.EncodeEchConfigList(configList)
	}
	return keySet, nil
}

// Loads the key set from the vault: ech.yml from keyFilePath, and each public
// name's certificate and key from resolve, which maps a vault resource to
// its path, else from the tls/ tree of the vault at vaultDir for env, as
// LoadCertificateStore finds a name's pair. Nil when keyFilePath is empty,
// the vault holding no ech.yml.
func LoadEchKeySet(keyFilePath string, resolve func(resource string) (string, error), vaultDir string, env string) (*EchKeySet, error) {
	if keyFilePath == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(keyFilePath)
	if err != nil {
		return nil, fmt.Errorf("%s: unreadable", EchKeyFileResource)
	}
	contents, err := ParseEchKeyFile(raw)
	if err != nil {
		return nil, err
	}
	certificatePems := map[string][]byte{}
	keyPems := map[string][]byte{}
	for _, publicName := range contents.PublicNames {
		// the pair beside ech.yml, when both are there
		pemResource := EchCertificateFolder + "/" + publicName + ".pem"
		keyResource := EchCertificateFolder + "/" + publicName + ".key"
		pemPath, pemErr := resolve(pemResource)
		keyPath, keyErr := resolve(keyResource)
		if pemErr != nil || keyErr != nil {
			tlsFiles, err := findLatestTls(tlsHomes(vaultDir, env), publicName)
			if err != nil {
				return nil, fmt.Errorf("ech certificate for public name %s: neither %s and %s nor a tls/ pair: %w", publicName, pemResource, keyResource, err)
			}
			pemPath, keyPath = tlsFiles.pemPath, tlsFiles.keyPath
		}
		certificatePem, err := os.ReadFile(pemPath)
		if err != nil {
			return nil, fmt.Errorf("ech certificate for public name %s: %s unreadable", publicName, pemPath)
		}
		keyPem, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, fmt.Errorf("ech certificate for public name %s: %s unreadable", publicName, keyPath)
		}
		certificatePems[publicName] = certificatePem
		keyPems[publicName] = keyPem
	}
	return NewEchKeySet(contents, certificatePems, keyPems)
}

// Refuses a key set with a public name the route table serves exactly: the
// public name's certificate and protocols would take that name's place. A
// public name under a served wildcard is fine, and served as the public
// name.
func checkEchPublicNames(keySet *EchKeySet, matcher *nameMatcher) error {
	if keySet == nil {
		return nil
	}
	for _, publicName := range keySet.publicNames {
		if match, ok := matcher.match(publicName); ok && match.name == publicName {
			return fmt.Errorf("lbalt front: the ech public name %s is a name the route table serves", publicName)
		}
	}
	return nil
}

// The public names, in the file's order.
func (self *EchKeySet) PublicNames() []string {
	return slices.Clone(self.publicNames)
}

// Every key and the advertised ones.
func (self *EchKeySet) KeyCounts() (keyCount int, retryKeyCount int) {
	return len(self.keys), self.retryKeyCount
}

// The newest key's created time, zero without keys.
func (self *EchKeySet) NewestKeyTime() time.Time {
	return self.newestKeyTime
}

// The earliest NotAfter of the public names' certificates.
func (self *EchKeySet) EarliestCertificateExpiry() time.Time {
	return self.earliestCertificateExpiry
}

// The advertised config list in standard base64, "" when no key is
// advertised.
func (self *EchKeySet) EncodedConfigList() string {
	return self.encodedConfigList
}

// The keys as a tls config takes them, a copy of the slice.
func (self *EchKeySet) encryptedClientHelloKeys() []tls.EncryptedClientHelloKey {
	return slices.Clone(self.keys)
}

// The certificate of a public name, normalized as nginx's $host is, or
// false.
func (self *EchKeySet) publicNameCertificate(name string) (*tls.Certificate, bool) {
	certificate, ok := self.publicNameCertificates[name]
	return certificate, ok
}

// What a completed handshake did with ECH, as the front's ECH metric labels
// it: accepted, when the front opened the client's config; rejected, when
// the client offered a config the front could not open and got the
// rejection and the retry configs, which a completed handshake with a
// public name as its server name is; and false for every other handshake,
// one with no ECH and a browser's GREASE included.
func (self *EchKeySet) HandshakeResult(state tls.ConnectionState) (string, bool) {
	if state.ECHAccepted {
		return EchHandshakeResultAccepted, true
	}
	if self == nil {
		return "", false
	}
	if name, ok := normalizeHost(state.ServerName); ok && slices.Contains(self.publicNames, name) {
		return EchHandshakeResultRejected, true
	}
	return "", false
}

// The results of EchKeySet.HandshakeResult.
const (
	EchHandshakeResultAccepted = "accepted"
	EchHandshakeResultRejected = "rejected"
)
