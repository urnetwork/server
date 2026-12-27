//go:build sidecar_pending

package computet3

// searchsigner on the private stores (SRCH-M13-03, SRCH-M13-04; DESIGN-COMPUTE §14.4's MG-S1, §21.5): its store's SQL
// on PostgreSQL 18 and its ticket map on the test Redis, through server's own adapters, with computetest.FakeBase as
// Base. MG-S1 belongs to the signer's own database, which CSRV-M13-01's list and `sidecarctl searchsigner migrate`
// will make; until then this test applies MG-S1's statements to its own database, beside the broker's groups, which
// production never does.

import (
	"context"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/hex"
	"math/big"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/searchsigner"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A screen that passes every payee.
type t3SearchSignerScreen struct{}

func (self t3SearchSignerScreen) Check(ctx context.Context, payee sidecar.WebSearchAddress, fresh bool) (searchsigner.SearchSignerScreenAnswer, error) {
	return searchsigner.SearchSignerScreenPass, nil
}

// The signer on the test's stores and a fake chain.
type t3SearchSigner struct {
	t3        *computeT3
	clock     *sidecartest.FakeClock
	base      *computetest.FakeBase
	settings  *searchsigner.SearchSignerSettings
	host      *searchsigner.SearchSignerHost
	signer    *searchsigner.SearchSigner
	line      *sidecar.WebSearchPolicyLine
	payer     sidecar.WebSearchAddress
	payerKey  *secp256k1.PrivateKey
	signerKey hpke.PrivateKey
}

func t3SearchSignerBytes(label string) []byte {
	hash := sha256.Sum256([]byte("searchsigner t3 " + label))
	return hash[:]
}

func newT3SearchSigner(t3 *computeT3) *t3SearchSigner {
	t := t3.t
	for _, migration := range searchsigner.SearchSignerMigrations() {
		t3.mustExec(migration.Sql)
	}
	self := &t3SearchSigner{t3: t3, clock: sidecartest.NewFakeClock(time.Date(2026, 11, 29, 12, 0, 10, 0, time.UTC))}
	base, err := computetest.NewFakeBase(&computetest.FakeBaseArgs{Clock: self.clock, Seed: "searchsigner t3"})
	if err != nil {
		t.Fatal(err)
	}
	self.base = base
	self.settings = searchsigner.DefaultSearchSignerSettings()
	self.settings.Enabled = true
	self.settings.DayMaxCount = 3
	sources := []searchsigner.SearchBaseSource{}
	for _, kind := range []computetest.FakeBaseSourceKind{computetest.FakeBaseCdp, computetest.FakeBaseAlchemy} {
		source, err := searchsigner.NewSearchBaseRpcSource(string(kind), base.Source(kind).Url(), base.HttpClient(), self.settings)
		if err != nil {
			t.Fatal(err)
		}
		sources = append(sources, source)
	}
	self.payerKey = secp256k1.PrivKeyFromBytes(t3SearchSignerBytes("payer"))
	self.payer = sidecar.WebSearchAddressOfKey(self.payerKey.PubKey())
	if self.signerKey, err = hpke.MLKEM768X25519().DeriveKeyPair(t3SearchSignerBytes("signer")); err != nil {
		t.Fatal(err)
	}
	signerBytes, err := self.signerKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	keysFile := []byte("payer_key: " + hex.EncodeToString(self.payerKey.Serialize()) + "\nsigner_key: " + hex.EncodeToString(signerBytes) + "\n")
	self.line = &sidecar.WebSearchPolicyLine{
		Network:      base.Network(),
		ChainId:      base.ChainId(),
		Asset:        sidecar.WebSearchAddress(base.Usdc()),
		AssetName:    computetest.FakeBaseUsdcName,
		AssetVersion: computetest.FakeBaseUsdcVersion,
		Payer:        self.payer,
		SignerKey:    self.signerKey.PublicKey(),
		Engines:      []*sidecar.WebSearchPolicyEngine{{Engine: sidecar.WebSearchEngineParallel, Host: "gateway.example", CeilingAmount: 15_000}},
	}
	lineJson, err := sidecar.WebSearchPolicyLineJson(self.line)
	if err != nil {
		t.Fatal(err)
	}
	self.host = &searchsigner.SearchSignerHost{
		SecretFile: func(name string) ([]byte, error) { return append([]byte{}, keysFile...), nil },
		Policy:     func() *sidecar.ComputePolicy { return &sidecar.ComputePolicy{Search: lineJson} },
		Db:         t3.db,
		Redis:      t3.redis,
		RedisPersistence: func(ctx context.Context) (*searchsigner.SearchSignerRedisPersistence, error) {
			return &searchsigner.SearchSignerRedisPersistence{}, nil
		},
		BaseSources: sources,
		Screen:      t3SearchSignerScreen{},
		Clock:       self.clock,
	}
	self.start()
	base.Fund(computetest.FakeEvmAddress(self.payer), big.NewInt(1_000_000_000))
	return self
}

// A signer process on the stores, as a restart makes one.
func (self *t3SearchSigner) start() {
	signer, err := searchsigner.NewSearchSigner(self.t3.ctx, self.host, self.settings)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	self.signer = signer
}

// One sign for label's ticket and nonce to payTo: the response, and the authorization where it signed.
func (self *t3SearchSigner) sign(label string, nonceLabel string, payTo sidecar.WebSearchAddress) (*protocol.SearchSignResponse, *protocol.ComputeSearchAuthorization) {
	t := self.t3.t
	sealed, key, err := sidecar.WebSearchSealPayee(self.line.SignerKey, &protocol.SearchPayee{PayTo: payTo[:], Nonce: t3SearchSignerBytes("nonce " + nonceLabel)}, &sidecar.WebSearchSealBinding{
		Engine: sidecar.WebSearchEngineParallel, Amount: 10_000, Asset: self.line.Asset, Network: self.line.Network,
	}, self.settings.WebSearch)
	if err != nil {
		t.Fatal(err)
	}
	response, err := self.signer.Sign(self.t3.ctx, &protocol.SearchSignRequest{
		Ticket: t3SearchSignerBytes("ticket " + label), Amount: 10_000, MinuteS: self.clock.Now().Truncate(time.Minute).Unix(), SealedPayee: sealed,
		Engine: sidecar.WebSearchEngineParallel,
	})
	if err != nil {
		t.Fatalf("sign %s: %v", label, err)
	}
	if response.GetRefusal() != protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_UNSPECIFIED {
		return response, nil
	}
	authorization, err := sidecar.WebSearchOpenAuthorization(key, response.GetSealedAuthorization())
	if err != nil {
		t.Fatal(err)
	}
	return response, authorization
}

// Submits authorization from sender.
func (self *t3SearchSigner) submit(sender computetest.FakeEvmAddress, authorization *protocol.ComputeSearchAuthorization) *computetest.FakeBaseReceipt {
	receipt, err := self.base.TransferWithAuthorization(sender, &computetest.FakeTransferAuthorization{
		From:        computetest.FakeEvmAddress(authorization.GetFrom()),
		To:          computetest.FakeEvmAddress(authorization.GetTo()),
		Value:       new(big.Int).SetUint64(authorization.GetValue()),
		ValidAfter:  uint64(authorization.GetValidAfterS()),
		ValidBefore: uint64(authorization.GetValidBeforeS()),
		Nonce:       [32]byte(authorization.GetNonce()),
	}, authorization.GetSignature())
	if err != nil {
		self.t3.t.Fatalf("the chain refused the authorization: %v", err)
	}
	return receipt
}

// Finalizes every block and runs a pass.
func (self *t3SearchSigner) settle() *searchsigner.SearchSettleResult {
	latest, _, _ := self.base.Heads()
	if err := self.base.Finalize(latest); err != nil {
		self.t3.t.Fatal(err)
	}
	result, err := self.signer.Settle(self.t3.ctx)
	if err != nil {
		self.t3.t.Fatalf("settle: %v", err)
	}
	return result
}

// MG-S1's statements, the issue under its advisory lock and caps, settlement, out-of-band and lapsed reports, the
// answers into the day, the retention, and a durable stop across a restart, all on PostgreSQL and the test Redis.
func TestSearchSignerOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		world := newT3SearchSigner(t3)
		defer world.base.Close()
		facilitator := computetest.NewFakeEvmKey("searchsigner t3", "facilitator")
		stranger := computetest.NewFakeEvmKey("searchsigner t3", "stranger")
		if err := world.signer.AddFacilitator(t3.ctx, sidecar.WebSearchAddress(facilitator.Address())); err != nil {
			t.Fatal(err)
		}
		if err := world.signer.AddFacilitator(t3.ctx, sidecar.WebSearchAddress(facilitator.Address())); err != nil {
			t.Fatalf("a facilitator added twice: %v", err)
		}
		if result := world.settle(); result.BlockCount != 1 {
			t.Fatalf("the first pass started the cursor at %+v", result)
		}

		payTo := sidecar.WebSearchAddress(computetest.NewFakeEvmKey("searchsigner t3", "payee").Address())
		_, settled := world.sign("settled", "settled", payTo)
		_, outOfBand := world.sign("out of band", "out of band", payTo)
		_, lapsing := world.sign("lapsing", "lapsing", payTo)
		if settled == nil || outOfBand == nil || lapsing == nil {
			t.Fatal("a sign was refused")
		}
		// a retry re-signs, a reused nonce refuses, the day's cap of three refuses a fourth
		if _, again := world.sign("settled", "settled", payTo); again == nil || string(again.GetSignature()) != string(settled.GetSignature()) {
			t.Fatal("a retry did not re-sign to the same bytes")
		}
		if response, _ := world.sign("reuse", "settled", payTo); response.GetRefusal() != protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_NONCE_REUSED {
			t.Fatalf("a reused nonce answered %s", response.GetRefusal())
		}
		if response, _ := world.sign("fourth", "fourth", payTo); response.GetRefusal() != protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_DAY_CAP {
			t.Fatalf("a fourth issue answered %s", response.GetRefusal())
		}
		dayStart := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
		if issued := t3.queryInt(`SELECT issued_count FROM search_signer_day WHERE day = $1::date`, dayStart.Format(time.DateOnly)); issued != 3 {
			t.Fatalf("the day issued %d", issued)
		}
		if open := t3.queryInt(`SELECT count(*) FROM search_signer_nonce WHERE outcome = 0`); open != 3 {
			t.Fatalf("%d open nonces", open)
		}

		world.clock.Advance(5 * time.Second)
		world.submit(facilitator.Address(), settled)
		receipt := world.submit(stranger.Address(), outOfBand)
		if result := world.settle(); result.SettledCount != 1 || result.OutOfBandCount != 1 || result.LapsedCount != 0 {
			t.Fatalf("the pass made %+v", result)
		}
		if again := world.settle(); again.BlockCount != 0 || again.SettledCount != 0 {
			t.Fatalf("a pass over no new block made %+v", again)
		}
		reports, err := world.signer.Reports(t3.ctx)
		if err != nil || len(reports.GetReports()) != 2 {
			t.Fatalf("reported %v (%v)", reports, err)
		}
		answers := &protocol.SearchSignerAnswers{}
		for _, report := range reports.GetReports() {
			if report.GetKind() == protocol.SearchSignerReportKind_SEARCH_SIGNER_REPORT_KIND_OUT_OF_BAND &&
				(string(report.GetPayee()) != string(payTo[:]) || string(report.GetTransaction()) != string(receipt.TxHash[:])) {
				t.Fatalf("the out-of-band report is %v", report)
			}
			answers.Answers = append(answers.Answers, &protocol.SearchSignerAnswer{Ticket: report.GetTicket(), Answer: protocol.SearchReportAnswer_SEARCH_REPORT_ANSWER_CHARGED})
		}
		for i := 0; i < 2; i++ {
			if err := world.signer.Answer(t3.ctx, answers); err != nil {
				t.Fatal(err)
			}
		}
		day, err := world.signer.Day(t3.ctx, &protocol.SearchSignerDayRequest{DayS: dayStart.Unix()})
		if err != nil || day.GetSettledCount() != 2 || day.GetAttributedCount() != 2 || day.GetAttributedValue() != 20_000 || day.GetUnattributedCount() != 0 {
			t.Fatalf("the day is %v (%v)", day, err)
		}

		// past the lapsing one's window
		world.clock.Advance(3 * time.Minute)
		world.base.Mine(1)
		if result := world.settle(); result.LapsedCount != 1 {
			t.Fatalf("the pass lapsed %d", result.LapsedCount)
		}
		reports, err = world.signer.Reports(t3.ctx)
		if err != nil || len(reports.GetReports()) != 1 || reports.GetReports()[0].GetKind() != protocol.SearchSignerReportKind_SEARCH_SIGNER_REPORT_KIND_LAPSED {
			t.Fatalf("after the window reported %v (%v)", reports, err)
		}
		if err := world.signer.Answer(t3.ctx, &protocol.SearchSignerAnswers{Answers: []*protocol.SearchSignerAnswer{
			{Ticket: reports.GetReports()[0].GetTicket(), Answer: protocol.SearchReportAnswer_SEARCH_REPORT_ANSWER_RELEASED},
		}}); err != nil {
			t.Fatal(err)
		}
		if unanswered := t3.queryInt(`SELECT count(*) FROM search_signer_nonce WHERE outcome <> 0 AND answer = 0`); unanswered != 0 {
			t.Fatalf("%d final authorizations unanswered", unanswered)
		}

		// a day past their windows, the answered nonces go; the day's totals stay
		world.clock.Advance(25 * time.Hour)
		world.base.Mine(1)
		if result := world.settle(); result.PrunedCount != 3 {
			t.Fatalf("the retention deleted %d", result.PrunedCount)
		}
		if rows := t3.queryInt(`SELECT count(*) FROM search_signer_nonce`); rows != 0 {
			t.Fatalf("%d nonces kept past their retention", rows)
		}
		if settledCount := t3.queryInt(`SELECT settled_count FROM search_signer_day WHERE day = $1::date`, dayStart.Format(time.DateOnly)); settledCount != 2 {
			t.Fatalf("the day's totals went with the nonces: %d", settledCount)
		}

		// Keep an existing signer online throughout the watcher decision. The broker has
		// yet to propagate any operator revision when this host must stop.
		other := *world
		other.start()
		defer other.signer.Close()
		if other.signer.Stopped() {
			t.Fatal("the second signer was already stopped")
		}
		// a foreign transfer stops signing, durably, until an operator restarts the signer
		if _, err := world.base.Transfer(computetest.FakeEvmAddress(world.payer), stranger.Address(), big.NewInt(1)); err != nil {
			t.Fatal(err)
		}
		if result, err := world.signer.Watch(t3.ctx); err != nil || !result.Stopped {
			t.Fatalf("the watcher answered %+v %v", result, err)
		}
		if response, authorization := other.sign("live replica", "live replica", payTo); authorization != nil ||
			response.GetRefusal() != protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_STOPPED || !other.signer.Stopped() {
			t.Fatalf("a live replica missed the watcher stop, refusal %s", response.GetRefusal())
		}
		world.signer.Close()
		world.start()
		defer world.signer.Close()
		if response, _ := world.sign("after the stop", "after the stop", payTo); response.GetRefusal() != protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_STOPPED {
			t.Fatalf("a restarted signer answered %s after a stop", response.GetRefusal())
		}
		if err := world.signer.Restart(t3.ctx); err != nil {
			t.Fatal(err)
		}
		if response, authorization := world.sign("after the restart", "after the restart", payTo); authorization == nil {
			t.Fatalf("after the operator's restart the signer answered %s", response.GetRefusal())
		}
	})
}

// Both a stop and a clear survive restarting the isolated signer. A stale update cannot roll either one back.
func TestSearchSignerOperatorStopOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		world := newT3SearchSigner(t3)
		defer world.base.Close()
		for _, revision := range []int64{1, 2, 3} {
			if answer, err := world.signer.OperatorStop(t3.ctx, revision); err != nil || answer.GetRevision() != revision {
				t3.t.Fatalf("delivery %v %v", answer, err)
			}
			world.signer.Close()
			world.start()
			if answer, err := world.signer.OperatorStop(t3.ctx, revision-1); err != nil || answer.GetRevision() != revision || world.signer.Stopped() != (revision%2 != 0) {
				t3.t.Fatalf("stale delivery %v %v", answer, err)
			}
			if held := t3.queryInt("SELECT revision FROM search_signer_operator_stop"); held != revision {
				t3.t.Fatalf("isolated primary holds %d", held)
			}
		}
	})
}
