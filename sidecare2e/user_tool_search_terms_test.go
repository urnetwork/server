//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A TOOL-1 companion for the native desktop SDK's human terms action and its effect at the broker. The daemon uses
// the ordinary confirm methods and the enrolled owner's core. No provider dispatch, disclosure or settlement runs.
func TestE2eUserTool1TermsAdmission(t *testing.T) {
	requireLoopbackOnly(t, "TOOL-1 Terms admission")
	qualification := qualifyUserReview(t, "TOOL-1 terms admission", 2)
	closing := newCaseClose(t, "TOOL-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		configureComputeLedgerWorld(settings, "")
		closing.join(settings)
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()

		publish := func(version int64, text string) computemodel.ComputeTermsClauseText {
			clause := computemodel.ComputeTermsClauseText{Clause: computemodel.ComputeTermsClauseWebSearch, Version: version, Text: text}
			t.Cleanup(handler.InstallComputeTermsPublicationForTest(world.settings, clause))
			return clause
		}
		broker := startTool1TermsBroker(ctx, t, world, nil, nil)
		network := world.addNetwork(ctx, "dana-tool-1-terms", 1, nil)
		device := network.Owner()
		core := device.Sidecar()
		identity := core.Identity()
		networkID := identity.NetworkId
		fundTool1Owner(ctx, t, world, broker, device)
		owner := world.client(device)
		initialBalance, err := owner.Balance(ctx)
		if err != nil || initialBalance == nil || initialBalance.AvailableNanoUsd <= 0 || initialBalance.HeldNanoUsd != 0 {
			t.Fatalf("the Owner did not read the funded fixture ledger: %+v, %v", initialBalance, err)
		}

		app, directory, closeApp := openTool1App(ctx, t, core)
		defer closeApp()
		appCompute := app.Compute()

		target := world.origin + "/v1/search/authorize"
		token, err := core.ServiceToken(ctx, world.origin, nil)
		if err != nil {
			t.Fatalf("mint the enrolled Owner's service token: %v", err)
		}
		prove, err := core.DpopSigner()
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte(token))
		authHash := base64.RawURLEncoding.EncodeToString(digest[:])
		client := world.apiClient()
		searches := []sidecar.Id{}
		authorize := func(phase string, wantSigning bool) {
			t.Helper()
			before := broker.signCalls.Load()
			requestID := sidecar.NewId()
			searches = append(searches, requestID)
			opKey, _, err := computeledger.ComputeOpKeyForSearch(world.settings, networkID, requestID, 1, world.clock.Now())
			if err != nil {
				t.Fatal(err)
			}
			payload, err := proto.Marshal(&protocol.ComputeSearchAuthorizeRequest{
				CatalogVersion: 1, RequestId: requestID.Bytes(), Attempt: 1,
				Amount: 10_000, Asset: broker.line.Asset[:], Network: broker.line.Network, Engine: sidecar.WebSearchEngineParallel,
				// An opaque fixture marker. The inert signer does not open it or
				// make a usable authorization in any phase.
				SealedPayee: []byte("private fixture only"),
			})
			if err != nil {
				t.Fatal(err)
			}
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			proof, err := prove(http.MethodPost, target, authHash)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Content-Type", "application/x-protobuf")
			request.Header.Set("Authorization", "Bearer "+token)
			request.Header.Set("DPoP", proof)
			response, err := client.Do(request)
			if err != nil {
				t.Fatalf("%s: send the enrolled device's search admission: %v", phase, err)
			}
			defer response.Body.Close()
			var refusal struct{ Code, Reason string }
			if err := json.NewDecoder(response.Body).Decode(&refusal); err != nil {
				t.Fatalf("%s: want a typed refusal, got HTTP %d: %v", phase, response.StatusCode, err)
			}
			wantStatus, wantCode, wantReason := http.StatusForbidden, computeservice.ComputeRefusalSearchOff, computeservice.ComputeSearchOffReasonClause
			if wantSigning {
				wantStatus, wantCode, wantReason = http.StatusServiceUnavailable, computeservice.ComputeRefusalCapacity, "stopped"
			}
			if response.StatusCode != wantStatus || refusal.Code != string(wantCode) || refusal.Reason != wantReason {
				t.Fatalf("%s: broker said %d %s (%s), want %d %s (%s)", phase, response.StatusCode, refusal.Code, refusal.Reason, wantStatus, wantCode, wantReason)
			}
			op, err := computemodel.ComputeOpGet(world.env, ctx, networkID, opKey)
			if wantSigning {
				if broker.signCalls.Load() != before+1 || err != nil || op == nil || op.State != computemodel.ComputeOpStateVoid || op.Outcome != nil {
					t.Fatalf("%s: signing sentinel was not reached once with its hold then voided: operation %+v, %v", phase, op, err)
				}
			} else if broker.signCalls.Load() != before || op != nil || !errors.Is(err, computemodel.ErrComputeOpNotFound) {
				t.Fatalf("%s: want no signer call and no operation, found operation %+v, %v", phase, op, err)
			}
			t.Logf("%s: %s (%s), signer calls %d", phase, refusal.Code, refusal.Reason, broker.signCalls.Load()-before)
		}

		readTerms := func() *sidecar.ComputeTerms {
			t.Helper()
			body, err := appCompute.Terms()
			if err != nil {
				t.Fatalf("read the Owner's terms through the SDK: %v", err)
			}
			closing.Screens().Showed(userToolLaptop, "terms", body)
			view := &sidecar.ComputeTerms{}
			if err := json.Unmarshal([]byte(body), view); err != nil {
				t.Fatalf("decode the native SDK's terms view: %v", err)
			}
			if !view.MayAccept || view.TermsVersion != computemodel.ComputeTermsVersion {
				t.Fatalf("unexpected terms view for the native Owner: %+v", view)
			}
			return view
		}
		read := func(publication computemodel.ComputeTermsClauseText, receipt *sidecar.ComputeTermsAcceptance) *sidecar.ComputeTerms {
			t.Helper()
			view := readTerms()
			if view.WebSearchClause == nil || view.WebSearchClause.Version != publication.Version || view.WebSearchClause.Text != publication.Text {
				t.Fatalf("read the Owner's published clause %d: %+v", publication.Version, view.WebSearchClause)
			}
			requireUserPay2TermsAcceptance(t, "enrolled Owner", view, receipt, receipt != nil && receipt.Version == publication.Version)
			var wantVersion int64
			if receipt != nil {
				wantVersion = receipt.Version
			}
			projection, err := computemodel.ComputeProjectionSearchClauseRead(world.env, ctx, networkID)
			if err != nil || projection == nil || !projection.Readable || projection.Version != wantVersion {
				t.Fatalf("accepted revision in the broker's projection: %+v, %v, want %d", projection, err, wantVersion)
			}
			return view
		}
		// kept is the receipt the services hold for this version already, nil for none
		accept := func(version int64, kept *sidecar.ComputeTermsAcceptance) *sidecar.ComputeTermsAcceptance {
			t.Helper()
			want := kept
			if want == nil {
				want = &sidecar.ComputeTermsAcceptance{
					Clause: sidecar.ComputeTermsClauseWebSearch, Version: version, MemberId: device.MemberId, AcceptTime: world.clock.Now(),
				}
			}
			if err := appCompute.AcceptTerms(strconv.FormatInt(version, 10)); err != nil {
				t.Fatalf("accept the shown web search clause %d through the SDK: %v", version, err)
			}
			view, err := owner.Terms(ctx)
			if err != nil || view == nil {
				t.Fatalf("verify the accepted web search clause %d through a separate API read: %v", version, err)
			}
			requireUserPay2TermsAcceptance(t, "enrolled Owner's acceptance", view, want, true)
			return want
		}
		refuse := func(version int64, code string) {
			t.Helper()
			err := appCompute.AcceptTerms(strconv.FormatInt(version, 10))
			if err == nil || err.Error() != "compute refused: "+code {
				t.Fatalf("the SDK should name refusal %s for clause version %d: %v", code, version, err)
			}
			closing.Screens().Showed(userToolLaptop, "a refused acceptance", err.Error())
		}

		// whatever text this build carries, the API starts with none
		t.Cleanup(handler.InstallNoComputeTermsPublicationForTest(world.settings))
		unpublished := readTerms()
		if unpublished.WebSearchClause != nil {
			t.Fatal("the API published a web search clause before the synthetic fixture installed one")
		}
		requireUserPay2TermsAcceptance(t, "enrolled Owner before fixture publication", unpublished, nil, false)
		refuse(1, sidecar.ComputeRefusalTermsUnpublished)
		first := publish(1, "First synthetic web search clause.\nThe Owner reads its entire text.")
		shown := read(first, nil).WebSearchClause.Version
		authorize("before any acceptance", false)
		second := publish(2, "Revised before the Owner answers.")
		refuse(shown, sidecar.ComputeRefusalTermsChanged)
		shown = read(second, nil).WebSearchClause.Version
		authorize("after the refused stale first acceptance", false)

		// Under chaos the services keep the acceptance and she hears nothing. The one she gives next adds no receipt: the
		// first stands, with its own time.
		var kept *sidecar.ComputeTermsAcceptance
		tries := func() error {
			err := appCompute.AcceptTerms(strconv.FormatInt(shown, 10))
			if err != nil {
				closing.Screens().Showed(userToolLaptop, "a refused acceptance", err.Error())
			}
			return err
		}
		qualification.losesAcceptance(t, world.World, false, tries, func() {
			kept = &sidecar.ComputeTermsAcceptance{
				Clause: sidecar.ComputeTermsClauseWebSearch, Version: shown, MemberId: device.MemberId, AcceptTime: world.clock.Now(),
			}
			read(second, kept)
			world.clock.Advance(time.Second)
		})
		receipt := accept(shown, kept)
		read(second, receipt)
		authorize("after acceptance of the shown revision", true)
		third := publish(3, "Revised after the Owner has an acceptance receipt.")
		read(third, receipt)
		refuse(receipt.Version, sidecar.ComputeRefusalTermsChanged)
		// An earlier legitimate acceptance remains sufficient for admission.
		// A stale submission does not create, upgrade or erase that receipt.
		shown = read(third, receipt).WebSearchClause.Version
		authorize("under the retained accepted revision", true)
		// or they turn the new one away, and the one before it still stands
		qualification.losesAcceptance(t, world.World, true, tries, func() { read(third, receipt) })
		world.clock.Advance(time.Second)
		read(third, accept(shown, nil))
		authorize("after acceptance of the new revision", true)

		balance, err := owner.Balance(ctx)
		if err != nil || balance == nil || balance.BalanceNanoUsd != initialBalance.BalanceNanoUsd ||
			balance.AvailableNanoUsd != initialBalance.AvailableNanoUsd || balance.HeldNanoUsd != 0 {
			t.Fatalf("the private admission fixture must not debit or leave credit reserved: %+v, %v", balance, err)
		}
		if broker.providerCalls.Load() != 0 {
			t.Fatal("the broker attempted a provider call")
		}
		t.Log("native SDK Owner receipts verified, no usable authorization or provider dispatch, no balance debit")

		// The clause is URnetwork's own text and the one device types nothing, so what must stay home is where its app
		// and its daemon meet.
		closing.Plant(world.T3().Net().Capture(), "a path on the device", directory)
		closing.settings.Privacy.UnshownKindReasons["a path on the device"] = "no view of the app names its daemon's socket"
		closing.Screens().Says(userToolLaptop, "terms", first.Text[:len("First synthetic web search clause.")], "Revised after the Owner has an acceptance receipt.")
		closing.Screens().Says(userToolLaptop, "a refused acceptance", sidecar.ComputeRefusalTermsUnpublished, sidecar.ComputeRefusalTermsChanged)
		name := network.Name
		ledger := closing.Ledgers().Add("compute", "nanodollars", func(ctx context.Context) (*sidecartest.CaseLedgerState, error) {
			return userToolComputeState(ctx, owner, name, 25*computeLedgerCredit)
		})
		for _, search := range searches {
			ledger.MovesNothing(userToolChargeCause(sidecar.ComputeChargeKindWebSearch, search), name)
		}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: device.Follower().Client(), draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			deviceNames: map[sidecar.Id]string{identity.SidecarId: userToolLaptop},
			unwritten:   "the Owner's one device accepts a clause, which the compute ledger keeps and no signed log",
		})
		qualification.finish(t)
		closing.finish(ctx, t)
	})
}

