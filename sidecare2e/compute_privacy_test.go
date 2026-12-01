//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// CTEST-M12-05, the compute-2 ledger privacy cases for promotion codes and
// Stripe card fingerprints. The scan covers the private stack's Postgres
// rows, Redis keys and values, and API and broker process logs.

package sidecare2e

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/sidecart3"
)

// The promotion code, the processor's card fingerprint, and its bearer and
// signing credentials are forbidden in ledger persistence and process logs.
func TestComputePrivacyOnTheLocalStack(t *testing.T) {
	var logDir string
	prepareLogs := func() { logDir = prepareComputePrivacyLogs(t) }
	runComputeLedgerStripeTest(t, prepareLogs, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		capture, report := captureComputePrivacyStores(ctx, t, logDir)
		capture.AddSecret("Stripe API credential", []byte(world.stripe.ApiKey()))
		capture.AddSecret("Stripe webhook signing credential", []byte(world.stripe.WebhookSecret()))

		buyer := world.buyer(ctx, "privacy-ledger")
		networkId := sidecar.Id(buyer.NetworkId)
		client := world.client(buyer.Owner())
		computeledger.RegisterComputeSpendableService("integration-stripe-privacy", computeLedgerStripeBuyer{networkId: networkId})
		intentId, lot := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{PackCredits: 25})
		intent := world.stripe.PaymentIntent(intentId)
		charge, _ := intent["latest_charge"].(map[string]any)
		details, _ := charge["payment_method_details"].(map[string]any)
		card, _ := details["card"].(map[string]any)
		fingerprint, _ := card["fingerprint"].(string)
		if fingerprint == "" {
			t.Fatal("the synthetic payment had no card fingerprint")
		}
		capture.Forbid("raw Stripe card fingerprint", []byte(fingerprint))
		requireComputePrivacyPayer(ctx, t, world.env, fingerprint)

		spent := 3 * computeLedgerCredit
		world.settleInference(ctx, buyer.Owner(), spent)
		promoAmount := computeLedgerCredit
		promo := world.promo(ctx, promoAmount)
		capture.Forbid("raw promotion code", []byte(promo.Code))
		redeemed, err := client.Redeem(ctx, promo.Code)
		if err != nil || redeemed == nil || redeemed.CreditNanoUsd != promoAmount {
			t.Fatalf("redeem the privacy fixture promotion: %v", err)
		}

		// Public fixture values prove the scanner read this world's three sinks.
		logWitness := "compute privacy fixture " + networkId.String()
		glog.Info(logWitness)
		witnesses := map[string]computePrivacyWitness{
			"purchase reference": {class: sidecartest.PrivacyClassPostgres},
			"projection key":     {class: sidecartest.PrivacyClassRedis},
			"process marker":     {class: sidecartest.PrivacyClassLog},
		}
		capture.Forbid("purchase reference", []byte(intentId))
		capture.Forbid("projection key", []byte(computemodel.ComputeProjectionKey(networkId)))
		capture.Forbid("process marker", []byte(logWitness))
		check := func(phase string) {
			t.Helper()
			checkComputePrivacyStores(t, capture, report, phase, witnesses,
				"compute_lot", "compute_payer", "compute_payer_day", "compute_op",
				"compute_charge", "compute_promo_code", "compute_promo_redemption",
			)
		}
		check("settled operation")

		world.book(ctx, networkId, 1)
		refund, err := client.Refund(ctx, lot.LotId)
		// Booking draws the promotional credit first.
		if err != nil || refund == nil || refund.RefundedNanoUsd != lot.AmountNanoUsd-(spent-promoAmount) {
			t.Fatalf("refund the unspent credit: %v", err)
		}
		world.checkCharge(intentId, lot.AmountNanoUsd, refund.RefundedNanoUsd)
		spend, err := client.Spend(ctx, sidecar.ComputeSpendByMember)
		if err != nil || spend == nil || spend.AllTotal == nil || spend.AllTotal.AmountNanoUsd != spent {
			t.Fatalf("read the booked spend: %v", err)
		}
		check("booked operation and refund")
	})
}

