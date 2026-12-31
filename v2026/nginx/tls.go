package nginx

// Certificates and TLS configs for the fronted names (owner: s-tls; D6, D9).
//
// Certificates load once, at start, before the block reports ready; a new
// certificate takes effect on the next connect deploy (D6, rotation (a)). The
// lookup is warpctl's findLatestTls, over every vault layout a block can see:
// the build machine's <vault>/<env>/tls and <vault>/all/tls, and the flat
// <vault>/tls a host has, which xops merges from both. Each key must match
// its certificate, as nginx requires too: OpenSSL's SSL_CTX_use_PrivateKey
// checks the key against the certificate loaded before it ("key values
// mismatch"), and nginx then refuses its configuration. The store checks one
// thing nginx never did: each certificate's SANs cover the name it serves.
//
// A leaf outside its validity window is loaded and served all the same, as
// nginx and warpctl load it: neither reads a NotAfter, so a lapsed pair
// fails only its own names' clients. Refusing it would stop every connect
// block of an lb_alt host at its next start over one name. The load logs
// each such name instead, the front's certificate expiry metric and
// X-UR-Front-Cert-Expiry show the earliest NotAfter, a lapsed one included,
// and NotValidNames lists them.
//
// The two base configs are built once and shared by every socket of the
// block, so Go's automatic per-process session ticket keys span all of them
// (D6c). crypto/tls takes the ticket keys from the config a listener was
// built with unless the config its GetConfigForClient returns sets keys of its
// own (Config.ticketKeys, crypto/tls common.go), and no config here sets any.
// quic-go under go1.27 uses the listener's config without cloning it
// (quic-go's internal/handshake/tls_config_go127.go). So a ticket
// resumes on any socket of the process, and on no other process; unless
// TlsSettings.SessionTicketSecrets is set, when the two base configs hold the
// day's keys those secrets derive, which every front holding them shares
// (tls_ticket.go; LBALT.md D6c, amended 2026-11-20).

