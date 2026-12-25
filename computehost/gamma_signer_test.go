// K_P's signer: the key file's form and what of it is used, the messages it signs, the limits it holds, and that no
// error or print shows a key. Every key here is made up.
package computehost

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChainSafe/go-schnorrkel"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
)

// A made-up seed, and its account under each scheme.
var testGammaSeed = bytes.Repeat([]byte{0x5a}, ed25519.SeedSize)

func testGammaSeedAccount(t *testing.T, scheme string) computeservice.GammaAccountId {
	t.Helper()
	var account computeservice.GammaAccountId
	if scheme == computeservice.ComputeBtauthSchemeEd25519 {
		copy(account[:], ed25519.NewKeyFromSeed(testGammaSeed).Public().(ed25519.PublicKey))
		return account
	}
	mini, err := schnorrkel.NewMiniSecretKeyFromRaw([32]byte(testGammaSeed))
	if err != nil {
		t.Fatal(err)
	}
	return mini.Public().Encode()
}

func testGammaKeyFile(scheme string) string {
	return "chutes:\n  scheme: " + scheme + "\n  seed: \"0x" + hex.EncodeToString(testGammaSeed) + "\"\n"
}

// Chutes in gamma under account, with members, lines of its own.
func testGammaSignerConfig(t *testing.T, account computeservice.GammaAccountId, members string) *computeservice.GammaTreasuryConfig {
	t.Helper()
	config, err := computeservice.ParseGammaTreasuryConfig([]byte("mint_coldkey: "+computeservice.GammaAccountId{8}.Ss58()+
		"\nproviders:\n  chutes:\n    method: gamma\n    netuid: 64\n    service_hotkey: "+computeservice.GammaAccountId{9}.Ss58()+
		"\n    api_key_hotkey: "+account.Ss58()+"\n    floor_usd: 200\n"+members), nil)
	if err != nil {
		t.Fatal(err)
	}
	return config
}

const testGammaLimits = "    call_max_usd: 1\n    day_max_usd: 10\n"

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

func testGammaMessage(scheme string, method string, sender string, receiver string) []byte {
	return []byte(strings.Join([]string{"btauth/1", scheme, method, "/e2e/invoke", strings.Repeat("ab", 32), "1766534400000000000", sender, receiver}, "\n"))
}

func newTestGammaSigner(t *testing.T, scheme string, members string) (*hostGammaSigner, *testGammaRecords, *time.Time) {
	t.Helper()
	records := &testGammaRecords{held: map[operator.Id]int64{}}
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
	signer, err := newHostGammaSigner([]byte(testGammaKeyFile(scheme)), testGammaSignerConfig(t, testGammaSeedAccount(t, scheme), members),
		records.read, func() time.Time { return now }, defaultHostGammaSignerSettings())
	if err != nil {
		t.Fatal(err)
	}
	return signer, records, &now
}

