package controller

// st_ctf_launch_db_test.go — capture the flag's launch configuration end to end
// in the database (sn CAPTURETHEFLAG.md §11.2): st.yml's ctf block as the
// vault kit writes it, first in shadow with a configured version 3 line and
// a carry that stands in for one not created yet, then live, both with the
// draw secret key; the signed version 3 entry published from E with its carry
// and a 5 α award cap; and the driver's rows written to and read back from
// the real tables, equal to what the validator's audit recomputes. Each
// refusal ends with nothing sent and nothing recorded that a live root reads.

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"gopkg.in/yaml.v3"

	"github.com/urfoundation/sn/v2026/amendment"
	"github.com/urfoundation/sn/v2026/ctf"
	"github.com/urfoundation/sn/v2026/ledger"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	stconn "github.com/urnetwork/server/v2026/st"
)

// ctfLaunchAwardCapAlpha is the launch entry's award cap, 5 α.
const ctfLaunchAwardCapAlpha = 5

// ctfLaunchFunding funds epoch E so that every slot exceeds the award cap:
// 13,000 α over 2,490 slots is about 5.22 α a slot.
const ctfLaunchFunding = 13_000_000_000_000

var (
	// ctfLaunchShadowCarry is a carry address no contract can be created at,
	// which a shadow block names before the carry exists.
	ctfLaunchShadowCarry = common.HexToAddress("0x000000000000000000000000000000000000Ca77")
	// ctfLaunchOtherCarry is a carry the deployment does not configure.
	ctfLaunchOtherCarry = common.HexToAddress("0x00000000000000000000000000000000000000d8")
	// ctfLaunchSignerKeyHex is the test amendment signer's key, synthetic.
	ctfLaunchSignerKeyHex = strings.Repeat("5a", 32)
)

// ctfLaunchBlock is st.yml's ctf block as the vault kit writes it (factury
// ctf1221/vaultkit/ctf_vault_block.py, block_text): a comment, the mode, the
// carry, the draw secret key unless key is nil, and the configured lines.
func ctfLaunchBlock(mode StCtfMode, carry common.Address, key []byte, lines ...string) string {
	block := "ctf:\n  # capture the flag (sn CAPTURETHEFLAG.md 11.2), written by ctf_vault_block.py 2026-12-21T08:06Z\n" +
		"  mode: " + string(mode) + "\n  carry_address: \"" + carry.Hex() + "\"\n"
	if key != nil {
		block += "  draw_secret_key: \"0x" + hex.EncodeToString(key) + "\"\n"
	}
	if len(lines) != 0 {
		block += "  amendment_lines:\n"
		for _, line := range lines {
			block += "    - \"" + line + "\"\n"
		}
	}
	return block
}

// ctfLaunchLiveBlock is the vault kit's live block: the carry and, unless key
// is nil, the draw secret key.
func ctfLaunchLiveBlock(carry common.Address, key []byte) string {
	return ctfLaunchBlock(StCtfModeLive, carry, key)
}

// ctfLaunchShadowBlock is the vault kit's shadow block: the stand-in carry,
// the draw secret key unless nil, and the configured version 3 line.
func ctfLaunchShadowBlock(carry common.Address, key []byte, line string) string {
	return ctfLaunchBlock(StCtfModeShadow, carry, key, line)
}

