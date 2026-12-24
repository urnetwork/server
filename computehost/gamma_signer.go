// K_P's signer on the compute hosts (DESIGN-COMPUTE §10.5, GAMMA-M12-03, CO-97): computeservice.ComputeHotkeySigner over
// this block's compute-gamma-signer.yml, read once as the block starts. That file is the only place the key is; it
// reaches no log, error, metric or other process.
//
//	chutes:
//	  scheme: sr25519      # or ed25519
//	  seed: "0x…"          # the hotkey's 32-byte secret seed, in hex ("secretSeed" in a Bittensor hotkey file)
//
// A key is used only where compute_gamma.yml pays its provider in gamma and names that very hotkey as api_key_hotkey. It
// signs btauth/1's eight lines and nothing else, from that hotkey to the provider's service_hotkey: a GET for free, and
// a POST for one call whose reservation stands in the account's records at the amount named, once, and only within
// compute_gamma.yml's call_max_usd and day_max_usd. A day is a UTC day, and its spend is what was settled in it plus
// every reservation still open, across all hosts (model.ComputeUsdcSpend). With no limits configured no POST is signed.
//
// Safe for concurrent use.
package computehost

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ChainSafe/go-schnorrkel"
	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/computeservice"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"gopkg.in/yaml.v3"
)

// The signer's tunables.
type hostGammaSignerSettings struct {
	// The longest key file read, in bytes.
	fileMaxByteCount int
	// How long a permitted call may take to be signed. Past it the limits are asked again.
	permitLifetime time.Duration
}

// The defaults, the only place one is set.
func defaultHostGammaSignerSettings() *hostGammaSignerSettings {
	return &hostGammaSignerSettings{fileMaxByteCount: 16 * 1024, permitLifetime: time.Minute}
}

// Reads what a call's reservation holds and what its account has spent since an instant.
type hostGammaSpendReader func(ctx context.Context, provider computeservice.ComputeProviderId, accountId string, requestId operator.Id, since time.Time) (heldNanoUsd int64, spentNanoUsd int64, err error)

// One provider's key, with what compute_gamma.yml says of it.
type hostGammaKey struct {
	hotkey         *computeservice.ComputeHotkey
	receiver       string
	callMaxNanoUsd int64
	dayMaxNanoUsd  int64
	sign           func(message []byte) ([]byte, error)
}

// See the file header.
type hostGammaSigner struct {
	settings *hostGammaSignerSettings
	keys     map[computeservice.ComputeProviderId]*hostGammaKey
	spent    hostGammaSpendReader
	now      func() time.Time

	stateLock sync.Mutex
	// permitted calls not signed yet, by request, and when each lapses
	permits map[operator.Id]hostGammaPermit
	// calls signed, until their permit would have lapsed, so no reservation is signed for twice in it
	signed map[operator.Id]time.Time
}

// One call the limits let pass.
type hostGammaPermit struct {
	provider computeservice.ComputeProviderId
	nanoUsd  int64
	until    time.Time
}

var _ computeservice.ComputeHotkeySigner = (*hostGammaSigner)(nil)

// What the signer refuses with. Its errors name a limit or what was wrong, never a key, a seed or a message.
var errHostGammaSigner = errors.New("gamma signer")

// One provider's entry in the key file.
type hostGammaSignerEntry struct {
	Scheme string `yaml:"scheme"`
	Seed   string `yaml:"seed"`
}

