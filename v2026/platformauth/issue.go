package platformauth

// The issuing of server keys: every day, in a fixed window, one fresh
// ML-DSA-87 key for each front host, certified by the root for 72 hours and
// recorded with its seed sealed for its host. The keys of consecutive days
// overlap by two days, so a missed day is no outage, and a front always has a
// key in date while the issuer runs.
//
// The same run issues the platform's other online signers the same way (G6,
// G8; connect PLATFORM-AUTH.md §10): one fresh key-history signer and one
// fresh extender directory signer, each certified for its own purpose and
// recorded under its purpose's name in place of a host (SignerHost), its seed
// sealed for that name. The api and the taskworker read them as a front reads
// its server key (NewPurposeSigner).
//
// Every issue is a row of the issue log, with whether the daily schedule made
// it. An issue outside the schedule, by hand or out of its window, alerts
// (the watch, taskworker/work/platform_auth_watch.go).

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026/model"
)

func DefaultIssueSettings() *IssueSettings {
	return &IssueSettings{
		Validity:  72 * time.Hour,
		Backdate:  1 * time.Hour,
		TimeOfDay: 20 * time.Minute,
		Window:    30 * time.Minute,
	}
}

// The schedule and the certificates of the daily issue, read by the issuer
// and by the watch that alerts on any issue outside it.
type IssueSettings struct {
	// How long a server key is certified for. 72 hours, renewed daily (owner
	// decision D4): a missed day leaves two days in date.
	Validity time.Duration
	// How far before the issue a certificate starts, so a front or a client
	// whose clock is a little behind takes it at once. 1 hour.
	Backdate time.Duration
	// When, after midnight UTC, the daily issue starts. 00:20, clear of the
	// midnight jobs.
	TimeOfDay time.Duration
	// How long after TimeOfDay a daily issue may run. 30 minutes; an issue
	// outside it alerts.
	Window time.Duration
}

// The start of the daily window on t's day, UTC.
func (self *IssueSettings) windowStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).Add(self.TimeOfDay)
}

// Whether t is in its day's issue window.
func (self *IssueSettings) InWindow(t time.Time) bool {
	start := self.windowStart(t)
	return !t.Before(start) && t.Before(start.Add(self.Window))
}

// The next window start at or after t.
func (self *IssueSettings) NextWindowStart(t time.Time) time.Time {
	start := self.windowStart(t)
	if t.After(start) {
		start = start.Add(24 * time.Hour)
	}
	return start
}

// Whether an issue was the schedule's: issued daily, in the window.
func (self *IssueSettings) Scheduled(issue *model.PlatformAuthIssue) bool {
	return issue.Schedule == model.PlatformAuthScheduleDaily && self.InWindow(issue.IssueTime)
}

// One key issued.
type IssuedKey struct {
	Host            string
	CertificateHash [protocol.PlatformCertificateHashSize]byte
	NotBefore       time.Time
	NotAfter        time.Time
}

// The purposes of the platform's other online signers, which the issuer
// issues a key for each day beside the server keys.
var SignerPurposes = []protocol.PlatformKeyPurpose{
	protocol.PlatformKeyPurposeKeyHistory,
	protocol.PlatformKeyPurposeExtenderDirectory,
}

// The name a signer's keys are recorded and sealed under in place of a host:
// its purpose's name ("key-history", "extender-directory"), which no front
// host of the inventory has.
func SignerHost(purpose protocol.PlatformKeyPurpose) string {
	return protocol.PlatformKeyPurposeName(purpose)
}

// Issues one fresh key for each signer purpose (SignerPurposes), certified by
// root for its purpose under the signer's name, and records each with insert,
// as IssueServerKeys does for the fronts.
func IssueSignerKeys(
	ctx context.Context,
	root *mldsa.PrivateKey,
	wrapSecret []byte,
	issuerHost string,
	schedule string,
	now time.Time,
	settings *IssueSettings,
	insert func(ctx context.Context, key *model.PlatformAuthServerKey),
) ([]*IssuedKey, error) {
	switch schedule {
	case model.PlatformAuthScheduleDaily, model.PlatformAuthScheduleManual:
	default:
		return nil, fmt.Errorf("schedule %q", schedule)
	}
	now = now.UTC().Truncate(time.Second)
	issued := []*IssuedKey{}
	for _, purpose := range SignerPurposes {
		host := SignerHost(purpose)
		issuedKey, err := issueKey(ctx, root, wrapSecret, host, purpose, []string{host}, issuerHost, schedule, now, settings, insert)
		if err != nil {
			return issued, err
		}
		issued = append(issued, issuedKey)
	}
	return issued, nil
}