// ctfLaunchConfig reads st.yml with block, a top-level ctf key, as the
// profile's ctf block, as the taskworker reads the vault's, and requires the
// block to stand.
func ctfLaunchConfig(t testing.TB, block string) *StConfig {
	t.Helper()
	var file struct {
		Ctf yaml.Node `yaml:"ctf"`
	}
	if err := yaml.Unmarshal([]byte(block), &file); err != nil || file.Ctf.Kind != yaml.MappingNode {
		t.Fatalf("the block %v", err)
	}
	f := releaseStVaultFile()
	f.TestnetNetuid = 25
	f.TestnetSettlementV2, f.TestnetVaultV2 = testLedgerV2Settlement, testLedgerV2Vault
	f.TestnetCtf = file.Ctf
	cfg, err := stConfigForProfile(stconn.ProfileTestnet, f, []string{"http://testnet.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CtfConfigError != "" || !cfg.Ctf.On() {
		t.Fatalf("the ctf block is refused: %q", cfg.CtfConfigError)
	}
	return cfg
}

// ctfLaunchUse makes cfg the driver's configuration, over the database's
// records.
func ctfLaunchUse(f *ctfFixture, cfg *StConfig) {
	f.cfg = cfg
	SetStConfig(cfg)
	setStCtfRecords(nil)
}

// ctfLaunchPublish pins the test signer and publishes entries, signed by it,
// as the amendment file; with up false the site answers 503.
func ctfLaunchPublish(t testing.TB, up bool, entries ...*amendment.Entry) {
	t.Helper()
	key, err := crypto.HexToECDSA(ctfLaunchSignerKeyHex)
	if err != nil {
		t.Fatal(err)
	}
	published := "sn: 25\nsigned_amendments:\n"
	for _, entry := range entries {
		if err := entry.Sign(key); err != nil {
			t.Fatal(err)
		}
		line, err := entry.Line()
		if err != nil {
			t.Fatal(err)
		}
		published += fmt.Sprintf("  - line: %q\n    signature: \"0x%s\"\n", line, hex.EncodeToString(entry.Signature))
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(published))
	}))
	t.Cleanup(site.Close)
	signer, url := stCtfAmendmentSigner, stCtfAmendmentUrl
	stCtfAmendmentSigner = func(uint64, uint16) (common.Address, bool) { return crypto.PubkeyToAddress(key.PublicKey), true }
	stCtfAmendmentUrl = site.URL
	stCtfAmendmentHolders.Clear()
	t.Cleanup(func() {
		stCtfAmendmentSigner, stCtfAmendmentUrl = signer, url
		stCtfAmendmentHolders.Clear()
	})
}

// ctfLaunchEntries are the signed entries of the launch's file: the extender
// pool's from epoch 6, and capture the flag's version 3 from E = 8 with carry.
func ctfLaunchEntries(carry common.Address) []*amendment.Entry {
	return []*amendment.Entry{
		amendment.NewExtenders(945, 25, ctfTestNoId, 6),
		amendment.NewCaptureTheFlagMixed(945, 25, ctfTestNoId, 8, carry, ctfLaunchAwardCapAlpha),
	}
}