// The signer over file for the providers config pays in gamma. It answers for every provider whose key it can use; the
// others it logs, and they stay closed. A file that does not read whole gives no key.
func newHostGammaSigner(file []byte, config *computeservice.GammaTreasuryConfig, spent hostGammaSpendReader, now func() time.Time, settings *hostGammaSignerSettings) (*hostGammaSigner, error) {
	if settings.fileMaxByteCount < len(file) {
		return nil, fmt.Errorf("%w: the key file is longer than %d bytes", errHostGammaSigner, settings.fileMaxByteCount)
	}
	entries := map[computeservice.ComputeProviderId]*hostGammaSignerEntry{}
	decoder := yaml.NewDecoder(bytes.NewReader(file))
	decoder.KnownFields(true)
	if err := decoder.Decode(&entries); err != nil {
		// never the decoder's own text, which quotes the file
		return nil, fmt.Errorf("%w: the key file is not its form", errHostGammaSigner)
	}
	signer := &hostGammaSigner{settings: settings, keys: map[computeservice.ComputeProviderId]*hostGammaKey{}, spent: spent, now: now,
		permits: map[operator.Id]hostGammaPermit{}, signed: map[operator.Id]time.Time{}}
	for id, entry := range entries {
		if _, known := computeservice.ComputeProviderCodeOf(id); !known {
			// never the text, which a misplaced secret could be
			glog.Errorf("[compute]%s names a provider this build does not know, whose key is not used\n", HostGammaSignerFileName)
			continue
		}
		key, err := newHostGammaKey(entry, config.Provider(id))
		if err != nil {
			glog.Errorf("[compute]%s's key for %s is not used, so its calls stay closed: %v\n", HostGammaSignerFileName, id, err)
			continue
		}
		if key.callMaxNanoUsd <= 0 || key.dayMaxNanoUsd <= 0 {
			glog.Errorf("[compute]%s sets no call_max_usd and day_max_usd for %s, so its balance is read but no call is signed\n", computeservice.GammaTreasuryConfigFileName, id)
		}
		signer.keys[id] = key
	}
	return signer, nil
}

// One entry's key: refused where provider is not paid in gamma, or the key is not the one its account is under.
func newHostGammaKey(entry *hostGammaSignerEntry, provider *computeservice.GammaTreasuryProvider) (*hostGammaKey, error) {
	if entry == nil || provider == nil || provider.Triple == nil {
		return nil, fmt.Errorf("%w: %s does not pay it in gamma", errHostGammaSigner, computeservice.GammaTreasuryConfigFileName)
	}
	digits, prefixed := strings.CutPrefix(strings.TrimSpace(entry.Seed), "0x")
	seed, err := hex.DecodeString(digits)
	if err != nil || !prefixed || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("%w: its seed is not 0x and 64 hex digits", errHostGammaSigner)
	}
	key := &hostGammaKey{receiver: provider.Triple.ServiceHotkey.Ss58(), callMaxNanoUsd: provider.CallMaxNanoUsd, dayMaxNanoUsd: provider.DayMaxNanoUsd}
	var account computeservice.GammaAccountId
	switch entry.Scheme {
	case computeservice.ComputeBtauthSchemeEd25519:
		private := ed25519.NewKeyFromSeed(seed)
		copy(account[:], private.Public().(ed25519.PublicKey))
		key.sign = func(message []byte) ([]byte, error) { return ed25519.Sign(private, message), nil }
	case computeservice.ComputeBtauthSchemeSr25519:
		mini, err := schnorrkel.NewMiniSecretKeyFromRaw([schnorrkel.MiniSecretKeySize]byte(seed))
		if err != nil {
			return nil, fmt.Errorf("%w: its seed makes no sr25519 key", errHostGammaSigner)
		}
		// as every Substrate tool expands a seed
		private := mini.ExpandEd25519()
		public, err := private.Public()
		if err != nil {
			return nil, fmt.Errorf("%w: its seed makes no sr25519 key", errHostGammaSigner)
		}
		account = public.Encode()
		key.sign = func(message []byte) ([]byte, error) {
			signature, err := private.Sign(schnorrkel.NewSigningContext([]byte("substrate"), message))
			if err != nil {
				return nil, err
			}
			encoded := signature.Encode()
			return encoded[:], nil
		}
	default:
		return nil, fmt.Errorf("%w: its scheme is neither sr25519 nor ed25519", errHostGammaSigner)
	}
	if account != provider.Triple.ApiKeyHotkey {
		return nil, fmt.Errorf("%w: it is not the key of api_key_hotkey in %s", errHostGammaSigner, computeservice.GammaTreasuryConfigFileName)
	}
	key.hotkey = &computeservice.ComputeHotkey{Ss58: account.Ss58(), PublicKey: account[:], Scheme: entry.Scheme}
	return key, nil
}