// Both schemes sign so that the public account checks, for the hotkey the config names. Another provider has no key.
func TestHostGammaSignerSignsUnderTheAccount(t *testing.T) {
	for _, scheme := range []string{computeservice.ComputeBtauthSchemeSr25519, computeservice.ComputeBtauthSchemeEd25519} {
		signer, records, _ := newTestGammaSigner(t, scheme, testGammaLimits)
		account := testGammaSeedAccount(t, scheme)
		hotkey, err := signer.Hotkey(computeservice.ComputeProviderIdChutes)
		if err != nil || hotkey.Ss58 != account.Ss58() || !bytes.Equal(hotkey.PublicKey, account[:]) || hotkey.Scheme != scheme {
			t.Fatalf("%s: hotkey %+v, %v", scheme, hotkey, err)
		}
		message := testGammaMessage(scheme, "POST", hotkey.Ss58, computeservice.GammaAccountId{9}.Ss58())
		spend := records.hold(1_000_000)
		signature, err := signer.SignBtauth(t.Context(), computeservice.ComputeProviderIdChutes, message, &spend)
		if err != nil {
			t.Fatalf("%s: %v", scheme, err)
		}
		valid := false
		if scheme == computeservice.ComputeBtauthSchemeEd25519 {
			valid = ed25519.Verify(account[:], message, signature)
		} else {
			public, err := schnorrkel.NewPublicKey(account)
			if err != nil {
				t.Fatal(err)
			}
			decoded := &schnorrkel.Signature{}
			if err := decoded.Decode([64]byte(signature)); err != nil {
				t.Fatal(err)
			}
			if valid, err = public.Verify(decoded, schnorrkel.NewSigningContext([]byte("substrate"), message)); err != nil {
				t.Fatal(err)
			}
		}
		if !valid {
			t.Errorf("%s: the signature does not check", scheme)
		}
		if _, err := signer.Hotkey(computeservice.ComputeProviderIdEngy); err == nil {
			t.Error("a provider with no key has a hotkey")
		}
	}
	// Substrate's own development seed for //Alice gives the address every tool shows, so a real seed gives its hotkey
	alice, err := hex.DecodeString("e5be9a5092b81bca64be81d212e7f2f9eba183bb7a90954f7b76361f6edb5c0a")
	if err != nil {
		t.Fatal(err)
	}
	mini, err := schnorrkel.NewMiniSecretKeyFromRaw([32]byte(alice))
	if err != nil {
		t.Fatal(err)
	}
	if address := computeservice.GammaAccountId(mini.Public().Encode()).Ss58(); address != "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY" {
		t.Errorf("//Alice's seed gives %s", address)
	}
}

// Nothing but a btauth/1 request from the key's own account to the provider's service hotkey is signed: a read without
// a cost, or a call with one.
func TestHostGammaSignerRefusesOtherMessages(t *testing.T) {
	scheme := computeservice.ComputeBtauthSchemeSr25519
	signer, records, _ := newTestGammaSigner(t, scheme, testGammaLimits)
	sender, receiver := testGammaSeedAccount(t, scheme).Ss58(), computeservice.GammaAccountId{9}.Ss58()
	read := testGammaMessage(scheme, "GET", sender, receiver)
	if _, err := signer.SignBtauth(t.Context(), computeservice.ComputeProviderIdChutes, read, nil); err != nil {
		t.Fatalf("a read: %v", err)
	}
	if records.reads != 0 {
		t.Error("a read asked for the day's spend")
	}
	call := testGammaMessage(scheme, "POST", sender, receiver)
	for label, c := range map[string]struct {
		message []byte
		spends  bool
	}{
		"a call without its cost":  {message: call},
		"a read with a cost":       {message: read, spends: true},
		"a delete":                 {message: testGammaMessage(scheme, "DELETE", sender, receiver), spends: true},
		"another scheme":           {message: testGammaMessage(computeservice.ComputeBtauthSchemeEd25519, "GET", sender, receiver)},
		"another sender":           {message: testGammaMessage(scheme, "GET", receiver, receiver)},
		"another receiver":         {message: testGammaMessage(scheme, "GET", sender, sender)},
		"no receiver":              {message: testGammaMessage(scheme, "GET", sender, "-")},
		"another protocol":         {message: bytes.Replace(read, []byte("btauth/1"), []byte("btauth/2"), 1)},
		"a line more":              {message: append(bytes.Clone(read), "\nmore"...)},
		"a transfer, or any bytes": {message: []byte("transfer")},
	} {
		var spend *computeservice.ComputeHotkeySpend
		if c.spends {
			held := records.hold(1)
			spend = &held
		}
		if signature, err := signer.SignBtauth(t.Context(), computeservice.ComputeProviderIdChutes, c.message, spend); err == nil || signature != nil {
			t.Errorf("%s was signed", label)
		}
	}
	if _, err := signer.SignBtauth(t.Context(), computeservice.ComputeProviderIdEngy, read, nil); err == nil {
		t.Error("another provider's read was signed")
	}
}

