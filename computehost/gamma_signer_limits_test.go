// The limits K_P's signer is held to (gamma_signer_limits.go): a reservation signed for once and only within them, and
// that no print of a signer shows a key. Every key here is made up or published.
package computehost

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

const testGammaLimits = ", call_max_usd: 1, day_max_usd: 10"

const testGammaReadTarget = "/v1/usage?nonce=1700000000000000000"

// The account's records: each call's reservation, and what else the day spent.
type testGammaRecords struct {
	stateLock sync.Mutex
	held      map[operator.Id]int64
	spent     int64
	since     time.Time
	reads     int
	err       error
}

func (self *testGammaRecords) read(ctx context.Context, provider computeservice.ComputeProviderId, accountId string, requestId operator.Id, since time.Time) (int64, int64, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.reads++
	self.since = since
	spent := self.spent
	for _, held := range self.held {
		spent += held
	}
	return self.held[requestId], spent, self.err
}

// A reservation of nanoUsd, as a call names it.
func (self *testGammaRecords) hold(nanoUsd int64) computeservice.ComputeHotkeySpend {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	requestId := sidecar.NewId()
	self.held[requestId] = nanoUsd
	return computeservice.ComputeHotkeySpend{RequestId: requestId, NanoUsd: nanoUsd}
}

// The block's signer over both of the fixture's keys, each provider under limits, lines of compute_gamma.yml.
func newTestGammaSigner(t *testing.T, limits string) (*hostGammaSigner, *testGammaRecords, *gammaSignerFixture) {
	t.Helper()
	fixture := newGammaSignerFixture(t)
	fixture.clock = sidecartest.NewFakeClock(time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC))
	fixture.policy.NotAfterMs = fixture.clock.Now().Add(time.Hour).UnixMilli()
	fixture.gammaFile = strings.ReplaceAll(fixture.gammaFile, "floor_usd: 1}", "floor_usd: 1"+limits+"}")
	signer, err := NewGammaSigner(fixture.args())
	if err != nil {
		t.Fatal(err)
	}
	config, err := fixture.args().Config()
	if err != nil {
		t.Fatal(err)
	}
	records := &testGammaRecords{held: map[operator.Id]int64{}}
	return newHostGammaSigner(signer, config, records.read, fixture.clock.Now, defaultHostGammaSignerSettings()), records, fixture
}

// A paid call signs under both schemes so that the public account checks, for the hotkey the config names. Another
// provider has no key.
func TestHostGammaSignerSignsUnderTheAccount(t *testing.T) {
	signer, records, fixture := newTestGammaSigner(t, testGammaLimits)
	for id, scheme := range map[computeservice.ComputeProviderId]string{
		computeservice.ComputeProviderIdEngy:  computeservice.ComputeBtauthSchemeSr25519,
		computeservice.ComputeProviderIdSaygm: computeservice.ComputeBtauthSchemeEd25519,
	} {
		hotkey, err := signer.Hotkey(id)
		if err != nil || hotkey.Ss58 != fixture.hotkey(id) || hotkey.Scheme != scheme {
			t.Fatalf("%s: hotkey %+v, %v", scheme, hotkey, err)
		}
		message := fixture.message(id, scheme, http.MethodPost, gammaTestCallPath, []byte("a call"))
		spend := records.hold(1_000_000)
		signature, err := signer.SignBtauth(t.Context(), id, message, &spend)
		if err != nil {
			t.Fatalf("%s: %v", scheme, err)
		}
		if scheme == computeservice.ComputeBtauthSchemeSr25519 {
			requireSr25519(t, hotkey.PublicKey, message, signature)
		} else if !ed25519.Verify(fixture.saygmPublic, message, signature) {
			t.Errorf("%s: the signature does not check", scheme)
		}
	}
	if _, err := signer.Hotkey(computeservice.ComputeProviderIdChutes); err == nil {
		t.Error("a provider with no key has a hotkey")
	}
}

