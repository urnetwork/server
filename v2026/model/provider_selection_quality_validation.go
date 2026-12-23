package model

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/server/v2026"
)

// Ordinary discovery can borrow Speed/Online when current subscriber facts are
// unavailable. One budget covers every Quality batch and refill in the request;
// a slow primary must not restart that budget once per candidate or page.
const defaultProviderQualityValidationTimeout = 250 * time.Millisecond

// The budget of a test that is not about it: a slow database cannot spend it,
// and a stuck query still ends.
const testingProviderQualityValidationTimeout = 60 * time.Second

// A test's budget in nanoseconds, 0 for the default. Only
// Testing_SetProviderQualityValidationTimeout stores one.
var providerQualityValidationTimeoutOverride atomic.Int64

func providerQualityValidationTimeout() time.Duration {
	if timeout := providerQualityValidationTimeoutOverride.Load(); 0 < timeout {
		return time.Duration(timeout)
	}
	return defaultProviderQualityValidationTimeout
}

// Sets the process's budget, 0 for the default, until the returned function
// puts back the one before it.
func Testing_SetProviderQualityValidationTimeout(timeout time.Duration) (restore func()) {
	if !testing.Testing() {
		panic("Testing_SetProviderQualityValidationTimeout runs only in a test binary")
	}
	previous := providerQualityValidationTimeoutOverride.Swap(int64(timeout))
	return func() {
		providerQualityValidationTimeoutOverride.Store(previous)
	}
}

// One validation round trip reads at most one subscriber SQL chunk, so query
// and result size stay bounded even for unusually large requests.
const providerQualityValidationBatchSize = 256

// How many candidates the next validation round trip reads while the request
// still needs `needed` validated members. Every round trip is a primary read
// charged to the request's one budget. Native members passed the Quality gate
// at export, so a weighted native draw is nearly always admitted and reads
// only what is needed. A force_minimum pool has no minimums: current facts
// refuse most of it, its flat weights make a small draw no better ranked than
// a full one, and needed-sized draws multiply round trips until the budget
// expires, which a forced request cannot survive. It reads full batches.
func providerQualityValidationDraw(needed int, forceMinimum bool) int {
	if forceMinimum {
		return providerQualityValidationBatchSize
	}
	return min(needed, providerQualityValidationBatchSize)
}

var providerQualityValidationSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "urnetwork_findproviders2_subscriber_validation_seconds",
	Help:    "Current subscriber validation within one provider discovery request, including database acquisition and query waits",
	Buckets: prometheus.DefBuckets,
}, []string{"outcome"})

var providerQualityValidationInflight = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "urnetwork_findproviders2_subscriber_validation_inflight",
	Help: "Provider discovery requests currently validating subscriber facts on the primary",
})

func init() {
	prometheus.MustRegister(providerQualityValidationSeconds, providerQualityValidationInflight)
}

type providerQualityValidation struct {
	parent      context.Context
	ctx         context.Context
	cancel      context.CancelFunc
	unavailable error
}

func (v *providerQualityValidation) close() {
	if v.cancel != nil {
		v.cancel()
	}
}

func (v *providerQualityValidation) read(ids []server.Id) (excluded, risky, offline map[server.Id]bool, err error) {
	if len(ids) == 0 {
		return nil, nil, nil, nil
	}
	if v.parent.Err() != nil {
		return nil, nil, nil, v.parent.Err()
	}
	if v.unavailable != nil {
		return nil, nil, nil, v.unavailable
	}
	if v.ctx == nil {
		v.ctx, v.cancel = context.WithTimeout(v.parent, providerQualityValidationTimeout())
	}
	started := time.Now()
	providerQualityValidationInflight.Inc()
	defer func() {
		// Db may raise an acquisition/ping failure instead of returning it.
		// Those failures also make this native source unavailable, never empty.
		if failure := recover(); failure != nil {
			if failureErr, ok := failure.(error); ok {
				err = failureErr
			} else {
				err = fmt.Errorf("subscriber validation: %v", failure)
			}
		}
		outcome := "ok"
		if err != nil {
			v.unavailable = err
			outcome = "unavailable"
			if v.parent.Err() != nil {
				err, outcome = v.parent.Err(), "canceled"
			}
		}
		providerQualityValidationInflight.Dec()
		providerQualityValidationSeconds.WithLabelValues(outcome).Observe(time.Since(started).Seconds())
	}()
	return getProviderSubscriberExclusions(v.ctx, ids)
}
