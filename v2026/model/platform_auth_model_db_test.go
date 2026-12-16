package model

// The fronts' post-quantum server keys against the database
// (platform_auth_model.go): a front reads its host's newest key in date, the
// watch reads the issues since a time and each host's latest key end. Needs
// the test database (server.DefaultTestEnv).

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A synthetic recorded key for host, issued at issueTime for three days.
// Test only: no certificate or seed is real.
func testPlatformAuthServerKey(host string, issueTime time.Time, hashByte byte, schedule string) *PlatformAuthServerKey {
	return &PlatformAuthServerKey{
		CertificateHash: bytes.Repeat([]byte{hashByte}, 32),
		Host:            host,
		Purpose:         1,
		IssuerKeyId:     bytes.Repeat([]byte{0xaa}, 32),
		NotBefore:       issueTime.Add(-time.Hour),
		NotAfter:        issueTime.Add(72 * time.Hour),
		IssueTime:       issueTime,
		IssuerHost:      "test-issuer",
		Schedule:        schedule,
		Certificate:     []byte{hashByte, 0x01},
		WrappedSeed:     []byte{hashByte, 0x02},
	}
}

// The newest key in date of the host is read, never another host's, an older
// one, or one outside its dates; the issues and key ends are what was
// recorded.
func TestPlatformAuthServerKeysReadBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		day := time.Date(2026, 12, 9, 0, 25, 0, 0, time.UTC)
		older := testPlatformAuthServerKey("test-edge-1", day, 0x01, PlatformAuthScheduleDaily)
		newer := testPlatformAuthServerKey("test-edge-1", day.Add(24*time.Hour), 0x02, PlatformAuthScheduleDaily)
		other := testPlatformAuthServerKey("test-edge-2", day.Add(24*time.Hour), 0x03, PlatformAuthScheduleManual)
		for _, key := range []*PlatformAuthServerKey{older, newer, other} {
			InsertPlatformAuthServerKey(ctx, key)
		}

		at := day.Add(30 * time.Hour)
		key := GetPlatformAuthServerKey(ctx, "test-edge-1", 1, at)
		if key == nil || !bytes.Equal(key.CertificateHash, newer.CertificateHash) || !bytes.Equal(key.WrappedSeed, newer.WrappedSeed) || key.Schedule != PlatformAuthScheduleDaily {
			t.Fatalf("read %+v, want the newer key", key)
		}
		// before the newer key starts, the older one
		if key := GetPlatformAuthServerKey(ctx, "test-edge-1", 1, day.Add(2*time.Hour)); key == nil || !bytes.Equal(key.CertificateHash, older.CertificateHash) {
			t.Fatalf("read %+v, want the older key", key)
		}
		// after both end, none
		if key := GetPlatformAuthServerKey(ctx, "test-edge-1", 1, day.Add(200*time.Hour)); key != nil {
			t.Fatalf("read an ended key %+v", key)
		}
		// another purpose, none
		if key := GetPlatformAuthServerKey(ctx, "test-edge-1", 2, at); key != nil {
			t.Fatalf("read a key of another purpose %+v", key)
		}

		issues := GetPlatformAuthIssues(ctx, day.Add(time.Hour))
		if len(issues) != 2 || issues[0].IssueTime.Before(day.Add(time.Hour)) {
			t.Fatalf("issues %v", issues)
		}
		schedules := map[string]string{}
		for _, issue := range issues {
			schedules[issue.Host] = issue.Schedule
		}
		if schedules["test-edge-1"] != PlatformAuthScheduleDaily || schedules["test-edge-2"] != PlatformAuthScheduleManual {
			t.Fatalf("schedules %v", schedules)
		}

		ends := GetPlatformAuthHostKeyEnds(ctx, 1)
		if !ends["test-edge-1"].Equal(newer.NotAfter) || !ends["test-edge-2"].Equal(other.NotAfter) {
			t.Fatalf("ends %v", ends)
		}
	})
}

// The certificates of a signer's keys in date are read newest first, at most
// the limit: never another purpose's, another signer's, or one outside its
// dates, and never a seed.
func TestPlatformAuthCertificatesInDateReadBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		day := time.Date(2026, 12, 9, 0, 25, 0, 0, time.UTC)
		signerKey := func(host string, purpose int, issueTime time.Time, hashByte byte) *PlatformAuthServerKey {
			key := testPlatformAuthServerKey(host, issueTime, hashByte, PlatformAuthScheduleDaily)
			key.Purpose = purpose
			return key
		}
		ended := signerKey("extender-directory", 3, day.Add(-4*24*time.Hour), 0x11)
		older := signerKey("extender-directory", 3, day, 0x12)
		newer := signerKey("extender-directory", 3, day.Add(24*time.Hour), 0x13)
		history := signerKey("key-history", 2, day.Add(24*time.Hour), 0x14)
		front := signerKey("extender-directory", 1, day.Add(24*time.Hour), 0x15)
		for _, key := range []*PlatformAuthServerKey{ended, older, newer, history, front} {
			InsertPlatformAuthServerKey(ctx, key)
		}

		at := day.Add(30 * time.Hour)
		certificates := GetPlatformAuthCertificates(ctx, "extender-directory", 3, at, 4)
		if len(certificates) != 2 || !bytes.Equal(certificates[0], newer.Certificate) || !bytes.Equal(certificates[1], older.Certificate) {
			t.Fatalf("certificates %x", certificates)
		}
		if certificates := GetPlatformAuthCertificates(ctx, "extender-directory", 3, at, 1); len(certificates) != 1 || !bytes.Equal(certificates[0], newer.Certificate) {
			t.Fatalf("limited certificates %x", certificates)
		}
		if certificates := GetPlatformAuthCertificates(ctx, "key-history", 2, at, 4); len(certificates) != 1 || !bytes.Equal(certificates[0], history.Certificate) {
			t.Fatalf("key-history certificates %x", certificates)
		}
		if certificates := GetPlatformAuthCertificates(ctx, "extender-directory", 3, day.Add(200*time.Hour), 4); len(certificates) != 0 {
			t.Fatalf("ended certificates %x", certificates)
		}
	})
}