// The native desktop SDK over an already enrolled device's core, through a real daemon's control socket. The app holds no
// credential, and its consent calls use the real terms methods. With it their directory, and the func that ends the
// app, the daemon and the directory.
func openTool1App(ctx context.Context, t testing.TB, core *sidecar.Sidecar) (*sdk.Sidecar, string, func()) {
	t.Helper()
	identity := core.Identity()
	closes := []func(){}
	closeAll := func() {
		for _, end := range slices.Backward(closes) {
			end()
		}
	}
	ready := false
	defer func() {
		if !ready {
			closeAll()
		}
	}()
	directory, err := os.MkdirTemp("", "tool1-terms-sdk-")
	if err != nil {
		t.Fatal(err)
	}
	closes = append(closes, func() {
		if err := os.RemoveAll(directory); err != nil {
			t.Errorf("remove the private SDK control directory: %v", err)
		}
	})
	appSettings := sdk.DefaultSidecarSettings()
	appSettings.DaemonSocketDir = directory
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: appSettings.Instance, StateDirectory: directory, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, sidecar.DaemonAppGroupSocketName(appSettings.Instance)),
		Local:      sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	daemonDone := make(chan error, 1)
	go func() { daemonDone <- daemon.Run() }()
	closes = append(closes, func() {
		daemon.Close()
		if err := <-daemonDone; err != nil {
			t.Errorf("stop the terms control daemon: %v", err)
		}
	})
	if err := daemon.AddSidecar(identity.NetworkId, core); err != nil {
		t.Fatal(err)
	}
	methods := append(sidecar.DaemonComputeTermsMethods(nil), sidecar.DaemonEventsMethod(daemon.Events()), &sidecar.DaemonMethod{
		Name: "status",
		Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
			status := core.Status()
			return map[string]any{"networks": []map[string]any{{
				"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId,
				"state": status.State, "reason": status.Reason, "generation": status.Generation,
			}}}, nil
		},
	})
	for _, method := range methods {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	app, err := sdk.NewSidecarRemote(nil, appSettings)
	if err != nil {
		t.Fatal(err)
	}
	closes = append(closes, func() {
		closeCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		if err := app.CloseAndWait(closeCtx); err != nil {
			t.Errorf("stop the native terms SDK: %v", err)
		}
	})
	userRecoveryWait(ctx, t, "the native SDK's enrolled Owner", func() (bool, error) {
		id := app.GetSidecarId()
		return id != nil && id.String() == identity.SidecarId.String(), nil
	})
	ready = true
	return app, directory, closeAll
}

