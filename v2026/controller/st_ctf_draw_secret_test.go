package controller

// st_ctf_draw_secret_test.go — the draw secret of a mixed draw (sn
// CAPTURETHEFLAG-DRAW-MIX.md): derived per deployment, pool and epoch from
// st.yml's ctf.draw_secret_key, committed by the census only under an entry
// that mixes the draw, kept out of the census objects published before the
// commitment, and revealed by the build. The driver test at the end runs an
// epoch under a version 3 entry through the fakes of st_ctf_fake_test.go and
// audits its root as the validator does, with the entry's rules.

import (
	"bytes"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"gopkg.in/yaml.v3"

	"github.com/urfoundation/sn/v2026/amendment"
	"github.com/urfoundation/sn/v2026/ctf"
	"github.com/urfoundation/sn/v2026/ledger"

	"github.com/urnetwork/server/v2026/model"
	stconn "github.com/urnetwork/server/v2026/st"
)

// ctfTestDrawSecretKey is a test-only draw secret key.
var ctfTestDrawSecretKey = bytes.Repeat([]byte{0x6b}, stCtfDrawSecretKeyBytes)

// ctfTestMixedEntryLine is the version 3 entry the mixed tests configure, with
// a 1 α award cap.
func ctfTestMixedEntryLine(t testing.TB, fromEpoch uint64) string {
	t.Helper()
	line, err := amendment.NewCaptureTheFlagMixed(945, 25, ctfTestNoId, fromEpoch, ctfTestCarry, 1).Line()
	if err != nil {
		t.Fatal(err)
	}
	return line
}

// ctfTestMixedConfig is the test deployment with the draw secret key and the
// version 3 entry from epoch 8 configured.
func ctfTestMixedConfig(t testing.TB) *StConfig {
	t.Helper()
	cfg := ledgerV2TestConfig()
	cfg.Netuid = 25
	cfg.Ctf = StCtfConfig{Mode: StCtfModeLive, CarryAddress: ctfTestCarry, PotCaptureAlertRao: stCtfDefaultPotCaptureAlertRao, DrandUrls: []string{"http://drand.invalid"},
		AmendmentLines: []string{ctfTestMixedEntryLine(t, 8)}, DrawSecretKey: ctfTestDrawSecretKey}
	return cfg
}

// An epoch's secret is a function of the key, the deployment, the pool and
// the epoch, and of nothing else; without the key there is none.
func TestStCtfDrawSecretIsDerivedPerEpoch(t *testing.T) {
	cfg := ctfTestMixedConfig(t)
	secret, err := stCtfDrawSecret(cfg, 8)
	if err != nil || len(secret) != ctf.DrawSecretBytes {
		t.Fatalf("%x %v", secret, err)
	}
	if again, _ := stCtfDrawSecret(cfg, 8); !bytes.Equal(again, secret) {
		t.Fatal("the derivation is not deterministic")
	}
	others := map[string]func(*StConfig) uint64{
		"another epoch": func(*StConfig) uint64 { return 9 },
		"another key": func(c *StConfig) uint64 {
			c.Ctf.DrawSecretKey = bytes.Repeat([]byte{0x6c}, stCtfDrawSecretKeyBytes)
			return 8
		},
		"another operator": func(c *StConfig) uint64 { c.NoId++; return 8 },
		"another chain":    func(c *StConfig) uint64 { c.ChainId++; return 8 },
		"another coordinator": func(c *StConfig) uint64 {
			c.ContractAddress = common.HexToAddress("0x00000000000000000000000000000000000000c0")
			return 8
		},
	}
	for name, change := range others {
		other := ctfTestMixedConfig(t)
		epoch := change(other)
		if secret2, err := stCtfDrawSecret(other, epoch); err != nil || bytes.Equal(secret2, secret) {
			t.Fatalf("%s: %x %v", name, secret2, err)
		}
	}
	cfg.Ctf.DrawSecretKey = nil
	if _, err := stCtfDrawSecret(cfg, 8); !errors.Is(err, errStCtfNoDrawSecretKey) {
		t.Fatal(err)
	}
}