// §11.2 live, from E = 8: st.yml's live block with the carry and the draw
// secret key, and the signed version 3 entry, mix the draw with the key's
// secret and cap each award at 5 α. The commitment, the draw, the result, its
// awards and pots, the ledger, the publish rows and the carry's return are
// written to the database and read back equal to the validator's audit, which
// approves the root under the entry's rules and refuses it by drand alone.
func TestStCtfLaunchLiveDrawsAMixedEpochInTheDatabase(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newCtfFixture(t, StCtfModeLive)
		ctfLaunchUse(f, ctfLaunchConfig(t, ctfLaunchLiveBlock(ctfTestCarry, ctfTestDrawSecretKey)))
		ctfLaunchPublish(t, true, ctfLaunchEntries(ctfTestCarry)...)
		key := f.cfg.DeploymentKey()
		awardCap := uint256.NewInt(ctfLaunchAwardCapAlpha * 1_000_000_000)
		if f.cfg.Ctf.Mode != StCtfModeLive || f.cfg.Ctf.CarryAddress != ctfTestCarry || !bytes.Equal(f.cfg.Ctf.DrawSecretKey, ctfTestDrawSecretKey) || len(f.cfg.Ctf.AmendmentLines) != 0 {
			t.Fatalf("live block %+v", f.cfg.Ctf)
		}

		// the signed entry is in force from E, not before
		if entry, err := stCtfInForce(f.ctx, f.cfg, 7); err != nil || entry != nil {
			t.Fatalf("before E: %v %v", entry, err)
		}
		entry, err := stCtfInForce(f.ctx, f.cfg, 8)
		if err != nil || entry == nil || entry.Configured() || entry.Version != amendment.V3 || entry.FromEpoch != 8 || entry.Ctf.Carry != ctfTestCarry ||
			!entry.Ctf.MixedDraw || entry.Ctf.AwardCapRao != awardCap.Uint64() {
			t.Fatalf("E: %+v %v", entry, err)
		}
		// the census of E commits the key's secret for E, and none before
		secret, err := stCtfDrawSecret(f.cfg, 8)
		if err != nil {
			t.Fatal(err)
		}
		if committed, err := stCtfCensusSecret(f.ctx, f.cfg, 8); err != nil || !bytes.Equal(committed, secret) {
			t.Fatalf("E's census secret: %v", err)
		}
		if committed, err := stCtfCensusSecret(f.ctx, f.cfg, 7); err != nil || committed != nil {
			t.Fatalf("a census secret before E: %v", err)
		}

		f.census[8] = ctfTestMixedCensusOf(t, 8, secret, ctfTestCandidates()...)
		f.commitRound(8, 1000)
		f.emission(8, ctfLaunchFunding)
		f.chain.head = f.chain.end(8)
		secretRef := ledger.RefOf(secret)

		requireLedgerV2Outcome(t, f.run(StCtfDriverStepCensus, 8), model.StPublishStatusConfirmed, false, "")
		if _, err := GetStLedgerV2Object(f.ctx, secretRef.String()); err == nil {
			t.Fatal("the draw secret is published with the commitment")
		}
		requireLedgerV2Outcome(t, f.run(StCtfDriverStepEpoch, 8), model.StPublishStatusConfirmed, false, "")
		requireCtfLog(t, f.takeLog(), "census 8", "close 8", "commit 8 prev 0")
		if data, err := GetStLedgerV2Object(f.ctx, secretRef.String()); err != nil || !bytes.Equal(data, secret) {
			t.Fatalf("the root does not reveal the draw secret: %v", err)
		}

		// the validator's audit, with the entry's rules, approves; by drand
		// alone it refuses
		f.rules = map[uint64]ctf.Rules{8: ctf.NewRules(true, awardCap.Uint64())}
		result := f.verify(nil)
		requireCtfAudit(t, result)
		e := result.Epochs[0]
		if !e.Drawn || !e.Mixed || e.Secret != [32]byte(secret) || e.Round != 1000 || len(e.Awards) != 6 || !e.AwardCap.Eq(awardCap) || e.Held.IsZero() {
			t.Fatalf("E: drawn %t mixed %t round %d awards %d cap %s held %s", e.Drawn, e.Mixed, e.Round, len(e.Awards), e.AwardCap.Dec(), e.Held.Dec())
		}
		f.rules = nil
		if refused := f.verify(nil); refused.Action() == ledger.ActionApprove {
			t.Fatal("audited by drand alone, the mixed root is approved")
		}

		// the commitment
		pending := f.chain.pending
		commitment := model.GetCtfCensusCommitment(f.ctx, key, ctfTestNoId, 8)
		if commitment == nil || commitment.Status != model.CtfCommitmentStatusCommitted || commitment.CensusHash != f.census[8].Hash ||
			commitment.Round == nil || *commitment.Round != 1000 || commitment.CommitBlock == nil || *commitment.CommitBlock != f.chain.end(8)+1 ||
			commitment.CommitBlockTime == nil || *commitment.CommitBlockTime != ctfTestCommitTime(1000) {
			t.Fatalf("commitment %+v", commitment)
		}
		// the draw, seeded by drand's round and the secret
		draw := model.GetCtfDraw(f.ctx, key, ctfTestNoId, 8)
		if draw == nil || draw.CensusHash != f.census[8].Hash || draw.Round != 1000 || draw.Seed != e.Seed || draw.Randomness != e.Randomness ||
			hex.EncodeToString(draw.Signature) != ctfTestPulses[1000] {
			t.Fatalf("draw %+v", draw)
		}
		if drandAlone := ctf.Seed(f.cfg.ChainId, uint16(f.cfg.Netuid), ctfTestPoolId, 8, ledger.Ref(f.census[8].Hash), e.Randomness); draw.Seed == drandAlone {
			t.Fatal("the draw is seeded by drand alone")
		}
		// the result
		fixed := model.GetCtfEpochResult(f.ctx, key, ctfTestNoId, 8)
		if fixed == nil || fixed.LedgerEpoch != 8 || fixed.LedgerHash != pending.LedgerHash || !fixed.Drawn || fixed.Round != 1000 || fixed.Awards != 6 ||
			fixed.CensusHash == nil || *fixed.CensusHash != f.census[8].Hash || !fixed.Funding.Eq(&e.Funding) || !fixed.Fresh.Eq(&e.Fresh) ||
			!fixed.PaidSlots.Eq(&e.PaidSlots) || !fixed.PaidPots.Eq(&e.PaidPots) || !fixed.Carried.Eq(&e.Carried) || !fixed.Matured ||
			ledger.Ref(fixed.AwardsRef) != e.AwardsRef || ledger.Ref(fixed.PotsRef) != e.PotsRef {
			t.Fatalf("result %+v", fixed)
		}
		// the awards, each at the cap
		audited := map[string]ctf.Award{}
		for _, award := range e.Awards {
			audited[fmt.Sprintf("%d %s %d", award.Role, award.Country, award.Rank)] = award
		}
		awards := model.GetCtfAwards(f.ctx, key, ctfTestNoId, 8)
		if len(awards) != len(audited) {
			t.Fatalf("%d awards, the audit %d", len(awards), len(audited))
		}
		for _, award := range awards {
			want, ok := audited[fmt.Sprintf("%d %s %d", award.Role, award.CountryCode, award.Rank)]
			var took uint256.Int
			took.Add(&award.Slot, &award.Pot)
			if !ok || award.ClientId != server.Id(want.ClientID) || award.Coldkey != want.Coldkey || award.Unit != want.Unit ||
				!award.Slot.Eq(&want.Slot) || !award.Pot.Eq(&want.Pot) || award.Deferred != want.Deferred || !took.Eq(awardCap) {
				t.Fatalf("award %+v, the audit's %+v", award, want)
			}
		}
		// the pots, which keep what the cap held back
		auditedPots := map[string]ctf.Pot{}
		for _, pot := range e.Pots {
			auditedPots[fmt.Sprintf("%s %d", pot.Country, pot.Role)] = pot
		}
		pots := model.GetCtfPots(f.ctx, key, ctfTestNoId, 8)
		if len(pots) != ctf.NumPots {
			t.Fatalf("%d pots", len(pots))
		}
		var carried uint256.Int
		for _, pot := range pots {
			want, ok := auditedPots[fmt.Sprintf("%s %d", pot.CountryCode, pot.Role)]
			if !ok || pot.Units != int(want.Units) || pot.Winners != want.Winners || !pot.In.Eq(&want.In) || !pot.Out.Eq(&want.Out) {
				t.Fatalf("pot %+v, the audit's %+v", pot, want)
			}
			carried.Add(&carried, &pot.Out)
		}
		if !carried.Eq(&e.Carried) {
			t.Fatalf("the pots carry %s, the result %s", carried.Dec(), e.Carried.Dec())
		}
		// the ledger, committed
		if built := model.GetCtfLedger(f.ctx, key, ctfTestNoId, 8, pending.LedgerHash); built == nil || built.Status != model.CtfLedgerStatusCommitted ||
			built.Shadow || built.FirstEpoch != 8 || built.Root != pending.Root || !built.Total.Eq(&pending.Total) {
			t.Fatalf("ledger %+v", built)
		}
		records := stCtfRecordsFor(f.cfg)
		for _, kind := range []string{model.StPublishKindCtfCensus, model.StPublishKindCtfClose, model.StPublishKindCtfCommit} {
			if status, reason := records.Outcome(f.ctx, 8, kind); status != model.StPublishStatusConfirmed {
				t.Fatalf("%s %s: %s", kind, status, reason)
			}
		}

		// the root, mirrored
		model.AddStLedgerV2Commit(f.ctx, key, &model.StLedgerV2Root{NoId: ctfTestPoolId, Seq: pending.Seq, Epoch: 8, Root: pending.Root, Total: pending.Total,
			LeafCount: pending.LeafCount, LedgerHash: pending.LedgerHash}, pending.CommittedBlock, 0)

		// GET /sn/ctf over these records in epoch 9: every slot was above the
		// cap, so every role's win estimate is the next draw's cap, 5 α
		SetStClient(newStubStClient(&StEpochState{Epoch: 9, EpochStartBlock: f.chain.end(8) + 1, TEpochBlocks: 50_400, HeadBlock: f.chain.head, HeadBlockTime: time.Now().UTC()}))
		snCtfPoolRegistrations.Clear()
		snCtfFinalizedEpochs.Clear()
		t.Cleanup(func() {
			SetStClient(nil)
			snCtfPoolRegistrations.Clear()
			snCtfFinalizedEpochs.Clear()
		})
		source, err := newSnCtfCoreSource()
		if err != nil {
			t.Fatal(err)
		}
		view, err := source.View(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if view.NotStarted || view.Pool.CarryContract != ctfTestCarry || view.AwardCapUnknown || !view.AwardCap.Eq(awardCap) || view.lastEpoch() == nil || view.lastEpoch().Epoch != 8 {
			t.Fatalf("view: not started %t, carry %s, cap %s unknown %t", view.NotStarted, view.Pool.CarryContract.Hex(), view.AwardCap.Dec(), view.AwardCapUnknown)
		}
		if slot := view.lastEpoch().SlotBase; !awardCap.Lt(&slot) {
			t.Fatalf("the slot amount %s is not above the cap", slot.Dec())
		}
		for _, country := range snCtfResultOf(view).Countries {
			for _, role := range []SnCtfRoleState{country.Providers, country.Extenders} {
				if role.WinEstimate == nil || role.WinEstimate.Rao != awardCap.Uint64() {
					t.Fatalf("%s: win estimate %+v, the cap %s", country.Code, role.WinEstimate, awardCap.Dec())
				}
			}
		}

		// final, recorded, and the carry returned
		f.chain.approvals = 1
		f.chain.head += f.chain.challenge
		requireLedgerV2Outcome(t, f.run(StCtfDriverStepFinalize, 8), model.StPublishStatusConfirmed, false, "")
		rootIndex := uint64(0)
		model.SetStLedgerV2RootFinalized(f.ctx, key, &model.StLedgerV2Root{NoId: ctfTestPoolId, Seq: pending.Seq, Epoch: 8, Root: pending.Root, Total: pending.Total,
			LeafCount: pending.LeafCount, LedgerHash: pending.LedgerHash, RootIndex: &rootIndex}, f.chain.head)
		requireLedgerV2Outcome(t, f.runStep(&StCtfDriverStep{Kind: StCtfDriverStepRecord, Seq: pending.Seq}), model.StPublishStatusConfirmed, false, "recorded")
		if built := model.GetCtfLedger(f.ctx, key, ctfTestNoId, 8, pending.LedgerHash); built.Status != model.CtfLedgerStatusFinalized || built.RootIndex == nil || *built.RootIndex != 0 {
			t.Fatalf("finalized ledger %+v", built)
		}
		requireLedgerV2Outcome(t, f.runStep(&StCtfDriverStep{Kind: StCtfDriverStepRecycle, RootIndex: 0}), model.StPublishStatusConfirmed, false, "")
		requireCtfLog(t, f.takeLog(), "finalize 8", "recycle root 0")
		returned := f.chain.recycled[9]
		if claimed := ctfTestCarryClaimed(f.chain); returned.IsZero() || !returned.Eq(&claimed) {
			t.Fatalf("returned %s of the carry account's %s", returned.Dec(), claimed.Dec())
		}
		for _, kind := range []string{model.StPublishKindCtfFinalize, model.StPublishKindCtfRecycle} {
			if status, reason := records.Outcome(f.ctx, 8, kind); status != model.StPublishStatusConfirmed {
				t.Fatalf("%s %s: %s", kind, status, reason)
			}
		}
		// the carry's Recycled log, as the chain sync mirrors it, rescanned
		recycled := []*model.StChainEvent{{BlockNumber: f.chain.head, LogIndex: 3, TxHash: "0xrecycle0", Kind: stCtfEventRecycled,
			DataJson: fmt.Sprintf(`{"e":"9","amount":"%s"}`, returned.Dec())}}
		stApplyCtfEvents(f.ctx, f.cfg, recycled)
		stApplyCtfEvents(f.ctx, f.cfg, recycled)
		mirrored := model.GetCtfRecycledFor(f.ctx, key, ctfTestNoId, 8, 9)
		if mirroredReturn := mirrored[9]; len(mirrored) != 1 || !returned.Eq(&mirroredReturn) {
			t.Fatalf("mirrored %v, returned %s", mirrored, returned.Dec())
		}
		// a second recycle has nothing left to return
		requireLedgerV2Outcome(t, f.runStep(&StCtfDriverStep{Kind: StCtfDriverStepRecycle, RootIndex: 0}), model.StPublishStatusSkipped, false, "NothingToRecycle")
		requireCtfAlerts(t, f.alerts)
	})
}

