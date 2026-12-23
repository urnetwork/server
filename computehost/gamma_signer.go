package computehost

// K_P's keys on the compute block (DESIGN-COMPUTE §10.5, D-GAMMA-1; QD-1636): the block's vault file
// compute-gamma-signer.yml, which no other service mounts, read once at start into the signer that holds the rate,
// policy, nonce and message bounds (computeservice.GammaHotkeySigner). Its form, one provider a direct call is paid at:
//
//	providers:
//	  engy: {scheme: sr25519, seed: "0x<64 hex>"}
//
// scheme is btauth/1's, sr25519 or ed25519, and seed the hotkey's 32-byte secret seed as subkey and btcli write it. Each
// key must make the api_key_hotkey compute_gamma.yml gives that provider, else the provider counts as not readable: it
// is left out, said once in the log, and its direct calls are refused capacity as with no key at all. A block whose
// vault holds no file has no signer, which is every environment until an operator adds one.
//
// Both schemes are the providers' own protocol, classical, and rest under §2.6's row for outside providers' keys. No
// error or log line here holds a seed, or quotes the file.

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ChainSafe/go-schnorrkel"
	"gopkg.in/yaml.v3"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/computesign"
)

// Substrate's signing context, which every sr25519 signature of a hotkey is made under.
const gammaSr25519Context = "substrate"

type GammaSignerSettings struct {
	// The most bytes the key file may hold: 16 KiB.
	FileMaxByteCount int
	// What each provider's key signs. nil: computeservice.DefaultGammaSignerSettings.
	Signer *computeservice.GammaSignerSettings
	// compute_gamma.yml's bounds. nil: computeservice.DefaultGammaTreasurySettings.
	Treasury *computeservice.GammaTreasurySettings
}

func DefaultGammaSignerSettings() *GammaSignerSettings {
	return &GammaSignerSettings{
		FileMaxByteCount: 16 * 1024,
		Signer:           computeservice.DefaultGammaSignerSettings(),
		Treasury:         computeservice.DefaultGammaTreasurySettings(),
	}
}

type GammaSignerArgs struct {
	// The newest verified policy, read again at each signature.
	Policy func() *sidecar.ComputePolicy
	// The broker's DirectNonceMaxSkew, which the signer holds a nonce to again.
	NonceMaxSkew time.Duration
	// nil: real time.
	Clock sidecar.Clock
	// The block's vault files. nil: the block's own vault.
	SecretFile func(name string) ([]byte, error)
	// compute_gamma.yml. nil: this environment's.
	Config func() (*computeservice.GammaTreasuryConfig, error)
	// nil: DefaultGammaSignerSettings.
	Settings *GammaSignerSettings
}

type gammaSignerFile struct {
	Providers map[string]*gammaSignerKey `yaml:"providers"`
}

type gammaSignerKey struct {
	Scheme string `yaml:"scheme"`
	Seed   string `yaml:"seed"`
}

// What the key file or one of its keys is refused with. The text never quotes the file.
var ErrGammaSignerKey = errors.New("gamma signer key refused")

// The signer of every key that checks, nil where there is none, and why each other key, or the whole file, is refused.
// A vault with no file is no error.
func NewGammaSigner(args *GammaSignerArgs) (*computeservice.GammaHotkeySigner, error) {
	settings := args.Settings
	if settings == nil {
		settings = DefaultGammaSignerSettings()
	}
	signerSettings := settings.Signer
	if signerSettings == nil {
		signerSettings = computeservice.DefaultGammaSignerSettings()
	}
	if err := signerSettings.Validate(); err != nil {
		return nil, err
	}
	secretFile := args.SecretFile
	if secretFile == nil {
		secretFile = vaultSecretFile
	}
	data, err := secretFile(HostGammaSignerFileName)
	if errors.Is(err, server.ErrResourceNotFound) && !errors.Is(err, server.ErrResourceUnavailable) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s did not read", ErrGammaSignerKey, HostGammaSignerFileName)
	}
	if settings.FileMaxByteCount < len(data) {
		return nil, fmt.Errorf("%w: %s is past %d bytes", ErrGammaSignerKey, HostGammaSignerFileName, settings.FileMaxByteCount)
	}
	file := &gammaSignerFile{}
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(file); err != nil {
		// the decoder's own words may quote a seed
		return nil, fmt.Errorf("%w: %s is not its form", ErrGammaSignerKey, HostGammaSignerFileName)
	}
	readConfig := args.Config
	if readConfig == nil {
		readConfig = func() (*computeservice.GammaTreasuryConfig, error) { return readGammaTreasuryConfig(settings.Treasury) }
	}
	config, err := readConfig()
	if err != nil {
		return nil, fmt.Errorf("%w: %s does not read, so no key is checked against it: %w", ErrGammaSignerKey, computeservice.GammaTreasuryConfigFileName, err)
	}
	clock := args.Clock
	if clock == nil {
		clock = sidecar.RealClock{}
	}
	newSigner := func(bindings map[computeservice.ComputeProviderId]computeservice.GammaBtauthBinding) (*computeservice.GammaHotkeySigner, error) {
		return computeservice.NewGammaHotkeySigner(computeservice.GammaHotkeySignerArgs{
			TreasuryConfig: config, Policy: args.Policy, Bindings: bindings, Clock: clock,
			NonceMaxSkew: args.NonceMaxSkew, MessageMaxByteCount: signerSettings.MessageMaxByteCount,
		})
	}
	bindings := map[computeservice.ComputeProviderId]computeservice.GammaBtauthBinding{}
	errs := []error{}
	for _, slug := range slices.Sorted(maps.Keys(file.Providers)) {
		id := computeservice.ComputeProviderId(slug)
		if _, known := computeservice.ComputeProviderKindOf(id); !known {
			// not named: it is the file's text
			errs = append(errs, fmt.Errorf("%w: a provider this build does not know", ErrGammaSignerKey))
			continue
		}
		publicKey, sign, err := file.Providers[slug].signing()
		if err != nil {
			errs = append(errs, fmt.Errorf("%w: %s's %w", ErrGammaSignerKey, id, err))
			continue
		}
		triple, err := config.Triple(id)
		if err != nil {
			errs = append(errs, fmt.Errorf("%w: %s gives %s no api_key_hotkey", ErrGammaSignerKey, computeservice.GammaTreasuryConfigFileName, id))
			continue
		}
		if triple.ApiKeyHotkey != publicKey {
			errs = append(errs, fmt.Errorf("%w: %s's key is not the api_key_hotkey %s gives it", ErrGammaSignerKey, id, computeservice.GammaTreasuryConfigFileName))
			continue
		}
		binding := computeservice.GammaBtauthBinding{
			PublicKey: publicKey, Scheme: file.Providers[slug].Scheme, Sign: sign,
			MaxSignatures: signerSettings.MaxSignatures, MaxReads: signerSettings.MaxReads, RateWindow: signerSettings.RateWindow,
		}
		if _, err := newSigner(map[computeservice.ComputeProviderId]computeservice.GammaBtauthBinding{id: binding}); err != nil {
			errs = append(errs, fmt.Errorf("%w: %s: %w", ErrGammaSignerKey, id, err))
			continue
		}
		bindings[id] = binding
	}
	if len(bindings) == 0 {
		return nil, errors.Join(errs...)
	}
	signer, err := newSigner(bindings)
	if err != nil {
		return nil, errors.Join(append(errs, err)...)
	}
	return signer, errors.Join(errs...)
}

