//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_beta_test.go -- the beta of Burner and Bot (model's early_access_model.go) as an account gets into it: the
// person asks, and the day's draw admits who asked. Until then the server has Sidecar open for no network, so an app shows
// none of it. No row is written here: a network that didn't ask is admitted by nothing. And what the
// apps asked of compute (alone_world_ingress_test.go), so that a journey sees that an account outside asks nothing.

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

const aloneBetaConfig = `
programs:
  sidecar:
    mode: "on"
    daily_admit: 100000
    random_share_bps: 1000
    max_members: 1000000
    run_at_utc: "15:00"
    platforms: [ios, macos, android]
    links:
      testflight: https://testflight.example/join/journeys
      play: https://play.example/apps/testing/journeys
`

type aloneBeta struct {
	stateLock sync.Mutex
	// draws so far. Each is another day's, since a day has one
	draws int
}

func newAloneBeta(t testing.TB) *aloneBeta {
	config, err := model.ParseEarlyAccessConfig([]byte(aloneBetaConfig), model.DefaultEarlyAccessSettings())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(model.Testing_SetEarlyAccessConfig(config))
	// as the servers of the beta, built without stage 2's tag: a network holds devices once it is admitted
	t.Cleanup(model.Testing_SetSidecarStage2Live(false))
	return &aloneBeta{}
}

// The day's draw, reviewed and then made as the operator makes it, for all who wait. It answers once networkId is in.
func (self *aloneBeta) admit(ctx context.Context, networkId server.Id) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	access := model.GetNetworkEarlyAccess(ctx, networkId, model.EarlyAccessProgramSidecar)
	if access == nil {
		return fmt.Errorf("the network %s hasn't asked for the beta", networkId)
	}
	if access.Admitted() {
		return nil
	}
	day := server.NowUtc().AddDate(0, 0, self.draws)
	self.draws += 1
	plan, err := model.ReviewEarlyAccessDay(ctx, model.EarlyAccessProgramSidecar, day, "")
	if err != nil {
		return err
	}
	// somebody who asks between the two changes the plan, and the next try has them in it
	if _, err := model.ReviewEarlyAccessDay(ctx, model.EarlyAccessProgramSidecar, day, plan.Digest); err != nil {
		return err
	}
	if !model.GetNetworkEarlyAccess(ctx, networkId, model.EarlyAccessProgramSidecar).Admitted() {
		return fmt.Errorf("the draw didn't admit %s", networkId)
	}
	// each process reads the admitted networks again within a minute; this one now
	server.Testing_ForgetSidecarConfig()
	return nil
}

func (self *aloneBeta) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	of("/beta/admit", func(ctx context.Context, value func(name string) string) (string, error) {
		networkId, err := server.ParseId(value("network_id"))
		if err != nil {
			return "", err
		}
		for range 5 {
			if err = self.admit(ctx, networkId); err == nil {
				return "", nil
			}
		}
		return "", err
	})
	// the paths that the network's apps asked of compute, in order
	of("/compute/asked", func(_ context.Context, value func(name string) string) (string, error) {
		encoded, err := json.Marshal(aloneComputeAsked.of(value("network_id")))
		return string(encoded), err
	})
}
