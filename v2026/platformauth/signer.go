package platformauth

// A front's signer: the host's current server key, reloaded in the
// background, and the proof of a connection, signed once per connection
// (ConnectionProof) under a bound on signatures at once.
//
// The platform's other online signers are the same kind of Signer over the
// keys of their purpose (NewPurposeSigner, G6 and G8): the api's key-history
// signer attests key histories, and the api's and the taskworker's extender
// directory signer signs directory records and revocations (Sign).

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The result labels of a proof request.
const (
	ProofResultSigned = "signed"
	// the connection's proof, signed for an earlier request
	ProofResultCached = "cached"
	// no key in date
	ProofResultNoKey = "no_key"
	// every signing slot was taken
	ProofResultBusy = "busy"
	// the connection's tls had no exporter
	ProofResultNoExporter = "no_exporter"
	ProofResultError      = "error"
)

var proofsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "platform_auth_proofs_total",
		Help:      "Post-quantum proofs of the platform's servers asked for by clients with post quantum on (platformauth, connect PLATFORM-AUTH.md), by transport (api, upgrade, platform_auth, h3, dns) and result: signed, cached (the connection's own, signed for an earlier request), no_key (no server key in date), busy (every signing slot taken), no_exporter, error",
	},
	[]string{"transport", "result"},
)

var signSecondsHistogram = prometheus.NewHistogram(
	prometheus.HistogramOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "platform_auth_sign_seconds",
		Help:      "The time of one ML-DSA-87 signature of a connection's proof",
		Buckets:   []float64{0.0005, 0.001, 0.002, 0.004, 0.008, 0.016, 0.032, 0.064},
	},
)

var keyExpiryGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "platform_auth_key_expiry_timestamp_seconds",
		Help:      "When the front's current post-quantum server key's certificate ends, Unix seconds; 0 while it holds none",
	},
)

var signaturesCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "platform_auth",
		Name:      "signatures_total",
		Help:      "Post-quantum signatures of the platform's online signers other than the fronts' (platformauth, connect PLATFORM-AUTH.md §11, §12), by purpose (key-history: the attestation of a key history's head, asked for by a client with post quantum on; extender-directory: the proof of a directory record or revocation) and result: signed, no_key (no key of the purpose in date), busy (every signing slot taken), error",
	},
	[]string{"purpose", "result"},
)

var clientOutcomesCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "platform_auth_client_outcomes_total",
		Help:      "What clients with post quantum on found when they checked the platform's post-quantum proof, as they report it on a later request: connections by outcome (verified, unavailable, malformed, unknown_certificate, unpinned_root, certificate_signature, expired, not_yet_valid, purpose, proof_signature, exporter_unavailable), and the platform's other post-quantum signatures by check and outcome (history_ for the attestation of a key history's head, directory_ for the proof of an extender directory record or revocation, each then verified, unavailable, malformed, unknown_certificate, unpinned_root, certificate_signature, expired, not_yet_valid, purpose or signature), the app's release month (the newest three, older, other, unknown) and platform",
	},
	[]string{"outcome", "version", "platform"},
)

func init() {
	prometheus.MustRegister(proofsCounter, signSecondsHistogram, keyExpiryGauge, signaturesCounter, clientOutcomesCounter)
}

// Counts a client's report, each outcome at most maxCount (connect
// ParsePlatformAuthReport keeps the closed set).
func CountClientReport(reportValue string, clientInfo connect.ClientInfo, now time.Time) {
	if reportValue == "" {
		return
	}
	report := connect.ParsePlatformAuthReport(reportValue, connect.DefaultPlatformAuthSettings().MaxReportCount)
	countClientReport(report, clientInfo, now)
}

// Counts a client's report given as parsed counts (the QUIC request's).
func CountClientReportCounts(report map[string]uint32, clientInfo connect.ClientInfo, now time.Time) {
	maxCount := connect.DefaultPlatformAuthSettings().MaxReportCount
	bounded := map[string]uint32{}
	for outcome, count := range report {
		if connect.IsPlatformAuthOutcome(outcome) {
			bounded[outcome] = min(count, maxCount)
		}
	}
	countClientReport(bounded, clientInfo, now)
}

func countClientReport(report map[string]uint32, clientInfo connect.ClientInfo, now time.Time) {
	version, platform := server.ClientReleaseLabels(clientInfo.AppVersion, clientInfo.DeviceType, now)
	for outcome, count := range report {
		if 0 < count {
			clientOutcomesCounter.WithLabelValues(outcome, version, platform).Add(float64(count))
		}
	}
}

func DefaultSignerSettings() *SignerSettings {
	return &SignerSettings{
		ReloadInterval:     10 * time.Minute,
		RetryInterval:      1 * time.Minute,
		ExpiryMargin:       10 * time.Minute,
		MaxConcurrentSigns: max(1, runtime.GOMAXPROCS(0)/4),
		SignSlotWait:       100 * time.Millisecond,
	}
}

