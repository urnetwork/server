//go:build !sidecar_pending

package model

// A release leg until MG0's Gn-out: no owner table, so the session cap's
// exemption reads no no-egress declaration (QD-1622), and a top-level client's
// mint is what it was. The leg's database has no network_client_owner, so a
// read would fail.

import (
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

func TestSessionCapReadsNoDeclarationWithoutMg0(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		if server.SidecarMg0Linked() {
			t.Fatal("a release build links MG0")
		}
		var declaresNoEgress bool
		var err error
		server.Tx(ctx, func(tx server.PgTx) {
			declaresNoEgress, err = clientDeclaresNoEgressInTx(ctx, tx, server.NewId())
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, declaresNoEgress, false)
	})
}
