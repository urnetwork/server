//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_ledger_diagnostics && sidecar_search_payment_diagnostics

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/computehost"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// CTEST-M13-06's public broker authorization boundary. The unpaid offer
// comes from a private FakeParallel. The fixture then sends the authorization
// request through the normal compute host with an enrolled device's token and
// DPoP proof. The test transport supplies the world proxy, and the test ends
// before a payment is submitted.
func TestE2eSearchAuthorizationThroughComputeHost(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 2*time.Minute)
		defer cancel()
		cache, abuse := startSearchAuthorizationComputeHost(ctx, t, world)
		device := world.addNetwork(ctx, "search-authorizer", 1, world.configureDevice).Owner()
		identity := device.Sidecar().Identity()
		awaitSearchAuthorizationCaller(ctx, t, cache, abuse, identity.NetworkId, device.Follower().Client().Pin().GetVersion())

		base, err := computetest.NewFakeBase(&computetest.FakeBaseArgs{Clock: world.clock, Seed: t.Name()})
		if err != nil {
			t.Fatal(err)
		}
		defer base.Close()
		parallel, err := computetest.NewFakeParallel(&computetest.FakeParallelArgs{Base: base, Clock: world.clock, Seed: t.Name()})
		if err != nil {
			t.Fatal(err)
		}
		defer parallel.Close()
		offer := searchAuthorizationOffer(ctx, t, parallel)
		amount, err := strconv.ParseUint(offer.Amount, 10, 64)
		if err != nil || amount == 0 {
			t.Fatalf("read fixture offer amount: %v", err)
		}
		asset, err := sidecar.ParseWebSearchAddress(offer.Asset)
		if err != nil || asset != sidecar.WebSearchAddress(base.Usdc()) || offer.Network != base.Network() {
			t.Fatalf("fixture offer does not name its chain and asset: %v", err)
		}
		payee, err := sidecar.ParseWebSearchAddress(offer.PayTo)
		if err != nil {
			t.Fatal(err)
		}
		// The route diagnostic has fixture signer and payer keys. A complete
		// signing composition needs matching signer and policy configuration.
		keySeed := sha256.Sum256([]byte(t.Name() + " fixture signer"))
		signer, err := hpke.MLKEM768X25519().DeriveKeyPair(keySeed[:])
		if err != nil {
			t.Fatal(err)
		}
		nonce := sha256.Sum256([]byte(t.Name() + " fixture nonce"))
		payer := sidecar.WebSearchAddress(computetest.NewFakeEvmKey(t.Name(), "fixture payer").Address())
		settings := sidecar.DefaultWebSearchSettings()
		sealed, answerKey, err := sidecar.WebSearchSealPayee(signer.PublicKey(), &protocol.SearchPayee{
			PayTo: payee[:], Nonce: nonce[:],
		}, &sidecar.WebSearchSealBinding{Engine: sidecar.WebSearchEngineParallel, Amount: amount, Asset: asset, Network: offer.Network}, settings)
		if err != nil {
			t.Fatal(err)
		}

		deviceClient := device.Sidecar()
		requestId := sidecar.NewId()
		body, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.ComputeSearchAuthorizeRequest{
			CatalogVersion: 1, RequestId: requestId.Bytes(), Attempt: 1, SealedPayee: sealed,
			Amount: amount, Asset: asset[:], Network: offer.Network, Engine: sidecar.WebSearchEngineParallel,
		})
		if err != nil {
			t.Fatal(err)
		}
		target := world.origin + "/v1/search/authorize"
		post := func(token, proof string) (int, []byte) {
			t.Helper()
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Content-Type", "application/x-protobuf")
			if token != "" {
				request.Header.Set("Authorization", "Bearer "+token)
				request.Header.Set("DPoP", proof)
			}
			response, err := world.apiClient().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			const cap = 64 << 10
			answer, err := io.ReadAll(io.LimitReader(response.Body, cap+1))
			if err != nil || cap < len(answer) {
				t.Fatalf("read compute response: %d bytes, %v", len(answer), err)
			}
			return response.StatusCode, answer
		}
		if status, _ := post("", ""); status != http.StatusUnauthorized {
			t.Fatalf("unauthenticated search authorization status %d, want 401", status)
		}
		token, err := deviceClient.ServiceToken(ctx, world.origin, nil)
		if err != nil {
			t.Fatal(err)
		}
		prove, err := deviceClient.DpopSigner()
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte(token))
		proof, err := prove(http.MethodPost, target, base64.RawURLEncoding.EncodeToString(digest[:]))
		if err != nil {
			t.Fatal(err)
		}

		status, answer := post(token, proof)
		if status != http.StatusOK {
			var refusal struct{ Code, Reason string }
			if err := json.Unmarshal(answer, &refusal); err != nil {
				t.Fatalf("enrolled search authorization returned HTTP %d and no typed refusal", status)
			}
			t.Fatalf("enrolled search authorization returned HTTP %d, code=%q reason=%q, want a sealed authorization",
				status, refusal.Code, refusal.Reason)
		}
		reply := &protocol.ComputeSearchAuthorizeResponse{}
		if err := proto.Unmarshal(answer, reply); err != nil || len(reply.GetSealedAuthorization()) == 0 {
			t.Fatalf("read the broker's sealed authorization: %v", err)
		}
		authorization, err := sidecar.WebSearchOpenAuthorization(answerKey, reply.GetSealedAuthorization())
		if err != nil {
			t.Fatalf("open the broker's authorization: %v", err)
		}
		if authorization.GetValue() != amount || !bytes.Equal(authorization.GetTo(), payee[:]) ||
			!bytes.Equal(authorization.GetFrom(), payer[:]) || !bytes.Equal(authorization.GetNonce(), nonce[:]) {
			t.Fatal("the opened authorization did not match the offered payment")
		}
		minuteS, ok := sidecar.WebSearchWindowMinute(settings, authorization.GetValidAfterS(), authorization.GetValidBeforeS())
		minute, now := time.Unix(minuteS, 0), time.Now()
		if !ok || minute.Before(now.Add(-settings.WindowSkew)) || now.Add(settings.WindowSkew).Before(minute) ||
			!now.Before(time.Unix(authorization.GetValidBeforeS(), 0)) {
			t.Fatal("the opened authorization is outside the current window")
		}
		transfer, err := sidecar.WebSearchTransferDigest(&sidecar.WebSearchEip712Domain{
			Name: computetest.FakeBaseUsdcName, Version: computetest.FakeBaseUsdcVersion,
			ChainId: base.ChainId(), VerifyingContract: asset,
		}, authorization)
		if err != nil {
			t.Fatal(err)
		}
		recovered, err := sidecar.WebSearchRecoverSigner(transfer, authorization.GetSignature())
		if err != nil || recovered != payer {
			t.Fatalf("the opened authorization did not recover to the fixture payer: %v", err)
		}
	})
}

