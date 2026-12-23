package controller

import (
	"bytes"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	connectprotocol "github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A child client's history, an app window client's, is answered 404 and
// counted, active or retired; a top-level device's and a providing device's
// are served as before.
func TestGetClientKeyHistoryRefusesChildClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		_, credential, _ := newStClientKeyHistoryControllerFixture(tb)
		ctx := tb.Context()
		parent := *credential.ClientId
		providerDevice, provider := server.NewId(), server.NewId()
		model.Testing_CreateDevice(ctx, credential.NetworkId, providerDevice, provider, "provider", "test")
		model.SetProvide(ctx, provider, map[model.ProvideMode][]byte{model.ProvideModePublic: bytes.Repeat([]byte{41}, 32)})
		childDevice, child := server.NewId(), server.NewId()
		model.Testing_CreateDevice(ctx, credential.NetworkId, childDevice, child, "window", "test")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET source_client_id = $2 WHERE client_id = $1`, child, parent))
		})
		for index, clientId := range []server.Id{parent, provider, child} {
			if err := SetClientKey(ctx, clientId, &connectprotocol.ClientKey{PublicKey: bytes.Repeat([]byte{byte(9 + index)}, 32)}); err != nil {
				tb.Fatal(err)
			}
		}
		clientSession := session.Testing_CreateClientSession(ctx, credential)
		for name, clientId := range map[string]server.Id{"top-level device": parent, "providing device": provider} {
			result, err := GetClientKeyHistory(&GetClientKeyHistoryArgs{ClientId: clientId}, clientSession)
			if err != nil || result == nil || len(result.History) != 1 {
				tb.Fatalf("%s history was not served as before: %v", name, err)
			}
		}
		if isChild, err := model.IsChildNetworkClient(ctx, provider); err != nil || isChild {
			tb.Fatalf("a providing device reads as a child: %v", err)
		}

		before := testutil.ToFloat64(clientKeyHistoryChildRefusalCounter)
		result, err := GetClientKeyHistory(&GetClientKeyHistoryArgs{ClientId: child}, clientSession)
		if err == nil || result != nil || !strings.HasPrefix(err.Error(), "404 ") {
			tb.Fatalf("a child client's history was served: %v", err)
		}
		if refused := testutil.ToFloat64(clientKeyHistoryChildRefusalCounter); refused != before+1 {
			tb.Fatalf("the refusal was counted %v times", refused-before)
		}
		// retired, it stays refused
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = false WHERE client_id = $1`, child))
		})
		if _, err := GetClientKeyHistory(&GetClientKeyHistoryArgs{ClientId: child}, clientSession); err == nil || !strings.HasPrefix(err.Error(), "404 ") {
			tb.Fatalf("a retired child client's history was answered: %v", err)
		}
		// an unknown client is still no signed evidence, as before
		if result, err := GetClientKeyHistory(&GetClientKeyHistoryArgs{ClientId: server.NewId()}, clientSession); err != nil || result == nil || len(result.History) != 0 {
			tb.Fatalf("an unknown client: %v", err)
		}
	})
}