// The census commits a secret exactly when the entry in force for its epoch
// mixes the draw, and an entry that mixes it without a key is refused.
func TestStCtfCensusSecretFollowsTheEntryInForce(t *testing.T) {
	_ = captureLedgerV2Alerts(t)
	cfg := ctfTestMixedConfig(t)
	want, _ := stCtfDrawSecret(cfg, 8)
	if secret, err := stCtfCensusSecret(t.Context(), cfg, 8); err != nil || !bytes.Equal(secret, want) {
		t.Fatalf("version 3: %x %v", secret, err)
	}
	if secret, err := stCtfCensusSecret(t.Context(), cfg, 7); err != nil || secret != nil {
		t.Fatalf("before E_c: %x %v", secret, err)
	}
	cfg.Ctf.AmendmentLines = []string{ctfTestEntryLine(t, 8)}
	if secret, err := stCtfCensusSecret(t.Context(), cfg, 8); err != nil || secret != nil {
		t.Fatalf("version 2: %x %v", secret, err)
	}
	cfg.Ctf.AmendmentLines, cfg.Ctf.DrawSecretKey = []string{ctfTestMixedEntryLine(t, 8)}, nil
	if secret, err := stCtfCensusSecret(t.Context(), cfg, 8); !errors.Is(err, errStCtfTerms) || !errors.Is(err, errStCtfNoDrawSecretKey) || secret != nil {
		t.Fatalf("version 3 without a key: %x %v", secret, err)
	}
	if rules := stCtfRules(mustCtfEntry(t, ctfTestMixedEntryLine(t, 8))); !rules.Mixed || rules.AwardCap.Uint64() != 1_000_000_000 {
		t.Fatalf("version 3 rules %+v", rules)
	}
	if rules := stCtfRules(mustCtfEntry(t, ctfTestEntryLine(t, 8))); rules != (ctf.Rules{}) {
		t.Fatalf("version 2 rules %+v", rules)
	}
	if rules := stCtfRules(nil); rules != (ctf.Rules{}) {
		t.Fatalf("no entry %+v", rules)
	}
}

