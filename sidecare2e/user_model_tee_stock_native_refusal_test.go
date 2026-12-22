//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// TestE2eUserModel4StockNativeRefusal is an unscheduled control. Unlike the
// scripted selection, this uses the device's unchanged router and its own TLS
// broker client. Only the policy signing roots and provider are synthetic. The
// signed policy lists the model and pins no TEE transport for its provider, so
// the device shows the model and refuses it before it opens a tunnel, sends or
// spends anything.
func TestE2eUserModel4StockNativeRefusal(t *testing.T) {
	requireUserSdkFixture(t)
	executable := os.Getenv("UR_START3_CLI")
	if !filepath.IsAbs(executable) {
		t.Fatal("the private MODEL-4 stock probe requires absolute UR_START3_CLI")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		ingress := newUserModel4StockIngress(t)
		world := newComputeLedgerWorldOnDomain(t, ingress.domain)
		defer world.Close()
		ingress.upstream = world.apiClient().Transport
		ingress.server.StartTLS()
		defer ingress.server.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		direct := newDirectComputeWorld(t, ctx, world)
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		providerId := computeservice.ComputeProviderIdChutes
		gate, _ := computeservice.ComputeProviderGateOf(providerId)
		providers := computeservice.NewComputeProviderStore(db, direct.settings.Providers)
		if _, err := providers.RecordGate(ctx, providerId, &computeservice.ComputeProviderGateResult{
			Gate: gate, Passed: true, By: "fixture operator", Evidence: "only for a synthetic catalog listing",
		}, direct.clock.Now()); err != nil {
			t.Fatalf("record the disposable deployment's catalog gate: %v", err)
		}
		publishUserPolicyTeeListing(t, ctx, direct)
		network := direct.addNetwork(ctx, "dana-stock-tee-refusal", 2, direct.configureDirectDevice)
		owner := network.Owner()
		running := owner.Sidecar()
		if _, err := direct.SaveAclPolicy(ctx, network, owner, defaultTeeComputeWorldSettings().AclPolicy); err != nil {
			t.Fatalf("save the Owner's compute policy: %v", err)
		}
		direct.awaitCaller(ctx, owner)
		vaultId, writer, reader := gatewaySessionRecords(t, ctx, world.World, network)

		router, err := running.InferRouter()
		if err != nil {
			t.Fatal(err)
		}
		client, err := running.ComputeServiceClient()
		if err != nil {
			t.Fatal(err)
		}
		policy, err := direct.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{
			Release: direct.policy, Clock: direct.clock, Sources: []sidecar.ComputePolicySource{direct.tickets},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := policy.Fetcher.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		if err := policy.Gate.RemoteWork(ctx, sidecar.ComputeRemoteModelCallTee); err != nil {
			t.Fatalf("the private signed policy and TEE freshness ticket did not pass: %v", err)
		}
		if err := sidecar.InstallComputePolicyForTest(running, policy.Store, policy.Gate); err != nil {
			t.Fatal(err)
		}
		if got, err := running.InferRouter(); err != nil || got != router {
			t.Fatalf("the test policy changed the ordinary router: %v", err)
		}
		if got, err := running.ComputeServiceClient(); err != nil || got != client {
			t.Fatalf("the test policy changed the ordinary compute client: %v", err)
		}

		balance, err := world.client(owner).Balance(ctx)
		if err != nil || balance == nil || balance.AvailableNanoUsd != 0 || balance.HeldNanoUsd != 0 || balance.BalanceNanoUsd != 0 {
			t.Fatalf("read the unfunded production balance projection: %+v, %v", balance, err)
		}
		requireNoModelCalls := func() {
			t.Helper()
			if err := writer.Flush(ctx); err != nil {
				t.Fatal(err)
			}
			if err := reader.Sync(ctx, vaultId); err != nil {
				t.Fatal(err)
			}
			if _, err := reader.FetchBodies(ctx, vaultId, nil); err != nil {
				t.Fatal(err)
			}
			if entries, _ := reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindModelCall); len(entries) != 0 {
				t.Fatalf("the independent reader opened %d model calls for the refusal", len(entries))
			}
		}
		requireNoModelCalls()

		cli := newUserModelPolicyCli(t, ctx, executable, running)
		cli.confirm(t, ctx, "set the models key?", "models", "set", "--tee-only=on")
		assertUserModelSettings(t, ctx, cli, true, nil)
		output, err := cli.command(ctx, executable, "models", "--json").CombinedOutput()
		listing := &sidecar.InferModelsListing{}
		if err != nil || json.Unmarshal(output, listing) != nil {
			t.Fatalf("read the native signed catalog: %s, %v", output, err)
		}
		const wantRefusal = "the policy pins no TEE transport for the selected provider"
		found := false
		for _, entry := range listing.Entries {
			if entry.Name == userPolicyTee && entry.Kind == sidecar.InferCatalogKindTee && entry.Signed &&
				entry.Label == sidecar.ComputeLabelAp && entry.Unavailable == "" {
				found = true
			}
		}
		if !found || ingress.catalog.Load() == 0 {
			t.Fatalf("the released terminal did not reach the signed private AP listing: %s", output)
		}
		const prompt = "Private stock TEE control should never dispatch this synthetic prompt."
		const promptLabel = "MODEL-4 stock refusal prompt"
		capture := world.T3().Net().Capture()
		capture.Forbid(promptLabel, []byte(prompt))
		direct.serviceLog.Forbid(promptLabel, []byte(prompt))
		output, err = runUserCliWithoutTty(cli.command(ctx, executable, "infer", "--model="+userPolicyTee, prompt))
		if err == nil || !strings.Contains(string(output), string(sidecar.InferErrorTeeUnverified)) || !strings.Contains(string(output), wantRefusal) ||
			strings.Contains(string(output), userTeeAnswer) {
			t.Fatalf("the ordinary native one-shot did not refuse without output: %s, %v", output, err)
		}
		events, err := router.Infer(ctx, teeStockRequest(prompt))
		if events == nil {
			closed := make(chan *sidecar.InferEvent)
			close(closed)
			events = closed
		}
		for event := range events {
			if event.Kind == sidecar.InferEventError {
				err = event.Error
			} else if event.Kind == sidecar.InferEventText || event.Kind == sidecar.InferEventAttestation {
				t.Fatalf("the untouched router answered without evidence: %+v", event)
			}
		}
		var refusal *sidecar.InferError
		if !errors.As(err, &refusal) || refusal.Code != sidecar.InferErrorTeeUnverified || refusal.Message != wantRefusal {
			t.Fatalf("the untouched router did not report the missing transport: %v", err)
		}
		tunnels := ingress.tunnels.Load()
		if tunnels != 0 || ingress.other.Load() != 0 || direct.authorizeCount.Load() != 0 || direct.signer.sign.Load() != 0 ||
			len(direct.provider.Calls()) != 0 {
			t.Fatalf("the refusal asked for %d tunnels and made %d requests to an infer, spending or fallback endpoint", tunnels, ingress.other.Load())
		}
		requireNoModelCalls()
		t.Logf("MODEL-4 stock native refusal: %d actual TLS catalog reads, %d refused tunnels, zero other broker requests, zero model receipts", ingress.catalog.Load(), tunnels)
		// Load the disposable network's standing only for these deliberate
		// controls, so /v1/infer reaches the route check after admission.
		direct.ledger.allowNetwork(running.Identity().NetworkId)
		requireUserModel4BrokerRoutesUnbuilt(t, ctx, direct, client)
		// The ordinary client retries each 503 once. Count the four
		// distinct control calls' eight wire requests, excluded above.
		if made := ingress.other.Load() + ingress.tunnels.Load() - tunnels; made != 8 {
			t.Fatalf("the four post-refusal broker controls made %d non-catalog requests, expected two attempts per route", made)
		}

		after, err := world.client(owner).Balance(ctx)
		if err != nil || after == nil || after.AvailableNanoUsd != 0 || after.HeldNanoUsd != 0 || after.BalanceNanoUsd != 0 ||
			after.Version != balance.Version || after.State != balance.State || after.PromoNanoUsd != balance.PromoNanoUsd ||
			direct.authorizeCount.Load() != 0 || direct.signer.sign.Load() != 0 || len(direct.provider.Calls()) != 0 {
			t.Fatalf("the refusal or authenticated broker controls changed the ledger: %+v, %v", after, err)
		}
		requireNoModelCalls()
		for _, finding := range append(capture.Scan(), direct.serviceLog.Scan()...) {
			if finding.Needle == promptLabel {
				t.Fatalf("the refused prompt appeared as %s in %s", finding.Form, finding.Class)
			}
		}
		t.Log("MODEL-4 stock privacy and accounting controls: refused canary absent from captures, ledger unchanged")
	})
}