// §11.2 shadow before E: st.yml's shadow block names a stand-in carry, the
// draw secret key and the version 3 line, which stands in while the signed
// file has no capture the flag entry. Without the key the shadow run waits
// and records nothing; with it, it draws the mixed, capped epoch, sends
// nothing, writes only its publish row and its shadow ledger, and its report
// audits under the line's rules.
func TestStCtfLaunchShadowDrawsAMixedEpochInTheDatabase(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newCtfShadowFixture(t)
		line, err := amendment.NewCaptureTheFlagMixed(945, 25, ctfTestNoId, 7, ctfLaunchShadowCarry, ctfLaunchAwardCapAlpha).Line()
		if err != nil {
			t.Fatal(err)
		}
		// the published file, as mainnet's before E: the extender pool's entry
		ctfLaunchPublish(t, true, amendment.NewExtenders(945, 25, ctfTestNoId, 6))
		end, window := f.chain.end(7), f.chain.window
		block := stCtfShadowCensusBlock(end, window)
		f.chain.times[block] = ctfTestCommitTime(1002)
		f.chain.head = block

		// without the key the configured line is refused: the census and the
		// shadow wait, and nothing is recorded
		ctfLaunchUse(f, ctfLaunchConfig(t, ctfLaunchShadowBlock(ctfLaunchShadowCarry, nil, line)))
		key := f.cfg.DeploymentKey()
		if _, err := stCtfCensusSecret(f.ctx, f.cfg, 7); err == nil {
			t.Fatal("a census secret without the key")
		}
		requireLedgerV2Outcome(t, f.run(StCtfDriverStepShadow, 7), model.StPublishStatusSkipped, true, "terms are unknown")
		requireCtfLog(t, f.takeLog())
		requireCtfLaunchNothingRecorded(t, f, 7)
		requireCtfAlerts(t, f.alerts, StCtfAlertAmendment+" epoch 7")

		// the kit's shadow block
		ctfLaunchUse(f, ctfLaunchConfig(t, ctfLaunchShadowBlock(ctfLaunchShadowCarry, ctfTestDrawSecretKey, line)))
		if f.cfg.Ctf.Mode != StCtfModeShadow || f.cfg.Ctf.CarryAddress != ctfLaunchShadowCarry || !bytes.Equal(f.cfg.Ctf.DrawSecretKey, ctfTestDrawSecretKey) || len(f.cfg.Ctf.AmendmentLines) != 1 {
			t.Fatalf("shadow block %+v", f.cfg.Ctf)
		}
		entry, err := stCtfInForce(f.ctx, f.cfg, 7)
		if err != nil || entry == nil || !entry.Configured() || entry.Ctf.Carry != ctfLaunchShadowCarry || !entry.Ctf.MixedDraw || entry.Ctf.AwardCapAlpha() != ctfLaunchAwardCapAlpha {
			t.Fatalf("the configured line: %+v %v", entry, err)
		}
		secret, err := stCtfDrawSecret(f.cfg, 7)
		if err != nil {
			t.Fatal(err)
		}
		if committed, err := stCtfCensusSecret(f.ctx, f.cfg, 7); err != nil || !bytes.Equal(committed, secret) {
			t.Fatalf("the census secret: %v", err)
		}
		f.census[7] = ctfTestMixedCensusOf(t, 7, secret, ctfTestCandidates()...)
		if got := f.sync(8); len(got) != 1 || got[0] != StCtfDriverStepShadow+" 7" {
			t.Fatalf("planned %q", got)
		}
		outcome := f.run(StCtfDriverStepShadow, 7)
		requireLedgerV2Outcome(t, outcome, model.StPublishStatusConfirmed, false, "report sha256:")
		requireCtfLog(t, f.takeLog())

		// only the publish row and the shadow ledger are written
		records := stCtfRecordsFor(f.cfg)
		if status, reason := records.Outcome(f.ctx, 7, model.StPublishKindCtfShadow); status != model.StPublishStatusConfirmed || reason != outcome.Reason {
			t.Fatalf("shadow row %s: %s", status, reason)
		}
		ledgers := model.GetCtfLedgers(f.ctx, key, ctfTestNoId, 7)
		if len(ledgers) != 1 || !ledgers[0].Shadow || ledgers[0].Status != model.CtfLedgerStatusShadow || ledgers[0].Epoch != 7 || ledgers[0].FirstEpoch != 7 || len(ledgers[0].Report) == 0 {
			t.Fatalf("shadow ledgers %+v", ledgers)
		}
		requireCtfLaunchNothingLiveRecorded(t, f, 7)
		if len(f.chain.census) != 0 || f.chain.pending != nil {
			t.Fatalf("the shadow wrote to the chain: census %v pending %v", f.chain.census, f.chain.pending)
		}

		// the report audits as the line's mixed draw with its cap, the secret
		// revealed with it
		if data, err := GetStLedgerV2Object(f.ctx, ledger.RefOf(secret).String()); err != nil || !bytes.Equal(data, secret) {
			t.Fatalf("the shadow run does not reveal the draw secret: %v", err)
		}
		ref, err := ledger.ParseRef(strings.TrimPrefix(outcome.Reason, "report "))
		if err != nil {
			t.Fatal(err)
		}
		report, err := GetStLedgerV2Object(f.ctx, ref.String())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(report, []byte(`"carry_contract":"`+strings.ToLower(ctfLaunchShadowCarry.Hex())+`"`)) || !bytes.Contains(report, []byte(`"mixed":true,"award_cap":"5000000000"`)) {
			t.Fatalf("report %s", report)
		}
		in, err := stCtfShadowVerifyInput(report, stCtfObjectFetcher{})
		if err != nil {
			t.Fatal(err)
		}
		in.MaxFetchBytes = 1 << 30
		result, err := ctf.Verify(f.ctx, *in)
		if err != nil {
			t.Fatal(err)
		}
		requireCtfAudit(t, result)
		if e := result.Epochs[0]; !e.Drawn || !e.Mixed || e.Secret != [32]byte(secret) || e.AwardCap.Uint64() != ctfLaunchAwardCapAlpha*1_000_000_000 || len(e.Awards) != 6 {
			t.Fatalf("shadow epoch: drawn %t mixed %t cap %s awards %d", e.Drawn, e.Mixed, e.AwardCap.Dec(), len(e.Awards))
		}

		// done once: a rerun reads its row back, and nothing more is planned
		requireLedgerV2Outcome(t, f.run(StCtfDriverStepShadow, 7), model.StPublishStatusConfirmed, false, outcome.Reason)
		if ledgers := model.GetCtfLedgers(f.ctx, key, ctfTestNoId, 7); len(ledgers) != 1 {
			t.Fatalf("ledgers after a rerun %+v", ledgers)
		}
		if got := f.sync(8); len(got) != 0 {
			t.Fatalf("planned again %q", got)
		}
		requireCtfAlerts(t, f.alerts, StCtfAlertAmendment+" epoch 7")
	})
}

