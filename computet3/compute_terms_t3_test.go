//go:build sidecar_pending

package computet3

// The compute terms' web search clause on the private stack's PostgreSQL and Redis, running the real Lua (BAL-M13-03;
// DESIGN-COMPUTE §14.3, §21.9, compute-2): an acceptance committed to compute_terms and carried by the network's
// projection, which a lost cache's rebuild writes back; a projection absent or marked read past, to compute_terms; a
// stale version and an unpublished clause refused with nothing written; a newer version raising the flag and the row;
// and GET api/compute/terms' handler answering who accepted each clause and when.

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// A synthetic published clause at version, test only.
func computeT3TermsClause(version int64) *model.ComputeTermsClauseText {
	return &model.ComputeTermsClauseText{Clause: model.ComputeTermsClauseWebSearch, Version: version, Text: "A synthetic web search clause, test only."}
}

// Whether the broker reads networkId's clause accepted.
func computeT3SearchClauseAccepted(t3 *computeT3, networkId server.Id) bool {
	t3.t.Helper()
	accepted, err := controller.ComputeSearchClauseAccepted(t3.env, t3.ctx, networkId)
	if err != nil {
		t3.t.Fatal(err)
	}
	return accepted
}

// The clause accepted at version by userId for networkId.
func computeT3AcceptSearchClause(t3 *computeT3, published *model.ComputeTermsClauseText, networkId server.Id, userId server.Id, version int64) (*model.ComputeTerms, error) {
	return controller.ComputeAcceptSearchClause(t3.env, t3.ctx, model.DefaultComputeLedgerSettings(), published, &controller.ComputeSearchClauseAcceptRequest{
		NetworkId: networkId, UserId: userId, Version: version,
	})
}

// An acceptance reaches the projection's flag, which the broker reads; a lost cache's rebuild writes it back from
// compute_terms; a marked projection, and an absent one, are read past to compute_terms; a stale version and an
// unpublished clause write nothing; a repeat keeps the first acceptance; a newer version raises the flag and the row.
func TestTermsFlagReachesTheProjectionAndSurvivesARebuild(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ledger := newComputeT3Ledger(t3)
		now := time.Now().UTC()
		ledger.credit(model.ComputeLotKindPurchase, computeT3Usd(10), now.Add(-time.Hour), nil)
		ledger.rebuildFromLedger()
		key := model.ComputeProjectionKey(ledger.networkId)
		rows := func() int64 {
			return t3.queryInt(`SELECT count(*) FROM compute_terms WHERE network_id = $1 AND clause = $2`, ledger.networkId, model.ComputeTermsClauseWebSearch)
		}
		owner, admin := server.NewId(), server.NewId()
		if computeT3SearchClauseAccepted(t3, ledger.networkId) {
			t.Fatal("a network that accepted nothing reads accepted")
		}
		if _, err := computeT3AcceptSearchClause(t3, computeT3TermsClause(2), ledger.networkId, owner, 1); !errors.Is(err, controller.ErrComputeTermsChanged) || rows() != 0 {
			t.Fatalf("a stale version: %v, %d rows", err, rows())
		}
		if _, err := computeT3AcceptSearchClause(t3, nil, ledger.networkId, owner, 1); !errors.Is(err, controller.ErrComputeTermsUnpublished) || rows() != 0 {
			t.Fatalf("no clause published: %v, %d rows", err, rows())
		}

		accepted, err := computeT3AcceptSearchClause(t3, computeT3TermsClause(2), ledger.networkId, owner, 2)
		if err != nil || accepted.TermsVersion != 2 || accepted.UserId != owner || accepted.AcceptTime.IsZero() {
			t.Fatalf("the acceptance: %+v, %v", accepted, err)
		}
		if ledger.field(key, "search_clause") != 2 || !computeT3SearchClauseAccepted(t3, ledger.networkId) {
			t.Fatalf("the flag %d after the acceptance", ledger.field(key, "search_clause"))
		}
		// a booking's drop leaves the flag
		ledger.bookedSearch(now)
		if ledger.field(key, "search_clause") != 2 {
			t.Fatal("the drop took the flag")
		}
		// a lost cache: the rebuild writes the flag back from compute_terms
		ledger.rebuildFromLedger()
		if ledger.field(key, "search_clause") != 2 || !computeT3SearchClauseAccepted(t3, ledger.networkId) {
			t.Fatalf("the flag %d after a rebuild", ledger.field(key, "search_clause"))
		}
		// marked after a failover, and absent, the projection is read past to compute_terms
		if err := model.ComputeProjectionMarkRebuild(t3.env, t3.ctx, ledger.networkId); err != nil {
			t.Fatal(err)
		}
		if !computeT3SearchClauseAccepted(t3, ledger.networkId) {
			t.Error("a marked projection hid the acceptance")
		}
		ledger.dropCache()
		if !computeT3SearchClauseAccepted(t3, ledger.networkId) {
			t.Error("an absent projection hid the acceptance")
		}
		ledger.rebuildFromLedger()
		// a repeat keeps the first acceptance, its member and time
		again, err := computeT3AcceptSearchClause(t3, computeT3TermsClause(2), ledger.networkId, admin, 2)
		if err != nil || again.UserId != owner || !again.AcceptTime.Equal(accepted.AcceptTime) {
			t.Fatalf("a repeat: %+v, %v", again, err)
		}
		// a newer version, accepted by an Admin, raises the row and the flag
		newer, err := computeT3AcceptSearchClause(t3, computeT3TermsClause(3), ledger.networkId, admin, 3)
		if err != nil || newer.TermsVersion != 3 || newer.UserId != admin || ledger.field(key, "search_clause") != 3 || rows() != 1 {
			t.Fatalf("a newer version: %+v, %v, flag %d", newer, err, ledger.field(key, "search_clause"))
		}

		// a network that accepted with no projection: read from compute_terms, then carried by its first rebuild
		other := newComputeT3Ledger(t3)
		if _, err := computeT3AcceptSearchClause(t3, computeT3TermsClause(3), other.networkId, owner, 3); err != nil {
			t.Fatal(err)
		}
		if !computeT3SearchClauseAccepted(t3, other.networkId) {
			t.Error("an acceptance with no projection reads not accepted")
		}
		other.rebuildFromLedger()
		if other.field(model.ComputeProjectionKey(other.networkId), "search_clause") != 3 {
			t.Error("the first rebuild did not carry the acceptance")
		}
		// a network that accepted nothing reads not accepted, its projection present or absent
		none := newComputeT3Ledger(t3)
		if computeT3SearchClauseAccepted(t3, none.networkId) {
			t.Error("an absent projection of a network that accepted nothing reads accepted")
		}
		none.rebuildFromLedger()
		if computeT3SearchClauseAccepted(t3, none.networkId) {
			t.Error("a present projection of a network that accepted nothing reads accepted")
		}
	})
}