// Waits until the broker knows the device's network and its standing, then gives the network a fixture-only paid lot, so
// that a balance can't hide a missing clause, and warms its projection: nothing goes to a store or a payment network.
func fundTool1Owner(ctx context.Context, t testing.TB, world *computeLedgerWorld, broker *tool1TermsBroker, device *sidecart3.T3Device) {
	t.Helper()
	networkID := device.Sidecar().Identity().NetworkId
	userRecoveryWait(ctx, t, "compute broker's verified caller and standing", func() (bool, error) {
		broker.cache.Changed(networkID)
		snapshot, state := broker.cache.State(networkID)
		standing, loaded := broker.abuse.Standing(connect.Id(networkID))
		return state == sidecar.AclGateLoaded && snapshot != nil && snapshot.Pin.GetVersion() >= device.Follower().Client().Pin().GetVersion() &&
			loaded && standing.Known() && standing != sidecar.AbuseStandingSuspended, nil
	})
	world.paidLot(ctx, networkID, 25*computeLedgerCredit)
	// Purchases update a projection only if it already exists. Warm a
	// new network through the normal rebuild before checking its flag.
	if _, err := computeledger.ComputeRebuild(world.env, ctx, world.settings, networkID, world.inferenceBudgets); err != nil {
		t.Fatalf("warm the Owner's ledger projection: %v", err)
	}
}

