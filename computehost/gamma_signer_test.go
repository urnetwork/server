package computehost

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ChainSafe/go-schnorrkel"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/computesign"
)

// The published development account every Substrate tool makes from this seed (subkey inspect //Alice).
const (
	gammaTestSr25519Seed   = "0xe5be9a5092b81bca64be81d212e7f2f9eba183bb7a90954f7b76361f6edb5c0a"
	gammaTestSr25519Hotkey = "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY"
)

const gammaTestCallPath = "/v1/chat/completions"

// One block's inputs: engy under an sr25519 key and SayGM under an ed25519 one, both as compute_gamma.yml gives them.
type gammaSignerFixture struct {
	clock       *sidecartest.FakeClock
	policy      *sidecar.ComputePolicy
	saygmSeed   string
	saygmPublic ed25519.PublicKey
	keyFile     string
	gammaFile   string
}

func newGammaSignerFixture(t *testing.T) *gammaSignerFixture {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	fixture := &gammaSignerFixture{
		clock:       clock,
		saygmSeed:   "0x" + hex.EncodeToString(seed),
		saygmPublic: ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey),
		policy:      &sidecar.ComputePolicy{Version: 1, NotAfterMs: clock.Now().Add(time.Hour).UnixMilli()},
	}
	fixture.keyFile = fmt.Sprintf("providers:\n  engy: {scheme: sr25519, seed: %q}\n  saygm: {scheme: ed25519, seed: %q}\n", gammaTestSr25519Seed, fixture.saygmSeed)
	fixture.gammaFile = fmt.Sprintf("mint_coldkey: %s\nproviders:\n", computeservice.GammaAccountId{1}.Ss58())
	for i, id := range []computeservice.ComputeProviderId{computeservice.ComputeProviderIdEngy, computeservice.ComputeProviderIdSaygm} {
		netuid, receiver := []uint32{53, 28}[i], computeservice.GammaAccountId{byte(i + 20)}.Ss58()
		fixture.gammaFile += fmt.Sprintf("  %s: {method: gamma, netuid: %d, service_hotkey: %s, api_key_hotkey: %s, floor_usd: 1}\n", id, netuid, receiver, fixture.hotkey(id))
		fixture.policy.Direct.Providers = append(fixture.policy.Direct.Providers, &sidecar.ComputePolicyDirect{
			Slug: string(id), ApiHost: "api." + string(id) + ".example", Netuid: netuid, ReceiverHotkey: receiver,
			Targets: []*sidecar.ComputePolicyDirectTarget{{Method: http.MethodPost, Path: gammaTestCallPath}},
		})
	}
	return fixture
}

func (self *gammaSignerFixture) hotkey(id computeservice.ComputeProviderId) string {
	if id == computeservice.ComputeProviderIdEngy {
		return gammaTestSr25519Hotkey
	}
	return computeservice.GammaAccountId(self.saygmPublic).Ss58()
}

func (self *gammaSignerFixture) args() *GammaSignerArgs {
	return &GammaSignerArgs{
		Policy: func() *sidecar.ComputePolicy { return self.policy }, NonceMaxSkew: time.Second, Clock: self.clock,
		SecretFile: func(name string) ([]byte, error) {
			if name != HostGammaSignerFileName {
				return nil, fmt.Errorf("%s was asked for", name)
			}
			return []byte(self.keyFile), nil
		},
		Config: func() (*computeservice.GammaTreasuryConfig, error) {
			return computeservice.ParseGammaTreasuryConfig([]byte(self.gammaFile), nil)
		},
	}
}

// btauth/1's eight lines as the provider rebuilds them from the request it received.
func (self *gammaSignerFixture) message(id computeservice.ComputeProviderId, scheme string, method string, target string, body []byte) []byte {
	bodySha256 := sha256.Sum256(body)
	return []byte(strings.Join([]string{"btauth/1", scheme, method, target, hex.EncodeToString(bodySha256[:]),
		strconv.FormatInt(self.clock.Now().UnixNano(), 10), self.hotkey(id), self.policy.DirectProvider(string(id)).ReceiverHotkey}, "\n"))
}

