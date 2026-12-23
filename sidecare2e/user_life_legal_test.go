//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The staff route uses synthetic credentials over the real ledger and hold
// object store. The expiry pass offers its sweep to a fixture task queue.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	life3AfterProduction   = "after-authorized-production"
	life3AfterHeldDeletion = "after-held-account-deletion"
	life3AfterHoldExpiry   = "after-hold-expiry"
	userLife3StaffPath     = "/abuse/action"
)

type userLife3Qualification struct {
	seed       string
	checkpoint string
	chaos      bool
	verified   bool
	completed  bool
	faults     int
}

func readUserLife3Qualification(t *testing.T) *userLife3Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("LIFE-3 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]string{life3AfterProduction, life3AfterHeldDeletion, life3AfterHoldExpiry}
	return &userLife3Qualification{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

func (self *userLife3Qualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	if !self.completed || !self.verified || self.faults != wantFaults {
		t.Fatalf("LIFE-3 completed=%t and verified receipt=%t with %d staff outages, want %d",
			self.completed, self.verified, self.faults, wantFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"LIFE-3","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.faults)
}

func startUserLife3StaffEndpoint(t testing.TB, ctx context.Context, address string, handler http.Handler) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		t.Fatalf("bind the private LIFE-3 staff route: %v", err)
	}
	endpoint := &httptest.Server{Listener: listener, Config: &http.Server{
		Handler:           handler,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
	}}
	endpoint.Start()
	return endpoint
}

// Exercises the hosted account path: authorized hold and disclosure, account
// removal under the hold, and actual deletion at expiry. On store the same
// requests meet a Community network, whose store URnetwork never held.
func TestE2eUserLife3(t *testing.T) {
	if os.Getenv("SIDECAR_E2E_VARIANT") == userVariantStore {
		runUserLife3Store(t, newUserVariantRun(t, "LIFE-3", userVariantStore))
		return
	}
	if !server.SidecarMg0Linked() || !server.SidecarMg5Linked() {
		t.Skip("requires the pending identity and legal tables")
	}
	requireLoopbackOnly(t, "the LIFE-3 fixture")
	qualification := readUserLife3Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	closing := newLife3Close(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		// Community's rules as production has them, under which only a network on a compute plan or a Team is hosted
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true})()
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 2*time.Minute)
		defer cancel()
		host := world.T3().Host()
		cluster, err := host.Blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		store := model.NewAbuseHoldStore(cluster)
		defer model.InstallAbuseHoldStore(store)()
		model.SetAbuseHoldSoftStateSource(model.NewAbuseHoldSoftStateSource(host, nil))
		defer model.SetAbuseHoldSoftStateSource(nil)
		defer server.Testing_PushAbuseConfig("holds_enabled: true\n")()
		clock := sidecartest.NewFakeClock(server.NowUtc().Truncate(time.Millisecond))
		defer controller.Testing_SetLegalHoldNow(clock.Now)()
		// Keep the real scheduler request but avoid starting an unrelated
		// worker. The pass still performs the SQL and object deletions.
		tasks := sidecartest.NewFakeTasks(clock, sidecartest.NewFakeBlobs(clock, nil, nil, nil).Faults(), nil)

		networkId, otherId, userId, deviceId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		networkName := "legal-fixture-" + networkId.String()[24:]
		userAuth := model.Testing_CreateNetwork(ctx, networkId, networkName, userId)
		if err := sidecart3.GrantComputePlan(ctx, networkId, 30*24*time.Hour); err != nil {
			t.Fatalf("put the subject's network on a compute plan: %v", err)
		}
		otherAuth := model.Testing_CreateNetwork(ctx, otherId, "legal-decoy-"+otherId.String()[24:], server.NewId())
		capture := sidecartest.NewPrivacyCapture()
		password := capture.Canary("stored password hash")
		publicKey := capture.Canary("stored identity public key")
		clientKey := capture.Canary("stored binding public key")
		signatures := capture.Canary("stored binding signatures")
		clientId := server.NewId()
		// within the plan, which begins a minute before its grant: a device enrolled before it keeps the network's store at home
		earlyBindingTime := clock.Now().Add(-time.Second)
		otherDeviceId, otherClientId := server.NewId(), server.NewId()
		otherKey := capture.Canary("out-of-scope binding public key")
		otherSignatures := capture.Canary("out-of-scope binding signatures")
		capture.Forbid("out-of-scope binding sidecar", []byte(otherDeviceId.String()))
		capture.Forbid("out-of-scope binding client", []byte(otherClientId.String()))
		ssoToken := capture.CanaryText("stored SSO credential")
		ssoIdentifier := "fixture-sso-" + userAuth
		capture.Forbid("unrelated account", []byte(otherAuth))
		capture.Forbid("unrelated network", []byte(otherId.String()))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET password_hash = $2 WHERE user_id = $1`, userId, password))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user_auth_password SET password_hash = $2 WHERE user_id = $1`, userId, password))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_user_auth_sso (user_id, auth_type, auth_jwt, user_auth)
				VALUES ($1, 'google', $2, $3)`, userId, ssoToken, ssoIdentifier))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
				VALUES ($1, $2, $3, 'ed25519', 'active', $7), ($4, $5, $6, 'ed25519', 'active', $7)`,
				deviceId, networkId, publicKey, otherDeviceId, otherId, otherKey, earlyBindingTime))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO sidecar_identity_binding (sidecar_id, generation, client_id, client_public_key, signatures, create_time)
				VALUES ($1, 1, $2, $3, $4, $9), ($5, 1, $6, $7, $8, $9)`,
				deviceId, clientId, clientKey, signatures, otherDeviceId, otherClientId, otherKey, otherSignatures, earlyBindingTime))
		})
		var earlyBindingTimeText string
		server.Db(ctx, func(conn server.PgConn) {
			var seeded bool
			server.Raise(conn.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM network_user u
					JOIN network_user_auth_password p USING (user_id)
					JOIN network_user_auth_sso s USING (user_id)
					CROSS JOIN sidecar_identity i
					JOIN sidecar_identity_binding b USING (sidecar_id)
					WHERE u.user_id = $1 AND u.password_hash = $2 AND p.password_hash = $2
					  AND s.auth_jwt = $3 AND i.sidecar_id = $4 AND i.identity_public_key = $5
					  AND b.client_id = $6 AND b.client_public_key = $7 AND b.signatures = $8 AND b.create_time = $9
				)
			`, userId, password, ssoToken, deviceId, publicKey, clientId, clientKey, signatures, earlyBindingTime).Scan(&seeded))
			if !seeded {
				t.Fatal("the protected canaries were not persisted for the scoped production")
			}
			server.Raise(conn.QueryRow(ctx, `
				SELECT create_time::text FROM sidecar_identity_binding WHERE sidecar_id = $1 AND generation = 1
			`, deviceId).Scan(&earlyBindingTimeText))
		})

		legalId, engineerId := server.NewId(), server.NewId()
		legalToken, engineerToken := capture.CanaryText("legal bearer"), capture.CanaryText("engineering bearer")
		expiry := clock.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		legalDigest, engineerDigest := sha256.Sum256([]byte(legalToken)), sha256.Sum256([]byte(engineerToken))
		staffFile := fmt.Sprintf("staff:\n  - reviewer_id: %s\n    sha256: %x\n    roles: [legal, engineering]\n    expires: %s\n  - reviewer_id: %s\n    sha256: %x\n    roles: [engineering]\n    expires: %s\n",
			legalId, legalDigest, expiry, engineerId, engineerDigest, expiry)
		routeNow := clock.Now
		var readerToken string
		if qualification != nil {
			// Advance only the hold deadline. Staff credentials still use the route's normal clock.
			routeNow = server.NowUtc
			readerToken = capture.CanaryText("independent legal receipt bearer")
			readerDigest := sha256.Sum256([]byte(readerToken))
			staffFile += fmt.Sprintf("  - reviewer_id: %s\n    sha256: %x\n    roles: [legal]\n    expires: %s\n",
				server.NewId(), readerDigest, expiry)
		}
		lifePlantStaff(world, legalToken, engineerToken)
		verifier, err := controller.NewAbuseStaffVerifier([]byte(staffFile))
		if err != nil {
			t.Fatal(err)
		}
		route := handlers.NewAbuseActionHandlers(&handlers.AbuseActionHandlersDeps{
			LoadVerifier: func() (*controller.AbuseStaffVerifier, error) { return verifier, nil }, Now: routeNow,
		})
		var endpoint *httptest.Server
		var endpointUrl string
		var staffClient *http.Client
		if qualification != nil {
			staffRouter := router.NewRouter(ctx, []*router.Route{router.NewRoute(http.MethodPost, userLife3StaffPath, route.Action)})
			endpoint = startUserLife3StaffEndpoint(t, ctx, "127.0.0.1:0", staffRouter)
			defer func() { endpoint.Close() }()
			endpointUrl = endpoint.URL + userLife3StaffPath
			staffClient = &http.Client{
				Timeout:       15 * time.Second,
				Transport:     &http.Transport{DisableKeepAlives: true},
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}
			defer staffClient.CloseIdleConnections()
		}
		request := func(token string, body map[string]any) (*http.Response, error) {
			payload, err := json.Marshal(body)
			if err != nil {
				return nil, err
			}
			if endpoint == nil {
				request := httptest.NewRequestWithContext(ctx, http.MethodPost, userLife3StaffPath, bytes.NewReader(payload))
				request.Header.Set("Authorization", "Bearer "+token)
				answer := httptest.NewRecorder()
				route.Action(answer, request)
				return answer.Result(), nil
			}
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointUrl, bytes.NewReader(payload))
			if err != nil {
				return nil, err
			}
			request.Header.Set("Authorization", "Bearer "+token)
			return staffClient.Do(request)
		}
		call := func(token string, body map[string]any, want int, result any) []byte {
			t.Helper()
			answer, err := request(token, body)
			if err != nil {
				t.Fatalf("staff action %s did not answer: %v", body["kind"], err)
			}
			defer answer.Body.Close()
			if answer.StatusCode != want {
				t.Fatalf("staff action %s returned %d, want %d", body["kind"], answer.StatusCode, want)
			}
			if want != http.StatusOK {
				return nil
			}
			if answer.Header.Get("Cache-Control") != "no-store" {
				t.Fatal("the staff response is cacheable")
			}
			bodyBytes, err := io.ReadAll(answer.Body)
			if err != nil {
				t.Fatal(err)
			}
			capture.Add(sidecartest.PrivacyClassObject, "staff response", bytes.Clone(bodyBytes))
			if result != nil {
				if err := json.Unmarshal(bodyBytes, result); err != nil {
					t.Fatal(err)
				}
			}
			return bodyBytes
		}
		requestId := server.NewId()
		fileRequest := map[string]any{"kind": "file_legal_request", "request_id": requestId,
			"instrument": model.LegalInstrumentCourtOrder, "country": "US", "network_ids": []server.Id{networkId}}
		var filed struct {
			Result controller.AbuseStaffLegalRequestResult
		}
		call(legalToken, fileRequest, http.StatusOK, &filed)
		if filed.Result.Request == nil || filed.Result.Request.CaseId == (server.Id{}) {
			t.Fatal("the preservation case did not stand")
		}
		caseId := filed.Result.Request.CaseId
		place := map[string]any{"kind": "place_hold", "case_id": caseId, "network_id": networkId, "hold_kind": sidecar.HoldKindPreserve2703f}
		call(engineerToken, place, http.StatusForbidden, nil)
		call(legalToken, place, http.StatusOK, nil)
		hold := model.GetLegalHold(ctx, networkId, caseId)
		if hold == nil || !hold.Scope.Network() || !hold.Live(clock.Now()) ||
			!hold.ExpireTime.Equal(clock.Now().AddDate(0, 0, 90)) {
			t.Fatal("the authorized 90-day hold did not stand")
		}
		requireUserLife3HoldObject(t, ctx, store, networkId, caseId, true)
		requireUserLife3HoldObject(t, ctx, store, otherId, caseId, false)

		produce := map[string]any{"kind": "produce", "request_id": requestId}
		call(legalToken, produce, http.StatusConflict, nil)
		call(legalToken, map[string]any{"kind": "sign_production", "request_id": requestId, "role": "legal"}, http.StatusOK, nil)
		sign := map[string]any{"kind": "sign_production", "request_id": requestId, "role": "engineering"}
		call(legalToken, sign, http.StatusConflict, nil)
		call(legalToken, produce, http.StatusConflict, nil)
		call(engineerToken, sign, http.StatusOK, nil)
		for _, field := range []string{"content", "prospective", "reader"} {
			call(legalToken, map[string]any{"kind": "produce", "request_id": requestId, field: true}, http.StatusBadRequest, nil)
		}
		call(engineerToken, produce, http.StatusForbidden, nil)
		var production struct{ Result model.AbuseProduction }
		call(legalToken, produce, http.StatusOK, &production)
		requireUserLife3Production(t, production.Result, requestId, caseId, networkId, legalId, engineerId, userId, deviceId, clientId, networkName, userAuth, ssoIdentifier)
		// Filing this exact request id again reads the existing receipt, including
		// after the subject is deleted. These reads leave its production state intact.
		var closeTimeMs int64
		checkReceipt := func(checkpoint string) {
			t.Helper()
			if qualification == nil || qualification.checkpoint != checkpoint {
				return
			}
			if qualification.verified || !filed.Result.Inserted {
				t.Fatal("LIFE-3 must verify the receipt once for the originally filed request")
			}
			readReceipt := func() []byte {
				t.Helper()
				var response struct {
					Kind   string
					Result controller.AbuseStaffLegalRequestResult
				}
				body := call(readerToken, fileRequest, http.StatusOK, &response)
				receipt := response.Result.Request
				original := filed.Result.Request
				if response.Kind != "file_legal_request" || response.Result.Inserted || receipt == nil ||
					receipt.RequestId != requestId || receipt.CaseId != caseId || !slices.Equal(receipt.NetworkIds, []server.Id{networkId}) ||
					receipt.Instrument != string(model.LegalInstrumentCourtOrder) || receipt.Country != "US" ||
					receipt.Sealed || receipt.SealUntilMs != original.SealUntilMs || receipt.DueTimeMs != original.DueTimeMs ||
					receipt.CreateTimeMs != original.CreateTimeMs || receipt.CloseTimeMs != closeTimeMs ||
					receipt.ProductionState != model.LegalProductionStateProduced ||
					receipt.LegalSignoffId == nil || *receipt.LegalSignoffId != legalId ||
					receipt.EngineeringSignoffId == nil || *receipt.EngineeringSignoffId != engineerId {
					t.Fatalf("LIFE-3 %s returned a different case, scope, signoffs or production state", checkpoint)
				}
				return body
			}
			before := readReceipt()
			t.Logf("LIFE-3 %s independent legal reader verified the original signed-off receipt (closed=%t)", checkpoint, closeTimeMs != 0)
			if qualification.chaos {
				address, handler := endpoint.Listener.Addr().String(), endpoint.Config.Handler
				endpoint.Close()
				response, err := request(readerToken, fileRequest)
				if response != nil {
					response.Body.Close()
				}
				if response != nil || !errors.Is(err, syscall.ECONNREFUSED) {
					t.Fatalf("LIFE-3 %s expected a fresh connection refusal with no staff response: %v", checkpoint, err)
				}
				t.Logf("LIFE-3 %s witnessed one private staff listener connection refusal with no response", checkpoint)
				endpoint = startUserLife3StaffEndpoint(t, ctx, address, handler)
				if endpoint.URL+userLife3StaffPath != endpointUrl || !bytes.Equal(readReceipt(), before) {
					t.Fatalf("LIFE-3 %s did not recover the same response from the original staff endpoint", checkpoint)
				}
				if closeTimeMs != 0 {
					call(legalToken, produce, http.StatusConflict, nil)
				}
				qualification.faults++
				t.Logf("LIFE-3 %s recovered the original signed-off receipt (closed=%t)", checkpoint, closeTimeMs != 0)
			}
			qualification.verified = true
		}
		checkReceipt(life3AfterProduction)

		// An emergency order's eight hours run from its filing whatever the hour: this one comes in on a Sunday night.
		var emergency struct {
			Result controller.AbuseStaffLegalRequestResult
		}
		filedAt := userLife3NextSundayNight(server.NowUtc())
		restoreStaffNow := controller.Testing_SetAbuseStaffNow(func() time.Time { return filedAt })
		defer restoreStaffNow()
		call(legalToken, map[string]any{"kind": "file_legal_request", "request_id": server.NewId(),
			"instrument": model.LegalInstrumentEuProductionOrder, "country": "DE", "network_ids": []server.Id{networkId},
			"emergency": true, "sealed": true}, http.StatusOK, &emergency)
		restoreStaffNow()
		if filed := emergency.Result.Request; filed == nil || !filed.Sealed || filed.CreateTimeMs != filedAt.UnixMilli() ||
			filed.DueTimeMs != filedAt.Add(8*time.Hour).UnixMilli() {
			t.Fatal("the sealed emergency request of a Sunday night did not carry its eight-hour deadline")
		}

		// Closing production does not authorize the worker to lift a live hold.
		var closed struct {
			Result controller.AbuseStaffLegalRequestResult
		}
		call(legalToken, map[string]any{"kind": "close_legal_request", "request_id": requestId}, http.StatusOK, &closed)
		if closed.Result.Request == nil || closed.Result.Request.CloseTimeMs <= 0 {
			t.Fatal("the original production did not record a close time")
		}
		closeTimeMs = closed.Result.Request.CloseTimeMs
		call(legalToken, produce, http.StatusConflict, nil)
		// Append a second, otherwise eligible binding after the hold stands.
		// Both generations are removed from the live account at deletion.
		lateClientId := server.NewId()
		lateKey := capture.Canary("post-placement binding public key")
		lateSignatures := capture.Canary("post-placement binding signatures")
		capture.Forbid("post-placement binding client", []byte(lateClientId.String()))
		lateBindingTime := hold.PlaceTime.Add(time.Millisecond)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO sidecar_identity_binding
				(sidecar_id, generation, client_id, client_public_key, signatures, create_time)
				VALUES ($1, 2, $2, $3, $4, $5)`, deviceId, lateClientId, lateKey, lateSignatures, lateBindingTime))
			var beforeCount, afterCount int
			server.Raise(tx.QueryRow(ctx, `
				SELECT COUNT(*) FILTER (WHERE create_time <= $2 AND generation = 1),
				       COUNT(*) FILTER (WHERE create_time > $2 AND generation = 2)
				FROM sidecar_identity_binding WHERE sidecar_id = $1
			`, deviceId, hold.PlaceTime).Scan(&beforeCount, &afterCount))
			if beforeCount != 1 || afterCount != 1 {
				t.Fatal("the fixture bindings did not span the authorized hold's placement")
			}
		})
		if removed, _ := model.RemoveNetwork(ctx, networkId, nil); !removed {
			t.Fatal("the held fixture account could not be deleted")
		}
		if server.SidecarMg1Linked() {
			server.Db(ctx, func(conn server.PgConn) {
				var targetRemains, decoyRemains bool
				server.Raise(conn.QueryRow(ctx, `
					SELECT EXISTS (SELECT 1 FROM sidecar_identity_binding WHERE sidecar_id = $1),
					       EXISTS (SELECT 1 FROM sidecar_identity_binding WHERE sidecar_id = $2 AND client_id = $3)
				`, deviceId, otherDeviceId, otherClientId).Scan(&targetRemains, &decoyRemains))
				if targetRemains || !decoyRemains {
					t.Fatal("account deletion did not remove just the scoped identity binding")
				}
			})
		}
		preservedParts := userLife3HoldParts(t, ctx, networkId, caseId)
		scanUserLife3Deletion(t, capture, preservedParts, networkId, deviceId, clientId, networkName, userAuth, publicKey, clientKey, signatures, earlyBindingTimeText)
		preservedObject := requireUserLife3HoldObject(t, ctx, store, networkId, caseId, true)
		closing.currentCapture().Add(sidecartest.PrivacyClassObject, "the legal hold", preservedObject.Body)
		checkReceipt(life3AfterHeldDeletion)
		deps := &controller.AbuseHoldPassDeps{Store: store, Tasks: tasks, Now: clock.Now}
		clock.AdvanceTo(hold.ExpireTime.Add(-time.Millisecond))
		if result := controller.RunAbuseHoldPass(ctx, deps); result.EndedCount != 0 || result.FailedCount != 0 {
			t.Fatalf("the pass ended or failed a live hold: %+v", result)
		}
		if model.GetLegalHold(ctx, networkId, caseId) == nil || len(tasks.AllRequests()) != 0 {
			t.Fatal("the live hold or its no-sweep boundary disappeared")
		}
		beforeExpiryObject := requireUserLife3HoldObject(t, ctx, store, networkId, caseId, true)
		beforeExpiryParts := userLife3HoldParts(t, ctx, networkId, caseId)
		if !bytes.Equal(beforeExpiryObject.Body, preservedObject.Body) || !slices.EqualFunc(beforeExpiryParts, preservedParts, bytes.Equal) {
			t.Fatal("the last live pass changed the keyed hold object or its preserved deletion copies")
		}
		clock.AdvanceTo(hold.ExpireTime)
		if result := controller.RunAbuseHoldPass(ctx, deps); result.EndedCount != 1 || result.FailedCount != 0 || len(tasks.AllRequests()) != 1 {
			t.Fatalf("the expiry pass did not end one hold and queue one sweep: %+v", result)
		}
		sweep, err := evsservice.EvsSweepHoldEndTaskRequest(hold.Record(), hold.ExpireTime)
		queuedSweep := tasks.AllRequests()[0]
		if err != nil || queuedSweep.Name != sweep.Name || queuedSweep.OnceKey != sweep.OnceKey ||
			!bytes.Equal(queuedSweep.Args, sweep.Args) || !queuedSweep.RunAt.Equal(hold.ExpireTime) {
			t.Fatalf("the expiry pass queued a different job or target: %v", err)
		}
		requireUserLife3HoldObject(t, ctx, store, networkId, caseId, false)
		if model.GetLegalHold(ctx, networkId, caseId) != nil || len(userLife3HoldParts(t, ctx, networkId, caseId)) != 0 {
			t.Fatal("the expiry pass left hold rows or copied account data")
		}
		checkReceipt(life3AfterHoldExpiry)
		if findings := capture.Scan(); len(findings) != 0 {
			t.Fatalf("the production or preserved copies carried %d protected values", len(findings))
		}
		closing.finish(ctx, t)
		if qualification != nil {
			qualification.completed = true
		}
	})
}

// Checks the actual durable object for the exact network and case.
func requireUserLife3HoldObject(t testing.TB, ctx context.Context, store *model.AbuseHoldStore, networkId server.Id, caseId server.Id, expected bool) *model.AbuseHoldObject {
	t.Helper()
	object, found, err := store.Read(ctx, networkId, caseId)
	if err != nil || found != expected || (found && (object == nil || object.Record == nil ||
		object.Record.NetworkId != sidecar.Id(networkId) || object.Record.CaseId != sidecar.Id(caseId))) {
		t.Fatalf("durable hold readback found=%t, expected=%t: %v", found, expected, err)
	}
	return object
}

// Queries the existing hold ledger and returns its opaque copied row parts.
func userLife3HoldParts(t testing.TB, ctx context.Context, networkId server.Id, caseId server.Id) [][]byte {
	t.Helper()
	var parts [][]byte
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `SELECT copied_rows FROM abuse_legal_hold WHERE network_id = $1 AND case_id = $2 AND part > 0 ORDER BY part`, networkId, caseId)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var body []byte
				server.Raise(rows.Scan(&body))
				parts = append(parts, body)
			}
		})
	})
	return parts
}

// Reads the preserved deletion metadata through the shipped compressed format.
func scanUserLife3Deletion(t testing.TB, capture *sidecartest.PrivacyCapture, parts [][]byte, networkId server.Id, deviceId server.Id, clientId server.Id, networkName string, userAuth string, publicKey []byte, clientKey []byte, signatures []byte, bindingTime string) {
	t.Helper()
	var networkFound, userFound bool
	identityRows, bindingRows := 0, 0
	for _, part := range parts {
		header, rows, err := model.ReadHoldCopyPart(part, model.DefaultAbuseHoldCopySettings())
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if header.Kind == model.HoldCopyPartKindDeletion {
				switch header.Table {
				case "network":
					networkFound = networkFound || bytes.Contains(row, []byte(networkName))
				case "network_user":
					userFound = userFound || bytes.Contains(row, []byte(userAuth))
				case "sidecar_identity":
					row = checkUserLife3HeldIdentity(t, header.Columns, row, networkId, deviceId, publicKey)
					identityRows++
				case "sidecar_identity_binding":
					row = checkUserLife3HeldBinding(t, header.Columns, row, deviceId, clientId, clientKey, signatures, bindingTime)
					bindingRows++
				}
			}
			capture.Add(sidecartest.PrivacyClassObject, "preserved account metadata", bytes.Clone(row))
		}
	}
	if !networkFound || !userFound {
		t.Fatal("the held deletion did not preserve both scoped account rows")
	}
	expectedIdentityRows := 0
	if server.SidecarMg1Linked() {
		expectedIdentityRows = 1
	}
	if identityRows != expectedIdentityRows || bindingRows != expectedIdentityRows {
		t.Fatalf("the held deletion produced %d api-5 identity and %d binding copies, want %d of each", identityRows, bindingRows, expectedIdentityRows)
	}
}

// Validates the §21.9 deletion copy of api-5. Its exact public verification
// key is allowed in the internal hold. Mask just that cell for the shared
// canary scan so the exporter and every other cell still forbid it.
func checkUserLife3HeldIdentity(t testing.TB, columns []string, row []byte, networkId server.Id, deviceId server.Id, publicKey []byte) []byte {
	t.Helper()
	expectedColumns := []string{"sidecar_id", "network_id", "identity_public_key", "identity_alg", "status", "create_time", "revoke_time"}
	var values []*string
	if err := json.Unmarshal(row, &values); err != nil || len(values) != len(expectedColumns) || !slices.Equal(columns, expectedColumns) {
		t.Fatalf("the internal identity row did not match the api-5 deletion shape: %v", err)
	}
	expectedPrefix := []string{deviceId.String(), networkId.String(), `\x` + hex.EncodeToString(publicKey), "ed25519", "active"}
	for index, expected := range expectedPrefix {
		if values[index] == nil || *values[index] != expected {
			t.Fatalf("the internal identity row did not preserve its seeded %s", expectedColumns[index])
		}
	}
	if values[5] == nil || *values[5] == "" || values[6] != nil {
		t.Fatal("the internal identity row did not preserve its active time fields")
	}
	values[2] = nil
	sanitized, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	return sanitized
}

// Checks the exact api-5 binding and masks only its known public
// verification material before the common capture scan.
func checkUserLife3HeldBinding(t testing.TB, columns []string, row []byte, deviceId server.Id, clientId server.Id, publicKey []byte, signatures []byte, bindingTime string) []byte {
	t.Helper()
	expectedColumns := []string{"sidecar_id", "generation", "client_id", "client_public_key", "signatures", "create_time"}
	var values []*string
	if err := json.Unmarshal(row, &values); err != nil || len(values) != len(expectedColumns) || !slices.Equal(columns, expectedColumns) {
		t.Fatalf("the internal identity binding did not match the api-5 deletion shape: %v", err)
	}
	if values[1] != nil && *values[1] == "2" {
		t.Fatal("the hold copied a binding generation created after placement")
	}
	const byteaHex = `\x`
	expectedPrefix := []string{deviceId.String(), "1", clientId.String(), byteaHex + hex.EncodeToString(publicKey), byteaHex + hex.EncodeToString(signatures)}
	for index, expected := range expectedPrefix {
		if values[index] == nil || *values[index] != expected {
			t.Fatalf("the internal identity binding did not preserve its seeded %s", expectedColumns[index])
		}
	}
	if values[5] == nil || bindingTime == "" || *values[5] != bindingTime {
		t.Fatal("the internal identity binding did not preserve its exact creation time")
	}
	values[3], values[4] = nil, nil
	sanitized, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	return sanitized
}

// The hosted production section names and §2.8 row labels from DESIGN §21.9.
// The GKM labels follow the membership disclosure at gkm-4 in metadata_list.yml.
var userLife3DesignRowsKVs = map[string][]string{
	"accounts":         {"api-1"},
	"identities":       {"api-5"},
	"reach_graph":      {"api-7"},
	"abuse_cases":      {"api-14"},
	"contracts":        {"connect-1"},
	"push_history":     {"evs-4", "evs-12", "evs-14"},
	"drops":            {"evs-28"},
	"request_log":      {"evs-7"},
	"group_membership": {"gkm-4", "gkm-5", "gkm-7", "gkm-10"},
	"edge_connections": {"tls-3"},
	"mail_connections": {"mx-2"},
	"sends":            {"smtp-3"},
	// a Community network's alone
	"socket_registrations": {"sock-1"},
}

// The next Sunday after now, at three in the morning.
func userLife3NextSundayNight(now time.Time) time.Time {
	now = now.UTC()
	day := now.AddDate(0, 0, 7-int(now.Weekday()))
	return time.Date(day.Year(), day.Month(), day.Day(), 3, 0, 0, 0, time.UTC)
}

// An independently expected JSON field value type where the exact value
// depends on the test's clock or on the seeded account's verification.
type userLife3FieldType int

const (
	userLife3PositiveMillis userLife3FieldType = iota
	userLife3Boolean
)

// Checks every design section and the exact seeded record shapes, including
// zero cardinality for sections where this fixture holds no matching rows.
func requireUserLife3Production(t testing.TB, file model.AbuseProduction, requestId server.Id, caseId server.Id, networkId server.Id, legalId server.Id, engineerId server.Id, userId server.Id, deviceId server.Id, clientId server.Id, networkName string, userAuth string, ssoIdentifier string) {
	t.Helper()
	if file.Version != model.AbuseProductionVersion || file.RequestId != requestId || file.CaseId != caseId ||
		file.LegalSignoffId != legalId || file.EngineeringSignoffId != engineerId ||
		!slices.Equal(file.NetworkIds, []server.Id{networkId}) || len(file.Sections) != len(userLife3DesignRowsKVs) {
		t.Fatal("production scope, signers or section count differed from the request")
	}
	recordsBySection := map[string][]map[string]any{
		"accounts": {
			{"kind": "network", "network_id": networkId.String(), "network_name": networkName,
				"admin_user_id": userId.String(), "create_time_ms": userLife3PositiveMillis, "tier": "pro", "verified": userLife3Boolean},
			{"kind": "user", "user_id": userId.String(), "user_name": "test", "auth_type": "password", "user_auth": userAuth},
			{"kind": "sign_in", "user_id": userId.String(), "method": "password", "auth_type": "email",
				"identifier": userAuth, "verified": true, "create_time_ms": userLife3PositiveMillis},
			{"kind": "sign_in", "user_id": userId.String(), "method": "sso", "auth_type": "google",
				"identifier": ssoIdentifier, "verified": true, "create_time_ms": userLife3PositiveMillis},
		},
		"identities": {
			{"kind": "identity", "sidecar_id": deviceId.String(), "status": "active",
				"create_time_ms": userLife3PositiveMillis, "revoke_time_ms": float64(0)},
			{"kind": "binding", "sidecar_id": deviceId.String(), "client_id": clientId.String(),
				"generation": float64(1), "create_time_ms": userLife3PositiveMillis},
		},
		"abuse_cases": {
			{"kind": "case", "case_id": caseId.String(), "category": "other", "target_kind": "network",
				"target": networkId.String(), "reporter_class": "law_enforcement", "join_kind": "network",
				"join_key": networkId.String(), "state": "open", "barred": false,
				"create_time_ms": userLife3PositiveMillis, "close_time_ms": float64(0)},
		},
	}
	unavailableNames := map[string]bool{
		"reach_graph": true, "push_history": true, "drops": true, "request_log": true, "group_membership": true,
		"mail_connections": !server.SidecarMg7Linked(), "sends": !server.SidecarMg9Linked(),
	}
	seenNames := map[string]bool{}
	for _, section := range file.Sections {
		if section == nil {
			t.Fatal("production included an empty section")
		}
		name := section.Name
		expectedRows, known := userLife3DesignRowsKVs[name]
		if !known || seenNames[name] || section.NetworkId != networkId || !slices.Equal(section.Rows, expectedRows) {
			t.Fatalf("production section %q did not match the scoped design allowlist", name)
		}
		seenNames[name] = true
		if name == "socket_registrations" {
			if section.State != model.AbuseProductionStateNotReached || section.Reason == "" || len(section.Records) != 0 {
				t.Fatalf("a hosted network's production says %s of its socket registrations, with %d records", section.State, len(section.Records))
			}
			continue
		}
		if unavailableNames[name] {
			if section.State != "unavailable" || section.Reason == "" || len(section.Records) != 0 {
				t.Fatalf("section %s says %s of its missing source, with the reason %q and %d records", name, section.State, section.Reason, len(section.Records))
			}
			continue
		}
		expectedRecords := slices.Clone(recordsBySection[name])
		if section.State != "exported" || section.Reason != "" || len(section.Records) != len(expectedRecords) {
			t.Fatalf("section %s did not export exactly %d expected records", name, len(expectedRecords))
		}
		for index, record := range section.Records {
			fields, ok := record.(map[string]any)
			if !ok {
				t.Fatalf("section %s row %d was not an object", name, index)
			}
			match := slices.IndexFunc(expectedRecords, func(expected map[string]any) bool {
				return userLife3MatchesFields(fields, expected)
			})
			if match < 0 {
				t.Fatalf("section %s row %d did not match an unused exact fixture record", name, index)
			}
			expectedRecords = slices.Delete(expectedRecords, match, match+1)
		}
	}
}

// Requires an exact field set, including type checks on dynamic values and
// rejection of undeclared fields even when their values are empty.
func userLife3MatchesFields(fields map[string]any, expected map[string]any) bool {
	if len(fields) != len(expected) {
		return false
	}
	for name, value := range expected {
		field, ok := fields[name]
		if !ok {
			return false
		}
		switch value {
		case userLife3PositiveMillis:
			millis, ok := field.(float64)
			if !ok || millis <= 0 || millis != float64(int64(millis)) {
				return false
			}
		case userLife3Boolean:
			if _, ok := field.(bool); !ok {
				return false
			}
		default:
			if field != value {
				return false
			}
		}
	}
	return true
}
