package model

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// The feedback log upload rows had no retention: every row stayed until its
// network was deleted. RemoveExpiredFeedbackLogUploads removes the rows
// uploaded before the cutoff, keeps the newer ones, counts the deletes under
// the table, and publishes the rows still due (none).
func TestRemoveExpiredFeedbackLogUploadsRemovesRowsPastTheirRetention(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		upload := func(age time.Duration) server.Id {
			networkId := server.NewId()
			_, allowed := CreateFeedbackLogUpload(ctx, CreateFeedbackLogUploadArgs{
				FeedbackId:  server.NewId(),
				NetworkId:   networkId,
				UserId:      server.NewId(),
				ContentType: "application/zip",
				Now:         now.Add(-age),
			})
			if !allowed {
				t.Fatalf("upload %s ago was rate limited", age)
			}
			return networkId
		}
		monthOld := upload(29 * 24 * time.Hour)
		justPast := upload(FeedbackLogUploadRetention + time.Minute)
		justInside := upload(FeedbackLogUploadRetention - time.Minute)
		recent := upload(time.Hour)

		deletedBefore := testutil.ToFloat64(retentionDeletedRowsCounter.WithLabelValues(RetentionTableFeedbackLogUpload))
		removed := RemoveExpiredFeedbackLogUploads(ctx, now.Add(-FeedbackLogUploadRetention))
		if removed != 2 {
			t.Fatalf("removed %d rows, want 2", removed)
		}
		for _, c := range []struct {
			networkId server.Id
			kept      bool
		}{
			{networkId: monthOld, kept: false},
			{networkId: justPast, kept: false},
			{networkId: justInside, kept: true},
			{networkId: recent, kept: true},
		} {
			if kept := len(GetFeedbackLogUploads(ctx, c.networkId)) == 1; kept != c.kept {
				t.Errorf("network %s kept=%t, want %t", c.networkId, kept, c.kept)
			}
		}
		if delta := testutil.ToFloat64(retentionDeletedRowsCounter.WithLabelValues(RetentionTableFeedbackLogUpload)) - deletedBefore; delta != 2 {
			t.Errorf("deleted rows counter rose by %v, want 2", delta)
		}
		if due := testutil.ToFloat64(retentionDueRowsGauge.WithLabelValues(RetentionTableFeedbackLogUpload)); due != 0 {
			t.Errorf("due rows = %v after the run", due)
		}

		// an hour later the row inside the retention is due too
		if removed := RemoveExpiredFeedbackLogUploads(ctx, now.Add(time.Hour).Add(-FeedbackLogUploadRetention)); removed != 1 || len(GetFeedbackLogUploads(ctx, justInside)) != 0 || len(GetFeedbackLogUploads(ctx, recent)) != 1 {
			t.Fatalf("the later run removed %d", removed)
		}
	})
}
