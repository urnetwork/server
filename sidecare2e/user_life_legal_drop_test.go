//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-3's hold over a pending drop: Dana drops history in her app, staff hold her network before the window ends, and
// the drop's job deletes nothing until the hold expired. Counsel and an engineer act through the staff route.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The legal tool: the staff route on a listener of its own, and the two people who sign a production, each with a
// credential of their own. Every answer it gives is looked through with the capture's canaries.
type life3Staff struct {
	legalId    server.Id
	engineerId server.Id
	// bearers
	legal    string
	engineer string

	url     string
	client  *http.Client
	capture *sidecartest.PrivacyCapture
}

// Two of URnetwork's staff, one of the legal desk and one an engineer, and the route they act over.
func newLife3Staff(ctx context.Context, t testing.TB, capture *sidecartest.PrivacyCapture) *life3Staff {
	t.Helper()
	self := &life3Staff{
		legalId: server.NewId(), engineerId: server.NewId(), capture: capture,
		legal: capture.CanaryText("legal bearer"), engineer: capture.CanaryText("engineering bearer"),
	}
	expires := server.NowUtc().Add(time.Hour).Format(time.RFC3339)
	verifier, err := controller.NewAbuseStaffVerifier(fmt.Appendf(nil,
		"staff:\n  - reviewer_id: %s\n    sha256: %x\n    roles: [legal]\n    expires: %s\n  - reviewer_id: %s\n    sha256: %x\n    roles: [engineering]\n    expires: %s\n",
		self.legalId, sha256.Sum256([]byte(self.legal)), expires, self.engineerId, sha256.Sum256([]byte(self.engineer)), expires))
	if err != nil {
		t.Fatal(err)
	}
	route := handlers.NewAbuseActionHandlers(&handlers.AbuseActionHandlersDeps{
		LoadVerifier: func() (*controller.AbuseStaffVerifier, error) { return verifier, nil }, Now: server.NowUtc,
	})
	endpoint := startUserLife3StaffEndpoint(t, ctx, "127.0.0.1:0",
		router.NewRouter(ctx, []*router.Route{router.NewRoute(http.MethodPost, userLife3StaffPath, route.Action)}))
	t.Cleanup(endpoint.Close)
	self.url = endpoint.URL + userLife3StaffPath
	self.client = &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	return self
}

