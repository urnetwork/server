//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NOTICE-6 (QD-1621, QD-1700): a deleted account's three ledger rows leave together, by the ledger's daily pass, once its
// last daily row has aged out, its last operation has closed and no preservation order covers it. Ana deletes her account
// with a call still open, Hal deletes his under an order, Ida deletes hers with nothing open, and Cyd's stays open.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The three rows that leave together.
var notice6AccountTables = []string{"compute_account", "compute_charge_total", "compute_charge_pruned"}

// A closed account's three rows and the daily rows that keep them.
var notice6Tables = append(slices.Clone(notice6AccountTables), "compute_charge_day")

const (
	// what Postgres answers for the case's own interruption
	notice6Interrupted = "P0001"
	// the note each account keeps, which no service may read
	notice6NotePath = "kiln.txt"
	notice6Note     = "The kiln is lit again on Thursday, after the glaze has dried."
	notice6Screen   = "Ana's laptop"
)

// One person with an account of their own and a device on it.
type notice6Account struct {
	*WorldPerson
	networkId sidecar.Id
	device    *sidecart3.T3Device
}

// The ledger, its clock and its settings as they ship.
type notice6World struct {
	*computeLedgerWorld
}

// Signs a person up, enrolls their device, saves a note on it and buys ten credits.
func (self *notice6World) addAccount(ctx context.Context, t testing.TB, name string) *notice6Account {
	t.Helper()
	person, err := self.NewPerson(ctx, "notice6-"+name)
	if err != nil {
		t.Fatal(err)
	}
	network, err := self.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
		Name: person.Name, NetworkId: person.PersonalNetworkId, OwnerUserId: person.UserId,
		OwnerMemberId: sidecar.Id(person.UserId), Root: person.PersonalRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	// the device keeps its log in the hosted store, as one from before the free tier's move does, and no plan stays
	if err := worldNameHostedStore(ctx, person.PersonalNetworkId, true); err != nil {
		t.Fatal(err)
	}
	devices, err := network.AddSidecars(ctx, 1, self.configureDevice)
	if err != nil {
		t.Fatal(err)
	}
	if err := network.Bootstrap(ctx, devices[0]); err != nil {
		t.Fatal(err)
	}
	notes, err := network.CreateRepo(ctx, devices[0], protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatal(err)
	}
	writeUserLife4File(ctx, t, notes, notice6NotePath, notice6Note, false)
	readUserLife4File(ctx, t, notes, notice6NotePath, notice6Note)
	if err := worldNameHostedStore(ctx, person.PersonalNetworkId, false); err != nil {
		t.Fatal(err)
	}
	self.awaitApiProjection(ctx, devices[0])
	account := &notice6Account{WorldPerson: person, networkId: sidecar.Id(person.PersonalNetworkId), device: devices[0]}
	self.paidLot(ctx, account.networkId, 10*computeLedgerCredit)
	return account
}

// One daily pass at the ledger's time, on the settings it ships with. Its sums must agree.
func (self *notice6World) sweep(ctx context.Context, t testing.TB, cursor *computeledger.ComputeRollupCursor) *computeledger.ComputeRollupResult {
	t.Helper()
	passed, err := computeledger.ComputeRollupDay(self.env, ctx, self.settings, cursor)
	if err != nil || passed.Cursor.Phase != computeledger.ComputeRollupPhaseDone {
		t.Fatalf("the ledger's daily pass at %s: %+v, %v", self.clock.Now(), passed, err)
	}
	if len(passed.Mismatches) != 0 {
		t.Errorf("the daily pass at %s found sums that disagree: %+v", self.clock.Now(), passed.Mismatches)
	}
	return passed
}