// Gives the stock host the fixture proxy's region while retaining the actual
// authorization cache and PostgreSQL-backed abuse standing.
func startSearchAuthorizationComputeHost(ctx context.Context, t testing.TB, world *computeWorld) (*sidecar.AclGateCache, *model.NetworkAbuseGate) {
	t.Helper()
	proxyAddr, err := netip.ParseAddrPort(world.t3.Api().Settings().RemoteAddr)
	if err != nil {
		t.Fatalf("parse the fixture proxy's address: %v", err)
	}
	if err := world.Stop(worldBlockCompute); err != nil {
		t.Fatal(err)
	}
	abuse := model.NewAbuseGate(ctx, nil, nil)
	world.closes = append(world.closes, abuse.Close)
	gates := make(chan *sidecar.AclGateCache, 1)
	world.Block(worldBlockCompute).run = func(hostCtx context.Context, listeners *worldBlockListeners) error {
		defer listeners.close()
		cache, closeCache, err := world.t3.AddGate(worldBlockCompute)
		if err != nil {
			return err
		}
		defer closeCache()
		gates <- cache
		return computehost.RunHost(hostCtx, nil, &computehost.HostDeps{
			AuthState: computeservice.NewComputeAuthState(cache, world.revocations(), sidecar.RealClock{}),
			Clusters:  world.clusters(), Env: world.env, Abuse: abuse,
			RegionLookup: searchAuthorizationFixtureRegion{addr: proxyAddr.Addr()},
			SecretFile: func(name string) ([]byte, error) {
				return nil, fmt.Errorf("search authorization fixture supplies no %s", name)
			},
			ServiceTokens: world.t3.ServiceTokens(), StatusListener: listeners.status, WarpStatus: &router.WarpStatusState{},
		}, 0)
	}
	if err := world.Start(worldBlockCompute); err != nil {
		t.Fatal(err)
	}
	select {
	case cache := <-gates:
		return cache, abuse
	case <-ctx.Done():
		t.Fatalf("the compute authorization cache did not start: %v", ctx.Err())
		return nil, nil
	}
}

type searchAuthorizationFixtureRegion struct {
	addr netip.Addr
}

func (self searchAuthorizationFixtureRegion) Region(addr netip.Addr) (*computeservice.ComputeRegion, error) {
	if addr != self.addr {
		return nil, fmt.Errorf("unknown fixture proxy address")
	}
	return &computeservice.ComputeRegion{CountryCode: "us"}, nil
}

func awaitSearchAuthorizationCaller(ctx context.Context, t testing.TB, cache *sidecar.AclGateCache, abuse *model.NetworkAbuseGate, networkId sidecar.Id, version uint64) {
	t.Helper()
	cache.Changed(networkId)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		snapshot, status := cache.State(networkId)
		standing, loaded := abuse.Standing(connect.Id(networkId))
		if status == sidecar.AclGateLoaded && snapshot != nil && version <= snapshot.Pin.GetVersion() && loaded &&
			standing.Known() && standing != sidecar.AbuseStandingSuspended {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the broker did not load caller authorization and standing: %v, version %d, standing %q, %v",
				status, snapshotVersion(snapshot), standing, ctx.Err())
		case <-tick.C:
		}
	}
}

func searchAuthorizationOffer(ctx context.Context, t testing.TB, parallel *computetest.FakeParallel) *computetest.FakeParallelOffer {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"objective":      "Locate the public observatory",
		"search_queries": []string{"synthetic observatory"},
		"mode":           "fast",
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, parallel.SearchUrl(), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := parallel.HttpClient().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	offer, err := computetest.FakeParallelReadChallenge(response.Header.Get("PAYMENT-REQUIRED"))
	requests := parallel.Requests()
	if response.StatusCode != http.StatusPaymentRequired || err != nil || offer == nil ||
		len(requests) != 1 || requests[0].Offer == nil || requests[0].Offer.PayTo != offer.PayTo || requests[0].Payment != nil {
		t.Fatalf("the fixture did not produce one unpaid offer: status=%d requests=%d challenge=%v", response.StatusCode, len(requests), err)
	}
	return offer
}
