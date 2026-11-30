//go:build sidecar_pending

package dnshost

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecarhost"
)

// A root of the test's own, so no case sees another's entries.
func edgeReportsTestRoot() string {
	id := server.NewId().String()
	return "e" + strings.ReplaceAll(id[len(id)-12:], "-", "") + ".example."
}

// sidecartest.RunDnsEdgeReportStoreSuite on Redis (D-TEST-2): one field a block, replaced by its next report,
// each root's hash apart, and every entry bounded by its report time and keep.
func TestEdgeReportsRunsItsSuite(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		reports, err := NewEdgeReports(sidecarhost.NewRedis(nil))
		if err != nil {
			t.Fatal(err)
		}
		sidecartest.RunDnsEdgeReportStoreSuite(t, &sidecartest.DnsEdgeReportStoreSubject{
			Store: reports,
			NewRoot: func(ctx context.Context) (string, error) {
				return edgeReportsTestRoot(), nil
			},
		})
	})
}

// A field this release does not read, a later format's or one stored under another block's name, is skipped
// and left for the release that reads it, and a field is written under {dns}edges:<root> with an expiry.
func TestEdgeReportsSkipAnEntryThisReleaseDoesNotRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		redis := sidecarhost.NewRedis(nil)
		reports, err := NewEdgeReports(redis)
		if err != nil {
			t.Fatal(err)
		}
		root := edgeReportsTestRoot()
		now := server.NowUtc()
		entry := &dnsservice.DnsEdgeReport{Format: dnsservice.DnsFormat, Host: "edge-a", Block: "g1", ServedSerial: 4, ReportTime: now}
		if err := reports.RecordEdgeReport(ctx, root, entry, time.Hour); err != nil {
			t.Fatal(err)
		}
		data, err := dnsservice.EncodeDnsEdgeReport(entry)
		if err != nil {
			t.Fatal(err)
		}
		later := []byte(strings.Replace(string(data), `"format":1`, `"format":2`, 1))
		if err := redis.HashSet(ctx, DnsEdgesKey(root), map[string][]byte{"edge-b/g1": later, "edge-c/g1": data}); err != nil {
			t.Fatal(err)
		}
		read, err := reports.EdgeReports(ctx, root, now, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if len(read) != 1 || read[0].Key() != "edge-a/g1" || read[0].ServedSerial != 4 {
			t.Fatalf("read %+v", read)
		}
		fieldValues, err := redis.HashGetAll(ctx, DnsEdgesKey(root))
		if err != nil || len(fieldValues) != 3 {
			t.Fatalf("the hash holds %d fields: %v", len(fieldValues), err)
		}
		if err := reports.RecordEdgeReport(ctx, root, &dnsservice.DnsEdgeReport{Format: dnsservice.DnsFormat, Host: "edge/a", Block: "g1", ReportTime: now}, time.Hour); err == nil {
			t.Error("a host with a slash was kept")
		}
	})
}