// Requires one network's lifetime total to be amount over count charges, and its daily and pruned rows to add up to it.
func (self *notice6World) requireTotal(ctx context.Context, t testing.TB, who string, networkId sidecar.Id, amount int64, count int64) {
	t.Helper()
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	var sums []*computemodel.ComputeRollupSums
	if err := db.Tx(ctx, func(tx operator.DbTx) (err error) {
		sums, err = computemodel.ComputeRollupSumsInTx(self.env, ctx, tx, []operator.Id{networkId})
		return err
	}, operator.DbIsolationReadCommitted); err != nil {
		t.Fatalf("read %s's sums: %v", who, err)
	}
	if len(sums) != 1 || !sums[0].Balanced() || sums[0].Total.AmountNanoUsd != amount || sums[0].Total.Count != count {
		found := []computemodel.ComputeRollupSums{}
		for _, sum := range sums {
			found = append(found, *sum)
		}
		t.Errorf("%s's sums are %+v, want a balanced total of %d over %d charges", who, found, amount, count)
	}
}

// Every ledger row of the case for networkId as JSON, by table.
func notice6Rows(ctx context.Context, networkId sidecar.Id) map[string][]string {
	tableRows := map[string][]string{}
	server.Db(ctx, func(conn server.PgConn) {
		for _, table := range notice6Tables {
			rows := []string{}
			result, err := conn.Query(ctx, `SELECT to_jsonb(r)::text FROM `+table+` r WHERE network_id = $1 ORDER BY 1`, server.Id(networkId))
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var row string
					server.Raise(result.Scan(&row))
					rows = append(rows, row)
				}
			})
			tableRows[table] = rows
		}
	})
	return tableRows
}

// Requires accountCount rows in each of the three tables and dayCount daily rows, and answers them.
func requireNotice6Rows(ctx context.Context, t testing.TB, who string, networkId sidecar.Id, accountCount int, dayCount int) map[string][]string {
	t.Helper()
	tableRows := notice6Rows(ctx, networkId)
	for _, table := range notice6Tables {
		want := accountCount
		if table == "compute_charge_day" {
			want = dayCount
		}
		if len(tableRows[table]) != want {
			t.Errorf("%s has %d %s rows, want %d", who, len(tableRows[table]), table, want)
		}
	}
	return tableRows
}

// Requires every row to be as it was.
func requireNotice6Same(ctx context.Context, t testing.TB, what string, networkId sidecar.Id, before map[string][]string) {
	t.Helper()
	if after := notice6Rows(ctx, networkId); !maps.EqualFunc(after, before, slices.Equal[[]string]) {
		t.Errorf("%s: the rows went from %v to %v", what, before, after)
	}
}

// How many lots networkId's credits stand in.
func notice6LotCount(ctx context.Context, networkId sidecar.Id) (count int64) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM compute_lot WHERE network_id = $1`, server.Id(networkId)).Scan(&count))
	})
	return count
}

// The private Stripe of a person who never had a subscription, which a deletion asks once.
func serveNoticeStripe(t testing.TB, networkId server.Id) (restore func()) {
	t.Helper()
	stripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != "/v1/subscriptions/search" ||
			request.URL.Query().Get("query") != fmt.Sprintf("metadata['network_id']:'%s'", networkId) {
			t.Errorf("the deletion asked Stripe for %s %s", request.Method, request.URL.Path)
			http.Error(w, "unexpected private Stripe request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"search_result","data":[],"has_more":false}`)
	}))
	popVault := server.Vault.PushSimpleResource("stripe.yml", []byte("api:\n  token: sk_test_notice_no_subscription\n"))
	restoreOrigin, err := controller.Testing_UseLoopbackStripeOrigin(stripe.URL)
	if err != nil {
		popVault()
		stripe.Close()
		t.Fatal(err)
	}
	return func() {
		restoreOrigin()
		popVault()
		stripe.Close()
	}
}

// A person's deletion of their own account, as their app asks for it.
func deleteNoticeAccount(ctx context.Context, t testing.TB, api *sidecart3.T3Api, networkId server.Id, root string) *controller.NetworkRemoveResult {
	t.Helper()
	defer serveNoticeStripe(t, networkId)()
	status, body, err := api.Call(ctx, http.MethodPost, "/auth/network-delete", root, nil)
	result := &controller.NetworkRemoveResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, result) != nil {
		t.Fatalf("the account's deletion answered HTTP %d, %v", status, err)
	}
	return result
}

