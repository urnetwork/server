package platformauth

// The issuing of server keys: every day, in a fixed window, one fresh
// ML-DSA-87 key for each front host, certified by the root for 72 hours and
// recorded with its seed sealed for its host. The keys of consecutive days
// overlap by two days, so a missed day is no outage, and a front always has a
// key in date while the issuer runs.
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

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/glog"

	"github.com/urnetwork/server/model"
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

// The issued keys, by schedule; pushed by the unit and counted by the
// command.
var issuedKeysCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "platform_auth",
		Name:      "issued_keys_total",
		Help:      "Post-quantum server keys this process issued for the fronts (platformauth), by schedule: daily, made by the daily issue in its window, or manual",
	},
	[]string{"schedule"},
)

func init() {
	prometheus.MustRegister(issuedKeysCounter)
}

// One key issued.
type IssuedKey struct {
	Host            string
	CertificateHash [protocol.PlatformCertificateHashSize]byte
	NotBefore       time.Time
	NotAfter        time.Time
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
		seed := make([]byte, mldsa.PrivateKeySize)
		if _, err := rand.Read(seed); err != nil {
			return issued, err
		}
		serverKey, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
		if err != nil {
			return issued, err
		}
		var serial [protocol.PlatformCertificateSerialSize]byte
		if _, err := rand.Read(serial[:]); err != nil {
			return issued, err
		}
		notBefore := now.Add(-settings.Backdate)
		notAfter := now.Add(settings.Validity)
		certificate, err := protocol.SignPlatformCertificate(root, &protocol.PlatformCertificate{
			Serial:    serial,
			Purpose:   protocol.PlatformKeyPurposeServer,
			NotBefore: notBefore,
			NotAfter:  notAfter,
			Names:     []string{protocol.PlatformServiceApi, protocol.PlatformServiceConnect},
			KeyKind:   protocol.PlatformKeyKindMlDsa87,
			PublicKey: serverKey.PublicKey().Bytes(),
		})
		if err != nil {
			return issued, err
		}
		parsed, _, _, err := protocol.ParsePlatformCertificate(certificate)
		if err != nil {
			return issued, err
		}
		certificateHash := protocol.PlatformCertificateHash(certificate)
		wrappedSeed, err := WrapServerKeySeed(wrapSecret, host, certificateHash, seed)
		if err != nil {
			return issued, err
		}
		insert(ctx, &model.PlatformAuthServerKey{
			CertificateHash: certificateHash[:],
			Host:            host,
			Purpose:         int(protocol.PlatformKeyPurposeServer),
			IssuerKeyId:     parsed.IssuerKeyId[:],
			NotBefore:       notBefore,
			NotAfter:        notAfter,
			IssueTime:       now,
			IssuerHost:      issuerHost,
			Schedule:        schedule,
			Certificate:     certificate,
			WrappedSeed:     wrappedSeed,
		})
		issuedKeysCounter.WithLabelValues(schedule).Inc()
		glog.Infof(
			"[platformauth]issued a server key for %s: certificate %x, issuer %x, %s to %s, %s\n",
			host,
			certificateHash[:8],
			parsed.IssuerKeyId[:8],
			notBefore.Format(time.RFC3339),
			notAfter.Format(time.RFC3339),
			schedule,
		)
		issued = append(issued, &IssuedKey{
			Host:            host,
			CertificateHash: certificateHash,
			NotBefore:       notBefore,
			NotAfter:        notAfter,
		})
	}
	return issued, nil
}
