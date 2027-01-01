package model

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
)

// The payout group read has a short time of its own, and the rule goes on
// without it. A read that ends for that time alone, here while it waits for a
// connection, is counted once and is no unexpected error; a read that fails
// for any other reason is counted and still reported with its stack.
func TestPayoutGroupReadTimeoutIsNotAnUnexpectedError(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		// the process knows the newest epochs, so that each read below comes to
		// its own statements and doesn't end waiting for the epochs
		if _, err := payoutGroupNewestEpochs.get(context.Background()); err != nil {
			t.Fatal(err)
		}
		unavailable := findProviders2PayoutGroupReads.WithLabelValues("unavailable")
		for _, c := range []struct {
			name        string
			ctx         context.Context
			readTimeout time.Duration
			reports     int
		}{
			{name: "the read's time ends", ctx: context.Background(), readTimeout: time.Nanosecond, reports: 0},
			{name: "the read fails", ctx: server.WithoutPostgres(context.Background()), readTimeout: time.Minute, reports: 1},
			{name: "the read fails after its time", ctx: server.WithoutPostgres(context.Background()), readTimeout: time.Nanosecond, reports: 1},
		} {
			settings := DefaultEgressIndexSettings()
			settings.PayoutGroupReadTimeout = c.readTimeout
			rule := newFindProviders2PayoutRule(c.ctx, settings, &FindProviders2Args{}, server.Id{}, map[server.Id]bool{})
			before := testutil.ToFloat64(unavailable)
			captured := captureTestProxyWgStderr(t, func() {
				glog.Infof("[test]the capture sees lines\n")
				rule.read([]server.Id{server.NewId()}, nil)
			})
			if !strings.Contains(captured, "the capture sees lines") {
				t.Fatal("the capture sees no lines")
			}
			if counted := testutil.ToFloat64(unavailable) - before; counted != 1 {
				t.Errorf("%s: counted %v failed reads, want 1", c.name, counted)
			}
			reports := 0
			for _, line := range strings.Split(captured, "\n") {
				if strings.Contains(line, "Unexpected error") && strings.Contains(line, "readProviderPayoutGroups") {
					reports += 1
				}
			}
			if reports != c.reports {
				t.Errorf("%s: %d unexpected-error reports, want %d", c.name, reports, c.reports)
			}
		}
	})
}

// The look for the newest epochs has a time of its own too, and the reads go on
// with the epochs the process knows. Its end is no unexpected error either.
func TestPayoutNewestEpochsLookTimeoutIsNotAnUnexpectedError(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ended, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		for _, c := range []struct {
			name    string
			ctx     context.Context
			reports int
		}{
			{name: "the look's time ends", ctx: ended, reports: 0},
			{name: "the look fails", ctx: server.WithoutPostgres(context.Background()), reports: 1},
		} {
			captured := captureTestProxyWgStderr(t, func() {
				glog.Infof("[test]the capture sees lines\n")
				if _, err := lookUpPayoutNewestEpochs(c.ctx); err == nil {
					t.Errorf("%s: no error", c.name)
				}
			})
			if !strings.Contains(captured, "the capture sees lines") {
				t.Fatal("the capture sees no lines")
			}
			reports := 0
			for _, line := range strings.Split(captured, "\n") {
				if strings.Contains(line, "Unexpected error") && strings.Contains(line, "lookUpPayoutNewestEpochs") {
					reports += 1
				}
			}
			if reports != c.reports {
				t.Errorf("%s: %d unexpected-error reports, want %d", c.name, reports, c.reports)
			}
		}
	})
}
