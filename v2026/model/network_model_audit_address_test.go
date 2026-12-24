package model

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/go-playground/assert/v2"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The network-create audit row keeps no part of the client's address (owner,
// 2026-12-10): neither the raw ip:port nor the peppered hash of its network
// and the port, which rows written before kept and nothing read.
func TestAuditNetworkCreateStoresNoAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		clientAddress := "192.0.2.6:4321"
		addressHash, err := server.ClientIpHash("192.0.2.6")
		assert.Equal(t, err, nil)

		clientSession := session.NewLocalClientSession(ctx, clientAddress, nil)
		defer clientSession.Cancel()

		networkId := server.NewId()
		auditNetworkCreate(
			NetworkCreateArgs{
				NetworkName: "audithashtest",
			},
			networkId,
			clientSession,
		)

		var eventDetails string
		server.Tx(ctx, func(tx server.PgTx) {
			result, err := tx.Query(
				ctx,
				`
					SELECT event_details
					FROM audit_network_event
					WHERE network_id = $1 AND event_type = $2
				`,
				networkId,
				AuditEventTypeNetworkCreated,
			)
			server.WithPgResult(result, err, func() {
				assert.Equal(t, result.Next(), true)
				server.Raise(result.Scan(&eventDetails))
			})
		})

		for _, address := range []string{"192.0.2.6", "4321", hex.EncodeToString(addressHash[:])} {
			if strings.Contains(eventDetails, address) {
				t.Fatalf("audit event details hold the client's address (%q): %s", address, eventDetails)
			}
		}

		details := map[string]any{}
		assert.Equal(t, json.Unmarshal([]byte(eventDetails), &details), nil)
		for _, key := range []string{"client_address", "client_address_hash", "client_port"} {
			_, has := details[key]
			assert.Equal(t, has, false)
		}
	})
}

// A session with no parseable address audits without address fields rather
// than failing or storing a zero hash.
func TestAuditNetworkCreateNoAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		clientSession := session.NewLocalClientSession(ctx, "", nil)
		defer clientSession.Cancel()

		networkId := server.NewId()
		auditNetworkCreate(
			NetworkCreateArgs{
				NetworkName: "auditnoaddrtest",
			},
			networkId,
			clientSession,
		)

		var eventDetails string
		server.Tx(ctx, func(tx server.PgTx) {
			result, err := tx.Query(
				ctx,
				`
					SELECT event_details
					FROM audit_network_event
					WHERE network_id = $1 AND event_type = $2
				`,
				networkId,
				AuditEventTypeNetworkCreated,
			)
			server.WithPgResult(result, err, func() {
				assert.Equal(t, result.Next(), true)
				server.Raise(result.Scan(&eventDetails))
			})
		})

		details := map[string]any{}
		assert.Equal(t, json.Unmarshal([]byte(eventDetails), &details), nil)
		_, hasRaw := details["client_address"]
		assert.Equal(t, hasRaw, false)
		_, hasHash := details["client_address_hash"]
		assert.Equal(t, hasHash, false)
	})
}