// Separately checks the current broker with the device's real token and TLS
// client. These deliberate control requests are after the no-request witness.
func requireUserModel4BrokerRoutesUnbuilt(t testing.TB, ctx context.Context, world *directComputeWorld, client *sidecar.ComputeServiceClient) {
	t.Helper()
	routes := []struct{ name, method, path string }{
		{computeservice.ComputeRouteTunnel, http.MethodGet, "/v1/tunnel"},
		{computeservice.ComputeRouteInferPrepare, http.MethodPost, "/v1/infer/prepare"},
		{computeservice.ComputeRouteInfer, http.MethodPost, "/v1/infer"},
		{computeservice.ComputeRouteCollateral, http.MethodGet, "/v1/collateral/intel/fixture"},
	}
	unbuilt := world.engine.UnbuiltRoutes()
	for _, route := range routes {
		if !slices.Contains(unbuilt, route.name) {
			t.Fatalf("the actual broker no longer reports %s as unbuilt", route.name)
		}
		var err error
		switch route.method {
		case http.MethodGet:
			err = client.Get(ctx, route.path, nil, 0)
		case http.MethodPost:
			err = client.Post(ctx, route.path, nil, nil, 0)
		}
		var refusal *sidecar.ComputeServiceError
		if !errors.As(err, &refusal) || refusal.Status != http.StatusServiceUnavailable || refusal.Code != string(computeservice.ComputeRefusalNotBuilt) {
			t.Fatalf("%s did not return the guarded 503 not_built answer: %v", route.name, err)
		}
		t.Logf("MODEL-4 real broker control: %s -> 503 not_built", route.name)
	}
}