// GET api/compute/terms' handler answers the compute terms' version, the clause published, and who accepted each
// clause and when: the compute clause a purchase recorded and the web search clause an Admin accepted; POST answers the
// same after its acceptance.
func TestTermsOfANetworkShowWhoAndWhen(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ledger := newComputeT3Ledger(t3)
		buyer, admin := server.NewId(), server.NewId()
		if written, err := controller.ComputeRecordPurchaseTerms(t3.env, t3.ctx, ledger.networkId, buyer); err != nil || !written {
			t.Fatalf("the purchase's terms: %v, %v", written, err)
		}
		get, post := handler.NewComputeTermsHandlers(nil, func() *model.ComputeTermsClauseText { return computeT3TermsClause(4) })
		sidecarId := server.NewId()
		caller := &handler.ComputeApiCaller{
			Credential: handler.ComputeApiCredentialSidecar, NetworkId: ledger.networkId, SidecarId: &sidecarId, MemberId: &admin,
			Role: bridge.MemberRole_MEMBER_ROLE_ADMIN, Consented: true,
		}
		read := func(answer any, err error) map[string]any {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(answer)
			if err != nil {
				t.Fatal(err)
			}
			decoded := map[string]any{}
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatal(err)
			}
			return decoded
		}
		before := read(get(t3.env, context.Background(), caller, &handler.ComputeApiRequest{}))
		accepted, _ := before["accepted"].([]any)
		if before["terms_version"] != float64(model.ComputeTermsVersion) || before["may_accept"] != true || len(accepted) != 1 {
			t.Fatalf("before: %v", before)
		}
		if row := accepted[0].(map[string]any); row["clause"] != model.ComputeTermsClauseCompute || row["member_id"] != buyer.String() {
			t.Errorf("the purchase's acceptance: %v", row)
		}
		after := read(post(t3.env, context.Background(), caller, &handler.ComputeApiRequest{Body: []byte(`{"clause":"web_search","version":4}`)}))
		accepted, _ = after["accepted"].([]any)
		if len(accepted) != 2 {
			t.Fatalf("after: %v", after)
		}
		search := accepted[1].(map[string]any)
		acceptTime := time.UnixMilli(int64(search["accept_time_ms"].(float64)))
		if search["clause"] != model.ComputeTermsClauseWebSearch || search["version"] != float64(4) || search["member_id"] != admin.String() ||
			time.Since(acceptTime) < 0 || time.Hour < time.Since(acceptTime) {
			t.Errorf("the web search acceptance: %v", search)
		}
		clause, _ := after["web_search_clause"].(map[string]any)
		if clause["version"] != float64(4) || clause["text"] != computeT3TermsClause(4).Text {
			t.Errorf("the clause: %v", clause)
		}
	})
}