func mustCtfEntry(t testing.TB, line string) *amendment.Entry {
	t.Helper()
	entry, err := amendment.ParseLine(line)
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

// The census step's encoding commits the secret by reference and leaves the
// secret out of the objects it stores and publishes before the commitment;
// the build reveals it only when the key derives the committed reference.
func TestStCtfCensusCommitsAndTheBuildRevealsTheSecret(t *testing.T) {
	cfg := ctfTestMixedConfig(t)
	secret, _ := stCtfDrawSecret(cfg, 8)
	f := newCtfCensusFixture()
	ids := ctfTestClientIds(2)
	f.provider(ids[0], "is", "u0", "a0")
	f.present(model.CtfRoleProvider, ids[0], "is", 0, 672)
	f.provider(ids[1], "de", "u1", "a1")
	f.present(model.CtfRoleProvider, ids[1], "de", 0, 672)
	encoded, err := encodeCtfCensus(ctfTestNoId, 8, &model.CtfSampleSet{}, decideCtfCensus(f.facts), secret)
	if err != nil {
		t.Fatal(err)
	}
	ref := ledger.RefOf(secret)
	if encoded.Secret == nil || *encoded.Secret != ref || !bytes.Contains(encoded.Header, []byte(`"schema":"`+ctf.CensusSchemaMixed+`"`)) {
		t.Fatalf("header %s", encoded.Header)
	}
	for objectRef, data := range encoded.Objects {
		if objectRef == ref || bytes.Equal(data, secret) {
			t.Fatal("the secret is among the census objects published before the commitment")
		}
	}
	objects := maps.Clone(encoded.Objects)
	if err := stCtfRevealSecret(cfg, 8, encoded.Hash, objects); err != nil || !bytes.Equal(objects[ref], secret) {
		t.Fatalf("reveal: %v", err)
	}
	// A census without a secret is left alone; a key that does not derive the
	// committed secret, or none, stops the build.
	plain, err := encodeCtfCensus(ctfTestNoId, 8, &model.CtfSampleSet{}, decideCtfCensus(f.facts), nil)
	if err != nil {
		t.Fatal(err)
	}
	plainObjects := maps.Clone(plain.Objects)
	if err := stCtfRevealSecret(cfg, 8, plain.Hash, plainObjects); err != nil || len(plainObjects) != len(plain.Objects) {
		t.Fatalf("a v1 census: %v", err)
	}
	rotated := ctfTestMixedConfig(t)
	rotated.Ctf.DrawSecretKey = bytes.Repeat([]byte{0x6c}, stCtfDrawSecretKeyBytes)
	if err := stCtfRevealSecret(rotated, 8, encoded.Hash, maps.Clone(encoded.Objects)); !errors.Is(err, errStCtfDrawSecret) {
		t.Fatalf("another key: %v", err)
	}
	rotated.Ctf.DrawSecretKey = nil
	if err := stCtfRevealSecret(rotated, 8, encoded.Hash, maps.Clone(encoded.Objects)); !errors.Is(err, errStCtfNoDrawSecretKey) {
		t.Fatalf("no key: %v", err)
	}
	if err := stCtfRevealSecret(cfg, 9, encoded.Hash, maps.Clone(encoded.Objects)); !errors.Is(err, errStCtfDrawSecret) {
		t.Fatalf("another epoch's secret: %v", err)
	}
}

// st.yml's ctf.draw_secret_key is 32 bytes of hex, with or without 0x, and a
// refusal never quotes it.
func TestStCtfConfigDrawSecretKey(t *testing.T) {
	_ = captureLedgerV2Alerts(t)
	key := strings.Repeat("ab", stCtfDrawSecretKeyBytes)
	for _, text := range []string{key, "0x" + key} {
		cfg := ledgerV2TestConfig()
		cfg.Netuid = 25
		var node yaml.Node
		if err := yaml.Unmarshal([]byte("mode: shadow\ndraw_secret_key: \""+text+"\""), &node); err != nil {
			t.Fatal(err)
		}
		stCtfSelect(cfg, stconn.ProfileTestnet, node.Content[0])
		if cfg.CtfConfigError != "" || !bytes.Equal(cfg.Ctf.DrawSecretKey, bytes.Repeat([]byte{0xab}, stCtfDrawSecretKeyBytes)) {
			t.Fatalf("%q: %q", text, cfg.CtfConfigError)
		}
	}
	for _, text := range []string{key[2:], key + "ab", strings.Repeat("zz", stCtfDrawSecretKeyBytes)} {
		cfg := ledgerV2TestConfig()
		cfg.Netuid = 25
		var node yaml.Node
		if err := yaml.Unmarshal([]byte("mode: shadow\ndraw_secret_key: \""+text+"\""), &node); err != nil {
			t.Fatal(err)
		}
		stCtfSelect(cfg, stconn.ProfileTestnet, node.Content[0])
		if !strings.Contains(cfg.CtfConfigError, "draw_secret_key is not 32 bytes of hex") || strings.Contains(cfg.CtfConfigError, text) || cfg.Ctf.On() {
			t.Fatalf("%q: %q", text, cfg.CtfConfigError)
		}
	}
}

// §4.3, §4.4 under a version 3 entry: the census commits the draw secret, the
// commitment is published without it, the build reveals it with the root,
// and the validator's audit, with the entry's rules, reproduces the mixed
// draw and its award cap. Audited by drand alone, the root is refused.
func TestStCtfDriverRunsAMixedEpoch(t *testing.T) {
	f := newCtfFixture(t, StCtfModeLive)
	f.cfg.Ctf.AmendmentLines, f.cfg.Ctf.DrawSecretKey = []string{ctfTestMixedEntryLine(t, 8)}, ctfTestDrawSecretKey
	SetStConfig(f.cfg)
	secret, err := stCtfDrawSecret(f.cfg, 8)
	if err != nil {
		t.Fatal(err)
	}
	f.census[8] = ctfTestMixedCensusOf(t, 8, secret, ctfTestCandidates()...)
	f.commitRound(8, 1000)
	f.emission(8, 1_000_000_000_000)
	f.chain.head = f.chain.end(8)
	secretRef := ledger.RefOf(secret)

	requireLedgerV2Outcome(t, f.run(StCtfDriverStepCensus, 8), model.StPublishStatusConfirmed, false, "")
	requireCtfLog(t, f.takeLog(), "census 8")
	for ref := range f.census[8].Objects {
		if _, err := GetStLedgerV2Object(f.ctx, ref.String()); err != nil {
			t.Fatalf("census object %v: %v", ref, err)
		}
	}
	if _, err := GetStLedgerV2Object(f.ctx, secretRef.String()); err == nil {
		t.Fatal("the draw secret is published with the commitment")
	}

	requireLedgerV2Outcome(t, f.run(StCtfDriverStepEpoch, 8), model.StPublishStatusConfirmed, false, "")
	requireCtfLog(t, f.takeLog(), "close 8", "commit 8 prev 0")
	if data, err := GetStLedgerV2Object(f.ctx, secretRef.String()); err != nil || !bytes.Equal(data, secret) {
		t.Fatalf("the root does not reveal the draw secret: %v", err)
	}
	f.rules = map[uint64]ctf.Rules{8: ctf.NewRules(true, 1_000_000_000)}
	result := f.verify(nil)
	requireCtfAudit(t, result)
	e := result.Epochs[0]
	if !e.Drawn || !e.Mixed || e.Secret != [32]byte(secret) || e.Round != 1000 || len(e.Awards) != 6 || !e.AwardCap.Eq(uint256.NewInt(1_000_000_000)) {
		t.Fatalf("epoch 8: drawn %t mixed %t round %d awards %d cap %s", e.Drawn, e.Mixed, e.Round, len(e.Awards), e.AwardCap.Dec())
	}
	for _, a := range e.Awards {
		var took uint256.Int
		took.Add(&a.Slot, &a.Pot)
		if took.Gt(&e.AwardCap) {
			t.Fatalf("an award of %s rao exceeds the cap", took.Dec())
		}
	}
	if draw := f.records.draws[8]; draw == nil || draw.Seed != e.Seed {
		t.Fatalf("draw %+v", draw)
	}
	// The auditor holding the rules of drand alone refuses the mixed root.
	f.rules = nil
	if refused := f.verify(nil); refused.Err == nil || refused.Action() == ledger.ActionApprove {
		t.Fatal("audited by drand alone, the mixed root is approved")
	}
	requireCtfAlerts(t, f.alerts)
}

// ctfTestMixedCensusOf is ctfTestCensusOf with a draw secret committed.
func ctfTestMixedCensusOf(t testing.TB, epoch uint64, secret []byte, candidates ...ctf.Candidate) *StCtfCensus {
	t.Helper()
	encoded, err := ctf.EncodeCensus(&ctf.Census{NoID: ctfTestNoId, Epoch: epoch, Candidates: candidates, Excluded: []ctf.Exclusion{
		{Country: ctf.Country{'i', 's'}, Role: ctf.RoleProvider, Reason: ctf.ReasonPresence, Count: 2},
	}, Secret: secret})
	if err != nil {
		t.Fatal(err)
	}
	coldkeys := map[[16]byte][32]byte{}
	for _, candidate := range candidates {
		coldkeys[candidate.ClientID] = ctfTestColdkey(candidate.ClientID)
	}
	return &StCtfCensus{Epoch: epoch, Hash: encoded.Hash, Objects: encoded.Objects, Coldkeys: coldkeys, Published: true}
}

// §11.2 under a version 3 entry: the shadow run draws as the entry would, from
// the census's draw secret, which it reveals with its report once no
// commitment of the census can follow; the report carries the entry's rules,
// so the validator's audit of it reproduces the mixed draw and its cap.
func TestStCtfShadowReportsAMixedDraw(t *testing.T) {
	f := newCtfShadowFixture(t)
	f.cfg.Ctf.AmendmentLines, f.cfg.Ctf.DrawSecretKey = []string{ctfTestMixedEntryLine(t, 7)}, ctfTestDrawSecretKey
	secret, err := stCtfDrawSecret(f.cfg, 7)
	if err != nil {
		t.Fatal(err)
	}
	f.census[7] = ctfTestMixedCensusOf(t, 7, secret, ctfTestCandidates()...)
	end, window := f.chain.end(7), f.chain.window
	block := stCtfShadowCensusBlock(end, window)
	f.chain.times[block] = ctfTestCommitTime(1002)
	f.chain.head = block
	outcome := f.run(StCtfDriverStepShadow, 7)
	requireLedgerV2Outcome(t, outcome, model.StPublishStatusConfirmed, false, "report sha256:")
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
	if !bytes.Contains(report, []byte(`"mixed":true,"award_cap":"1000000000"`)) {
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
	if e := result.Epochs[0]; !e.Drawn || !e.Mixed || e.Secret != [32]byte(secret) || e.AwardCap.Uint64() != 1_000_000_000 || len(e.Awards) != 6 {
		t.Fatalf("shadow epoch: drawn %t mixed %t cap %s awards %d", e.Drawn, e.Mixed, e.AwardCap.Dec(), len(e.Awards))
	}
}

// A key changed after the census committed its secret stops the live build,
// as it stops the shadow's, and is alerted at once: retrying brings nothing
// until the vault holds the key the census committed under again, and without
// the alert the first sign would be the missed commit window. Nothing is
// committed or revealed meanwhile; with the key back the root commits.
func TestStCtfDriverAlertsADrawSecretTheKeyNoLongerDerives(t *testing.T) {
	f := newCtfFixture(t, StCtfModeLive)
	f.cfg.Ctf.AmendmentLines, f.cfg.Ctf.DrawSecretKey = []string{ctfTestMixedEntryLine(t, 8)}, ctfTestDrawSecretKey
	SetStConfig(f.cfg)
	secret, err := stCtfDrawSecret(f.cfg, 8)
	if err != nil {
		t.Fatal(err)
	}
	f.census[8] = ctfTestMixedCensusOf(t, 8, secret, ctfTestCandidates()...)
	f.commitRound(8, 1000)
	f.emission(8, 1_000_000_000_000)
	f.chain.head = f.chain.end(8)
	requireLedgerV2Outcome(t, f.run(StCtfDriverStepCensus, 8), model.StPublishStatusConfirmed, false, "")
	requireCtfLog(t, f.takeLog(), "census 8")

	// the vault's key is replaced after the commitment
	f.cfg.Ctf.DrawSecretKey = bytes.Repeat([]byte{0x6c}, stCtfDrawSecretKeyBytes)
	requireLedgerV2Outcome(t, f.run(StCtfDriverStepEpoch, 8), model.StPublishStatusFailed, true, "does not derive the draw secret")
	requireCtfLog(t, f.takeLog(), "close 8")
	requireCtfAlerts(t, f.alerts, StCtfAlertBuild+" epoch 8")
	if f.chain.pending != nil || len(f.records.results) != 0 || len(f.records.draws) != 0 || len(f.records.ledgers) != 0 {
		t.Fatalf("built without the key: pending %v results %v draws %v ledgers %v", f.chain.pending, f.records.results, f.records.draws, f.records.ledgers)
	}
	if _, err := GetStLedgerV2Object(f.ctx, ledger.RefOf(secret).String()); err == nil {
		t.Fatal("the draw secret is revealed without a root")
	}

	// the key the census committed under, back in the vault
	f.cfg.Ctf.DrawSecretKey = ctfTestDrawSecretKey
	requireLedgerV2Outcome(t, f.run(StCtfDriverStepEpoch, 8), model.StPublishStatusConfirmed, false, "")
	requireCtfLog(t, f.takeLog(), "commit 8 prev 0")
	if data, err := GetStLedgerV2Object(f.ctx, ledger.RefOf(secret).String()); err != nil || !bytes.Equal(data, secret) {
		t.Fatalf("the root does not reveal the draw secret: %v", err)
	}
}