// requireCtfLaunchNothingLiveRecorded requires that no row a live root reads
// was written for epoch: no commitment, draw, result, award or pot, and no
// concluded census or commit.
func requireCtfLaunchNothingLiveRecorded(t testing.TB, f *ctfFixture, epoch uint64) {
	t.Helper()
	key := f.cfg.DeploymentKey()
	if commitment := model.GetCtfCensusCommitment(f.ctx, key, ctfTestNoId, epoch); commitment != nil {
		t.Fatalf("commitment %+v", commitment)
	}
	if draw := model.GetCtfDraw(f.ctx, key, ctfTestNoId, epoch); draw != nil {
		t.Fatalf("draw %+v", draw)
	}
	if result := model.GetCtfEpochResult(f.ctx, key, ctfTestNoId, epoch); result != nil {
		t.Fatalf("result %+v", result)
	}
	if awards, pots := model.GetCtfAwards(f.ctx, key, ctfTestNoId, epoch), model.GetCtfPots(f.ctx, key, ctfTestNoId, epoch); len(awards) != 0 || len(pots) != 0 {
		t.Fatalf("%d awards, %d pots", len(awards), len(pots))
	}
	records := stCtfRecordsFor(f.cfg)
	for _, kind := range []string{model.StPublishKindCtfCensus, model.StPublishKindCtfCommit} {
		if status, reason := records.Outcome(f.ctx, epoch, kind); status != "" {
			t.Fatalf("%s concluded %s: %s", kind, status, reason)
		}
	}
}