// Asks for one staff act with bearer, requires want of its status, and reads the act's result into result where that is
// not nil.
func (self *life3Staff) call(ctx context.Context, t testing.TB, bearer string, act map[string]any, want int, result any) {
	t.Helper()
	payload, err := json.Marshal(act)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.url, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+bearer)
	response, err := self.client.Do(request)
	if err != nil {
		t.Fatalf("the staff act %s got no answer: %v", act["kind"], err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	self.capture.Add(sidecartest.PrivacyClassObject, fmt.Sprintf("staff answer to %s", act["kind"]), body)
	if response.StatusCode != want {
		t.Fatalf("the staff act %s answered HTTP %d, want %d", act["kind"], response.StatusCode, want)
	}
	if want != http.StatusOK || result == nil {
		return
	}
	var answer struct{ Result json.RawMessage }
	if err := json.Unmarshal(body, &answer); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(answer.Result, result); err != nil {
		t.Fatalf("read the result of the staff act %s: %v", act["kind"], err)
	}
}

// Files an order over networkId and answers its request and case.
func (self *life3Staff) file(ctx context.Context, t testing.TB, networkId server.Id) (requestId server.Id, caseId server.Id) {
	t.Helper()
	requestId = server.NewId()
	var filed controller.AbuseStaffLegalRequestResult
	self.call(ctx, t, self.legal, map[string]any{
		"kind": "file_legal_request", "request_id": requestId, "instrument": model.LegalInstrumentCourtOrder, "country": "US",
		"network_ids": []server.Id{networkId},
	}, http.StatusOK, &filed)
	if !filed.Inserted || filed.Request == nil || filed.Request.CaseId == (server.Id{}) {
		t.Fatal("the order was not filed under a case")
	}
	return requestId, filed.Request.CaseId
}

// The holds of a world: the object store api writes them to, and the clock they are placed and expire by.
type life3Holds struct {
	store *model.AbuseHoldStore
	clock *sidecartest.FakeClock
	tasks *sidecartest.FakeTasks
}

// Turns holds on for the world, as abuse.yml does, and puts everything back with the test.
func newLife3Holds(t testing.TB, world *World) *life3Holds {
	t.Helper()
	host := world.T3().Host()
	cluster, err := host.Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	self := &life3Holds{store: model.NewAbuseHoldStore(cluster), clock: sidecartest.NewFakeClock(server.NowUtc().Truncate(time.Millisecond))}
	if budget := world.T3().ApiWriteBudget(); budget != nil {
		prices, err := evsservice.DefaultPriceTable(evsservice.DefaultEvsSettings().PriceBlockByteCount)
		if err != nil {
			t.Fatal(err)
		}
		self.store.SetWriteBudget(budget, prices)
	}
	self.tasks = sidecartest.NewFakeTasks(self.clock, sidecartest.NewFakeBlobs(self.clock, nil, nil, nil).Faults(), nil)
	t.Cleanup(model.InstallAbuseHoldStore(self.store))
	model.SetAbuseHoldSoftStateSource(model.NewAbuseHoldSoftStateSource(host, nil))
	t.Cleanup(func() { model.SetAbuseHoldSoftStateSource(nil) })
	t.Cleanup(server.Testing_PushAbuseConfig("holds_enabled: true\n"))
	t.Cleanup(controller.Testing_SetLegalHoldNow(self.clock.Now))
	return self
}

// Runs the hold pass at the hold's last live moment, which ends nothing, and at its expiry, which ends it. No staff act
// lifts a hold sooner.
func (self *life3Holds) expire(ctx context.Context, t testing.TB, hold *model.LegalHold) {
	t.Helper()
	deps := &controller.AbuseHoldPassDeps{Store: self.store, Tasks: self.tasks, Now: self.clock.Now}
	self.clock.AdvanceTo(hold.ExpireTime.Add(-time.Millisecond))
	if passed := controller.RunAbuseHoldPass(ctx, deps); passed.EndedCount != 0 || passed.FailedCount != 0 {
		t.Fatalf("the pass ended or failed a live hold: %+v", passed)
	}
	requireUserLife3HoldObject(t, ctx, self.store, hold.NetworkId, hold.CaseId, true)
	self.clock.AdvanceTo(hold.ExpireTime)
	if passed := controller.RunAbuseHoldPass(ctx, deps); passed.EndedCount != 1 || passed.FailedCount != 0 {
		t.Fatalf("the pass did not end the expired hold: %+v", passed)
	}
	requireUserLife3HoldObject(t, ctx, self.store, hold.NetworkId, hold.CaseId, false)
	if model.GetLegalHold(ctx, hold.NetworkId, hold.CaseId) != nil || len(userLife3HoldParts(t, ctx, hold.NetworkId, hold.CaseId)) != 0 {
		t.Fatal("the expired hold left its row or a copy")
	}
}

// Dana's drop is approved and waits for its window when the hold comes. Her app says of it what it says of any drop,
// pending and then done (owner decision 184, which keeps a hold from her app, where INTEGRATION.md has it show the
// drop as waiting), while every dropped byte stands. The bytes go once the hold expired, and nothing outside the drop.
func TestE2eUserLife3PendingDrop(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "LIFE-3", userVariantHosted)
	closing := newCaseClose(t, "LIFE-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) {
			settings.SidecarYamlLines = slices.DeleteFunc(settings.SidecarYamlLines, func(line string) bool {
				return strings.HasPrefix(line, "  format2:")
			})
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, userStoreRetentionFormat,
				"  file_clusters:", "    seg-1:", "      hdd_capacity_ops: 1000")
		})
		defer world.Close()
		defer space.Close()
		network := userStoreNetwork(ctx, t, world, 1)
		owner := network.Owner()
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, owner, phone.app)
		evs := phone.app.GetEvs()
		appId := userStoreCreateRepo(ctx, t, network, evs, "Held notes")
		repoId, err := sidecar.ParseId(appId.String())
		if err != nil {
			t.Fatal(err)
		}
		ownerId := owner.Sidecar().Identity().SidecarId
		if _, err := network.FileStatement(ctx, owner, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
			RepoId: repoId.Bytes(), SidecarId: ownerId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
		}); err != nil {
			t.Fatalf("make Dana's first device an administrator of the repo: %v", err)
		}
		userStoreCatchUp(ctx, t, phone)
		ownerClient, err := owner.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, owner, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}
		phoneClient := phone.app.Core().EvsClient()
		awaitPassiveVaultT3(t, ctx, "both devices' Format 2 admission", func(context.Context) (bool, error) {
			return ownerClient.Format2Admitted() && phoneClient.Format2Admitted(), nil
		})
		ownerRepo, phoneRepo := ownerClient.Repo(repoId), phoneClient.Repo(repoId)
		worker, err := newEvsConcurrencyWorker(world)
		if err != nil {
			t.Fatal(err)
		}
		defer worker.close()
		budget, stopBudget := userStoreRetentionBudget(ctx, t, worker)
		defer stopBudget()
		clusterId, err := worker.repoClusterId(ctx, repoId)
		if err != nil {
			t.Fatal(err)
		}

		// two versions she drops, and a file she keeps
		dropped := []userStoreRetentionVersion{}
		for revision := range 2 {
			dropped = append(dropped, userStoreRetentionWrite(ctx, t, ownerRepo, "archive/old.bin", byte(1+revision), 128*1024))
		}
		segments := userStoreRetentionSegments(ctx, t, worker.host, repoId)
		if len(segments) == 0 {
			t.Fatal("the history Dana drops has no stored segments")
		}
		kept := userStoreRetentionWrite(ctx, t, ownerRepo, "keep/outline.bin", 9, 128*1024)
		for _, version := range append(slices.Clone(dropped), kept) {
			userStoreRetentionRead(ctx, t, phoneRepo, version, ownerId)
		}
		life1Cut(t, run, world, WorldBlockGkm)
		dropId := life3Drop(ctx, t, worker, evs, appId, repoId, dropped[0].path, int64(len(dropped)))
		pending := userStoreRetentionDrop(ctx, t, evs, appId, dropId, "pending")
		cutoff := time.UnixMilli(pending.NotBeforeMillis)
		if !time.Now().Add(time.Hour).Before(cutoff) {
			t.Fatalf("the approved drop leaves no window before %s", cutoff)
		}

		holds := newLife3Holds(t, world)
		staff := newLife3Staff(ctx, t, sidecartest.NewPrivacyCapture())
		lifePlantStaff(world, staff.legal, staff.engineer)
		var hold *model.LegalHold
		userStoreRetentionCollect(ctx, t, world, network, worker, budget, repoId, clusterId, dropId, cutoff, segments, &userStoreRetentionHold{
			place: func(ctx context.Context) (func(context.Context) error, error) {
				_, caseId := staff.file(ctx, t, network.NetworkId)
				place := map[string]any{"kind": "place_hold", "case_id": caseId, "network_id": network.NetworkId, "hold_kind": sidecar.HoldKindPreserve2703f}
				staff.call(ctx, t, staff.engineer, place, http.StatusForbidden, nil)
				staff.call(ctx, t, staff.legal, place, http.StatusOK, nil)
				if hold = model.GetLegalHold(ctx, network.NetworkId, caseId); hold == nil || !hold.Scope.Network() {
					return nil, errors.New("counsel's hold over the network does not stand")
				}
				// her app says nothing new while the drop's window runs
				life3RequireSameDrop(t, pending, userStoreRetentionDrop(ctx, t, evs, appId, dropId, "pending"))
				return func(ctx context.Context) error {
					if hold != nil {
						holds.expire(ctx, t, hold)
						hold = nil
					}
					return nil
				}, nil
			},
			held: func(ctx context.Context) {
				// the app reads the drop as done, and the kept file as ever
				waiting := userStoreRetentionDrop(ctx, t, evs, appId, dropId, "done")
				shown, err := json.Marshal(waiting)
				if err != nil {
					t.Fatal(err)
				}
				if text := strings.ToLower(string(shown)); strings.Contains(text, "hold") || strings.Contains(text, "held") {
					t.Errorf("the app shows Dana the hold: %s", text)
				}
				userStoreRetentionRead(ctx, t, phoneRepo, kept, ownerId)
			},
		})
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatalf("reopen evs on the collected history: %v", err)
		}
		if collected := userStoreRetentionDrop(ctx, t, evs, appId, dropId, "done"); collected.FreedBytes <= 0 {
			t.Fatalf("the drop reports %d freed bytes once the hold ended", collected.FreedBytes)
		}
		var body bytes.Buffer
		var gone *sidecar.EvsDroppedError
		if _, err := phoneRepo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: dropped[0].path, Version: dropped[0].written.PathVersion, Fresh: true}, &body); !errors.As(err, &gone) || gone.Drop.DropId != dropId || body.Len() != 0 {
			t.Fatalf("the dropped version answers %d bytes and %v after the hold ended", body.Len(), err)
		}
		userStoreRetentionRead(ctx, t, phoneRepo, kept, ownerId)

		screens := closing.Screens()
		screens.Showed("phone", "drop preview", dropped[0].path)
		screens.Says("phone", "drop preview", dropped[0].path)
		screens.Reads("phone", "drop", func(ctx context.Context) (string, error) {
			return userStoreRetentionDrop(ctx, t, evs, appId, dropId, "done").State, nil
		})
		screens.Says("phone", "drop", "done")
		screens.Reads("phone", "kept file", func(ctx context.Context) (string, error) {
			var content strings.Builder
			_, err := phoneRepo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: kept.path, Fresh: true}, &content)
			return content.String(), err
		})
		screens.Says("phone", "kept file", string(kept.body))
		closing.Plant(closing.currentCapture(), "dropped file's path", dropped[0].path)
		closing.Plant(closing.currentCapture(), "kept file", string(kept.body[:64]))
		closing.expect(&caseNetwork{
			network: network.T3Network, client: owner.Follower().Client(),
			deviceNames: map[sidecar.Id]string{ownerId: "first device", phone.app.Core().Identity().SidecarId: "phone"},
			files:       []*caseRepoFile{{repo: phoneRepo, path: kept.path, versions: []*caseFileWrite{{"first device", 128 * 1024}}}},
			statements: []string{
				"sidecar_admit by first device", "repo_create by phone", "repo_grant by first device", "repo_admin by first device",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Previews and approves the drop of path's history in Dana's app, with the dry-run worker the preview waits for, and
// answers the drop's id.
func life3Drop(ctx context.Context, t testing.TB, worker *evsConcurrencyWorker, evs *sdk.SidecarEvs, appId *sdk.Id, repoId sidecar.Id, path string, versionCount int64) sidecar.Id {
	t.Helper()
	done := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		_, err := worker.runDryRuns(ctx, repoId, 50*time.Millisecond, done)
		finished <- err
	}()
	previewed, previews := connect.NewBlockingApiCallback[*sdk.SidecarDropPreview](ctx)
	evs.DropHistoryPreview(appId, path, false, previewed)
	preview := userStoreAwait(ctx, t, "preview the drop in the app", previews)
	close(done)
	if err := <-finished; err != nil {
		t.Fatalf("run the dry runs of the preview: %v", err)
	}
	if preview == nil || !preview.Ok || !preview.ListMatch || preview.PreviewId == nil || preview.ConfirmPath != path || int64(preview.VersionCount) != versionCount {
		t.Fatalf("the app's preview of %s: %+v", path, preview)
	}
	approved, approvals := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	evs.DropHistory(appId, preview.PreviewId, preview.ConfirmPath, false, approved)
	return userStoreRetentionDropId(t, userStoreAwait(ctx, t, "approve the drop in the app", approvals))
}

// Requires that nothing the app shows of a drop changed.
func life3RequireSameDrop(t testing.TB, before *sdk.SidecarDrop, now *sdk.SidecarDrop) {
	t.Helper()
	first, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	second, err := json.Marshal(now)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Errorf("the app shows the drop as %s, where it showed %s", second, first)
	}
}
