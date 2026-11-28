package model

import (
	"context"
	"testing"
	"time"
)

// Replaces the flush's settings for ctx (transferDebitFlushSettingsKey) with
// a copy of the current ones that edit changes.
func testingWithTransferDebitFlushSettings(ctx context.Context, edit func(*transferDebitFlushSettings)) context.Context {
	settings := *transferDebitFlushSettingsOf(ctx)
	edit(&settings)
	return context.WithValue(ctx, transferDebitFlushSettingsKey{}, &settings)
}

// Replaces the flush's bounded wait for a held owner (OwnerWait).
func testingWithTransferDebitOwnerWait(ctx context.Context, wait time.Duration) context.Context {
	return testingWithTransferDebitFlushSettings(ctx, func(settings *transferDebitFlushSettings) { settings.OwnerWait = wait })
}

// The wait is bounded by OwnerWait, or the seam, and by the batch margin the
// page keeps for the visit after it, at a fixed clock.
func TestTransferDebitOwnerWaitKeepsThePageReserve(t *testing.T) {
	now := time.Date(2026, 11, 25, 23, 0, 0, 0, time.UTC)
	page := func(left time.Duration) context.Context {
		ctx, cancel := context.WithDeadline(context.Background(), now.Add(left))
		t.Cleanup(cancel)
		return ctx
	}
	settings := defaultTransferDebitFlushSettings()
	seamed := testingWithTransferDebitOwnerWait(page(time.Hour), time.Minute)
	for _, sample := range []struct {
		name string
		ctx  context.Context
		want time.Duration
	}{
		{name: "no page deadline", ctx: context.Background(), want: settings.OwnerWait},
		{name: "a fresh page", ctx: page(15 * time.Second), want: settings.OwnerWait},
		{name: "the seam", ctx: seamed, want: time.Minute},
		{name: "the batch keeps its margin", ctx: page(8 * time.Second), want: 3 * time.Second},
		{name: "inside the margin", ctx: page(4 * time.Second), want: 0},
		{name: "at the margin", ctx: page(settings.BatchMargin), want: 0},
		{name: "an expired page", ctx: page(-time.Second), want: 0},
	} {
		if wait := transferDebitOwnerWaitAt(sample.ctx, transferDebitFlushSettingsOf(sample.ctx), now); wait != sample.want {
			t.Fatalf("%s: wait %s, want %s", sample.name, wait, sample.want)
		}
	}
}