func requireSr25519(t *testing.T, publicKey []byte, message []byte, signature []byte) {
	t.Helper()
	key, err := schnorrkel.NewPublicKey([32]byte(publicKey))
	if err != nil {
		t.Fatal(err)
	}
	signed := &schnorrkel.Signature{}
	if err := signed.Decode([64]byte(signature)); err != nil {
		t.Fatal(err)
	}
	if ok, err := key.Verify(signed, schnorrkel.NewSigningContext([]byte("substrate"), message)); err != nil || !ok {
		t.Fatalf("the sr25519 signature does not verify: %v", err)
	}
}

// Each key of the vault's file signs its own provider's calls under its own scheme, as the account compute_gamma.yml
// gives, and the policy is read again at each signature.
func TestGammaSignerSignsUnderEachKeyOfTheVault(t *testing.T) {
	fixture := newGammaSignerFixture(t)
	signer, err := NewGammaSigner(fixture.args())
	if err != nil {
		t.Fatal(err)
	}
	// no log of the signer, by any verb, shows a seed
	saygmSeed, err := hex.DecodeString(fixture.saygmSeed[2:])
	if err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		text := fmt.Sprintf(verb, signer)
		for _, part := range []string{gammaTestSr25519Seed[2:14], fixture.saygmSeed[2:14], strings.Trim(fmt.Sprint(saygmSeed[:6]), "[]")} {
			if strings.Contains(strings.ToLower(text), part) {
				t.Fatalf("%s of the signer shows a seed", verb)
			}
		}
	}
	engy, saygm := computeservice.ComputeProviderIdEngy, computeservice.ComputeProviderIdSaygm
	hotkey, err := signer.Hotkey(engy)
	if err != nil || hotkey.Ss58 != gammaTestSr25519Hotkey || hotkey.Scheme != computeservice.ComputeBtauthSchemeSr25519 {
		t.Fatalf("engy's hotkey: %+v, %v", hotkey, err)
	}
	message := fixture.message(engy, "sr25519", http.MethodPost, gammaTestCallPath, []byte("a call"))
	signature, err := signer.SignBtauth(t.Context(), engy, message)
	if err != nil {
		t.Fatal(err)
	}
	requireSr25519(t, hotkey.PublicKey, message, signature)
	message = fixture.message(saygm, "ed25519", http.MethodPost, gammaTestCallPath, []byte("a call"))
	if signature, err = signer.SignBtauth(t.Context(), saygm, message); err != nil || !ed25519.Verify(fixture.saygmPublic, message, signature) {
		t.Fatalf("SayGM's signature: %v", err)
	}
	// the next policy no longer pins SayGM
	fixture.policy = &sidecar.ComputePolicy{Version: 2, NotAfterMs: fixture.policy.NotAfterMs, Direct: fixture.policy.Direct}
	fixture.policy.Direct.Providers = fixture.policy.Direct.Providers[:1]
	if _, err := signer.SignBtauth(t.Context(), saygm, message); !errors.Is(err, computeservice.GammaSignerPolicyRefused) {
		t.Fatalf("a provider the policy dropped: %v", err)
	}
}