// The key's public side and what signs with it.
func (self *gammaSignerKey) signing() (computeservice.GammaAccountId, func(context.Context, []byte) ([]byte, error), error) {
	refuse := func(why string) (computeservice.GammaAccountId, func(context.Context, []byte) ([]byte, error), error) {
		return computeservice.GammaAccountId{}, nil, errors.New(why)
	}
	if self == nil {
		return refuse("entry is empty")
	}
	text, prefixed := strings.CutPrefix(self.Seed, "0x")
	seed, err := hex.DecodeString(text)
	if !prefixed || err != nil || len(seed) != ed25519.SeedSize {
		return refuse("seed is not 0x and 32 bytes of hex")
	}
	switch self.Scheme {
	case computeservice.ComputeBtauthSchemeEd25519:
		key := ed25519.NewKeyFromSeed(seed)
		return computeservice.GammaAccountId(key.Public().(ed25519.PublicKey)), func(_ context.Context, message []byte) ([]byte, error) {
			return ed25519.Sign(key, message), nil
		}, nil
	case computeservice.ComputeBtauthSchemeSr25519:
		mini, err := schnorrkel.NewMiniSecretKeyFromRaw([schnorrkel.MiniSecretKeySize]byte(seed))
		if err != nil {
			return refuse("seed makes no sr25519 key")
		}
		// subkey's and btcli's expansion, which the chain's accounts are made by
		key := mini.ExpandEd25519()
		publicKey, err := key.Public()
		if err != nil {
			return refuse("seed makes no sr25519 key")
		}
		return computeservice.GammaAccountId(publicKey.Encode()), func(_ context.Context, message []byte) ([]byte, error) {
			signature, err := key.Sign(schnorrkel.NewSigningContext([]byte(gammaSr25519Context), message))
			if err != nil {
				return nil, errors.New("sr25519 did not sign")
			}
			encoded := signature.Encode()
			return encoded[:], nil
		}, nil
	}
	return refuse("scheme is neither sr25519 nor ed25519")
}

// This environment's compute_gamma.yml, empty where it has none.
func readGammaTreasuryConfig(settings *computeservice.GammaTreasurySettings) (*computeservice.GammaTreasuryConfig, error) {
	resource, err := server.Config.SimpleResource(computeservice.GammaTreasuryConfigFileName)
	if errors.Is(err, server.ErrResourceNotFound) && !errors.Is(err, server.ErrResourceUnavailable) {
		return &computeservice.GammaTreasuryConfig{}, nil
	}
	if err != nil {
		return nil, err
	}
	data, err := resource.BytesE()
	if err != nil {
		return nil, err
	}
	return computeservice.ParseGammaTreasuryConfig(data, settings)
}

// The route taskworker has its lookups signed by (computesign), nil where the block's vault gives it no caller: the
// block then serves no such route.
func newGammaSignRoute(signer computesign.AccountReadSigner, secretFile func(name string) ([]byte, error)) *computesign.Handler {
	data, err := secretFile(computesign.VerifyFileName)
	if err != nil {
		if !errors.Is(err, server.ErrResourceNotFound) || errors.Is(err, server.ErrResourceUnavailable) {
			glog.Errorf("[compute]%s did not read, so no usage lookup is signed for taskworker\n", computesign.VerifyFileName)
		}
		return nil
	}
	verifier, err := server.NewInternalGateVerifier(data)
	if err != nil {
		glog.Errorf("[compute]%s was refused, so no usage lookup is signed for taskworker: %v\n", computesign.VerifyFileName, err)
		return nil
	}
	handler, err := computesign.NewHandler(signer, verifier, nil)
	if err != nil {
		glog.Errorf("[compute]no usage lookup is signed for taskworker: %v\n", err)
		return nil
	}
	return handler
}