// The next point of the case, a deletion at path that root asks for. Where a chaos run loses its answer the app asks again,
// and must hear that the sign-in went with what it deleted. Answers whether that was this run's fault.
func (self *userReviewQualification) losesDeletion(ctx context.Context, t testing.TB, world *World, networkId server.Id, root string, path string, request any) bool {
	t.Helper()
	defer serveNoticeStripe(t, networkId)()
	status, body, lost := self.loseAnswer(t, world, path, func() (int, []byte, error) {
		return world.T3().Api().Call(ctx, http.MethodPost, path, root, request)
	})
	if lost && status != http.StatusUnauthorized && status != http.StatusForbidden {
		t.Errorf("asked again after its lost answer, %s answered HTTP %d %s, want the sign-in to be gone", path, status, body)
	}
	return lost
}

// Deletes the account, at a point of the case where qualification names one, and requires its three rows to outlast it,
// closed and otherwise as they were.
func (self *notice6World) deleteAccount(ctx context.Context, t testing.TB, account *notice6Account, qualification *userReviewQualification) {
	t.Helper()
	before := notice6Rows(ctx, account.networkId)
	result := &controller.NetworkRemoveResult{}
	if qualification == nil || !qualification.losesDeletion(ctx, t, self.World, account.PersonalNetworkId, account.PersonalRoot, "/auth/network-delete", nil) {
		result = deleteNoticeAccount(ctx, t, self.T3().Api(), account.PersonalNetworkId, account.PersonalRoot)
	}
	if result.Error != nil || !model.IsNetworkDeleted(ctx, account.PersonalNetworkId) || model.GetNetworkUser(ctx, account.UserId) != nil {
		t.Fatalf("%s could not delete the account: %+v", account.Name, result.Error)
	}
	after := requireNotice6Rows(ctx, t, account.Name+" after the deletion", account.networkId, 1, 1)
	for _, table := range notice6Tables[1:] {
		if !slices.Equal(after[table], before[table]) {
			t.Errorf("%s's deletion changed its %s rows from %v to %v", account.Name, table, before[table], after[table])
		}
	}
	state, err := computemodel.ComputeAccountGet(self.env, ctx, account.networkId)
	if err != nil || state == nil || state.State != computemodel.ComputeAccountStateClosed {
		t.Errorf("%s's compute account after the deletion: %+v, %v", account.Name, state, err)
	}
}

// An order of 18 U.S.C. 2703(f) for all of account's network, filed at the ledger's time.
func (self *notice6World) hold(ctx context.Context, t testing.TB, account *notice6Account) *model.LegalHold {
	t.Helper()
	networkId := account.PersonalNetworkId
	var caseId server.Id
	server.Tx(ctx, func(tx server.PgTx) {
		var err error
		caseId, _, err = model.OpenAbuseCaseInTx(ctx, tx, &model.AbuseCaseArgs{
			NetworkId:     &networkId,
			Category:      model.AbuseCategoryOther,
			Target:        model.AbuseTarget{Kind: model.AbuseTargetKindNetwork, Name: networkId.String()},
			ReporterClass: model.AbuseReporterClassLawEnforcement,
			JoinKind:      model.AbuseJoinKindNetwork,
			JoinKey:       networkId.String(),
		}, self.clock.Now(), model.DefaultAbuseSettings())
		server.Raise(err)
	})
	placed, err := controller.PlaceLegalHold(ctx, &model.LegalHoldArgs{
		NetworkId: networkId, CaseId: caseId, Kind: sidecar.HoldKindPreserve2703f, Scope: sidecar.HoldScopeNetwork(),
	})
	if err != nil || !placed.Inserted {
		t.Fatalf("place the hold: %+v, %v", placed, err)
	}
	return placed.Hold
}

