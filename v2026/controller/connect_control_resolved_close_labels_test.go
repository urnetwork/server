package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A party the contract no longer names and an outcome without a close time
// have fixed labels, whatever the refusal is wrapped in. A failure that is no
// resolved contract's stays out.
func TestResolvedContractCloseLabelsStayFixed(t *testing.T) {
	ctx := context.Background()
	resolvedAt := server.NowUtc().Add(-time.Second)
	refusal := errors.New("synthetic refusal")
	for _, c := range []struct {
		resolved *model.ContractResolvedCloseError
		labels   []string
	}{
		{&model.ContractResolvedCloseError{ResolvedAt: &resolvedAt, Err: refusal}, []string{"internal", "other", "legacy", "final", "under_10s"}},
		{&model.ContractResolvedCloseError{Party: "synthetic-party", ResolvedAt: &resolvedAt, Err: refusal}, []string{"internal", "other", "legacy", "final", "under_10s"}},
		{&model.ContractResolvedCloseError{Party: model.ContractPartyDestination, Err: refusal}, []string{"internal", "destination", "legacy", "final", "over_5m"}},
	} {
		counter := resolvedCloseCounter.WithLabelValues(c.labels...)
		before := testutil.ToFloat64(counter)
		recordControlFrameFailure(ctx, &protocol.CloseContract{}, fmt.Errorf("synthetic frame: %w", c.resolved))
		if after := testutil.ToFloat64(counter); after != before+1 {
			t.Errorf("%v counted %v more, want 1", c.labels, after-before)
		}
	}
	seriesCount := testutil.CollectAndCount(resolvedCloseCounter)
	if seriesCount != 72 {
		t.Errorf("the counter has %d series, want its 72 fixed ones", seriesCount)
	}
	before := resolvedCloseSeries(t)
	recordControlFrameFailure(ctx, &protocol.CloseContract{}, errors.New("Contract in dispute: synthetic"))
	recordControlFrameFailure(ctx, nil, &model.ContractResolvedCloseError{ResolvedAt: &resolvedAt, Err: refusal})
	for labels, count := range resolvedCloseSeries(t) {
		if count != before[labels] {
			t.Errorf("series %q counted a failure that is no close of a resolved contract", labels)
		}
	}
}
