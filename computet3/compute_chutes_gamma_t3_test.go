//go:build sidecar_pending && sidecar_testhooks

// Installed Chutes gamma on private PostgreSQL and Redis. The synthetic balance and key are
// deliberately independent of the device's account and of the USDC fixture.
package computet3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A private host fixture. The clock barrier orders the real broker after the hourly observation.
type computeT3GammaService struct {
	account      computeservice.GammaAccountId
	receiver     computeservice.GammaAccountId
	config       *computeservice.GammaTreasuryConfig
	balanceMicro int64
	reads        atomic.Int64
	clock        *sidecartest.FakeClock
	metrics      *sidecartest.FakeMetrics
}

// A public test configuration with a 200-dollar daily floor, and members in Chutes' entry.
func newComputeT3GammaService(t *testing.T, balanceMicro int64, members ...string) *computeT3GammaService {
	t.Helper()
	cold := computeservice.GammaAccountId{1}
	service := &computeT3GammaService{account: computeservice.GammaAccountId{2}, receiver: computeservice.GammaAccountId{3}, balanceMicro: balanceMicro}
	config, err := computeservice.ParseGammaTreasuryConfig([]byte(fmt.Sprintf(`mint_coldkey: %s
providers:
  chutes:
    method: gamma
    netuid: 64
    service_hotkey: %s
    api_key_hotkey: %s
    floor_usd: 200
%s`, cold.Ss58(), service.receiver.Ss58(), service.account.Ss58(), computeT3GammaMembers(members))), nil)
	if err != nil {
		t.Fatal(err)
	}
	service.config = config
	return service
}

// Members as lines of a provider's entry.
func computeT3GammaMembers(members []string) string {
	text := ""
	for _, member := range members {
		text += "    " + member + "\n"
	}
	return text
}

// The installed compute host obtains only this provider's public key.
func (self *computeT3GammaService) Hotkey(provider computeservice.ComputeProviderId) (*computeservice.ComputeHotkey, error) {
	if provider != computeservice.ComputeProviderIdChutes {
		return nil, errors.New("unexpected provider")
	}
	return &computeservice.ComputeHotkey{Ss58: self.account.Ss58(), PublicKey: self.account[:], Scheme: computeservice.ComputeBtauthSchemeEd25519}, nil
}

// The fixture sets no limits.
func (self *computeT3GammaService) Permit(ctx context.Context, provider computeservice.ComputeProviderId, spend computeservice.ComputeHotkeySpend) error {
	return ctx.Err()
}

// Return a fixture marker only for the expected receiver. The adapter test checks real test signatures.
func (self *computeT3GammaService) SignBtauth(ctx context.Context, provider computeservice.ComputeProviderId, message []byte, _ *computeservice.ComputeHotkeySpend) ([]byte, error) {
	if provider != computeservice.ComputeProviderIdChutes || !strings.HasSuffix(string(message), "\n"+self.receiver.Ss58()) {
		return nil, errors.New("unexpected btauth receiver")
	}
	return []byte{42}, ctx.Err()
}

// The relay and account read must never use the fallback's secret.
func (self *computeT3GammaService) authorized(request *http.Request) bool {
	return request.Header.Get("Authorization") == "" && request.Header.Get(computeservice.ComputeBtauthHeaderHotkey) == self.account.Ss58() &&
		request.Header.Get(computeservice.ComputeBtauthHeaderReceiver) == self.receiver.Ss58() && request.Header.Get(computeservice.ComputeBtauthHeaderSignature) == "0x2a"
}