// A vault with no key file has no signer and says nothing. A key that is not the public file's leaves its provider out
// and no other, and a file that does not check gives none. No refusal quotes the file.
func TestGammaSignerLeavesOutAKeyThatDoesNotCheck(t *testing.T) {
	fixture := newGammaSignerFixture(t)
	args := fixture.args()
	args.SecretFile = func(name string) ([]byte, error) { return nil, fmt.Errorf("%s: %w", name, server.ErrResourceNotFound) }
	if signer, err := NewGammaSigner(args); signer != nil || err != nil {
		t.Fatalf("a vault with no key: %v, %v", signer, err)
	}
	args.SecretFile = func(name string) ([]byte, error) { return nil, errors.New("the disk's own words") }
	if signer, err := NewGammaSigner(args); signer != nil || !errors.Is(err, ErrGammaSignerKey) || strings.Contains(err.Error(), "own words") {
		t.Fatalf("a file that does not read: %v, %v", signer, err)
	}

	other := newGammaSignerFixture(t)
	saygm := "  saygm: {scheme: ed25519, seed: " + strconv.Quote(fixture.saygmSeed) + "}\n"
	for name, engy := range map[string]string{
		"another key":           "  engy: {scheme: ed25519, seed: " + strconv.Quote(other.saygmSeed) + "}\n",
		"another scheme":        "  engy: {scheme: ed25519, seed: " + strconv.Quote(gammaTestSr25519Seed) + "}\n",
		"an unknown scheme":     "  engy: {scheme: hashed, seed: " + strconv.Quote(gammaTestSr25519Seed) + "}\n",
		"a short seed":          "  engy: {scheme: sr25519, seed: " + strconv.Quote(gammaTestSr25519Seed[:64]) + "}\n",
		"a seed with no 0x":     "  engy: {scheme: sr25519, seed: " + strconv.Quote(gammaTestSr25519Seed[2:]) + "}\n",
		"an empty entry":        "  engy:\n",
		"no seed":               "  engy: {scheme: sr25519}\n",
		"a seed that is no hex": "  engy: {scheme: sr25519, seed: " + strconv.Quote(gammaTestSr25519Seed[:65]+"g") + "}\n",
		"an unknown name":       "  nobody: {scheme: sr25519, seed: " + strconv.Quote(gammaTestSr25519Seed) + "}\n",
		"a provider unlisted":   "  chutes: {scheme: sr25519, seed: " + strconv.Quote(gammaTestSr25519Seed) + "}\n",
	} {
		fixture.keyFile = "providers:\n" + engy + saygm
		signer, err := NewGammaSigner(fixture.args())
		if signer == nil || !errors.Is(err, ErrGammaSignerKey) {
			t.Fatalf("%s: %v, %v", name, signer, err)
		}
		if _, err := signer.Hotkey(computeservice.ComputeProviderIdEngy); !errors.Is(err, computeservice.GammaSignerUnknownProvider) {
			t.Fatalf("%s gave engy a signer: %v", name, err)
		}
		if _, err := signer.Hotkey(computeservice.ComputeProviderIdSaygm); err != nil {
			t.Fatalf("%s took SayGM's signer away: %v", name, err)
		}
		requireNoSeed(t, err, fixture, other)
	}
	for name, file := range map[string]string{
		"no yaml":          "providers: [" + gammaTestSr25519Seed,
		"an unknown field": "providers:\n  engy: {scheme: sr25519, seed: \"" + gammaTestSr25519Seed + "\", note: x}\n",
		"a bare seed":      gammaTestSr25519Seed,
		"a seed for a map": "providers:\n  engy: " + strconv.Quote(gammaTestSr25519Seed) + "\n",
		"past its size":    "providers:\n" + saygm + strings.Repeat("#", DefaultGammaSignerSettings().FileMaxByteCount),
	} {
		fixture.keyFile = file
		signer, err := NewGammaSigner(fixture.args())
		if signer != nil || !errors.Is(err, ErrGammaSignerKey) {
			t.Fatalf("%s: %v, %v", name, signer, err)
		}
		requireNoSeed(t, err, fixture, other)
	}
}

func requireNoSeed(t *testing.T, err error, fixtures ...*gammaSignerFixture) {
	t.Helper()
	for _, seed := range []string{gammaTestSr25519Seed, fixtures[0].saygmSeed, fixtures[1].saygmSeed} {
		if strings.Contains(err.Error(), seed[2:34]) {
			t.Fatal("a refusal quoted a seed")
		}
	}
}