// Runs the ordinary Compute engine and real auth, ACL, API, catalog and ledger.
// The region and policy are synthetic. The signer is a spy that refuses each request, unless the case gives it a sign.
type tool1TermsBroker struct {
	line          *sidecar.WebSearchPolicyLine
	cache         *sidecar.AclGateCache
	abuse         *model.NetworkAbuseGate
	signCalls     atomic.Int64
	providerCalls atomic.Int64
	// signs an admitted search as the case asks; nil refuses each, stopped
	sign func(*protocol.SearchSignRequest) (*protocol.SearchSignResponse, error)
	// every request that reached the broker, whole
	privacy *sidecartest.PrivacyCapture
}

// line nil takes a fixture's own, whose chain and addresses exist nowhere.
func startTool1TermsBroker(ctx context.Context, t testing.TB, world *computeLedgerWorld, line *sidecar.WebSearchPolicyLine,
	sign func(*protocol.SearchSignRequest) (*protocol.SearchSignResponse, error)) *tool1TermsBroker {
	t.Helper()
	seed := sha256.Sum256([]byte("search terms policy fixture public key"))
	fixtureKey, err := hpke.MLKEM768X25519().DeriveKeyPair(seed[:])
	if err != nil {
		t.Fatal(err)
	}
	if line == nil {
		line = &sidecar.WebSearchPolicyLine{
			Network: "eip155:84532", ChainId: 84532,
			Asset: sidecar.WebSearchAddress{1}, Payer: sidecar.WebSearchAddress{2}, AssetName: "Fixture USDC", AssetVersion: "2",
			SignerKey: fixtureKey.PublicKey(),
			Engines:   []*sidecar.WebSearchPolicyEngine{{Engine: sidecar.WebSearchEngineParallel, Host: "search-terms.example", CeilingAmount: 10_000}},
		}
	}
	broker := &tool1TermsBroker{line: line, sign: sign, privacy: sidecartest.NewPrivacyCapture()}
	search, err := sidecar.WebSearchPolicyLineJson(broker.line)
	if err != nil {
		t.Fatal(err)
	}
	section, err := proto.Marshal(&protocol.WebSearchCatalogSection{Entries: []*protocol.WebSearchCatalogEntry{{
		Engine: sidecar.WebSearchEngineParallel, Mode: sidecar.WebSearchModeFast, NanoUsdPerSearch: 12_000_000,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	settings := computeservice.DefaultComputeEngineSettings()
	settings.Search.ReportPollInterval = 0
	now := world.clock.Now()
	// the engine's own gate passed, without which the broker answers search_off with the reason engine
	if err := db.Db(ctx, func(conn operator.DbConn) error {
		_, err := conn.Exec(ctx, `
			INSERT INTO compute_provider (provider, slug, kind, status, status_time, history) VALUES ($1, 'parallel', $2, $3, $4, '[]')
			ON CONFLICT (provider) DO UPDATE SET status = EXCLUDED.status, status_time = EXCLUDED.status_time
		`, int16(computeservice.ComputeProviderCodeParallel), int16(computeservice.ComputeProviderKindSearch), int16(computeservice.ComputeProviderStatusGated), now.UTC())
		return err
	}, operator.DbReadWrite); err != nil {
		t.Fatalf("open the fixture's search engine: %v", err)
	}
	err = computeservice.NewComputeCatalogStore(db, settings.Broker).Publish(ctx, &computeservice.ComputeCatalogVersion{
		Version: 1, PublishedTime: now, ExposureTime: now,
		Answer: &protocol.InferCatalogAnswer{Version: 1, PublishedMs: now.UnixMilli(), Sections: []*protocol.InferCatalogSection{{
			Name: computeservice.ComputeSearchCatalogSectionName, Body: section,
		}}},
	})
	if err != nil {
		t.Fatalf("publish fixture search catalog: %v", err)
	}
	proxy, err := netip.ParseAddrPort(world.t3.Api().Settings().RemoteAddr)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	world.brokerRunsOn(world.clock)
	world.Block(worldBlockComputeLedger).run = func(hostCtx context.Context, listeners *worldBlockListeners) error {
		defer listeners.close()
		cache, closeCache, err := world.t3.AddGate(worldBlockComputeLedger)
		if err != nil {
			return err
		}
		defer closeCache()
		abuse := model.NewAbuseGate(hostCtx, nil, nil)
		defer abuse.Close()
		host := sidecarhost.NewServiceHost(hostCtx, &sidecarhost.ServiceHostOptions{
			Blobs: world.clusters(), Clock: world.clock, ServiceTokens: world.t3.ServiceTokens(), Abuse: abuse,
		})
		policy := &sidecar.ComputePolicy{Search: search}
		engine, err := computeservice.NewComputeEngine(hostCtx, host, settings, &computeservice.ComputeEngineDeps{
			AuthState: computeservice.NewComputeAuthState(cache, world.revocations(), sidecar.RealClock{}),
			Env:       world.env, RegionLookup: directFixtureRegion{address: proxy.Addr()},
			Policy: func() *sidecar.ComputePolicy { return policy },
			// The test stack's Redis is disposable with snapshots and AOF off.
			AdmissionsRedis: host.Redis,
			AdmissionsPersistence: func(context.Context) (*computeservice.ComputeRedisPersistence, error) {
				return &computeservice.ComputeRedisPersistence{}, nil
			},
			SearchSigner:       broker,
			ProviderHttpClient: &http.Client{Transport: broker},
		})
		if err != nil {
			return err
		}
		defer engine.Close()
		mux := http.NewServeMux()
		mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status":"ok"}`)
		})
		mux.Handle("/", broker.privacy.WrapHandler("compute", engine.Handler()))
		server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		stop := context.AfterFunc(hostCtx, func() { server.Close() })
		defer stop()
		broker.cache, broker.abuse = cache, abuse
		close(ready)
		if err := server.Serve(listeners.status); !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
	if err := world.Start(worldBlockComputeLedger); err != nil {
		t.Fatalf("start the private Terms admission broker: %v", err)
	}
	select {
	case <-ready:
		return broker
	case <-ctx.Done():
		t.Fatalf("wait for the private Terms admission broker: %v", ctx.Err())
		return nil
	}
}

func (self *tool1TermsBroker) Sign(_ context.Context, request *protocol.SearchSignRequest) (*protocol.SearchSignResponse, error) {
	self.signCalls.Add(1)
	if self.sign != nil {
		return self.sign(request)
	}
	return &protocol.SearchSignResponse{Refusal: protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_STOPPED}, nil
}

func (self *tool1TermsBroker) Reports(context.Context) (*protocol.SearchSignerReports, error) {
	return nil, errors.New("the Terms fixture does not settle searches")
}

func (self *tool1TermsBroker) Answer(context.Context, *protocol.SearchSignerAnswers) error {
	return errors.New("the Terms fixture does not settle searches")
}

func (self *tool1TermsBroker) Day(context.Context, *protocol.SearchSignerDayRequest) (*protocol.SearchSignerDay, error) {
	return nil, errors.New("the Terms fixture does not settle searches")
}

func (self *tool1TermsBroker) RoundTrip(*http.Request) (*http.Response, error) {
	self.providerCalls.Add(1)
	return nil, errors.New("the Terms fixture has no provider")
}