// Only the public service document and the hotkey account are offered here.
func (self *computeT3GammaService) read(request *http.Request) (*http.Response, error) {
	if request.Method != http.MethodGet {
		return nil, errors.New("unexpected payment mutation")
	}
	var body string
	switch request.URL.Path {
	case "/gamma/services.json":
		body = fmt.Sprintf(`{"publishers":[{"netuid":64,"hotkey":%q}],"payments":[{"type":"gamma","signature":"btauth/1","balance":"https://api.chutes.ai/gamma/balance"}]}`, self.receiver.Ss58())
	case "/gamma/balance":
		if !self.authorized(request) {
			return nil, errors.New("unsigned balance")
		}
		self.reads.Add(1)
		body = fmt.Sprintf(`{"hotkey":%q,"balance_micro":%d}`, self.account.Ss58(), self.balanceMicro)
	default:
		return nil, errors.New("unrecognized gamma route")
	}
	return &http.Response{Request: request, Header: http.Header{}, StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// A timer at the next UTC hour is armed only after accounting and page delivery.
func (self *computeT3GammaService) waitForHour(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	next := self.clock.Now().Truncate(time.Hour).Add(time.Hour)
	for {
		pending, added := self.clock.WatchTimers()
		for _, at := range pending {
			if at.Equal(next) {
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("hourly balance observation did not complete")
		case <-added:
		}
	}
}

// Exercise the real TEE routes after the scheduler's balance read, then the next scheduled read.
func runComputeT3GammaCall(t *testing.T, available bool) {
	t.Helper()
	runComputeT3(t, func(t3 *computeT3) {
		balance := int64(0)
		if available {
			balance = 1_000_000_000
		}
		service := newComputeT3GammaService(t, balance)
		world := &computeT3Tee{ledger: newComputeT3Direct(t3), gamma: service}
		world.ledger.fund(10_000_000)
		_, client := world.install(t)
		service.waitForHour(t)
		if service.reads.Load() != 1 || t3.queryInt("SELECT count(*) FROM compute_provider_ledger WHERE provider=$1", int16(computeservice.ComputeProviderCodeChutes)) != 1 {
			t.Fatal("hourly balance not recorded exactly once")
		}
		args := &sidecar.ComputeTeeInvokeTestArgs{Model: "chutes-test-model-27b-low", RequestId: sidecar.NewId(), AgentId: &world.ledger.agentId, CatalogVersion: 1, InstanceId: "first", Nonce: "same", MaxInputTokens: 1, MaxOutputTokens: 1, Envelope: []byte("sealed")}
		if _, err := client.Prepare(t3.ctx, args.Model, args.RequestId, args.AgentId, 1); err != nil {
			t.Fatal(err)
		}
		reply, err := client.Invoke(t3.ctx, args)
		page := service.metrics.Value(computeservice.ComputeProviderBalancePageMetric, "chutes")
		if available {
			if err != nil || reply == nil || reply.ChargeId == nil || world.calls != 1 || page != 0 || t3.queryInt("SELECT unreflected_units FROM compute_usdc_account") != 110 {
				t.Fatalf("gamma relay: %v, %+v, calls %d page %v", err, reply, world.calls, page)
			}
		} else {
			var refusal *sidecar.ComputeServiceError
			if !errors.As(err, &refusal) || refusal.Code != string(computeservice.ComputeRefusalCapacity) || reply != nil || world.calls != 0 || page != 1 || t3.queryInt("SELECT held_units FROM compute_usdc_account") != 0 {
				t.Fatalf("short balance: %v, %+v, calls %d page %v", err, reply, world.calls, page)
			}
		}
		service.clock.Advance(time.Hour)
		service.waitForHour(t)
		if service.reads.Load() != 2 || t3.queryInt("SELECT count(*) FROM compute_gamma_op") != 0 {
			t.Fatal("expected exactly two reads and no automated spend")
		}
		if available && t3.queryInt("SELECT unreflected_units FROM compute_usdc_account") != 110 {
			t.Fatal("a balance alone cannot confirm a particular charged request")
		}
	})
}

// The installed host signs every call and settles in nano-gamma.
func TestComputeTeeGammaHost(t *testing.T) {
	runComputeT3GammaCall(t, true)
}

// The device gets capacity, with no fallback, charge or dispatch.
func TestComputeTeeGammaHostShortBalance(t *testing.T) {
	runComputeT3GammaCall(t, false)
}

// Only the explicitly installed K-112 fallback can request a manual USDC top-up. Its account and
// unit must survive both the authority check and the authenticated observation.
func TestComputeTeeChutesUsdcOperatorPage(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		now := time.Now().UTC()
		clock := sidecartest.NewFakeClock(now)
		account := computeservice.DefaultComputeChutesUsdcSettings()
		account.AccountId = "approved-usdc"
		account.UnitId = "synthetic-micro-usdc"
		authority := &computeT3Tee{eligibility: computeservice.ComputeTeeEligibility{AccountId: account.AccountId, UnitId: account.UnitId, Until: now.Add(time.Hour)}}
		config, err := computeservice.ParseGammaTreasuryConfig([]byte("providers:\n  chutes:\n    method: manual\n    netuid: 64\n    floor_usd: 200\n"), nil)
		if err != nil {
			t.Fatal(err)
		}
		reads := 0
		var reports []computeservice.ComputeProviderBalanceObservation
		job := &computeservice.ComputeChutesUsdcTopUpJob{
			Env: t3.env, Clock: clock, Config: config, Chutes: computeservice.DefaultComputeChutesProviderSettings(),
			Installation: &computeservice.ComputeTeeInstallation{Account: account, Authority: authority},
			Read: func(ctx context.Context) (*computeservice.ComputeChutesUsdcReading, error) {
				reads++
				return &computeservice.ComputeChutesUsdcReading{AccountId: account.AccountId, UnitId: account.UnitId, At: now, Units: 17, NanoUsdPerUnit: 1000}, nil
			},
			Deliver: func(ctx context.Context, observation computeservice.ComputeProviderBalanceObservation) error {
				reports = append(reports, observation)
				return nil
			},
		}
		if err := job.Run(t3.ctx); err == nil || reads != 0 {
			t.Fatal("fallback started without selection")
		}
		job.Chutes.UsdcFallback = true
		authority.denyAccount = true
		if err := job.Run(t3.ctx); err == nil || reads != 0 || len(reports) != 1 || reports[0].Lasts != nil {
			t.Fatal("unverified account reached balance reader")
		}
		authority.denyAccount = false
		if err := job.Run(t3.ctx); err != nil || reads != 1 || len(reports) != 2 || reports[1].PageClass != "compute-provider-balance-low" || reports[1].Lasts == nil {
			t.Fatalf("K-112 page %+v: %v", reports, err)
		}
		if t3.queryInt("SELECT amount_nano_usd FROM compute_provider_ledger") != 17000 || t3.queryInt("SELECT count(*) FROM compute_payout") != 0 ||
			t3.queryInt("SELECT count(*) FROM compute_gamma_op") != 0 || t3.queryInt("SELECT count(*) FROM compute_usdc_account WHERE account_id=$1 AND unit_id=$2", account.AccountId, account.UnitId) != 1 {
			t.Fatal("manual top-up asked on the wrong account or transferred money")
		}
	})
}
