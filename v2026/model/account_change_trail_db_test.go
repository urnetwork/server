package model

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The account change trail (account_change_trail.go) of the changes whose
// routes call a chain or a store, made at the model.

type accountChangeTrailTestRecord struct {
	Change   string `json:"change"`
	Subject  string `json:"subject_id"`
	Previous string `json:"previous"`
	New      string `json:"new"`
	Actor    *struct {
		ClientId *server.Id `json:"client_id"`
	} `json:"actor"`
}

// The network's records by change; a change recorded twice fails the test.
func accountChangeTrailTestRecords(t testing.TB, ctx context.Context, networkId server.Id) map[string]*accountChangeTrailTestRecord {
	t.Helper()
	records := map[string]*accountChangeTrailTestRecord{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT event_details FROM audit_network_event WHERE network_id = $1 AND event_type = 'account_changed'`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var details string
				server.Raise(result.Scan(&details))
				record := &accountChangeTrailTestRecord{}
				server.Raise(json.Unmarshal([]byte(details), record))
				if records[record.Change] != nil {
					t.Errorf("%s is recorded twice", record.Change)
				}
				records[record.Change] = record
			}
		})
	})
	return records
}

// The Gamma switches and limit a request moves, the Gamma purchase it starts
// and the Seeker holder it marks each make one record naming its client. The
// same settings again, and the same changes under a context no request made (a
// task, as the automatic charges are), make none.
func TestGammaAndSeekerChangesRecordTheRequestsClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId, clientId := server.NewId(), server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "accountchangetrail", userId)
		clientSession := payoutWalletTrailTestRequest(t, session.NewByJwt(networkId, userId, "accountchangetrail", false, false).Client(server.NewId(), clientId), false)
		now := server.NowUtc()

		off, limit := false, int64(5)
		settings := &GammaAccountSettings{AutoRenew: &off, MonthlyLimit: &limit}
		SetGammaAccountSettings(clientSession.Ctx, networkId, settings, now)
		SetGammaAccountSettings(clientSession.Ctx, networkId, settings, now)
		intent := gammaRemovalTestIntent(t, clientSession.Ctx, networkId, "synthetic-hotkey", GammaPurposePurchase, now)
		connect.AssertEqual(t, MarkWalletSeekerHolder("synthetic-wallet", clientSession), nil)
		connect.AssertEqual(t, MarkWalletSeekerHolder("synthetic-wallet", clientSession), nil)

		// no request's
		on := true
		SetGammaAccountSettings(ctx, networkId, &GammaAccountSettings{AutoRenew: &on}, now)
		gammaRemovalTestIntent(t, ctx, networkId, "synthetic-hotkey-2", GammaPurposePurchase, now)

		records := accountChangeTrailTestRecords(t, ctx, networkId)
		connect.AssertEqual(t, len(records), 4)
		for _, want := range []accountChangeTrailTestRecord{
			{Change: "gamma_auto_renew", Previous: "on", New: "off"},
			{Change: "gamma_monthly_limit", Previous: "none", New: "5"},
			{Change: "gamma_purchase_started", Subject: intent.IntentId.String(), New: SolanaPlanMonthly},
			{Change: "wallet_seeker_holder", New: "on"},
		} {
			record := records[want.Change]
			if record == nil {
				t.Errorf("no record of %s", want.Change)
				continue
			}
			if record.Subject != want.Subject || record.Previous != want.Previous || record.New != want.New {
				t.Errorf("%s recorded %+v, want %+v", want.Change, record, want)
			}
			if record.Actor == nil || record.Actor.ClientId == nil || *record.Actor.ClientId != clientId {
				t.Errorf("the record of %s does not name the client", want.Change)
			}
		}
	})
}
