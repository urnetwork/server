//go:build linux && amd64 && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_plan_end_test.go -- a plan whose paid month is over and that nobody paid again, and whether our servers then
// still take the network's files. The network's own month is moved back, so that no day passes for another journey.

import (
	"context"
	"fmt"
	"time"

	"github.com/urnetwork/connect"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

type alonePlanEnd struct{}

// The plan that "/pay" began ended a minute ago.
func (self alonePlanEnd) end(ctx context.Context, networkId server.Id) error {
	end := server.NowUtc().Add(-time.Minute)
	if err := worldEndQuotaProBalance(ctx, networkId, end); err != nil {
		return err
	}
	tier := model.NetworkTier("")
	if failure := server.HandleError(func() {
		model.Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateEnded, end.AddDate(0, -1, 0))
		tier = model.NetworkTierOfFresh(ctx, networkId)
	}); failure != nil {
		return fmt.Errorf("the plan doesn't end: %v", failure)
	}
	if tier != model.NetworkTierFree {
		return fmt.Errorf("network %s is %s after its plan ended", networkId, tier)
	}
	return nil
}

func (self alonePlanEnd) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	of("/plan/end", func(ctx context.Context, value func(name string) string) (string, error) {
		networkId, err := server.ParseId(value("network_id"))
		if err != nil {
			return "", err
		}
		return "", self.end(ctx, networkId)
	})
	// no while the network is among those whose files our servers refuse, by the list that evs reads
	of("/plan/takes-files", func(ctx context.Context, value func(name string) string) (string, error) {
		networkId, err := server.ParseId(value("network_id"))
		if err != nil {
			return "", err
		}
		over, err := model.GetQuotaOverLimit(ctx)
		if err != nil {
			return "", err
		}
		if over.StorageNetworkIdRefusals[connect.Id(networkId)] != nil {
			return "no", nil
		}
		return "yes", nil
	})
}
