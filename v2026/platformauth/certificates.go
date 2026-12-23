package platformauth

// The certificates in date of a signer's keys, reloaded in the background:
// what the api's hello hands to a client with post quantum on so it can check
// the extender directory proofs (G8; connect PLATFORM-AUTH.md §12). A record
// lives a day and the issuer certifies each day's key for 72 hours, so a
// record signed under any certificate in date may still be valid.

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func DefaultCertificateSetSettings() *CertificateSetSettings {
	return &CertificateSetSettings{
		ReloadInterval: 10 * time.Minute,
		RetryInterval:  1 * time.Minute,
		MaxCount:       4,
	}
}

type CertificateSetSettings struct {
	// How often the certificates are read. 10 minutes, as a signer reads its
	// key: a new key is issued a day.
	ReloadInterval time.Duration
	// How soon a failed read is tried again. 1 minute.
	RetryInterval time.Duration
	// The most certificates kept, newest first. 4: three days of daily keys
	// are in date at once.
	MaxCount int
}

// The certificates in date of one signer purpose. Safe for concurrent use.
type CertificateSet struct {
	ctx      context.Context
	settings *CertificateSetSettings
	purpose  protocol.PlatformKeyPurpose
	load     func(ctx context.Context, at time.Time) ([][]byte, error)
	now      func() time.Time

	certificates atomic.Pointer[[][]byte]
	// closed after the first load, good or not
	loaded     chan struct{}
	loadedOnce sync.Once
}

// The set of a signer purpose's certificates, read from the database until
// ctx ends.
func NewCertificateSet(ctx context.Context, purpose protocol.PlatformKeyPurpose, settings *CertificateSetSettings) *CertificateSet {
	load := func(ctx context.Context, at time.Time) (certificates [][]byte, returnErr error) {
		server.HandleError(func() {
			certificates = model.GetPlatformAuthCertificates(ctx, SignerHost(purpose), int(purpose), at, settings.MaxCount)
		}, func(err error) {
			returnErr = err
		})
		return
	}
	return NewCertificateSetWithSources(ctx, purpose, settings, load, time.Now)
}

// NewCertificateSet over the given sources.
func NewCertificateSetWithSources(
	ctx context.Context,
	purpose protocol.PlatformKeyPurpose,
	settings *CertificateSetSettings,
	load func(ctx context.Context, at time.Time) ([][]byte, error),
	now func() time.Time,
) *CertificateSet {
	set := &CertificateSet{
		ctx:      ctx,
		settings: settings,
		purpose:  purpose,
		load:     load,
		now:      now,
		loaded:   make(chan struct{}),
	}
	go set.run()
	return set
}

// Closes after the first load, good or not.
func (self *CertificateSet) Loaded() <-chan struct{} {
	return self.loaded
}

// Reads the certificates at start and every ReloadInterval, sooner after a
// failure, until the set's context ends. A failed read keeps the last ones.
func (self *CertificateSet) run() {
	for {
		wait := self.settings.ReloadInterval
		certificates, err := self.load(self.ctx, self.now())
		if err != nil {
			glog.Infof("[platformauth]%s certificates: %s\n", protocol.PlatformKeyPurposeName(self.purpose), err)
			wait = self.settings.RetryInterval
		} else {
			self.certificates.Store(&certificates)
		}
		self.loadedOnce.Do(func() { close(self.loaded) })
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// The certificates still in date, newest first, less those held names (a
// client's hash prefixes). Nil for a nil set.
func (self *CertificateSet) Certificates(held [][protocol.PlatformCertificateHashPrefixSize]byte) [][]byte {
	if self == nil {
		return nil
	}
	loaded := self.certificates.Load()
	if loaded == nil {
		return nil
	}
	now := self.now()
	certificates := [][]byte{}
	for _, certificate := range *loaded {
		parsed, _, _, err := protocol.ParsePlatformCertificate(certificate)
		if err != nil || !now.Before(parsed.NotAfter) {
			continue
		}
		if slices.Contains(held, protocol.PlatformCertificateHashPrefix(protocol.PlatformCertificateHash(certificate))) {
			continue
		}
		certificates = append(certificates, certificate)
	}
	return certificates
}
