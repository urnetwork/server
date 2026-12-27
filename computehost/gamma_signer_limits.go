// The limits K_P's signer is held to on the compute hosts (DESIGN-COMPUTE §10.5, GAMMA-M12-03, CO-97), around
// gamma_signer.go's, which holds every message to the policy, its nonce and its rate. A GET is signed for free, and a
// POST for one call whose reservation stands in the account's records at the amount named, once, and only within
// compute_gamma.yml's call_max_usd and day_max_usd. A day is a UTC day, and its spend is what was settled in it plus
// every reservation still open, across all hosts (model.ComputeUsdcSpend). With no limits configured no POST is signed.
//
// Safe for concurrent use.
package computehost

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/computeservice"
	sidecarmodel "github.com/urnetwork/sidecar/model"
)

// The limits' tunables.
type hostGammaSignerSettings struct {
	// How long a permitted call may take to be signed. Past it the limits are asked again.
	permitLifetime time.Duration
}

// The defaults, the only place one is set.
func defaultHostGammaSignerSettings() *hostGammaSignerSettings {
	return &hostGammaSignerSettings{permitLifetime: time.Minute}
}

// Reads what a call's reservation holds and what its account has spent since an instant.
type hostGammaSpendReader func(ctx context.Context, provider computeservice.ComputeProviderId, accountId string, requestId operator.Id, since time.Time) (heldNanoUsd int64, spentNanoUsd int64, err error)

// See the file header.
type hostGammaSigner struct {
	settings *hostGammaSignerSettings
	signer   *computeservice.GammaHotkeySigner
	config   *computeservice.GammaTreasuryConfig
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

// What the limits refuse with. Its errors name a limit or what was wrong, never a key, a seed or a message.
var errHostGammaSigner = errors.New("gamma signer")

// signer within the limits config gives each provider. Providers it signs for without limits are logged: their balance
// is read and no call is signed.
func newHostGammaSigner(signer *computeservice.GammaHotkeySigner, config *computeservice.GammaTreasuryConfig, spent hostGammaSpendReader, now func() time.Time, settings *hostGammaSignerSettings) *hostGammaSigner {
	limited := &hostGammaSigner{settings: settings, signer: signer, config: config, spent: spent, now: now,
		permits: map[operator.Id]hostGammaPermit{}, signed: map[operator.Id]time.Time{}}
	for _, id := range config.Providers() {
		if _, err := signer.Hotkey(id); err != nil {
			continue
		}
		if callMaxNanoUsd, dayMaxNanoUsd := limited.limitsOf(id); callMaxNanoUsd <= 0 || dayMaxNanoUsd <= 0 {
			glog.Errorf("[compute]%s sets no call_max_usd and day_max_usd for %s, so its balance is read but no call is signed\n", computeservice.GammaTreasuryConfigFileName, id)
		}
	}
	return limited
}

func (self *hostGammaSigner) limitsOf(provider computeservice.ComputeProviderId) (callMaxNanoUsd int64, dayMaxNanoUsd int64) {
	if paid := self.config.Provider(provider); paid != nil {
		return paid.CallMaxNanoUsd, paid.DayMaxNanoUsd
	}
	return 0, 0
}

// So no log of the value, by any verb, shows what it holds.
func (self *hostGammaSigner) String() string   { return "gamma signer" }
func (self *hostGammaSigner) GoString() string { return "gamma signer" }

// See computeservice.ComputeHotkeySigner.
func (self *hostGammaSigner) Hotkey(provider computeservice.ComputeProviderId) (*computeservice.ComputeHotkey, error) {
	return self.signer.Hotkey(provider)
}

// An account read alone, for taskworker's lookups (computesign.AccountReadSigner).
func (self *hostGammaSigner) SignAccountRead(ctx context.Context, provider computeservice.ComputeProviderId, message []byte) ([]byte, error) {
	return self.signer.SignAccountRead(ctx, provider, message)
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
	hotkey, err := self.signer.Hotkey(provider)
	if err != nil {
		return fmt.Errorf("%w: no key for %s: %w", errHostGammaSigner, provider, err)
	}
	callMaxNanoUsd, dayMaxNanoUsd := self.limitsOf(provider)
	switch {
	case callMaxNanoUsd <= 0 || dayMaxNanoUsd <= 0:
		return fmt.Errorf("%w: %s has no call_max_usd and day_max_usd", errHostGammaSigner, provider)
	case spend.NanoUsd <= 0 || spend.RequestId == (operator.Id{}):
		return fmt.Errorf("%w: a call that names no cost", errHostGammaSigner)
	case callMaxNanoUsd < spend.NanoUsd:
		return fmt.Errorf("%w: a call that may cost %s passes %s's call_max_usd of %s", errHostGammaSigner, hostGammaUsd(spend.NanoUsd), provider, hostGammaUsd(callMaxNanoUsd))
	}
	held, spent, err := self.spent(ctx, provider, hotkey.Ss58, spend.RequestId, self.now().UTC().Truncate(24*time.Hour))
	switch {
	case err != nil:
		return fmt.Errorf("%w: the call's reservation or the day's spend does not read: %w", errHostGammaSigner, err)
	case held != spend.NanoUsd:
		return fmt.Errorf("%w: the call's reservation is for another amount", errHostGammaSigner)
	case dayMaxNanoUsd < spent:
		return fmt.Errorf("%w: with this call the day's spend and open calls are %s, past %s's day_max_usd of %s", errHostGammaSigner, hostGammaUsd(spent), provider, hostGammaUsd(dayMaxNanoUsd))
	}
	return nil
}

// See computeservice.ComputeHotkeySigner.
func (self *hostGammaSigner) SignBtauth(ctx context.Context, provider computeservice.ComputeProviderId, message []byte, spend *computeservice.ComputeHotkeySpend) ([]byte, error) {
	lines := strings.Split(string(message), "\n")
	if len(lines) != 8 {
		return nil, fmt.Errorf("%w: not a btauth/1 request", errHostGammaSigner)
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
	signature, err := self.signer.SignBtauth(ctx, provider, message)
	if err != nil {
		return nil, fmt.Errorf("%w: the message was not signed: %w", errHostGammaSigner, err)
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

// The block's signer over its key file (NewGammaSigner) within config's limits, or nil where compute_gamma.yml pays
// nobody in gamma or no key of the file checks, which leaves every provider paid in gamma closed. The log says which.
func newBlockGammaSigner(config *computeservice.GammaTreasuryConfig, args *GammaSignerArgs, env func() operator.Env, now func() time.Time) *hostGammaSigner {
	if config == nil || !slices.ContainsFunc(config.Providers(), func(id computeservice.ComputeProviderId) bool { return config.Provider(id).Triple != nil }) {
		return nil
	}
	keyed := *args
	keyed.Config = func() (*computeservice.GammaTreasuryConfig, error) { return config, nil }
	signer, err := NewGammaSigner(&keyed)
	if err != nil {
		glog.Errorf("[compute]direct and private calls stay refused where a K_P does not read: %v\n", err)
	}
	if signer == nil {
		if err == nil {
			glog.Errorf("[compute]the vault holds no %s, so every provider paid in gamma stays closed\n", HostGammaSignerFileName)
		}
		return nil
	}
	return newHostGammaSigner(signer, config, hostGammaSpend(env), now, defaultHostGammaSignerSettings())
}
