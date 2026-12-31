//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What is left open, as one of the person's devices shows it: the THR cases read, answer and drop threads through the
// SDK's review, as the apps do, and an auditor reads who closed each from the signed record.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// One device's open threads in its app.
type thrReviewer struct {
	name    string
	threads *sdk.SidecarThreads
}

// The laptop's own app.
func (self *due6Desk) reviewer() *thrReviewer {
	return &thrReviewer{name: "the laptop", threads: self.app.Threads()}
}

// The app on the person's phone.
func (self *due6Phone) reviewer() *thrReviewer {
	return &thrReviewer{name: "the phone", threads: self.phone.app.Threads()}
}

// The review as the app shows it now.
func (self *thrReviewer) read() (*sidecar.ThreadReview, error) {
	raw, err := self.threads.List()
	if err != nil {
		return nil, err
	}
	review := &sidecar.ThreadReview{}
	return review, json.Unmarshal([]byte(raw), review)
}

// The indicator's words.
func thrReviewCounts(review *sidecar.ThreadReview) string {
	return fmt.Sprintf("%d questions · %d unmerged", review.Questions, review.Work)
}

// The review's rows of one kind of group.
func thrReviewRows(review *sidecar.ThreadReview, group string) []*sidecar.ThreadReviewRow {
	rows := []*sidecar.ThreadReviewRow{}
	for _, one := range review.Groups {
		if one.Kind == group {
			rows = append(rows, one.Rows...)
		}
	}
	return rows
}

// The row of a title in one kind of group, nil where there is none.
func thrReviewRow(review *sidecar.ThreadReview, group, title string) *sidecar.ThreadReviewRow {
	for _, row := range thrReviewRows(review, group) {
		if row.Title == title {
			return row
		}
	}
	return nil
}

// Every row by group, for a failure to read.
func thrReviewText(review *sidecar.ThreadReview) string {
	if review == nil {
		return "no review"
	}
	lines := []string{thrReviewCounts(review)}
	for _, group := range review.Groups {
		for _, row := range group.Rows {
			lines = append(lines, fmt.Sprintf("%s (%s): %q · %q · %s · %s · closed %q", group.Kind, group.Name, row.Title, row.Next, row.What, row.Source, row.Closed))
		}
	}
	return strings.Join(lines, "\n")
}

// Waits until the device's review holds what holds asks of it, publishing the laptop's record before each look.
func (self *thrReviewer) await(ctx context.Context, t testing.TB, desk *due6Desk, what string, holds func(*sidecar.ThreadReview) bool) *sidecar.ThreadReview {
	t.Helper()
	var review *sidecar.ThreadReview
	defer func() {
		if review == nil || !holds(review) {
			t.Logf("%s last showed\n%s", self.name, thrReviewText(review))
		}
	}()
	awaitPassiveVaultT3(t, ctx, what+" on "+self.name, func(ctx context.Context) (bool, error) {
		if err := flushCaseRecord(ctx, desk.record); err != nil {
			return false, err
		}
		next, err := self.read()
		if err != nil {
			return false, err
		}
		review = next
		return holds(review), nil
	})
	thrShowed(self.name, thrCloseReview, thrReviewText(review))
	return review
}

// What the person is shown before a choice on one thread takes effect.
func (self *thrReviewer) preview(t testing.TB, choice *sidecar.ThreadChoice) *sidecar.ThreadPreview {
	t.Helper()
	preview, err := self.tryPreview(t, choice)
	if err != nil {
		t.Fatalf("%s shows no %s of the thread: %v", self.name, choice.Verb, err)
	}
	return preview
}

// The same for a choice that may be refused.
func (self *thrReviewer) tryPreview(t testing.TB, choice *sidecar.ThreadChoice) (*sidecar.ThreadPreview, error) {
	t.Helper()
	raw, err := self.threads.Preview(thrReviewJson(t, choice))
	if err != nil {
		return nil, err
	}
	preview := &sidecar.ThreadPreview{}
	if err := json.Unmarshal([]byte(raw), preview); err != nil {
		t.Fatal(err)
	}
	return preview, nil
}

// The person's one tap on what the preview showed.
func (self *thrReviewer) confirm(t testing.TB, choice *sidecar.ThreadChoice, preview *sidecar.ThreadPreview) {
	t.Helper()
	apply := map[string]func(string, string) error{
		sidecar.ThreadFinish: self.threads.Finish, sidecar.ThreadDrop: self.threads.Drop, sidecar.ThreadRestore: self.threads.Restore,
	}[choice.Verb]
	if err := apply(thrReviewJson(t, choice), preview.Digest); err != nil {
		t.Fatalf("%s the thread on %s: %v\n%s", choice.Verb, self.name, err, strings.Join(preview.Lines, "\n"))
	}
}

// A choice as the apps send it.
func thrReviewJson(t testing.TB, choice *sidecar.ThreadChoice) string {
	t.Helper()
	raw, err := json.Marshal(choice)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The thread a row shows, as the person's signed record keeps it. The phone reads it where there is one, so what it
// answers came through the vault.
func (self *due6Desk) recordedThread(ctx context.Context, t testing.TB, row string) *sidecar.Thread {
	t.Helper()
	versions := self.recordedThreads(ctx, t)
	at := slices.IndexFunc(versions, func(version *sidecar.ThreadVersion) bool {
		return strings.ReplaceAll(version.Thread.Id.String(), "-", "") == row
	})
	if at < 0 {
		t.Fatalf("the record holds no thread %s among %d", row, len(versions))
	}
	return versions[at].Thread
}

// Every thread of the person's signed record.
func (self *due6Desk) recordedThreads(ctx context.Context, t testing.TB) []*sidecar.ThreadVersion {
	t.Helper()
	if err := flushCaseRecord(ctx, self.record); err != nil {
		t.Fatalf("publish the laptop's threads: %v", err)
	}
	record := self.record
	if self.phone != nil {
		record = self.phone.record
	}
	store, err := sidecar.NewThreadStore(record, sidecar.DefaultThreadSettings(), self.clock)
	if err != nil {
		t.Fatalf("read the record's threads: %v", err)
	}
	versions, err := store.List(ctx)
	if err != nil {
		t.Fatalf("read the record's threads: %v", err)
	}
	return versions
}

// Fails unless the record says who closed the thread, by what evidence, and that it was after since.
func thrReviewClosed(t testing.TB, thread *sidecar.Thread, state sidecar.ThreadState, by sidecar.ThreadCloser, evidence sidecar.ThreadEvidence, text string, since time.Time) {
	t.Helper()
	if thread.State != state || thread.Close == nil {
		t.Errorf("the record keeps %q in state %d with the close %+v", thread.Title, thread.State, thread.Close)
		return
	}
	if thread.Close.By != by || thread.Close.Evidence != evidence || !strings.Contains(thread.Close.Text, text) || thread.Close.AtMillis < since.UnixMilli() {
		t.Errorf("the record closed %q by %d on evidence %d, %q, at %s, not by %d on %d, %q, after %s", thread.Title, thread.Close.By, thread.Close.Evidence,
			thread.Close.Text, time.UnixMilli(thread.Close.AtMillis), by, evidence, text, since)
	}
}

// What the run's end lists as left open.
func (self *due6Run) leftOpen(ctx context.Context, t testing.TB, turn int) []*sidecar.HarnessThreadView {
	t.Helper()
	end := self.await(ctx, t, sidecar.HarnessEventAgentEnd, turn)[turn-1]
	left := []*sidecar.HarnessThreadView{}
	end.Decode("leftOpen", &left)
	return left
}
