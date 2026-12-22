//go:build sidecar_pending

package computet3

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/taskworker"
)

// engy's public balance answer at the host the policy pins; any other request fails.
type computeT3EngyBalance struct {
	micro string
	asked int
}

func (self *computeT3EngyBalance) RoundTrip(request *http.Request) (*http.Response, error) {
	status, body := http.StatusNotFound, ""
	if request.Method == http.MethodGet && request.URL.Host == "engy.example" && request.URL.Path == "/gamma/balance" {
		self.asked++
		status, body = http.StatusOK, `{"hotkey":"`+request.URL.Query().Get("hotkey")+`","balance_micro":`+self.micro+`}`
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
}

// The worker's own run (§10.4, §14.5): the registry over Postgres and the account compute_gamma.yml lists, engy's real
// adapter at the policy's host, one ledger row an hour and the page's gauges. A balance under three days of the floor
// pages and one above it clears. Without a verified policy the account is unreadable: it pages and writes no row.
func TestComputeProviderBalanceWorkerReadsAnAccount(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		clock := sidecartest.NewFakeClock(time.Date(2026, time.November, 28, 6, 0, 0, 0, time.UTC))
		metrics := sidecartest.NewFakeMetrics(nil)
		env, err := core.NewEnv(&sidecar.ServiceHost{Redis: t3.redis, Clock: clock, Metrics: metrics}, &core.Grants{Db: true})
		if err != nil {
			t3.t.Fatal(err)
		}
		account := func(b byte) string {
			var id computeservice.GammaAccountId
			for i := range id {
				id[i] = b
			}
			return id.Ss58()
		}
		text := "mint_coldkey: " + account(1) + "\nproviders:\n  engy:\n    method: gamma\n    netuid: 53\n    service_hotkey: " + account(2) +
			"\n    api_key_hotkey: " + account(3) + "\n    floor_usd: 10\n"
		providers := computeservice.DefaultComputeProviderSettings()
		providers.Environment = "local"
		providers.ProviderEnvironments[computeservice.ComputeProviderIdEngy] = []string{"local"}
		gate, _ := computeservice.ComputeProviderGateOf(computeservice.ComputeProviderIdEngy)
		if _, err := computeservice.NewComputeProviderStore(t3.db, providers).RecordGate(t3.ctx, computeservice.ComputeProviderIdEngy,
			&computeservice.ComputeProviderGateResult{Gate: gate, Passed: true, By: "fixture-operator", Evidence: "synthetic"}, clock.Now()); err != nil {
			t3.t.Fatal(err)
		}
		policy := &sidecar.ComputePolicy{Direct: sidecar.ComputePolicyDirectLine{Providers: []*sidecar.ComputePolicyDirect{
			{Slug: string(computeservice.ComputeProviderIdEngy), ApiHost: "engy.example", ReceiverHotkey: account(2), Netuid: 53},
		}}}
		engy := &computeT3EngyBalance{micro: "29000000"}
		run := taskworker.NewComputeProviderBalanceRun(&taskworker.ComputeProviderBalanceArgs{
			Providers: providers, Clock: clock, HttpClient: &http.Client{Transport: engy},
			Config: func() (*computeservice.GammaTreasuryConfig, error) {
				return computeservice.ParseGammaTreasuryConfig([]byte(text), nil)
			},
			Policy: func() *sidecar.ComputePolicy { return policy },
			Env:    func() operator.Env { return env },
		})
		if !run.Due() {
			t3.t.Fatal("the listed account is not this worker's")
		}
		name := string(computeservice.ComputeProviderIdEngy)
		hour := func(page float64, rows int64, why string) {
			t3.t.Helper()
			ctx, cancel := context.WithTimeout(t3.ctx, time.Minute)
			defer cancel()
			if err := run.Run(ctx); err != nil {
				t3.t.Fatalf("%s: %v", why, err)
			}
			if value := metrics.Value(computeservice.ComputeProviderBalancePageMetric, name); value != page {
				t3.t.Fatalf("%s: the page gauge is %v, want %v", why, value, page)
			}
			if count := t3.queryInt(`SELECT count(*) FROM compute_provider_ledger WHERE provider = $1 AND kind = $2`,
				int16(computeservice.ComputeProviderCodeEngy), int16(model.ComputeProviderLedgerBalance)); count != rows {
				t3.t.Fatalf("%s: %d balance rows, want %d", why, count, rows)
			}
			clock.Advance(time.Hour)
		}
		hour(1, 1, "$29 against $10 a day")
		engy.micro = "31000000"
		hour(0, 2, "$31 against $10 a day")
		policy = nil
		hour(1, 2, "no verified policy")
		if engy.asked != 2 {
			t3.t.Fatalf("engy was asked %d times, want 2", engy.asked)
		}
	})
}