// A block whose vault holds the keys and taskworker's digest signs its lookups at the route, and starts no call there.
// Without the key file it has no signer and no route.
func TestComputeBlockSignsForTaskworkerFromItsVault(t *testing.T) {
	fixture := newGammaSignerFixture(t)
	defer server.Config.PushSimpleResource(computeservice.GammaTreasuryConfigFileName, []byte(fixture.gammaFile))()
	bearer := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	otherBearer := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{8}, 32))
	digest, otherDigest := sha256.Sum256([]byte(bearer)), sha256.Sum256([]byte(otherBearer))
	block := func(files map[string]string) *Host {
		t.Helper()
		engine := newBlockEngine(t.Context(), DefaultHostSettings(), &HostDeps{
			AuthState: hostTestAuthState{}, Clock: fixture.clock,
			Clusters:    &hostTestClusters{FakeBlobs: sidecartest.NewFakeBlobs(fixture.clock, nil, nil, nil)},
			GroupLinked: func(group computeservice.ComputeMigrationGroup) bool { return true },
			Policy:      func() *sidecar.ComputePolicy { return fixture.policy },
			SecretFile: func(name string) ([]byte, error) {
				if file, ok := files[name]; ok {
					return []byte(file), nil
				}
				return nil, fmt.Errorf("%s: %w", name, server.ErrResourceNotFound)
			},
		})
		host, ok := engine.(*Host)
		if !ok {
			t.Fatalf("the block did not start: %T", engine)
		}
		t.Cleanup(host.Close)
		host.recoveryHeld = func(context.Context) bool { return false }
		return host
	}
	verify := fmt.Sprintf("taskworker: {class: taskworker, sha256: [%x]}\nevs: {class: evs, sha256: [%x]}\n", digest, otherDigest)
	engy := computeservice.ComputeProviderIdEngy
	client := func(host *Host, bearer string) *computesign.Client {
		t.Helper()
		listener := httptest.NewServer(host.Handler())
		t.Cleanup(listener.Close)
		client, err := computesign.NewClient(&computesign.ClientArgs{ComputeUrl: listener.URL, Bearer: bearer, HttpClient: listener.Client()})
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	host := block(map[string]string{HostGammaSignerFileName: fixture.keyFile, computesign.VerifyFileName: verify})
	taskworker := client(host, bearer)
	hotkey, err := taskworker.Hotkey(engy)
	if err != nil || hotkey.Ss58 != gammaTestSr25519Hotkey || hotkey.Scheme != computeservice.ComputeBtauthSchemeSr25519 {
		t.Fatalf("taskworker's reading of K_P: %+v, %v", hotkey, err)
	}
	lookup := fixture.message(engy, "sr25519", http.MethodGet, "/v1/usage?nonce=1700000000000000000", nil)
	signature, err := taskworker.SignBtauth(t.Context(), engy, lookup, nil)
	if err != nil {
		t.Fatal(err)
	}
	requireSr25519(t, hotkey.PublicKey, lookup, signature)
	call := fixture.message(engy, "sr25519", http.MethodPost, gammaTestCallPath, []byte("a call"))
	if _, err := taskworker.SignBtauth(t.Context(), engy, call, nil); !errors.Is(err, computesign.ErrRefused) {
		t.Fatalf("taskworker had a direct call signed: %v", err)
	}
	if _, err := client(host, otherBearer).Hotkey(engy); !errors.Is(err, computesign.ErrRefused) {
		t.Fatalf("another service's bearer was answered: %v", err)
	}
	for name, files := range map[string]map[string]string{
		"no key file":    {computesign.VerifyFileName: verify},
		"no verify file": {HostGammaSignerFileName: fixture.keyFile},
	} {
		if dark := block(files); dark.gammaSignRoute != nil {
			t.Fatalf("a block with %s serves the route", name)
		}
	}
}