import (
	"cmp"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coreos/go-semver/semver"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// ALPN protocol ids (RFC 7301's registry).
const (
	tlsNextProtoHttp1 = "http/1.1"
	tlsNextProtoH2    = "h2"
	tlsNextProtoH3    = "h3"
)

// The text of ErrTlsNoCertificate, which connect's error log reads to label
// the failed handshake.
const TlsNoCertificateMessage = "lbalt: no certificate for the server name"

// The handshake error when the front has no certificate for a ClientHello:
// on QUIC a missing, invalid or unknown server name, and on TCP any name the
// default server can't stand in for. It names no server name, since the
// client chose it. crypto/tls answers it with internal_error. Under QUIC,
// quic-go closes the connection with a local CRYPTO_ERROR 0x150 whose error
// wraps this one, so errors.Is finds it in the connection's close cause,
// which connect's QUIC handshake reasons read.
var ErrTlsNoCertificate = errors.New(TlsNoCertificateMessage)

// The class a QUIC ClientHello's server name is counted under when the front
// doesn't serve it on QUIC, so its handshake fails. A served name is counted
// under its NameClass.
const (
	// alt, alt-v4 or alt-v6 as the first label, on any domain: the names of
	// the retired alt, which older clients still present
	tlsQuicNameClassAlt = "alt"
	// any other name the front doesn't serve
	tlsQuicNameClassUnknown = "unknown"
	// no name, or one nginx's rule refuses (normalizeHost)
	tlsQuicNameClassNone = "none"
	// an ECH public name: a client whose config the front could not open,
	// which completes its handshake under the public name's certificate to
	// read the retry configs, or a probe (ech.go)
	tlsQuicNameClassEch = "ech"
)

// The port a QUIC ClientHello arrived on, as the ClientHello metric labels
// it: connect's port kinds (connect/front.go), told apart by the route table's
// listen ports.
const (
	tlsQuicPortQuic   = "quic"
	tlsQuicPortWhodis = "whodis"
	// any other local port, or a ClientHello with no local address
	tlsQuicPortOther = "other"
)

// The interface label of a QUIC ClientHello whose local address is no route
// table interface's, or that has none. Every other ClientHello is labeled
// with its interface's name.
const tlsQuicInterfaceOther = "other"

// Every served name's certificate and key. Read-only once loaded, so safe
// for concurrent use.
type CertificateStore struct {
	// the pair serving each served name, keyed as the route table writes it
	// (a wildcard as *.b.c). Names whose files are the same share one pair.
	nameCertificates map[string]*tls.Certificate
	// the pairs of the served wildcards, each *.b.c keyed by its base b.c
	wildcardBaseCertificates map[string]*tls.Certificate
	// the longest base in wildcardBaseCertificates, in bytes: no longer part
	// of a name can match, so certificate looks none up
	maxWildcardBaseLength int
	// the earliest NotAfter of the leaves
	earliestExpiry time.Time
}

// Loads a certificate and key pair for every name the route table serves
// (RouteTable.ServedNames), by warpctl's findLatestTls rule (findLatestTls
// below) over <vault>/<env>/tls, then <vault>/all/tls, then the flat host
// layout <vault>/tls. Each name then needs:
//   - a key that matches its certificate;
//   - a leaf whose SANs cover the name. An exact name, found in its own
//     directory, a star.<parent> one or its parent's, must verify as the
//     leaf's host name. A wildcard *.x must be a SAN itself, since it serves
//     every label under x.
//
// Any miss fails, naming the server name, so a block never reports ready
// without every certificate. A leaf not valid now is no miss: it is loaded,
// as nginx loads it, and logged at error level with its name and path. env
// names the vault's environment directory.
func LoadCertificateStore(vaultDir string, env string, routeTable *RouteTable) (*CertificateStore, error) {
	if env == "" || env == "." || env == ".." || strings.ContainsAny(env, `/\`) {
		return nil, fmt.Errorf("certificates: env %q is not a vault directory name", env)
	}
	tlsHomes := tlsHomes(vaultDir, env)
	now := time.Now()

	// whether leaf covers name, the server name it serves
	checkCovers := func(leaf *x509.Certificate, name string) error {
		if strings.HasPrefix(name, "*.") {
			// only the wildcard SAN covers every label under the base: an
			// exact SAN under it covers only itself
			hasWildcard := slices.ContainsFunc(leaf.DNSNames, func(dnsName string) bool {
				return strings.EqualFold(dnsName, name)
			})
			if !hasWildcard {
				return fmt.Errorf("lists no subject alternative name %s (it lists %s)", name, strings.Join(leaf.DNSNames, ", "))
			}
			return nil
		}
		if err := leaf.VerifyHostname(name); err != nil {
			return fmt.Errorf("doesn't cover the name (it lists %s)", strings.Join(leaf.DNSNames, ", "))
		}
		return nil
	}

	// each pair loads once, however many names share it
	pemPathCertificates := map[string]*tls.Certificate{}
	loadPair := func(tlsFiles *tlsVaultFiles) (*tls.Certificate, error) {
		if certificate, ok := pemPathCertificates[tlsFiles.pemPath]; ok {
			return certificate, nil
		}
		pemBytes, err := os.ReadFile(tlsFiles.pemPath)
		if err != nil {
			return nil, err
		}
		keyBytes, err := os.ReadFile(tlsFiles.keyPath)
		if err != nil {
			return nil, err
		}
		// refuses a key that doesn't match the leaf's public key
		certificate, err := tls.X509KeyPair(pemBytes, keyBytes)
		if err != nil {
			return nil, fmt.Errorf("%s and %s: %w", tlsFiles.pemPath, tlsFiles.keyPath, err)
		}
		leaf, err := x509.ParseCertificate(certificate.Certificate[0])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", tlsFiles.pemPath, err)
		}
		certificate.Leaf = leaf
		pemPathCertificates[tlsFiles.pemPath] = &certificate
		return &certificate, nil
	}

	certificateStore := &CertificateStore{
		nameCertificates:         map[string]*tls.Certificate{},
		wildcardBaseCertificates: map[string]*tls.Certificate{},
	}
	for _, name := range routeTable.ServedNames() {
		tlsFiles, err := findLatestTls(tlsHomes, name)
		if err != nil {
			return nil, fmt.Errorf("certificate for %s: %w", name, err)
		}
		certificate, err := loadPair(tlsFiles)
		if err != nil {
			return nil, fmt.Errorf("certificate for %s: %w", name, err)
		}
		if err := checkCovers(certificate.Leaf, name); err != nil {
			return nil, fmt.Errorf("certificate for %s: %s %w", name, tlsFiles.pemPath, err)
		}
		if !certificateValidAt(certificate.Leaf, now) {
			glog.Errorf(
				"[front]certificate for %s: %s is valid only from %s to %s, and serves as nginx would serve it\n",
				name,
				tlsFiles.pemPath,
				certificate.Leaf.NotBefore.UTC().Format(time.RFC3339),
				certificate.Leaf.NotAfter.UTC().Format(time.RFC3339),
			)
		}

		certificateStore.nameCertificates[name] = certificate
		if base, ok := strings.CutPrefix(name, "*."); ok {
			certificateStore.wildcardBaseCertificates[base] = certificate
			certificateStore.maxWildcardBaseLength = max(certificateStore.maxWildcardBaseLength, len(base))
		}
		if certificateStore.earliestExpiry.IsZero() || certificate.Leaf.NotAfter.Before(certificateStore.earliestExpiry) {
			certificateStore.earliestExpiry = certificate.Leaf.NotAfter
		}
	}
	return certificateStore, nil
}

// The earliest NotAfter of the loaded certificates, reported in
// X-UR-Front-Cert-Expiry: in the past when a served name's leaf has lapsed.
func (self *CertificateStore) EarliestExpiry() time.Time {
	return self.earliestExpiry
}

// The served names, as the route table writes them, whose leaf isn't valid
// at now, sorted: expired, or not yet valid. Their clients fail to verify
// the certificate, as they would through nginx.
func (self *CertificateStore) NotValidNames(now time.Time) []string {
	notValidNames := []string{}
	for name, certificate := range self.nameCertificates {
		if !certificateValidAt(certificate.Leaf, now) {
			notValidNames = append(notValidNames, name)
		}
	}
	slices.Sort(notValidNames)
	return notValidNames
}

// Whether a leaf is valid at now, within its NotBefore and NotAfter, both
// included, as crypto/x509 verifies.
func certificateValidAt(leaf *x509.Certificate, now time.Time) bool {
	return !now.Before(leaf.NotBefore) && !now.After(leaf.NotAfter)
}

// The certificate for a served name as the route table writes it (a wildcard
// as *.b.c), or for a normalized name that a served wildcard covers, by
// nginx's rule: one or more leading labels, the longest wildcard first. False
// for any other name. A long name costs no more than a short one, as in
// nameMatcher.match.
func (self *CertificateStore) certificate(name string) (*tls.Certificate, bool) {
	if certificate, ok := self.nameCertificates[name]; ok {
		return certificate, true
	}
	for base := range wildcardBases(name, self.maxWildcardBaseLength) {
		if certificate, ok := self.wildcardBaseCertificates[base]; ok {
			return certificate, true
		}
	}
	return nil, false
}

// The homes findLatestTls searches in a vault for env, in order: the build
// machine's <vault>/<env> and <vault>/all, then the flat <vault> a host has,
// which xops merges from both.
func tlsHomes(vaultDir string, env string) []string {
	return []string{
		filepath.Join(vaultDir, env),
		filepath.Join(vaultDir, "all"),
		vaultDir,
	}
}

// The files of one certificate and key pair in the vault.
type tlsVaultFiles struct {
	// <home>/tls/<version>/<dir>/<dir>.pem: the leaf, then its chain
	pemPath string
	// <home>/tls/<version>/<dir>/<dir>.key
	keyPath string
}

// The pair warpctl's findLatestTls (warp/warpctl/config.go:910-988) picks for
// a served name, with the fallbacks of NewNginxConfig (:841-895), over
// tlsHomes in order.
//
// The directories a name's pair may live in come first, in order:
//   - a wildcard *.x: star.x only;
//   - any other name: its own; then, for a name of more than two labels,
//     star.<parent> and <parent>, whose certificates must list the name
//     (LoadCertificateStore checks, where warpctl didn't).
//
// For each directory in turn, each home in turn is searched, and the first
// home that has the directory decides. In <home>/tls, a candidate is a
// subdirectory, not a symlink, whose name parses as semver (coreos
// go-semver, as warpctl) and which holds both <dir>/<dir>.pem and
// <dir>/<dir>.key. The latest candidate wins: by Major, Minor and Patch, then
// Metadata in string order, with PreRelease ignored (warpctl's
// semverCmpWithBuild, util.go:298-313). Each name takes its own latest, so
// two names can come from different versions.
//
// On a tie, which warpctl breaks by map order, the greatest directory name
// wins: the one warpctl's map keeps when two names parse to the same version.
// warpctl's flat-file fallback, a <home>/<dir>/<dir>.pem with no version
// directory, is not ported: it returned a path missing its directory.
func findLatestTls(tlsHomes []string, name string) (*tlsVaultFiles, error) {
	dirNames := []string{}
	if base, ok := strings.CutPrefix(name, "*."); ok {
		dirNames = append(dirNames, "star."+base)
	} else {
		dirNames = append(dirNames, name)
		if labels := strings.Split(name, "."); 2 < len(labels) {
			parent := strings.Join(labels[1:], ".")
			dirNames = append(dirNames, "star."+parent, parent)
		}
	}

	// the latest version directory of tlsHome/tls holding dirName's pair
	findIn := func(tlsHome string, dirName string) (*tlsVaultFiles, bool) {
		versionsPath := filepath.Join(tlsHome, "tls")
		entries, err := os.ReadDir(versionsPath)
		if err != nil {
			return nil, false
		}
		hasFile := func(path string) bool {
			_, err := os.Stat(path)
			return err == nil
		}
		var latestVersion *semver.Version
		var latestTlsFiles *tlsVaultFiles
		// ReadDir sorts by name, so a later candidate that ties replaces the
		// earlier
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			version, err := semver.NewVersion(entry.Name())
			if err != nil {
				continue
			}
			tlsFiles := &tlsVaultFiles{
				pemPath: filepath.Join(versionsPath, entry.Name(), dirName, dirName+".pem"),
				keyPath: filepath.Join(versionsPath, entry.Name(), dirName, dirName+".key"),
			}
			if !hasFile(tlsFiles.pemPath) || !hasFile(tlsFiles.keyPath) {
				continue
			}
			if latestVersion != nil {
				order := cmp.Or(
					cmp.Compare(version.Major, latestVersion.Major),
					cmp.Compare(version.Minor, latestVersion.Minor),
					cmp.Compare(version.Patch, latestVersion.Patch),
					strings.Compare(version.Metadata, latestVersion.Metadata),
				)
				if order < 0 {
					continue
				}
			}
			latestVersion = version
			latestTlsFiles = tlsFiles
		}
		return latestTlsFiles, latestTlsFiles != nil
	}

	for _, dirName := range dirNames {
		for _, tlsHome := range tlsHomes {
			if tlsFiles, ok := findIn(tlsHome, dirName); ok {
				return tlsFiles, nil
			}
		}
	}
	versionsPaths := []string{}
	for _, tlsHome := range tlsHomes {
		versionsPaths = append(versionsPaths, filepath.Join(tlsHome, "tls"))
	}
	return nil, fmt.Errorf(
		"no version directory holds both <dir>/<dir>.pem and <dir>/<dir>.key for %s under %s",
		strings.Join(dirNames, ", "),
		strings.Join(versionsPaths, ", "),
	)
}

// The protocols to advertise to one QUIC client: its offer intersected with
// h3, the one protocol the front speaks on QUIC, or nil when they share none
// (alt's negotiableNextProtos, alt/alt.go:376-387). RFC 9001 makes a QUIC
// server that advertises any protocol refuse a client that offers none, and
// raw-QUIC connect offers none, so advertising h3 to every client would shut
// connect out.
func quicNegotiableNextProtos(offeredNextProtos []string) []string {
	nextProtos := []string{}
	for _, nextProto := range []string{tlsNextProtoH3} {
		if slices.Contains(offeredNextProtos, nextProto) {
			nextProtos = append(nextProtos, nextProto)
		}
	}
	if len(nextProtos) == 0 {
		return nil
	}
	return nextProtos
}

// Builds the front's two base configs, each the long-lived config every
// socket of its kind serves through (D6c).
//
// Every config a handshake gets comes from GetConfigForClient, and all of
// them are built here, once: one per served name and protocol answer, with
// the name's certificate (certificateStore.certificate) and settings'
// versions, suites and groups. None sets ticket keys, so crypto/tls uses the
// base's. Server names are normalized first (normalizeHost) and matched by
// matcher. certificateStore and matcher come from the same table; a served
// name the store lacks is treated as unknown.
//
// tlsConfig serves TCP 443. A served name gets its certificate and ALPN by
// class (D9): http/1.1 only for connect names, whose websocket and H1+
// carriers need it, and h2 then http/1.1 for the rest, as nginx prefers. A
// missing, invalid or unknown SNI gets the default server, nginx's first lb
// server: defaultName's certificate, with h2 and http/1.1. An SNI ending in a
// dot is none of these: crypto/tls refuses its ClientHello with decode_error
// before GetConfigForClient runs, where nginx drops the dot and serves the
// name (RFC 6066 forbids the dot). A client offering protocols but none of
// these is refused with an alert, as nginx refuses it, though nginx also
// selects http/1.0 and http/0.9, which the front refuses; one offering none
// gets HTTP/1.1.
//
// quicTlsConfig serves QUIC, and ports alt's tlsConfigForClient
// (alt/alt.go:356-374): a served name gets its certificate, and the ALPN is
// quicNegotiableNextProtos of the client's offer, so raw-QUIC connect without
// ALPN still passes. Every served name completes its handshake, and connect's
// dispatch refuses any but connect and api names with 0x1000. A missing,
// invalid or unknown SNI gets no certificate, as in alt, so its handshake
// fails. QUIC itself requires TLS 1.3.
//
// tlsConfig reads each ClientHello's offer (TlsClientOffer) into the slot its
// handshake's context carries, when it carries one (NewTlsListener), with the
// class of its server name: a served name's class, none for no name, and
// unknown for any other name.
//
// quicTlsConfig counts every ClientHello it reads in metrics'
// quicClientHellos, once each, since crypto/tls calls GetConfigForClient once
// per handshake, a HelloRetryRequest's included: by the interface whose
// address its local address is among interfaces, by the port kind its local
// port is among listen's ports, by its name's class, and by whether it offered
// h3. A failed handshake of a name the front doesn't serve is counted only
// there: quic-go accepts a connection once the client's transport parameters
// are read, after GetConfigForClient, so connect's dispatch never sees it.
// Neither the name nor an address ever reaches a label.
//
// Early data stays off (D9): Go's TLS never accepts it over TCP, and on QUIC
// tickets carry it only when connect's public quic.Config allows 0-RTT,
// which it doesn't.
//
// With settings' SessionTicketSecrets, both bases hold the shared keys of
// the day now reads (tlsTicketKeys), refreshed by each handshake's
// GetConfigForClient, and a TCP client that offers no TLS 1.3 gets a config
// that issues and accepts no ticket: one built alongside each per-name
// config and the default server's. Without them, nothing sets keys.
//
// The oldest version is settings' MinVersion for every config, and TLS 1.2
// for the configs of tls12Names, the served names that still take it
// (tls12NamesOf). crypto/tls chooses the version with the config
// GetConfigForClient returns, so the floor is the name's.
func newTlsConfigs(
	certificateStore *CertificateStore,
	matcher *nameMatcher,
	defaultName string,
	listen *RouteListen,
	interfaces []*RouteInterface,
	settings *TlsSettings,
	tls12Names map[string]bool,
	metrics *frontMetrics,
	now func() time.Time,
) (tlsConfig *tls.Config, quicTlsConfig *tls.Config) {
	newNameTlsConfig := func(name string, certificate *tls.Certificate, nextProtos []string) *tls.Config {
		minVersion := settings.MinVersion
		if tls12Names[name] && (minVersion == 0 || tls.VersionTLS12 < minVersion) {
			minVersion = tls.VersionTLS12
		}
		return &tls.Config{
			Certificates:     []tls.Certificate{*certificate},
			NextProtos:       nextProtos,
			MinVersion:       minVersion,
			CipherSuites:     slices.Clone(settings.CipherSuites),
			CurvePreferences: slices.Clone(settings.CurvePreferences),
		}
	}
	// nil without secrets
	ticketKeys := newTlsTicketKeys(settings.SessionTicketSecrets, now)
	// a name's config for a TCP client offering no TLS 1.3 while the keys are
	// shared: no ticket issued or accepted
	newNoTicketNameTlsConfig := func(name string, certificate *tls.Certificate, nextProtos []string) *tls.Config {
		nameTlsConfig := newNameTlsConfig(name, certificate, nextProtos)
		nameTlsConfig.SessionTicketsDisabled = true
		return nameTlsConfig
	}
	// connect names serve their websocket and H1+ carriers over h1 only
	connectNextProtos := []string{tlsNextProtoHttp1}
	// nginx's order for every other name, and for the default server
	otherNextProtos := []string{tlsNextProtoH2, tlsNextProtoHttp1}

	tcpNameTlsConfigs := map[string]*tls.Config{}
	// for a TCP client offering no TLS 1.3 while the keys are shared
	tcpNoTicketNameTlsConfigs := map[string]*tls.Config{}
	// for a QUIC client that offers h3, and for one that doesn't
	quicH3NameTlsConfigs := map[string]*tls.Config{}
	quicRawNameTlsConfigs := map[string]*tls.Config{}
	for _, match := range matcher.servedMatches() {
		certificate, ok := certificateStore.certificate(match.name)
		if !ok {
			continue
		}
		tcpNextProtos := otherNextProtos
		if match.class == NameClassConnect {
			tcpNextProtos = connectNextProtos
		}
		tcpNameTlsConfigs[match.name] = newNameTlsConfig(match.name, certificate, slices.Clone(tcpNextProtos))
		if ticketKeys != nil {
			tcpNoTicketNameTlsConfigs[match.name] = newNoTicketNameTlsConfig(match.name, certificate, slices.Clone(tcpNextProtos))
		}
		// QUIC itself requires TLS 1.3, whatever the config's floor
		quicH3NameTlsConfigs[match.name] = newNameTlsConfig(match.name, certificate, []string{tlsNextProtoH3})
		quicRawNameTlsConfigs[match.name] = newNameTlsConfig(match.name, certificate, nil)
	}
	// The ECH enclave set's public names (ech_split.go) are served names:
	// the hosted MCP answers there. A hello under one that the split step
	// couldn't open reaches TLS as a hello for the name itself, so the
	// name's TCP configs hold the set's keys, whose advertised configs
	// crypto/tls sends as the retry configs where ECH was offered. Only the
	// retry configs come from them: crypto/tls opens a hello with the base
	// config's keys, the edge set's.
	if settings.EchSplit != nil {
		for _, publicName := range settings.EchSplit.PublicNames() {
			if nameTlsConfig, ok := tcpNameTlsConfigs[publicName]; ok {
				nameTlsConfig.EncryptedClientHelloKeys = settings.EchSplit.retryClientHelloKeys()
			}
			if nameTlsConfig, ok := tcpNoTicketNameTlsConfigs[publicName]; ok {
				nameTlsConfig.EncryptedClientHelloKeys = settings.EchSplit.retryClientHelloKeys()
			}
		}
	}
	var defaultTlsConfig *tls.Config
	var defaultNoTicketTlsConfig *tls.Config
	if certificate, ok := certificateStore.certificate(defaultName); ok {
		defaultTlsConfig = newNameTlsConfig(defaultName, certificate, slices.Clone(otherNextProtos))
		if ticketKeys != nil {
			defaultNoTicketTlsConfig = newNoTicketNameTlsConfig(defaultName, certificate, slices.Clone(otherNextProtos))
		}
	}

	// With ECH keys (ech.go), both bases hold every key, so each decrypts a
	// ClientHello whose config it can open before GetConfigForClient reads
	// the inner hello and its real name. A ClientHello whose config it can't
	// open keeps its outer hello, whose name is a public name: that name gets
	// its own certificate, so the client can check the rejection, and the
	// keys, whose advertised configs crypto/tls sends as the retry configs.
	var echKeys []tls.EncryptedClientHelloKey
	tcpPublicNameTlsConfigs := map[string]*tls.Config{}
	tcpNoTicketPublicNameTlsConfigs := map[string]*tls.Config{}
	quicH3PublicNameTlsConfigs := map[string]*tls.Config{}
	quicRawPublicNameTlsConfigs := map[string]*tls.Config{}
	if settings.Ech != nil {
		echKeys = settings.Ech.encryptedClientHelloKeys()
		withEchKeys := func(nameTlsConfig *tls.Config) *tls.Config {
			nameTlsConfig.EncryptedClientHelloKeys = settings.Ech.encryptedClientHelloKeys()
			return nameTlsConfig
		}
		for _, publicName := range settings.Ech.PublicNames() {
			certificate, _ := settings.Ech.publicNameCertificate(publicName)
			tcpPublicNameTlsConfigs[publicName] = withEchKeys(newNameTlsConfig(publicName, certificate, slices.Clone(otherNextProtos)))
			if ticketKeys != nil {
				tcpNoTicketPublicNameTlsConfigs[publicName] = withEchKeys(newNoTicketNameTlsConfig(publicName, certificate, slices.Clone(otherNextProtos)))
			}
			quicH3PublicNameTlsConfigs[publicName] = withEchKeys(newNameTlsConfig(publicName, certificate, []string{tlsNextProtoH3}))
			quicRawPublicNameTlsConfigs[publicName] = withEchKeys(newNameTlsConfig(publicName, certificate, nil))
		}
	}
	// the config among publicNameTlsConfigs for a ClientHello's server name,
	// or false when the name is no public name
	publicNameTlsConfig := func(serverName string, publicNameTlsConfigs map[string]*tls.Config) (*tls.Config, bool) {
		if len(publicNameTlsConfigs) == 0 {
			return nil, false
		}
		name, ok := normalizeHost(serverName)
		if !ok {
			return nil, false
		}
		nameTlsConfig, ok := publicNameTlsConfigs[name]
		return nameTlsConfig, ok
	}

	// the config among nameTlsConfigs for a TCP ClientHello's server name,
	// nil for the default server's, and the class its offer is counted
	// under: a served name's, none for no name, or unknown
	tcpNameTlsConfig := func(serverName string, nameTlsConfigs map[string]*tls.Config) (*tls.Config, string) {
		if serverName == "" {
			return nil, tlsClientOfferNameNone
		}
		if name, ok := normalizeHost(serverName); ok {
			if match, ok := matcher.match(name); ok {
				if nameTlsConfig, ok := nameTlsConfigs[match.name]; ok {
					return nameTlsConfig, match.class.String()
				}
			}
		}
		return nil, NameClassUnknown.String()
	}
	tlsConfig = &tls.Config{
		NextProtos:               slices.Clone(otherNextProtos),
		MinVersion:               settings.MinVersion,
		CipherSuites:             slices.Clone(settings.CipherSuites),
		CurvePreferences:         slices.Clone(settings.CurvePreferences),
		EncryptedClientHelloKeys: slices.Clone(echKeys),
		GetConfigForClient: func(clientHello *tls.ClientHelloInfo) (*tls.Config, error) {
			if tlsClientClosed(clientHello.Conn) {
				return nil, ErrTlsClientClosed
			}
			nameTlsConfigs := tcpNameTlsConfigs
			serverDefaultTlsConfig := defaultTlsConfig
			publicNameTlsConfigs := tcpPublicNameTlsConfigs
			if ticketKeys != nil {
				ticketKeys.refresh()
				if !slices.Contains(clientHello.SupportedVersions, tls.VersionTLS13) {
					nameTlsConfigs = tcpNoTicketNameTlsConfigs
					serverDefaultTlsConfig = defaultNoTicketTlsConfig
					publicNameTlsConfigs = tcpNoTicketPublicNameTlsConfigs
				}
			}
			if nameTlsConfig, ok := publicNameTlsConfig(clientHello.ServerName, publicNameTlsConfigs); ok {
				recordTlsClientOffer(clientHello, tlsClientOfferNameEch)
				return nameTlsConfig, nil
			}
			nameTlsConfig, nameClass := tcpNameTlsConfig(clientHello.ServerName, nameTlsConfigs)
			recordTlsClientOffer(clientHello, nameClass)
			if nameTlsConfig != nil {
				return nameTlsConfig, nil
			}
			if serverDefaultTlsConfig == nil {
				return nil, ErrTlsNoCertificate
			}
			return serverDefaultTlsConfig, nil
		},
	}

	// the interface of each address the route table binds, so a ClientHello
	// is labeled by the name, never the address
	addressInterfaceNames := map[netip.Addr]string{}
	for _, routeInterface := range interfaces {
		for _, address := range []string{routeInterface.Ipv4, routeInterface.Ipv6} {
			if parsedAddress, err := netip.ParseAddr(address); err == nil {
				addressInterfaceNames[parsedAddress.Unmap()] = routeInterface.Name
			}
		}
	}
	// the interface and port kind of a QUIC ClientHello, by the local address
	// quic-go reports for it: the socket group's, so the interface address
	// and listen port it was bound to
	quicLocalLabels := func(clientHello *tls.ClientHelloInfo) (interfaceName string, portKind string) {
		interfaceName, portKind = tlsQuicInterfaceOther, tlsQuicPortOther
		if clientHello.Conn == nil {
			return
		}
		localAddr, ok := clientHello.Conn.LocalAddr().(*net.UDPAddr)
		if !ok {
			return
		}
		if address, ok := netip.AddrFromSlice(localAddr.IP); ok {
			if addressInterfaceName, ok := addressInterfaceNames[address.Unmap()]; ok {
				interfaceName = addressInterfaceName
			}
		}
		if listen == nil {
			return
		}
		switch localAddr.Port {
		case listen.QuicPort:
			portKind = tlsQuicPortQuic
		case listen.WhodisPort:
			portKind = tlsQuicPortWhodis
		}
		return
	}
	// the config for a QUIC ClientHello's server name among nameTlsConfigs,
	// nil for none, and the class it is counted under: a served name's, or
	// the class of a name the front doesn't serve on QUIC
	quicNameTlsConfig := func(serverName string, nameTlsConfigs map[string]*tls.Config) (*tls.Config, string) {
		name, ok := normalizeHost(serverName)
		if !ok {
			return nil, tlsQuicNameClassNone
		}
		if match, ok := matcher.match(name); ok {
			if nameTlsConfig, ok := nameTlsConfigs[match.name]; ok {
				return nameTlsConfig, match.class.String()
			}
		}
		if firstLabel, _, hasDomain := strings.Cut(name, "."); hasDomain {
			switch firstLabel {
			case "alt", "alt-v4", "alt-v6":
				return nil, tlsQuicNameClassAlt
			}
		}
		return nil, tlsQuicNameClassUnknown
	}
	quicTlsConfig = &tls.Config{
		MinVersion:               settings.MinVersion,
		CipherSuites:             slices.Clone(settings.CipherSuites),
		CurvePreferences:         slices.Clone(settings.CurvePreferences),
		EncryptedClientHelloKeys: slices.Clone(echKeys),
		GetConfigForClient: server.ContainTlsConfigForClient(func(clientHello *tls.ClientHelloInfo) (*tls.Config, error) {
			if ticketKeys != nil {
				ticketKeys.refresh()
			}
			h3Offered := quicNegotiableNextProtos(clientHello.SupportedProtos) != nil
			nameTlsConfigs := quicRawNameTlsConfigs
			publicNameTlsConfigs := quicRawPublicNameTlsConfigs
			if h3Offered {
				nameTlsConfigs = quicH3NameTlsConfigs
				publicNameTlsConfigs = quicH3PublicNameTlsConfigs
			}
			interfaceName, portKind := quicLocalLabels(clientHello)
			if nameTlsConfig, ok := publicNameTlsConfig(clientHello.ServerName, publicNameTlsConfigs); ok {
				metrics.quicClientHellos.WithLabelValues(interfaceName, portKind, tlsQuicNameClassEch, strconv.FormatBool(h3Offered)).Inc()
				return nameTlsConfig, nil
			}
			nameTlsConfig, nameClass := quicNameTlsConfig(clientHello.ServerName, nameTlsConfigs)
			metrics.quicClientHellos.WithLabelValues(interfaceName, portKind, nameClass, strconv.FormatBool(h3Offered)).Inc()
			if nameTlsConfig == nil {
				return nil, ErrTlsNoCertificate
			}
			return nameTlsConfig, nil
		}),
	}
	if ticketKeys != nil {
		ticketKeys.install(tlsConfig, quicTlsConfig)
	}
	return tlsConfig, quicTlsConfig
}

// The served names a client may still negotiate TLS 1.2 on, as the matcher
// holds them. While settings' ApiTakesTls12 is set: every name of the api
// service, its wildcards and redirect aliases included. Otherwise, the
// carve-out: the api service's env names, <env>-<api service>.<domain> for
// each of the route table's domains, where the api serves it as an exact
// name, while settings' Tls12Paths gives TLS 1.2 something to answer; none
// otherwise. The warp lb's nginx keeps TLS 1.2 on the same names. Every warp
// env serves the env names, with a certificate and DNS, so no env needs a
// name of its own for its senders without TLS 1.3.
func tls12NamesOf(routeTable *RouteTable, matcher *nameMatcher, settings *TlsSettings) map[string]bool {
	tls12Names := map[string]bool{}
	if settings.ApiTakesTls12 {
		for _, match := range matcher.servedMatches() {
			if match.service != nil && match.service.Name == routeTable.Front.ApiService {
				tls12Names[match.name] = true
			}
		}
		return tls12Names
	}
	if len(settings.Tls12Paths) == 0 {
		return tls12Names
	}
	for _, domain := range routeTable.Domains {
		name := strings.ToLower(routeTable.Env + "-" + routeTable.Front.ApiService + "." + domain)
		// the api's own exact name, never one a wildcard or another service
		// covers
		if match, ok := matcher.match(name); ok && match.name == name && match.class == NameClassApi {
			tls12Names[name] = true
		}
	}
	return tls12Names
}

// Refuses TLS 1.2 paths that can't be a request's path: each must start
// with /.
func checkTls12Paths(tls12Paths []string) error {
	for i, tls12Path := range tls12Paths {
		if !strings.HasPrefix(tls12Path, "/") {
			return fmt.Errorf("lbalt front: tls 1.2 path %d must start with /", i)
		}
	}
	return nil
}