// requireCtfLaunchNothingRecorded is requireCtfLaunchNothingLiveRecorded with
// no ledger, shadow or live, either.
func requireCtfLaunchNothingRecorded(t testing.TB, f *ctfFixture, epoch uint64) {
	t.Helper()
	requireCtfLaunchNothingLiveRecorded(t, f, epoch)
	if ledgers := model.GetCtfLedgers(f.ctx, f.cfg.DeploymentKey(), ctfTestNoId, epoch); len(ledgers) != 0 {
		t.Fatalf("ledgers %+v", ledgers)
	}
}

// §11.2 live without the key, as a live block that left it out would be: the
// signed version 3 entry is refused for E, so the census builder, the census
// step and the epoch step wait and alert; nothing is sent or recorded. Once
// the vault holds the key, the same steps commit E.
func TestStCtfLaunchLiveWithoutTheKeySendsNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newCtfFixture(t, StCtfModeLive)
		ctfLaunchUse(f, ctfLaunchConfig(t, ctfLaunchLiveBlock(ctfTestCarry, nil)))
		ctfLaunchPublish(t, true, ctfLaunchEntries(ctfTestCarry)...)
		f.commitRound(8, 1000)
		f.emission(8, ctfLaunchFunding)
		f.chain.head = f.chain.end(8)

		if _, err := stCtfCensusSecret(f.ctx, f.cfg, 8); !errors.Is(err, errStCtfNoDrawSecretKey) {
			t.Fatalf("the census builder without the key: %v", err)
		}
		requireLedgerV2Outcome(t, f.run(StCtfDriverStepCensus, 8), model.StPublishStatusSkipped, true, "ctf.draw_secret_key is not set")
		requireLedgerV2Outcome(t, f.run(StCtfDriverStepEpoch, 8), model.StPublishStatusSkipped, true, "ctf.draw_secret_key is not set")
		requireCtfLog(t, f.takeLog())
		requireCtfLaunchNothingRecorded(t, f, 8)
		requireCtfAlerts(t, f.alerts, StCtfAlertAmendment+" epoch 8")

		// the vault's key, and the census it lets the builder commit
		ctfLaunchUse(f, ctfLaunchConfig(t, ctfLaunchLiveBlock(ctfTestCarry, ctfTestDrawSecretKey)))
		secret, err := stCtfCensusSecret(f.ctx, f.cfg, 8)
		if err != nil {
			t.Fatal(err)
		}
		f.census[8] = ctfTestMixedCensusOf(t, 8, secret, ctfTestCandidates()...)
		requireLedgerV2Outcome(t, f.run(StCtfDriverStepCensus, 8), model.StPublishStatusConfirmed, false, "")
		requireLedgerV2Outcome(t, f.run(StCtfDriverStepEpoch, 8), model.StPublishStatusConfirmed, false, "")
		requireCtfLog(t, f.takeLog(), "census 8", "close 8", "commit 8 prev 0")
		if draw := model.GetCtfDraw(f.ctx, f.cfg.DeploymentKey(), ctfTestNoId, 8); draw == nil || draw.Round != 1000 {
			t.Fatalf("draw %+v", draw)
		}
	})
}