// A call is signed once, only for the amount its reservation holds, within the call's limit and the day's. The day is
// read from UTC midnight and holds all open calls. A permit stands for one minute, past which the limits are asked
// again. Without limits no call is signed and reads still are.
func TestHostGammaSignerHoldsTheLimits(t *testing.T) {
	scheme := computeservice.ComputeBtauthSchemeEd25519
	signer, records, now := newTestGammaSigner(t, scheme, testGammaLimits)
	message := testGammaMessage(scheme, "POST", testGammaSeedAccount(t, scheme).Ss58(), computeservice.GammaAccountId{9}.Ss58())
	chutes := computeservice.ComputeProviderIdChutes
	sign := func(spend computeservice.ComputeHotkeySpend) error {
		_, err := signer.SignBtauth(t.Context(), chutes, message, &spend)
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
	if err := signer.Permit(t.Context(), chutes, spend); err != nil {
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
	refused("past the call's limit", signer.Permit(t.Context(), chutes, records.hold(1_000_000_001)), "call_max_usd")
	// the reservation
	refused("no reservation", sign(computeservice.ComputeHotkeySpend{RequestId: sidecar.NewId(), NanoUsd: 1}), "another amount")
	less := records.hold(500)
	less.NanoUsd = 499
	refused("less than reserved", sign(less), "another amount")
	refused("no request", sign(computeservice.ComputeHotkeySpend{NanoUsd: 1}), "names no cost")
	refused("no amount", sign(computeservice.ComputeHotkeySpend{RequestId: sidecar.NewId()}), "names no cost")
	// a permit for one amount is none for another
	changed := records.hold(700)
	if err := signer.Permit(t.Context(), chutes, changed); err != nil {
		t.Fatal(err)
	}
	changed.NanoUsd = 900_000_000
	refused("another amount than permitted", sign(changed), "another amount")
	// the day's limit, met exactly and then passed by one
	records.held = map[operator.Id]int64{}
	records.spent = 9_000_000_000
	last := records.hold(1_000_000_000)
	if err := signer.Permit(t.Context(), chutes, last); err != nil {
		t.Errorf("the day's last dollar: %v", err)
	}
	refused("past the day's limit", sign(records.hold(1)), "day_max_usd")
	// a lapsed permit asks again
	*now = now.Add(time.Minute)
	refused("a lapsed permit", sign(last), "day_max_usd")
	records.err = errors.New("the database is away")
	refused("records that do not read", sign(records.hold(1)), "does not read")

	signer, records, _ = newTestGammaSigner(t, scheme, "")
	refused("no limits", signer.Permit(t.Context(), chutes, records.hold(1)), "has no call_max_usd")
	if _, err := signer.Hotkey(chutes); err != nil {
		t.Errorf("without limits the balance is not read either: %v", err)
	}
}

// One reservation gets one signature however many ask at once.
func TestHostGammaSignerSignsOnceConcurrently(t *testing.T) {
	scheme := computeservice.ComputeBtauthSchemeEd25519
	signer, records, _ := newTestGammaSigner(t, scheme, testGammaLimits)
	message := testGammaMessage(scheme, "POST", testGammaSeedAccount(t, scheme).Ss58(), computeservice.GammaAccountId{9}.Ss58())
	spend := records.hold(1)
	results := make(chan error, 16)
	for range cap(results) {
		go func() {
			_, err := signer.SignBtauth(t.Context(), computeservice.ComputeProviderIdChutes, message, &spend)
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

// A file that is not its form gives no signer, and a key that is not its provider's gives that provider none. No error
// and no print of a signer holds any of the file.
func TestHostGammaSignerKeepsItsFileSecret(t *testing.T) {
	scheme := computeservice.ComputeBtauthSchemeSr25519
	seed := hex.EncodeToString(testGammaSeed)
	account := testGammaSeedAccount(t, scheme)
	config := testGammaSignerConfig(t, account, testGammaLimits)
	records := &testGammaRecords{held: map[operator.Id]int64{}}
	secret := func(label string, text string) {
		t.Helper()
		for _, part := range []string{seed, seed[:12], strings.ToUpper(seed[:12]), fmt.Sprint(testGammaSeed[:4])[1:9]} {
			if strings.Contains(text, part) {
				t.Errorf("%s shows the seed: %s", label, text)
			}
		}
	}
	for label, file := range map[string]string{
		"not yaml":         "chutes: [0x" + seed,
		"a bare seed":      "0x" + seed,
		"a member more":    testGammaKeyFile(scheme) + "  mnemonic: \"0x" + seed + "\"\n",
		"a seed for a map": "chutes: \"0x" + seed + "\"\n",
		"past its size":    testGammaKeyFile(scheme) + strings.Repeat("#", 16*1024),
	} {
		signer, err := newHostGammaSigner([]byte(file), config, records.read, time.Now, defaultHostGammaSignerSettings())
		if err == nil || signer != nil {
			t.Errorf("%s gave a signer", label)
			continue
		}
		secret(label, err.Error())
	}
	pays := config.Provider(computeservice.ComputeProviderIdChutes)
	for label, entry := range map[string]*hostGammaSignerEntry{
		"no entry":       nil,
		"no seed":        {Scheme: scheme},
		"no 0x":          {Scheme: scheme, Seed: seed},
		"a short seed":   {Scheme: scheme, Seed: "0x" + seed[:62]},
		"no hex":         {Scheme: scheme, Seed: "0x" + seed[:63] + "g"},
		"another scheme": {Scheme: "hashed", Seed: "0x" + seed},
		"another key":    {Scheme: computeservice.ComputeBtauthSchemeEd25519, Seed: "0x" + seed},
	} {
		key, err := newHostGammaKey(entry, pays)
		if err == nil || key != nil {
			t.Errorf("%s gave a key", label)
			continue
		}
		secret(label, err.Error())
	}
	if _, err := newHostGammaKey(&hostGammaSignerEntry{Scheme: scheme, Seed: "0x" + seed}, nil); err == nil {
		t.Error("a provider the config does not list has a key")
	}
	signer, err := newHostGammaSigner([]byte(testGammaKeyFile(scheme)), config, records.read, time.Now, defaultHostGammaSignerSettings())
	if err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		secret(verb, fmt.Sprintf(verb, signer))
		secret(verb, fmt.Sprintf(verb, signer.keys[computeservice.ComputeProviderIdChutes]))
	}
}

// The block's signer needs a config that pays someone in gamma and a key file that reads; else there is none, and the
// block goes on.
func TestBlockGammaSigner(t *testing.T) {
	scheme := computeservice.ComputeBtauthSchemeSr25519
	config := testGammaSignerConfig(t, testGammaSeedAccount(t, scheme), testGammaLimits)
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
		"whole":          {config: config, file: testGammaKeyFile(scheme), signs: true, read: true},
		"no config":      {file: testGammaKeyFile(scheme)},
		"paid by hand":   {config: manual, file: testGammaKeyFile(scheme)},
		"no file":        {config: config, err: errors.New("no file"), read: true},
		"not its form":   {config: config, file: "[", read: true},
		"another's file": {config: config, file: "", read: true},
	} {
		names := []string{}
		signer := newBlockGammaSigner(c.config, func(name string) ([]byte, error) {
			names = append(names, name)
			return []byte(c.file), c.err
		}, operator.GlobalEnv, time.Now)
		if (signer != nil) != c.signs {
			t.Errorf("%s: a signer %t", label, signer != nil)
		}
		if read := len(names) == 1 && names[0] == HostGammaSignerFileName; read != c.read {
			t.Errorf("%s: read %q", label, names)
		}
	}
}