// Nothing but a btauth/1 request from the key's own account to the provider's service hotkey is signed: a read without
// a cost, or a call with one.
func TestHostGammaSignerRefusesOtherMessages(t *testing.T) {
	const scheme = computeservice.ComputeBtauthSchemeSr25519
	engy := computeservice.ComputeProviderIdEngy
	signer, records, fixture := newTestGammaSigner(t, testGammaLimits)
	sender, receiver := fixture.hotkey(engy), fixture.policy.DirectProvider(string(engy)).ReceiverHotkey
	read := fixture.message(engy, scheme, http.MethodGet, testGammaReadTarget, nil)
	if _, err := signer.SignBtauth(t.Context(), engy, read, nil); err != nil {
		t.Fatalf("a read: %v", err)
	}
	if records.reads != 0 {
		t.Error("a read asked for the day's spend")
	}
	line := func(message []byte, index int, text string) []byte {
		lines := strings.Split(string(message), "\n")
		lines[index] = text
		return []byte(strings.Join(lines, "\n"))
	}
	for label, c := range map[string]struct {
		message []byte
		spends  bool
	}{
		"a call without its cost":  {message: fixture.message(engy, scheme, http.MethodPost, gammaTestCallPath, []byte("a call"))},
		"a read with a cost":       {message: read, spends: true},
		"a delete":                 {message: fixture.message(engy, scheme, http.MethodDelete, gammaTestCallPath, nil), spends: true},
		"another scheme":           {message: line(read, 1, computeservice.ComputeBtauthSchemeEd25519)},
		"another sender":           {message: line(read, 6, receiver)},
		"another receiver":         {message: line(read, 7, sender)},
		"no receiver":              {message: line(read, 7, "-")},
		"another protocol":         {message: line(read, 0, "btauth/2")},
		"a line more":              {message: append(bytes.Clone(read), "\nmore"...)},
		"a transfer, or any bytes": {message: []byte("transfer")},
	} {
		var spend *computeservice.ComputeHotkeySpend
		if c.spends {
			held := records.hold(1)
			spend = &held
		}
		if signature, err := signer.SignBtauth(t.Context(), engy, c.message, spend); err == nil || signature != nil {
			t.Errorf("%s was signed", label)
		}
	}
	if _, err := signer.SignBtauth(t.Context(), computeservice.ComputeProviderIdSaygm, read, nil); err == nil {
		t.Error("another provider's read was signed")
	}
}

// A call is signed once, only for the amount its reservation holds, within the call's limit and the day's. The day is
// read from UTC midnight and holds all open calls. A permit stands for one minute, past which the limits are asked
// again. Without limits no call is signed and reads still are.
func TestHostGammaSignerHoldsTheLimits(t *testing.T) {
	const scheme = computeservice.ComputeBtauthSchemeEd25519
	saygm := computeservice.ComputeProviderIdSaygm
	signer, records, fixture := newTestGammaSigner(t, testGammaLimits)
	sign := func(spend computeservice.ComputeHotkeySpend) error {
		_, err := signer.SignBtauth(t.Context(), saygm, fixture.message(saygm, scheme, http.MethodPost, gammaTestCallPath, []byte("a call")), &spend)
		return err
	}
	refused := func(label string, err error, says string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v, want %q", label, err, says)
		}
	}
	// at the call's limit, permitted once and signed once
	spend := records.hold(1_000_000_000)
	if err := signer.Permit(t.Context(), saygm, spend); err != nil {
		t.Fatal(err)
	}
	if !records.since.Equal(time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("the day is read from %v", records.since)
	}
	reads := records.reads
	if err := sign(spend); err != nil || records.reads != reads {
		t.Fatalf("a permitted call: %v, after %d more reads", err, records.reads-reads)
	}
	refused("signed again", sign(spend), "signed already")
	refused("past the call's limit", signer.Permit(t.Context(), saygm, records.hold(1_000_000_001)), "call_max_usd")
	// the reservation
	refused("no reservation", sign(computeservice.ComputeHotkeySpend{RequestId: sidecar.NewId(), NanoUsd: 1}), "another amount")
	less := records.hold(500)
	less.NanoUsd = 499
	refused("less than reserved", sign(less), "another amount")
	refused("no request", sign(computeservice.ComputeHotkeySpend{NanoUsd: 1}), "names no cost")
	refused("no amount", sign(computeservice.ComputeHotkeySpend{RequestId: sidecar.NewId()}), "names no cost")
	// a permit for one amount is none for another
	changed := records.hold(700)
	if err := signer.Permit(t.Context(), saygm, changed); err != nil {
		t.Fatal(err)
	}
	changed.NanoUsd = 900_000_000
	refused("another amount than permitted", sign(changed), "another amount")
	// the day's limit, met exactly and then passed by one
	records.held = map[operator.Id]int64{}
	records.spent = 9_000_000_000
	last := records.hold(1_000_000_000)
	if err := signer.Permit(t.Context(), saygm, last); err != nil {
		t.Errorf("the day's last dollar: %v", err)
	}
	refused("past the day's limit", sign(records.hold(1)), "day_max_usd")
	// a lapsed permit asks again
	fixture.clock.Advance(time.Minute)
	refused("a lapsed permit", sign(last), "day_max_usd")
	records.err = errors.New("the database is away")
	refused("records that do not read", sign(records.hold(1)), "does not read")

	signer, records, fixture = newTestGammaSigner(t, "")
	refused("no limits", signer.Permit(t.Context(), saygm, records.hold(1)), "has no call_max_usd")
	if _, err := signer.Hotkey(saygm); err != nil {
		t.Errorf("without limits the balance is not read either: %v", err)
	}
	engy := computeservice.ComputeProviderIdEngy
	if _, err := signer.SignBtauth(t.Context(), engy, fixture.message(engy, computeservice.ComputeBtauthSchemeSr25519, http.MethodGet, testGammaReadTarget, nil), nil); err != nil {
		t.Errorf("without limits a read is not signed: %v", err)
	}
}