type SignerSettings struct {
	// How often the host's newest key is read. 10 minutes: a new key is issued
	// a day, two days before the last one ends.
	ReloadInterval time.Duration
	// How soon a failed read is tried again. 1 minute.
	RetryInterval time.Duration
	// How long before its certificate ends a key is no longer used, so no
	// client is sent a proof that expires on its way. 10 minutes.
	ExpiryMargin time.Duration
	// The most signatures at once. A quarter of the process's cores: one
	// ML-DSA-87 signature is about a millisecond of one core, and a front's
	// cores serve its traffic first.
	MaxConcurrentSigns int
	// How long a proof waits for a signing slot before it is skipped as busy.
	// 100 milliseconds: a client in log mode only counts a skipped proof.
	SignSlotWait time.Duration
}

// The key a signer signs with, parsed once. Immutable.
type signerKey struct {
	certificate     []byte
	certificateHash [protocol.PlatformCertificateHashSize]byte
	hashPrefix      [protocol.PlatformCertificateHashPrefixSize]byte
	notAfter        time.Time
	privateKey      *mldsa.PrivateKey
}

// A front's signer for one host, or a signer of another purpose (its
// purpose's name as its host). Safe for concurrent use.
type Signer struct {
	ctx      context.Context
	settings *SignerSettings
	host     string
	// what the keys it signs with are certified for; only a front's server
	// key's end is the process's key expiry gauge
	purpose protocol.PlatformKeyPurpose
	// the host's newest key in date (model.GetPlatformAuthServerKey)
	load func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error)
	// the wrapping secret (LoadWrapSecret)
	wrapSecret func() ([]byte, error)
	now        func() time.Time

	current atomic.Pointer[signerKey]
	slots   chan struct{}
	// closed after the first load, good or not
	loaded     chan struct{}
	loadedOnce sync.Once
}

// A signer for host, reading its keys from the database and the vault's
// wrapping secret, until ctx ends.
func NewSigner(ctx context.Context, host string, settings *SignerSettings) *Signer {
	load := func(ctx context.Context, host string, at time.Time) (key *model.PlatformAuthServerKey, returnErr error) {
		server.HandleError(func() {
			key = model.GetPlatformAuthServerKey(ctx, host, int(protocol.PlatformKeyPurposeServer), at)
		}, func(err error) {
			returnErr = err
		})
		return
	}
	return NewSignerWithSources(ctx, host, settings, load, LoadWrapSecret, time.Now)
}

// A signer for host over the given sources: load reads the host's newest key
// in date, wrapSecret the wrapping secret, now the clock.
func NewSignerWithSources(
	ctx context.Context,
	host string,
	settings *SignerSettings,
	load func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error),
	wrapSecret func() ([]byte, error),
	now func() time.Time,
) *Signer {
	return newSignerWithSources(ctx, host, protocol.PlatformKeyPurposeServer, settings, load, wrapSecret, now)
}

// The signer of one of the platform's other online keys (G6, G8): the newest
// key of purpose in date, recorded and sealed under the signer's name
// (SignerHost), read from the database and opened with the vault's wrapping
// secret, until ctx ends.
func NewPurposeSigner(ctx context.Context, purpose protocol.PlatformKeyPurpose, settings *SignerSettings) *Signer {
	load := func(ctx context.Context, host string, at time.Time) (key *model.PlatformAuthServerKey, returnErr error) {
		server.HandleError(func() {
			key = model.GetPlatformAuthServerKey(ctx, host, int(purpose), at)
		}, func(err error) {
			returnErr = err
		})
		return
	}
	return NewPurposeSignerWithSources(ctx, purpose, settings, load, LoadWrapSecret, time.Now)
}

// NewPurposeSigner over the given sources.
func NewPurposeSignerWithSources(
	ctx context.Context,
	purpose protocol.PlatformKeyPurpose,
	settings *SignerSettings,
	load func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error),
	wrapSecret func() ([]byte, error),
	now func() time.Time,
) *Signer {
	return newSignerWithSources(ctx, SignerHost(purpose), purpose, settings, load, wrapSecret, now)
}

func newSignerWithSources(
	ctx context.Context,
	host string,
	purpose protocol.PlatformKeyPurpose,
	settings *SignerSettings,
	load func(ctx context.Context, host string, at time.Time) (*model.PlatformAuthServerKey, error),
	wrapSecret func() ([]byte, error),
	now func() time.Time,
) *Signer {
	signer := &Signer{
		ctx:        ctx,
		settings:   settings,
		host:       host,
		purpose:    purpose,
		load:       load,
		wrapSecret: wrapSecret,
		now:        now,
		slots:      make(chan struct{}, max(1, settings.MaxConcurrentSigns)),
		loaded:     make(chan struct{}),
	}
	go signer.run()
	return signer
}