// Issues one fresh server key for each host, certified by root for its
// purpose and names, and records each with insert (model.InsertPlatformAuthServerKey
// outside tests), the seed sealed for its host. schedule says whether the
// daily schedule makes the issue. The first failure stops the issue; the keys
// recorded before it stand.
func IssueServerKeys(
	ctx context.Context,
	root *mldsa.PrivateKey,
	wrapSecret []byte,
	hosts []string,
	issuerHost string,
	schedule string,
	now time.Time,
	settings *IssueSettings,
	insert func(ctx context.Context, key *model.PlatformAuthServerKey),
) ([]*IssuedKey, error) {
	switch schedule {
	case model.PlatformAuthScheduleDaily, model.PlatformAuthScheduleManual:
	default:
		return nil, fmt.Errorf("schedule %q", schedule)
	}
	if len(hosts) == 0 {
		return nil, errors.New("no hosts to issue for")
	}
	now = now.UTC().Truncate(time.Second)
	issued := []*IssuedKey{}
	for _, host := range hosts {
		issuedKey, err := issueKey(ctx, root, wrapSecret, host, protocol.PlatformKeyPurposeServer, []string{protocol.PlatformServiceApi, protocol.PlatformServiceConnect}, issuerHost, schedule, now, settings, insert)
		if err != nil {
			return issued, err
		}
		issued = append(issued, issuedKey)
	}
	return issued, nil
}

// Issues one fresh key for host, certified by root for purpose and names, and
// records it with insert, its seed sealed for host and the certificate.
func issueKey(
	ctx context.Context,
	root *mldsa.PrivateKey,
	wrapSecret []byte,
	host string,
	purpose protocol.PlatformKeyPurpose,
	names []string,
	issuerHost string,
	schedule string,
	now time.Time,
	settings *IssueSettings,
	insert func(ctx context.Context, key *model.PlatformAuthServerKey),
) (*IssuedKey, error) {
	seed := make([]byte, mldsa.PrivateKeySize)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
	if err != nil {
		return nil, err
	}
	var serial [protocol.PlatformCertificateSerialSize]byte
	if _, err := rand.Read(serial[:]); err != nil {
		return nil, err
	}
	notBefore := now.Add(-settings.Backdate)
	notAfter := now.Add(settings.Validity)
	certificate, err := protocol.SignPlatformCertificate(root, &protocol.PlatformCertificate{
		Serial:    serial,
		Purpose:   purpose,
		NotBefore: notBefore,
		NotAfter:  notAfter,
		Names:     names,
		KeyKind:   protocol.PlatformKeyKindMlDsa87,
		PublicKey: key.PublicKey().Bytes(),
	})
	if err != nil {
		return nil, err
	}
	parsed, _, _, err := protocol.ParsePlatformCertificate(certificate)
	if err != nil {
		return nil, err
	}
	certificateHash := protocol.PlatformCertificateHash(certificate)
	wrappedSeed, err := WrapServerKeySeed(wrapSecret, host, certificateHash, seed)
	if err != nil {
		return nil, err
	}
	insert(ctx, &model.PlatformAuthServerKey{
		CertificateHash: certificateHash[:],
		Host:            host,
		Purpose:         int(purpose),
		IssuerKeyId:     parsed.IssuerKeyId[:],
		NotBefore:       notBefore,
		NotAfter:        notAfter,
		IssueTime:       now,
		IssuerHost:      issuerHost,
		Schedule:        schedule,
		Certificate:     certificate,
		WrappedSeed:     wrappedSeed,
	})
	glog.Infof(
		"[platformauth]issued a %s key for %s: certificate %x, issuer %x, %s to %s, %s\n",
		protocol.PlatformKeyPurposeName(purpose),
		host,
		certificateHash[:8],
		parsed.IssuerKeyId[:8],
		notBefore.Format(time.RFC3339),
		notAfter.Format(time.RFC3339),
		schedule,
	)
	return &IssuedKey{
		Host:            host,
		CertificateHash: certificateHash,
		NotBefore:       notBefore,
		NotAfter:        notAfter,
	}, nil
}