// So no log of the value, by any verb, shows what it holds.
func (self *hostGammaSigner) String() string   { return "gamma signer" }
func (self *hostGammaSigner) GoString() string { return "gamma signer" }
func (self *hostGammaKey) String() string      { return "gamma key" }
func (self *hostGammaKey) GoString() string    { return "gamma key" }

// See computeservice.ComputeHotkeySigner.
func (self *hostGammaSigner) Hotkey(provider computeservice.ComputeProviderId) (*computeservice.ComputeHotkey, error) {
	key := self.keys[provider]
	if key == nil {
		return nil, fmt.Errorf("%w: no key for %s", errHostGammaSigner, provider)
	}
	copied := *key.hotkey
	copied.PublicKey = bytes.Clone(key.hotkey.PublicKey)
	return &copied, nil
}

// See computeservice.ComputeHotkeySigner: the limits asked once, and the answer kept for the signature.
func (self *hostGammaSigner) Permit(ctx context.Context, provider computeservice.ComputeProviderId, spend computeservice.ComputeHotkeySpend) error {
	if err := self.within(ctx, provider, spend); err != nil {
		return err
	}
	now := self.now()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.prune(now)
	self.permits[spend.RequestId] = hostGammaPermit{provider: provider, nanoUsd: spend.NanoUsd, until: now.Add(self.settings.permitLifetime)}
	return nil
}

// Whether spend is within provider's limits: at most call_max_usd, reserved at that amount, and with everything else
// spent this UTC day at most day_max_usd.
func (self *hostGammaSigner) within(ctx context.Context, provider computeservice.ComputeProviderId, spend computeservice.ComputeHotkeySpend) error {
	key := self.keys[provider]
	switch {
	case key == nil:
		return fmt.Errorf("%w: no key for %s", errHostGammaSigner, provider)
	case key.callMaxNanoUsd <= 0 || key.dayMaxNanoUsd <= 0:
		return fmt.Errorf("%w: %s has no call_max_usd and day_max_usd", errHostGammaSigner, provider)
	case spend.NanoUsd <= 0 || spend.RequestId == (operator.Id{}):
		return fmt.Errorf("%w: a call that names no cost", errHostGammaSigner)
	case key.callMaxNanoUsd < spend.NanoUsd:
		return fmt.Errorf("%w: a call that may cost %s passes %s's call_max_usd of %s", errHostGammaSigner, hostGammaUsd(spend.NanoUsd), provider, hostGammaUsd(key.callMaxNanoUsd))
	}
	held, spent, err := self.spent(ctx, provider, key.hotkey.Ss58, spend.RequestId, self.now().UTC().Truncate(24*time.Hour))
	switch {
	case err != nil:
		return fmt.Errorf("%w: the call's reservation or the day's spend does not read: %w", errHostGammaSigner, err)
	case held != spend.NanoUsd:
		return fmt.Errorf("%w: the call's reservation is for another amount", errHostGammaSigner)
	case key.dayMaxNanoUsd < spent:
		return fmt.Errorf("%w: with this call the day's spend and open calls are %s, past %s's day_max_usd of %s", errHostGammaSigner, hostGammaUsd(spent), provider, hostGammaUsd(key.dayMaxNanoUsd))
	}
	return nil
}