// §2.4 live with a carry the signed entry does not name: two independent
// sources disagree, so the entry is refused for E, the census builder and the
// steps wait and alert, and nothing is sent or recorded.
func TestStCtfLaunchLiveRefusesACarryTheEntryDoesNotName(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newCtfFixture(t, StCtfModeLive)
		ctfLaunchUse(f, ctfLaunchConfig(t, ctfLaunchLiveBlock(ctfTestCarry, ctfTestDrawSecretKey)))
		ctfLaunchPublish(t, true, ctfLaunchEntries(ctfLaunchOtherCarry)...)
		secret, err := stCtfDrawSecret(f.cfg, 8)
		if err != nil {
			t.Fatal(err)
		}
		f.census[8] = ctfTestMixedCensusOf(t, 8, secret, ctfTestCandidates()...)
		f.commitRound(8, 1000)
		f.emission(8, ctfLaunchFunding)
		f.chain.head = f.chain.end(8)

		if _, err := stCtfCensusSecret(f.ctx, f.cfg, 8); !errors.Is(err, errStCtfTerms) {
			t.Fatalf("the census builder with another carry: %v", err)
		}
		requireLedgerV2Outcome(t, f.run(StCtfDriverStepCensus, 8), model.StPublishStatusSkipped, true, "carry "+ctfLaunchOtherCarry.Hex())
		requireLedgerV2Outcome(t, f.run(StCtfDriverStepEpoch, 8), model.StPublishStatusSkipped, true, "carry "+ctfLaunchOtherCarry.Hex())
		requireCtfLog(t, f.takeLog())
		requireCtfLaunchNothingRecorded(t, f, 8)
		requireCtfAlerts(t, f.alerts, StCtfAlertAmendment+" epoch 8")
	})
}

