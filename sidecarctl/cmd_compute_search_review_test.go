// `sidecarctl compute search-review` with its env and review replaced: what it prints, and the lines it refuses before
// an env is opened.

package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
)

// A wrong line opens no env, no finding says so, and a finding is printed with its network, first payment and days.
func TestComputeSearchReviewNamesTheNetworks(t *testing.T) {
	opened := 0
	found := []*computeservice.ComputeSearchVolumeFlag{}
	deps := &computeSearchReviewDeps{
		timeout: time.Minute,
		openEnv: func(ctx context.Context, env string) (operator.Env, error) {
			opened += 1
			return nil, nil
		},
		review: func(ctx context.Context, env operator.Env) ([]*computeservice.ComputeSearchVolumeFlag, error) {
			return found, nil
		},
	}
	run := func(args ...string) (string, error) {
		out := &bytes.Buffer{}
		err := runComputeSearchReview(context.Background(), args, deps, out)
		return out.String(), err
	}
	for _, args := range [][]string{nil, {"local", "main"}, {"../main"}, {"local", "--by=x"}} {
		if printed, err := run(args...); err == nil || printed != "" || opened != 0 {
			t.Errorf("%v: %q %v, %d envs opened", args, printed, err, opened)
		}
	}
	if printed, err := run("local"); err != nil || printed != "no network to look at\n" {
		t.Errorf("none: %q %v", printed, err)
	}
	day := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	networkId := sidecar.NewId()
	found = append(found, &computeservice.ComputeSearchVolumeFlag{
		NetworkId: networkId, FirstPaidTime: day.Add(9 * time.Hour), Days: []time.Time{day, day.AddDate(0, 0, 1)}, Searches: []int64{200, 210}, Caps: []int64{200, 200},
	})
	if printed, err := run("local"); err != nil || printed != "network "+networkId.String()+", first paid 2026-11-28T09:00:00Z\n  2026-11-28  200 of 200\n  2026-11-29  210 of 200\n" {
		t.Errorf("one: %q %v", printed, err)
	}
}