// Closes after the first load, good or not.
func (self *Signer) Loaded() <-chan struct{} {
	return self.loaded
}

// No key in date was recorded for the host: not a failure, so the next read
// waits the whole ReloadInterval.
var errNoKey = errors.New("no key in date")

// Reads the host's key at start and every ReloadInterval, sooner after a
// failure, until the signer's context ends. No key is logged once, until one
// comes.
func (self *Signer) run() {
	noKeyLogged := false
	for {
		err := self.reload()
		self.loadedOnce.Do(func() { close(self.loaded) })
		wait := self.settings.ReloadInterval
		switch {
		case errors.Is(err, errNoKey):
			if !noKeyLogged {
				glog.Infof("[platformauth]%s key of %s: %s\n", protocol.PlatformKeyPurposeName(self.purpose), self.host, err)
				noKeyLogged = true
			}
		case err != nil:
			glog.Infof("[platformauth]%s key of %s: %s\n", protocol.PlatformKeyPurposeName(self.purpose), self.host, err)
			wait = self.settings.RetryInterval
		default:
			noKeyLogged = false
		}
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Reads the host's newest key in date and makes it current, or drops the
// current one once it is too near its end. A key whose seed does not open for
// this host and certificate, or that is not the certificate's key, is never
// used.
func (self *Signer) reload() error {
	now := self.now()
	defer self.publishExpiry()
	current := self.current.Load()
	if current != nil && !now.Before(current.notAfter.Add(-self.settings.ExpiryMargin)) {
		self.current.Store(nil)
		current = nil
	}
	key, err := self.load(self.ctx, self.host, now.Add(self.settings.ExpiryMargin))
	if err != nil {
		return err
	}
	if key == nil {
		if current == nil {
			return errNoKey
		}
		return nil
	}
	if current != nil && bytes.Equal(current.certificateHash[:], key.CertificateHash) {
		return nil
	}
	loaded, err := self.openKey(key)
	if err != nil {
		return err
	}
	self.current.Store(loaded)
	glog.Infof("[platformauth]%s key of %s: certificate %x until %s\n", protocol.PlatformKeyPurposeName(self.purpose), self.host, loaded.certificateHash[:8], loaded.notAfter.Format(time.RFC3339))
	return nil
}

// Opens a recorded key: its certificate must parse with this hash and be of
// the signer's purpose, and its seed must open for this host and certificate
// and make the certificate's key.
func (self *Signer) openKey(key *model.PlatformAuthServerKey) (*signerKey, error) {
	certificate, _, _, err := protocol.ParsePlatformCertificate(key.Certificate)
	if err != nil {
		return nil, err
	}
	if certificate.Purpose != self.purpose {
		return nil, fmt.Errorf("the certificate is for %s, not %s", protocol.PlatformKeyPurposeName(certificate.Purpose), protocol.PlatformKeyPurposeName(self.purpose))
	}
	certificateHash := protocol.PlatformCertificateHash(key.Certificate)
	if !bytes.Equal(certificateHash[:], key.CertificateHash) {
		return nil, errors.New("the certificate does not have its recorded hash")
	}
	wrapSecret, err := self.wrapSecret()
	if err != nil {
		return nil, err
	}
	seed, err := UnwrapServerKeySeed(wrapSecret, self.host, certificateHash, key.WrappedSeed)
	if err != nil {
		return nil, err
	}
	privateKey, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(privateKey.PublicKey().Bytes(), certificate.PublicKey) {
		return nil, errors.New("the seed is not the certificate's key")
	}
	return &signerKey{
		certificate:     key.Certificate,
		certificateHash: certificateHash,
		hashPrefix:      protocol.PlatformCertificateHashPrefix(certificateHash),
		notAfter:        certificate.NotAfter,
		privateKey:      privateKey,
	}, nil
}

func (self *Signer) publishExpiry() {
	if self.purpose != protocol.PlatformKeyPurposeServer {
		return
	}
	if current := self.current.Load(); current != nil {
		keyExpiryGauge.Set(float64(current.notAfter.Unix()))
	} else {
		keyExpiryGauge.Set(0)
	}
}

// The status of a proof request, as the QUIC answer carries it.
func statusOfResult(result string) uint8 {
	switch result {
	case ProofResultSigned, ProofResultCached:
		return protocol.PlatformAuthResponseStatusProof
	case ProofResultBusy:
		return protocol.PlatformAuthResponseStatusBusy
	default:
		return protocol.PlatformAuthResponseStatusNoKey
	}
}

// The proof of a connection whose exporter is exporter, for service: the
// encoded proof, without the certificate when held names it, and the result.
// Nil with any result but signed.
func (self *Signer) Prove(exporter []byte, service string, held [][protocol.PlatformCertificateHashPrefixSize]byte) ([]byte, string) {
	current := self.current.Load()
	if current == nil || !self.now().Before(current.notAfter.Add(-self.settings.ExpiryMargin)) {
		return nil, ProofResultNoKey
	}
	select {
	case self.slots <- struct{}{}:
	default:
		select {
		case self.slots <- struct{}{}:
		case <-time.After(self.settings.SignSlotWait):
			return nil, ProofResultBusy
		}
	}
	defer func() { <-self.slots }()
	start := time.Now()
	signature, err := protocol.SignPlatformAuthProof(current.privateKey, current.certificateHash, service, exporter)
	signSecondsHistogram.Observe(time.Since(start).Seconds())
	if err != nil {
		return nil, ProofResultError
	}
	proof := &protocol.PlatformAuthProof{
		CertificateHash: current.certificateHash,
		Signature:       signature,
	}
	sendCertificate := true
	for _, prefix := range held {
		if prefix == current.hashPrefix {
			sendCertificate = false
			break
		}
	}
	if sendCertificate {
		proof.Certificate = current.certificate
	}
	encoded, err := proof.Encode()
	if err != nil {
		return nil, ProofResultError
	}
	return encoded, ProofResultSigned
}

// The certificate of the key a signature was made with.
type SignedBy struct {
	Certificate     []byte
	CertificateHash [protocol.PlatformCertificateHashSize]byte
}

// Signs with the current key under the bound on signatures at once: sign gets
// the key and its certificate's hash. The certificate the signature is under,
// the signature, and the result (signed, no_key, busy, error), counted by the
// signer's purpose. Nil with any result but signed.
func (self *Signer) Sign(sign func(privateKey *mldsa.PrivateKey, certificateHash [protocol.PlatformCertificateHashSize]byte) ([]byte, error)) (*SignedBy, []byte, string) {
	signedBy, signature, result := func() (*SignedBy, []byte, string) {
		if self == nil {
			return nil, nil, ProofResultNoKey
		}
		current := self.current.Load()
		if current == nil || !self.now().Before(current.notAfter.Add(-self.settings.ExpiryMargin)) {
			return nil, nil, ProofResultNoKey
		}
		select {
		case self.slots <- struct{}{}:
		default:
			select {
			case self.slots <- struct{}{}:
			case <-time.After(self.settings.SignSlotWait):
				return nil, nil, ProofResultBusy
			}
		}
		defer func() { <-self.slots }()
		signature, err := sign(current.privateKey, current.certificateHash)
		if err != nil {
			return nil, nil, ProofResultError
		}
		return &SignedBy{
			Certificate:     current.certificate,
			CertificateHash: current.certificateHash,
		}, signature, ProofResultSigned
	}()
	if self != nil {
		signaturesCounter.WithLabelValues(protocol.PlatformKeyPurposeName(self.purpose), result).Inc()
	}
	return signedBy, signature, result
}

// The proof of a connection whose tls state is state (Prove).
func (self *Signer) ProveState(state *tls.ConnectionState, service string, held [][protocol.PlatformCertificateHashPrefixSize]byte) ([]byte, string) {
	if state == nil || !state.HandshakeComplete {
		return nil, ProofResultNoExporter
	}
	exporter, err := exportTlsState(state)
	if err != nil {
		return nil, ProofResultNoExporter
	}
	return self.Prove(exporter, service, held)
}

// The platform-auth exporter of a server-side tls state, an error and never a
// panic for a state that has none.
func exportTlsState(state *tls.ConnectionState) (exporter []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			exporter = nil
			err = errors.New("no exporter")
		}
	}()
	return state.ExportKeyingMaterial(protocol.PlatformAuthExporterLabel, nil, protocol.PlatformAuthExporterSize)
}

// One connection's proof, kept once signed: every later request on the
// connection that asks gets the same. A request that got none (no key, busy)
// leaves the next one free to try. Safe for concurrent use; requests of one
// connection wait for each other's signature, so it signs once.
type ConnectionProof struct {
	stateLock sync.Mutex
	proof     []byte
}

// The connection's proof: the kept one (ProofResultCached), or prove's,
// kept when it signed.
func (self *ConnectionProof) Get(prove func() ([]byte, string)) ([]byte, string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.proof != nil {
		return self.proof, ProofResultCached
	}
	proof, result := prove()
	if result == ProofResultSigned {
		self.proof = proof
	}
	return proof, result
}

// Counts a proof request's result for a transport.
func CountProof(transport string, result string) {
	proofsCounter.WithLabelValues(transport, result).Inc()
}

// For tests: makes key current.
func (self *Signer) setCurrentForTest(key *signerKey) {
	self.current.Store(key)
}
