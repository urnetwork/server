// The upload reaper through the stores the vault minio.yml configures and the
// MinIO client, against the S3 fake: in the production layout, where the
// feedback log bucket is the blob bucket, a run removes exactly the feedback
// logs past 7 days and the crash reports past 30, and nothing of the bucket's
// other prefixes. All names and keys are synthetic.
package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func TestReapUploadedBlobsRemovesOnlyExpiredUploadsFromTheSharedBucket(t *testing.T) {
	isolateBlobReapObservations(t, func() time.Time { return blobReapTestNow })
	fake := newFakeMinio(t)
	oldCrash := "crash/2026-11-01/ios/" + strings.Repeat("a", 32) + ".json"
	newCrash := "crash/2026-12-01/android/" + strings.Repeat("b", 32) + ".json"
	for key, age := range map[string]time.Duration{
		"logs/network_a/feedback_a.zip":           8 * blobReapTestDay,
		"logs/network_b/feedback_b.zip":           29 * blobReapTestDay,
		"logs/network_c/feedback_c.zip":           blobReapTestDay,
		oldCrash:                                  38 * blobReapTestDay,
		newCrash:                                  8 * blobReapTestDay,
		"blob/main/findproviders2/2026/11/01.gob": 400 * blobReapTestDay,
		"st/v1/evidence/content/sha256/aa":        400 * blobReapTestDay,
		"logsarchive/network_a/a.zip":             400 * blobReapTestDay,
		"crashes/old.json":                        400 * blobReapTestDay,
	} {
		fake.PutObjectAt("blob", key, blobReapTestAgo(age))
	}
	pop := server.Vault.PushSimpleResource("minio.yml", []byte(fakeMinioYml(fake, "blob")))
	defer pop()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	results := ReapUploadedBlobs(ctx, blobReapTestNow, DefaultBlobReapSettings(), 3*time.Hour)
	if len(results) != 2 {
		t.Fatalf("%d prefixes reaped, want logs and crash", len(results))
	}
	for _, result := range results {
		if result.Err != nil || result.Outcome != BlobReapOutcomeComplete {
			t.Errorf("%s: %+v", result.Prefix, result)
		}
	}
	removed := []string{}
	for _, remove := range fake.Removes() {
		if remove.bucket != "blob" {
			t.Errorf("a removal went to bucket %q", remove.bucket)
		}
		removed = append(removed, remove.keys...)
	}
	slices.Sort(removed)
	if want := []string{oldCrash, "logs/network_a/feedback_a.zip", "logs/network_b/feedback_b.zip"}; !slices.Equal(removed, want) {
		t.Fatalf("removed %q, want %q", removed, want)
	}
	if want := []string{"blob/main/findproviders2/2026/11/01.gob", newCrash, "crashes/old.json", "logs/network_c/feedback_c.zip", "logsarchive/network_a/a.zip", "st/v1/evidence/content/sha256/aa"}; !slices.Equal(fake.ObjectKeys("blob"), want) {
		t.Fatalf("left %q, want %q", fake.ObjectKeys("blob"), want)
	}
	gauges := collectBlobReapGauges(t)
	if gauges["urnetwork_blob_reaper_oldest_object_age_seconds"]["logs"] != blobReapTestDay.Seconds() ||
		gauges["urnetwork_blob_reaper_oldest_object_age_seconds"]["crash"] != (8*blobReapTestDay).Seconds() ||
		gauges["urnetwork_blob_reaper_retention_seconds"]["crash"] != (30*blobReapTestDay).Seconds() ||
		gauges["urnetwork_blob_reaper_objects"]["logs"] != 1 || gauges["urnetwork_blob_reaper_objects"]["crash"] != 1 {
		t.Fatalf("gauges = %v", gauges)
	}
}

// With log storage off the reaper has no store, sends nothing and exports
// nothing.
func TestReapUploadedBlobsWithStorageOffDoesNothing(t *testing.T) {
	isolateBlobReapObservations(t, func() time.Time { return blobReapTestNow })
	fake := newFakeMinio(t)
	fake.PutObjectAt("blob", "logs/network_a/feedback_a.zip", blobReapTestAgo(400*blobReapTestDay))
	pop := server.Vault.PushSimpleResource("minio.yml", []byte(fakeMinioYml(fake, "")))
	defer pop()
	if results := ReapUploadedBlobs(t.Context(), blobReapTestNow, DefaultBlobReapSettings(), 3*time.Hour); len(results) != 0 {
		t.Fatalf("results = %+v", results)
	}
	if fake.RequestCount() != 0 || len(fake.ObjectKeys("blob")) != 1 {
		t.Fatalf("%d requests, %q left", fake.RequestCount(), fake.ObjectKeys("blob"))
	}
	if gauges := collectBlobReapGauges(t); len(gauges) != 0 {
		t.Fatalf("exported %v", gauges)
	}
}

// The log rows and the log files they describe are kept as long.
func TestFeedbackLogUploadRowsAreKeptAsLongAsTheirFiles(t *testing.T) {
	if FeedbackLogRetention != 7*blobReapTestDay {
		t.Fatalf("feedback log retention %s", FeedbackLogRetention)
	}
	if model.FeedbackLogUploadRetention != FeedbackLogRetention {
		t.Fatalf("feedback_log_upload rows are kept %s, their files %s", model.FeedbackLogUploadRetention, FeedbackLogRetention)
	}
}