func prepareComputePrivacyLogs(t testing.TB) string {
	t.Helper()
	logDir := t.TempDir()
	if err := glog.SetLogDir(logDir); err != nil {
		t.Fatal(err)
	}
	return logDir
}

func captureComputePrivacyStores(ctx context.Context, t testing.TB, logDir string) (*sidecartest.PrivacyCapture, *sidecart3.CaptureStoresReport) {
	t.Helper()
	capture := sidecartest.NewPrivacyCapture()
	capture.AddSource(func() []*sidecartest.PrivacyItem { return readComputePrivacyLogs(t, logDir) })
	report, err := sidecart3.CaptureStoreRows(ctx, capture, sidecart3.DefaultCaptureStoresSettings())
	if err != nil {
		t.Fatal(err)
	}
	return capture, report
}

type computePrivacyWitness struct {
	class  sidecartest.PrivacyClass
	source string
}

func checkComputePrivacyStores(t testing.TB, capture *sidecartest.PrivacyCapture, report *sidecart3.CaptureStoresReport,
	phase string, witnesses map[string]computePrivacyWitness, tables ...string) {
	t.Helper()
	seen := map[string]bool{}
	for _, finding := range capture.Scan() {
		if witness, isWitness := witnesses[finding.Needle]; isWitness {
			if finding.Class == witness.class && (witness.source == "" || finding.Source == witness.source) {
				seen[finding.Needle] = true
			}
			continue
		}
		// Findings can name a Redis key. Keep possibly private names out of output.
		t.Errorf("%s exposed %s in %s as %s at offset %d", phase, finding.Needle, finding.Class, finding.Form, finding.Offset)
	}
	for label, witness := range witnesses {
		if !seen[label] {
			t.Errorf("%s scan read no %s in %s", phase, label, witness.class)
		}
	}
	_, redisKeys, rows := report.Counts()
	if redisKeys == 0 || rows == 0 || len(report.Errors()) != 0 {
		t.Fatalf("%s scan read %d Redis keys and %d SQL rows with %d read errors", phase, redisKeys, rows, len(report.Errors()))
	}
	notRead := report.TablesNotRead()
	for _, table := range tables {
		if slices.Contains(notRead, table) {
			t.Fatalf("the privacy scan could not read %s", table)
		}
	}
}

func readComputePrivacyLogs(t testing.TB, dir string) []*sidecartest.PrivacyItem {
	t.Helper()
	glog.Flush()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	byteCount := 0
	var items []*sidecartest.PrivacyItem
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		byteCount += len(body)
		items = append(items, &sidecartest.PrivacyItem{Class: sidecartest.PrivacyClassLog, Name: "compute process log", Body: body})
	}
	if byteCount == 0 {
		t.Fatal("the compute privacy scan had no process logs to read")
	}
	return items
}

// Proves that the ledger actually received this fixture's fingerprint and
// used its keyed representation in the payer tables.
func requireComputePrivacyPayer(ctx context.Context, t testing.TB, env operator.Env, fingerprint string) {
	t.Helper()
	hash, err := computeledger.ComputePayerHash(computeledger.ComputeRegisteredLedgerSecrets(), computeledger.ComputePayerStripeCard, fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	db, err := env.Db()
	if err != nil {
		t.Fatal(err)
	}
	var present bool
	err = db.Db(ctx, func(conn operator.DbConn) error {
		rows, err := conn.Query(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM compute_payer JOIN compute_payer_day USING (payer_hash)
				WHERE payer_hash = $1
			)
		`, hash)
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			return rows.Err()
		}
		return rows.Scan(&present)
	}, operator.DbReadOnly)
	if err != nil || !present {
		t.Fatalf("the keyed payer was absent from the ledger: %v", err)
	}
}
