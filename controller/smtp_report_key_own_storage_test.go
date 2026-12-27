//go:build sidecar_pending

package controller

import (
	"errors"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The source api's projection installs, over its own cache and store: a network that keeps its own log has no key to
// seal to (owner decision 816), so its reports are taken in without a copy, where the listener would answer their
// reporters to come back for good. The same network with its log at api has none told until that log is read.
func TestSmtpReportKeySourceOfANetworkThatKeepsItsOwnLog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		t.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true}))
		closeViews, err := installApiProjection(ctx, sidecartest.NewFakeHost(ctx, nil, nil, nil, nil).ServiceHost())
		if err != nil {
			t.Fatal(err)
		}
		defer closeViews()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "report-key-"+networkId.String(), server.NewId())
		if key, err := CurrentSmtpReportKeySource().ReportSealKey(ctx, sidecar.Id(networkId)); err != nil || key != nil {
			t.Fatalf("a network that keeps its own log: %+v, %v", key, err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_log_hosted (network_id, hosted_time) VALUES ($1, $2)`, networkId, server.NowUtc()))
		})
		if key, err := CurrentSmtpReportKeySource().ReportSealKey(ctx, sidecar.Id(networkId)); !errors.Is(err, smtpedgeservice.ErrSmtpReportKeyUnavailable) || key != nil {
			t.Errorf("the same network before its hosted log is read: %+v, %v", key, err)
		}
	})
}