// A real TLS ingress only for the private .localhost compute authority.
// The ordinary compute client trusts its test root through the process root pool.
type userModel4StockIngress struct {
	server                  *httptest.Server
	upstream                http.RoundTripper
	domain                  string
	catalog, tunnels, other atomic.Int64
}

func teeStockRequest(prompt string) *sidecar.InferRequest {
	request := teeWorldRequest(prompt)
	request.Model = userPolicyTee
	return request
}

func newUserModel4StockIngress(t testing.TB) *userModel4StockIngress {
	t.Helper()
	const host = "compute.s12.localhost"
	ingress := &userModel4StockIngress{}
	ingress.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "compute."+ingress.domain {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/v1/catalog" {
			ingress.catalog.Add(1)
		} else if r.Method == http.MethodGet && r.URL.Path == "/v1/tunnel" {
			ingress.tunnels.Add(1)
		} else {
			ingress.other.Add(1)
		}
		request := r.Clone(r.Context())
		request.RequestURI = ""
		request.URL.Scheme, request.URL.Host = "https", r.Host
		reply, err := ingress.upstream.RoundTrip(request)
		if err != nil {
			t.Errorf("forward the private broker endpoint: %v", err)
			http.Error(w, "private broker unreachable", http.StatusBadGateway)
			return
		}
		defer reply.Body.Close()
		for name, values := range reply.Header {
			w.Header()[name] = values
		}
		w.WriteHeader(reply.StatusCode)
		if _, err := io.Copy(w, reply.Body); err != nil {
			t.Errorf("return the private broker response: %v", err)
		}
	}))
	t.Cleanup(ingress.server.Close)
	ingress.domain = "s12.localhost:" + strconv.Itoa(ingress.server.Listener.Addr().(*net.TCPAddr).Port)
	certificate, root := s12SdkCertificate(t, map[string]bool{host: true})
	ingress.server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	t.Setenv("SSL_CERT_FILE", root)
	return ingress
}