// See computeservice.ComputeHotkeySigner.
func (self *hostGammaSigner) SignBtauth(ctx context.Context, provider computeservice.ComputeProviderId, message []byte, spend *computeservice.ComputeHotkeySpend) ([]byte, error) {
	key := self.keys[provider]
	if key == nil {
		return nil, fmt.Errorf("%w: no key for %s", errHostGammaSigner, provider)
	}
	lines := strings.Split(string(message), "\n")
	if len(lines) != 8 || lines[0] != "btauth/1" || lines[1] != key.hotkey.Scheme || !strings.HasPrefix(lines[3], "/") ||
		lines[6] != key.hotkey.Ss58 || lines[7] != key.receiver {
		return nil, fmt.Errorf("%w: not a btauth/1 request from this key to %s's service hotkey", errHostGammaSigner, provider)
	}
	switch {
	case lines[2] == "GET" && spend == nil:
	case lines[2] == "POST" && spend != nil:
		if err := self.claim(ctx, provider, *spend); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: neither a read nor a call with its cost", errHostGammaSigner)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	signature, err := key.sign(message)
	if err != nil {
		return nil, fmt.Errorf("%w: the message did not sign", errHostGammaSigner)
	}
	return signature, nil
}

// Takes spend's one signature: its standing permit, or the limits asked now where none stands.
func (self *hostGammaSigner) claim(ctx context.Context, provider computeservice.ComputeProviderId, spend computeservice.ComputeHotkeySpend) error {
	take := func(permitted bool) (bool, error) {
		now := self.now()
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.prune(now)
		if _, signed := self.signed[spend.RequestId]; signed {
			return false, fmt.Errorf("%w: a call that was signed already", errHostGammaSigner)
		}
		permit, found := self.permits[spend.RequestId]
		if !permitted && (!found || permit.provider != provider || permit.nanoUsd != spend.NanoUsd) {
			return false, nil
		}
		delete(self.permits, spend.RequestId)
		self.signed[spend.RequestId] = now.Add(self.settings.permitLifetime)
		return true, nil
	}
	if taken, err := take(false); taken || err != nil {
		return err
	}
	if err := self.within(ctx, provider, spend); err != nil {
		return err
	}
	_, err := take(true)
	return err
}

// Drops what lapsed by now. The caller holds stateLock.
func (self *hostGammaSigner) prune(now time.Time) {
	for id, permit := range self.permits {
		if !now.Before(permit.until) {
			delete(self.permits, id)
		}
	}
	for id, until := range self.signed {
		if !now.Before(until) {
			delete(self.signed, id)
		}
	}
}

// Nano-USD as dollars, for the log.
func hostGammaUsd(nanoUsd int64) string {
	return fmt.Sprintf("$%.4f", float64(nanoUsd)/1e9)
}

// The reader over the account's records in env's database, in nano-USD (computeservice.ComputeChutesGammaUnit).
func hostGammaSpend(env func() operator.Env) hostGammaSpendReader {
	return func(ctx context.Context, provider computeservice.ComputeProviderId, accountId string, requestId operator.Id, since time.Time) (int64, int64, error) {
		code, known := computeservice.ComputeProviderCodeOf(provider)
		if !known {
			return 0, 0, sidecarmodel.ErrComputeUsdcInput
		}
		return sidecarmodel.ComputeUsdcSpend(env(), ctx, sidecarmodel.ComputeUsdcAccountRef{
			Provider: int16(code), AccountId: accountId, UnitId: computeservice.ComputeChutesGammaUnit,
		}, requestId, since)
	}
}

// The block's signer over its key file, or nil where compute_gamma.yml pays nobody in gamma or the file does not read,
// which leaves every provider paid in gamma closed. The log says which.
func newBlockGammaSigner(config *computeservice.GammaTreasuryConfig, secretFile func(name string) ([]byte, error), env func() operator.Env, now func() time.Time) computeservice.ComputeHotkeySigner {
	if config == nil || !slices.ContainsFunc(config.Providers(), func(id computeservice.ComputeProviderId) bool { return config.Provider(id).Triple != nil }) {
		return nil
	}
	file, err := secretFile(HostGammaSignerFileName)
	if err != nil {
		glog.Errorf("[compute]%s did not read, so every provider paid in gamma stays closed\n", HostGammaSignerFileName)
		return nil
	}
	signer, err := newHostGammaSigner(file, config, hostGammaSpend(env), now, defaultHostGammaSignerSettings())
	if err != nil {
		glog.Errorf("[compute]every provider paid in gamma stays closed: %v\n", err)
		return nil
	}
	return signer
}
