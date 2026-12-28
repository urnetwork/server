//go:build sidecar_pending

package controller

// A Community network's log and keys are in its local store, so api answers that its reports are sealed to none, where
// a network whose rows are only late stays unavailable (§14.14; owner decision 816).

import (
	"context"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A network's report key is unavailable while its log is api's and not loaded, and none, with no error, on Community.
func TestSmtpReportKeySourceSealsACommunityNetworksReportsToNone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, hostedId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "report-key-community", server.NewId())
		model.Testing_CreateNetwork(ctx, hostedId, "report-key-hosted", server.NewId())
		if _, err := model.AdvanceNetworkAclHead(ctx, hostedId, 1, make([]byte, 32), false); err != nil {
			t.Fatal(err)
		}
		source := newApiSmtpReportKeySource(sidecartest.NewFakeAclContractStates(), "", nil)
		if key, err := source.ReportSealKey(ctx, sidecar.Id(hostedId)); err == nil || key != nil {
			t.Fatalf("a network whose log is api's and is not loaded: %+v, %v", key, err)
		}
		if key, err := source.ReportSealKey(ctx, sidecar.Id(networkId)); err != nil || key != nil {
			t.Fatalf("a Community network: %+v, %v", key, err)
		}
	})
}