// §2.4 live while the signed file cannot be read and no verified copy is
// kept: the entry in force is unknown, never "not in force", so the census
// builder and the steps wait; nothing is sent or recorded.
func TestStCtfLaunchLiveWaitsWhileTheEntryIsUnknown(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newCtfFixture(t, StCtfModeLive)
		ctfLaunchUse(f, ctfLaunchConfig(t, ctfLaunchLiveBlock(ctfTestCarry, ctfTestDrawSecretKey)))
		ctfLaunchPublish(t, false, ctfLaunchEntries(ctfTestCarry)...)
		f.commitRound(8, 1000)
		f.emission(8, ctfLaunchFunding)
		f.chain.head = f.chain.end(8)

		if _, err := stCtfCensusSecret(f.ctx, f.cfg, 8); !errors.Is(err, amendment.ErrUnknown) {
			t.Fatalf("the census builder with the entry unknown: %v", err)
		}
		requireLedgerV2Outcome(t, f.run(StCtfDriverStepCensus, 8), model.StPublishStatusSkipped, true, "terms for epoch 8 are unknown")
		requireLedgerV2Outcome(t, f.run(StCtfDriverStepEpoch, 8), model.StPublishStatusSkipped, true, "terms for epoch 8 are unknown")
		requireCtfLog(t, f.takeLog())
		requireCtfLaunchNothingRecorded(t, f, 8)
		requireCtfAlerts(t, f.alerts, StCtfAlertAmendment+" file")
	})
}
