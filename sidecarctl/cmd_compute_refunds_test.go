// compute refunds' tests, over a queue, credits and Stripe's refunds in memory.

package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/sidecarhost"
)

// The command's settings with nothing owed and nothing sent back.
func testComputeRefundsSettings(now time.Time) *computeRefundsSettings {
	settings := defaultComputeRefundsSettings()
	settings.now = func() time.Time { return now }
	settings.openEnv = func(context.Context, string) (operator.Env, error) { return payoutStatusTestEnv{}, nil }
	settings.owed = func(context.Context) ([]*sidecarhost.PendingRequest, error) { return nil, nil }
	settings.lot = func(operator.Env, context.Context, operator.Id) (*model.ComputeLot, error) {
		return nil, errors.New("unexpected read of a credit")
	}
	settings.sentBack = func(context.Context, time.Time) ([]*controller.ComputeStripeFailedRefund, error) { return nil, nil }
	return settings
}

// A refund owed for a day is listed with what somebody needs to settle it, a newer one is not, and the queue's list is
// printed also where Stripe does not answer.
func TestComputeRefundsListsWhatDidNotGetToTheCard(t *testing.T) {
	now := time.Date(2026, 12, 26, 15, 0, 0, 0, time.UTC)
	settings := testComputeRefundsSettings(now)
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := runComputeRefunds(args, settings, &out)
		return out.String(), err
	}
	if text, err := run("main"); err != nil || !strings.Contains(text, "no refund has been owed for longer than 24h0m0s") || !strings.Contains(text, "no refund since 2026-11-11 was sent back") {
		t.Fatalf("nothing owed: %q %v", text, err)
	}

	oldId, newId, networkId, taskId := sidecar.NewId(), sidecar.NewId(), sidecar.NewId(), server.NewId()
	owed := func(lotId sidecar.Id, age time.Duration, errorCount int) *sidecarhost.PendingRequest {
		return &sidecarhost.PendingRequest{TaskId: taskId, Request: &sidecar.TaskRequest{Args: []byte(lotId.String())}, QueueTime: now.Add(-age), ErrorCount: errorCount}
	}
	settings.owed = func(context.Context) ([]*sidecarhost.PendingRequest, error) {
		return []*sidecarhost.PendingRequest{owed(oldId, 25*time.Hour, 36), owed(newId, 23*time.Hour, 34)}, nil
	}
	refundedNanoUsd := int64(12_340_000_000)
	settings.lot = func(_ operator.Env, _ context.Context, lotId operator.Id) (*model.ComputeLot, error) {
		return &model.ComputeLot{LotId: lotId, NetworkId: networkId, MarketRef: "pi_synthetic_owed", RefundedNanoUsd: &refundedNanoUsd}, nil
	}
	settings.sentBack = func(_ context.Context, since time.Time) ([]*controller.ComputeStripeFailedRefund, error) {
		if !since.Equal(now.Add(-45 * 24 * time.Hour)) {
			t.Fatalf("read since %v", since)
		}
		return []*controller.ComputeStripeFailedRefund{{PaymentIntentId: "pi_synthetic_back", LotId: newId.String(), AmountCents: 599, Reason: "self_serve", FailureReason: "lost_or_stolen_card", CreateTime: now.Add(-48 * time.Hour)}}, nil
	}
	text, err := run("main")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"refused by Stripe: 1\n", "2026-12-25T14:00:00Z", "36", "12.34", networkId.String(), oldId.String(), "pi_synthetic_owed", taskId.String(),
		"sent back since 2026-11-11, the money on our Stripe balance: 1\n", "2026-12-24T15:00:00Z", "lost_or_stolen_card", "5.99", newId.String(), "pi_synthetic_back"} {
		if !strings.Contains(text, want) {
			t.Fatalf("no %q in\n%s", want, text)
		}
	}
	if text, err := run("main", "--older-than=22h"); err != nil || !strings.Contains(text, "refused by Stripe: 2\n") {
		t.Fatalf("a shorter wait: %q %v", text, err)
	}

	unanswered := errors.New("synthetic: Stripe does not answer")
	settings.sentBack = func(context.Context, time.Time) ([]*controller.ComputeStripeFailedRefund, error) {
		return nil, unanswered
	}
	if text, err := run("main"); !errors.Is(err, unanswered) || !strings.Contains(text, "pi_synthetic_owed") {
		t.Fatalf("without Stripe: %q %v", text, err)
	}
	if _, err := run(); err == nil {
		t.Fatal("it ran without an env")
	}
}