// The order of the steps is the ledger's own: an account opened, used and pruned once like any other, then two of the
// three kinds of closure on one day, and one pass 401 days after that day for all of them.
func TestE2eUserNotice6(t *testing.T) {
	qualification := qualifyUserReview(t, "NOTICE-6", 2)
	closing := newCaseClose(t, "NOTICE-6", nil)
	closing.leaveOut("the case counts each kept and removed row by its table", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case moves the ledger's clock and reads each account's own totals", sidecartest.CaseCheckMoney)
	closing.leaveOut("a deleted account's signed log goes with it", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := &notice6World{computeLedgerWorld: newComputeLedgerWorld(t)}
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		if world.settings.DayRowRetention != 400*24*time.Hour {
			t.Fatalf("the ledger ships with daily rows kept for %s, want 400 days", world.settings.DayRowRetention)
		}

		// a hold's store and clock, as an abuse host has them
		cluster, err := world.T3().Host().Blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		defer model.InstallAbuseHoldStore(model.NewAbuseHoldStore(cluster))()
		model.SetAbuseHoldSoftStateSource(model.NewAbuseHoldSoftStateSource(world.T3().Host(), nil))
		defer model.SetAbuseHoldSoftStateSource(nil)
		defer server.Testing_PushAbuseConfig("holds_enabled: true\n")()
		defer controller.Testing_SetLegalHoldNow(world.clock.Now)()

		// the ledger's whole day is the case's clock from here, so no step straddles a real midnight
		world.clock.AdvanceTo(computemodel.ComputeUtcDay(world.clock.Now()).Add(26 * time.Hour))
		world.redis.followsClock.Store(true)
		// the pass of that day, over no account yet, makes the days its charges are kept in
		world.sweep(ctx, t, nil)
		ana, hal := world.addAccount(ctx, t, "ana"), world.addAccount(ctx, t, "hal")
		ida, cyd := world.addAccount(ctx, t, "ida"), world.addAccount(ctx, t, "cyd")
		accounts := []*notice6Account{ana, hal, ida, cyd}
		closing.Screens().Showed(notice6Screen, "her note", notice6Note)
		closing.Screens().Says(notice6Screen, "her note", notice6Note)
		closing.Plant(world.T3().Net().Capture(), "note", notice6Note)
		networkIds := []sidecar.Id{}
		for _, account := range accounts {
			networkIds = append(networkIds, account.networkId)
			world.settleInference(ctx, account.device, computeLedgerCredit)
		}
		if booked := world.bookNetworks(ctx, networkIds...); booked != len(accounts) {
			t.Fatalf("the ledger booked %d charges, want one for each account", booked)
		}
		// Each account has an older day already summed away, which a pass that keeps one day takes in two.
		short := *world.settings
		short.DayRowRetention = 24 * time.Hour
		world.clock.Advance(48 * time.Hour)
		if pruned, err := computeledger.ComputeRollupDay(world.env, ctx, &short, nil); err != nil || pruned.PrunedRowCount != int64(len(accounts)) || len(pruned.Mismatches) != 0 {
			t.Fatalf("the prune of the first day: %+v, %v", pruned, err)
		}

		// The last day any of them is used. Ana starts two more calls.
		lastDay := computemodel.ComputeUtcDay(world.clock.Now())
		for _, account := range accounts {
			world.settleInference(ctx, account.device, computeLedgerCredit)
		}
		if booked := world.bookNetworks(ctx, networkIds...); booked != len(accounts) {
			t.Fatalf("the ledger booked %d charges of the last day, want one for each account", booked)
		}
		finishing, err := world.prepareInference(ctx, ana.device, computeLedgerCredit)
		if err != nil {
			t.Fatal(err)
		}
		staying, err := world.prepareInference(ctx, ana.device, computeLedgerCredit)
		if err != nil {
			t.Fatal(err)
		}
		for _, account := range accounts {
			requireNotice6Rows(ctx, t, account.Name, account.networkId, 1, 1)
			world.requireTotal(ctx, t, account.Name, account.networkId, 2*computeLedgerCredit, 2)
		}

		// 1. Nothing has closed Cyd's account, so the deletion's transaction refuses and leaves everything.
		cydBefore := notice6Rows(ctx, cyd.networkId)
		staff := session.NewLocalClientSession(ctx, "", nil)
		defer staff.Cancel()
		if err := closing.Surprises().Expect("the deletion's transaction refuses Cyd's open account, whose caller recovers the refusal and logs it",
			sidecartest.CaseSurpriseError, regexp.QuoteMeta(computemodel.ErrComputeNetworkOpen.Error()), 1, 1); err != nil {
			t.Fatal(err)
		}
		var refused error
		server.HandleError(func() {
			controller.RemoveNetworkAndContacts(staff, cyd.PersonalNetworkId, &cyd.UserId, nil)
		}, func(err error) {
			refused = err
		})
		if !errors.Is(refused, computemodel.ErrComputeNetworkOpen) {
			t.Errorf("the deletion of an open account answered %v, want ErrComputeNetworkOpen", refused)
		}
		if model.IsNetworkDeleted(ctx, cyd.PersonalNetworkId) || model.GetNetworkUser(ctx, cyd.UserId) == nil {
			t.Fatal("the refused deletion took Cyd's account")
		}
		requireNotice6Same(ctx, t, "the refused deletion of Cyd's account", cyd.networkId, cydBefore)
		requireUserLife4Identity(ctx, t, world.T3().Api(), cyd.device.Sidecar().Identity().SidecarId, cyd.device.Bearer(), true)
		if balance, err := world.client(cyd.device).Balance(ctx); err != nil || balance.BalanceNanoUsd != 8*computeLedgerCredit {
			t.Errorf("Cyd's balance after the refusal: %+v, %v, want %d", balance, err, 8*computeLedgerCredit)
		}

		world.deleteAccount(ctx, t, ana, qualification)
		world.deleteAccount(ctx, t, ida, nil)

		// A webhook that comes late cannot credit a closed account, nor reopen it.
		anaClosed, lots := notice6Rows(ctx, ana.networkId), notice6LotCount(ctx, ana.networkId)
		late, err := computeledger.ComputeCreditLot(world.env, ctx, world.settings, &computeledger.ComputeCreditRequest{
			NetworkId: ana.networkId, Kind: computemodel.ComputeLotKindPurchase, Market: computemodel.ComputeMarketGooglePlay,
			MarketRef: "late-" + ana.networkId.String(), AmountNanoUsd: 5 * computeLedgerCredit,
		})
		if !errors.Is(err, computeledger.ErrComputeAccountClosed) {
			t.Errorf("a late credit answered %+v, %v, want ErrComputeAccountClosed", late, err)
		}
		if after := notice6LotCount(ctx, ana.networkId); after != lots {
			t.Errorf("the late credit left %d lots, want %d", after, lots)
		}
		requireNotice6Same(ctx, t, "the late credit", ana.networkId, anaClosed)
		if held, err := world.holdInference(ctx, ana.device, computeLedgerCredit); err == nil && held.Admitted {
			t.Error("a deleted account was admitted to a new call")
		}

		// One of the calls Ana started before the deletion ends, and its charge joins the kept totals.
		for _, want := range []computeledger.ComputeSettleState{computeledger.ComputeSettleSettled, computeledger.ComputeSettleRepeat} {
			settled, err := computeledger.ComputeSettle(world.env, ctx, world.settings, finishing)
			if err != nil || settled.State != want {
				t.Fatalf("the call from before the deletion settled as %+v, %v, want %s", settled, err, want)
			}
		}
		world.book(ctx, ana.networkId, 1)
		world.clock.Advance(24 * time.Hour)
		world.sweep(ctx, t, nil)
		world.requireTotal(ctx, t, ana.Name, ana.networkId, 3*computeLedgerCredit, 3)
		requireNotice6Rows(ctx, t, "Ana after the late settlement", ana.networkId, 1, 1)
		t.Log("Cyd's open account refused its deletion. Ana's closed one refused a late credit and took the charge of the call it had already started.")

		// Hal's order comes while his last day is still kept, and he deletes his account under it.
		world.clock.AdvanceTo(lastDay.Add(330*24*time.Hour + 2*time.Hour))
		hold := world.hold(ctx, t, hal)
		world.deleteAccount(ctx, t, hal, qualification)
		halHeld := notice6Rows(ctx, hal.networkId)

		// 2. At 400 days the last daily row is still there, on every account.
		world.clock.AdvanceTo(lastDay.Add(400*24*time.Hour + 2*time.Hour))
		if !world.clock.Now().Add(24 * time.Hour).Before(hold.ExpireTime) {
			t.Fatalf("Hal's hold ends at %s, before the pass the case checks it in", hold.ExpireTime)
		}
		if passed := world.sweep(ctx, t, nil); passed.PrunedRowCount != 0 {
			t.Errorf("the pass at 400 days took %d daily rows, want none", passed.PrunedRowCount)
		}
		for _, account := range accounts {
			requireNotice6Rows(ctx, t, account.Name+" at 400 days", account.networkId, 1, 1)
		}

		// A day later Ida's idle account goes whole. Ana's open call alone keeps hers.
		world.clock.Advance(24 * time.Hour)
		if passed := world.sweep(ctx, t, nil); passed.PrunedRowCount != 3 {
			t.Errorf("the pass at 401 days took %d daily rows, want Ana's, Ida's and Cyd's", passed.PrunedRowCount)
		}
		requireNotice6Rows(ctx, t, "Ida at 401 days", ida.networkId, 0, 0)
		anaKept := requireNotice6Rows(ctx, t, "Ana with a call still open", ana.networkId, 1, 0)
		world.requireTotal(ctx, t, ana.Name, ana.networkId, 3*computeLedgerCredit, 3)
		requireNotice6Same(ctx, t, "the pass over Hal's held account", hal.networkId, halHeld)
		cydKept := requireNotice6Rows(ctx, t, "Cyd at 401 days", cyd.networkId, 1, 0)
		t.Log("At 401 days Ida's idle account left whole, and Ana's outlasted its last daily row while her call was open.")

		released, err := computeledger.ComputeRelease(world.env, ctx, world.settings, ana.networkId, staying.OpKey)
		if err != nil || released != computeledger.ComputeReleaseReleased {
			t.Fatalf("Ana's last call closed as %s, %v", released, err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				CREATE FUNCTION notice6_interrupt() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION 'the case interrupts this cleanup' USING ERRCODE = 'P0001'; END $$
			`))
			server.RaisePgResult(tx.Exec(ctx, `
				CREATE TRIGGER notice6_interrupt AFTER DELETE ON compute_charge_pruned
				FOR EACH ROW EXECUTE FUNCTION notice6_interrupt()
			`))
		})
		interrupted, err := computeledger.ComputeRollupDay(world.env, ctx, world.settings, nil)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != notice6Interrupted || interrupted == nil || interrupted.Cursor.After != nil || interrupted.NetworkCount != 0 {
			t.Fatalf("the interrupted cleanup answered %+v, %v", interrupted, err)
		}
		requireNotice6Same(ctx, t, "the interrupted cleanup of Ana's account", ana.networkId, anaKept)
		requireNotice6Same(ctx, t, "the interrupted cleanup beside Hal's account", hal.networkId, halHeld)
		requireNotice6Same(ctx, t, "the interrupted cleanup beside Cyd's account", cyd.networkId, cydKept)

		// 3. The retry goes on from where the pass stopped.
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DROP TRIGGER notice6_interrupt ON compute_charge_pruned`))
		})
		world.sweep(ctx, t, interrupted.Cursor)
		requireNotice6Rows(ctx, t, "Ana after the retried cleanup", ana.networkId, 0, 0)
		requireNotice6Same(ctx, t, "the retried cleanup beside Hal's held account", hal.networkId, halHeld)
		requireNotice6Same(ctx, t, "the retried cleanup beside Cyd's open account", cyd.networkId, cydKept)
		t.Log("The interrupted cleanup left Ana's three rows as they were, and its retry took them together.")

		// The order alone kept Hal's account.
		world.clock.AdvanceTo(hold.ExpireTime)
		world.sweep(ctx, t, nil)
		requireNotice6Rows(ctx, t, "Hal after the order's end", hal.networkId, 0, 0)
		requireNotice6Same(ctx, t, "the last pass beside Cyd's open account", cyd.networkId, cydKept)

		qualification.finish(t)
		closing.finish(ctx, t)
	})
}