// One reservation gets one signature however many ask at once.
func TestHostGammaSignerSignsOnceConcurrently(t *testing.T) {
	saygm := computeservice.ComputeProviderIdSaygm
	signer, records, fixture := newTestGammaSigner(t, testGammaLimits)
	message := fixture.message(saygm, computeservice.ComputeBtauthSchemeEd25519, http.MethodPost, gammaTestCallPath, []byte("a call"))
	spend := records.hold(1)
	results := make(chan error, 16)
	for range cap(results) {
		go func() {
			_, err := signer.SignBtauth(t.Context(), saygm, message, &spend)
			results <- err
		}()
	}
	signed := 0
	for range cap(results) {
		if err := <-results; err == nil {
			signed++
		}
	}
	if signed != 1 {
		t.Fatalf("%d signatures for one reservation", signed)
	}
}

// No print of a signer holds a seed.
func TestHostGammaSignerPrintsNoKey(t *testing.T) {
	signer, _, fixture := newTestGammaSigner(t, testGammaLimits)
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		text := strings.ToLower(fmt.Sprintf(verb, signer))
		for _, seed := range []string{gammaTestSr25519Seed, fixture.saygmSeed} {
			if strings.Contains(text, seed[2:14]) {
				t.Errorf("%s shows a seed", verb)
			}
		}
	}
}

// The block's signer needs a config that pays someone in gamma and a key file that reads; else there is none, and the
// block goes on.
func TestBlockGammaSigner(t *testing.T) {
	fixture := newGammaSignerFixture(t)
	config, err := fixture.args().Config()
	if err != nil {
		t.Fatal(err)
	}
	manual, err := computeservice.ParseGammaTreasuryConfig([]byte("providers:\n  chutes:\n    method: manual\n    floor_usd: 5\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for label, c := range map[string]struct {
		config *computeservice.GammaTreasuryConfig
		file   string
		err    error
		signs  bool
		read   bool
	}{
		"whole":          {config: config, file: fixture.keyFile, signs: true, read: true},
		"no config":      {file: fixture.keyFile},
		"paid by hand":   {config: manual, file: fixture.keyFile},
		"no file":        {config: config, err: errors.New("no file"), read: true},
		"not its form":   {config: config, file: "[", read: true},
		"another's file": {config: config, file: "", read: true},
	} {
		names := []string{}
		args := fixture.args()
		args.SecretFile = func(name string) ([]byte, error) {
			names = append(names, name)
			return []byte(c.file), c.err
		}
		signer := newBlockGammaSigner(c.config, args, operator.GlobalEnv, time.Now)
		if (signer != nil) != c.signs {
			t.Errorf("%s: a signer %t", label, signer != nil)
		}
		if read := len(names) == 1 && names[0] == HostGammaSignerFileName; read != c.read {
			t.Errorf("%s: read %q", label, names)
		}
	}
}
