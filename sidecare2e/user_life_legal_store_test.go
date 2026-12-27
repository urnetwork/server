//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// LIFE-3 on Community: what URnetwork can answer an order with where the store is on the person's own NAS.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

const (
	life3StoreFirstPath = "harvest/ledger.txt"
	life3StoreLaterPath = "harvest/after-the-order.txt"
	// where the seed may restart the NAS once more
	life3StoreCuts = 3
	// past the 30 seconds between a device's dials of a holder that was away, and the dial after them
	life3StoreRedial = 90 * time.Second
)

// Dana's Community network, whose store is on her NAS, and the order staff answer over it.
type life3Store struct {
	world  *userVariantWorld
	run    *userVariantRun
	repoId *sdk.Id
}

// LIFE-3 on Community: the same order over Dana's network, whose store her NAS holds. URnetwork answers with the rows it
// keeps of every network and with the live registrations that name the device holding the store, and says of the store
// itself that it holds none. The hold collects nothing of what she writes under it, and ends at its expiry.
func runUserLife3Store(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "LIFE-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Laptop = false
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		journey := &life3Store{world: world, run: run}
		body, laterBody := privacy.Canary("ledger text")+"\n", privacy.Canary("later ledger text")+"\n"
		repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			world.Phone.app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		journey.repoId = repoId
		world.Grant(ctx, t, repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		journey.write(ctx, t, life3StoreFirstPath, body)
		journey.cut(ctx, t, 0)

		holds := newLife3Holds(t, world.World)
		staff := newLife3Staff(ctx, t, privacy.Capture)
		networkId := world.Network.NetworkId
		requestId, caseId := staff.file(ctx, t, networkId)
		staff.call(ctx, t, staff.legal, map[string]any{
			"kind": "place_hold", "case_id": caseId, "network_id": networkId, "hold_kind": sidecar.HoldKindPreserve2703f,
		}, http.StatusOK, nil)
		hold := model.GetLegalHold(ctx, networkId, caseId)
		if hold == nil || !hold.Scope.Network() || !hold.Live(holds.clock.Now()) {
			t.Fatal("the hold over Dana's network does not stand")
		}
		requireUserLife3HoldObject(t, ctx, holds.store, networkId, caseId, true)

		produce := map[string]any{"kind": "produce", "request_id": requestId}
		sign := func(bearer string, role string) {
			t.Helper()
			staff.call(ctx, t, bearer, map[string]any{"kind": "sign_production", "request_id": requestId, "role": role}, http.StatusOK, nil)
		}
		staff.call(ctx, t, staff.legal, produce, http.StatusConflict, nil)
		sign(staff.legal, "legal")
		sign(staff.engineer, "engineering")
		// the tool has no way to ask for content, for what is still to come, or to add a reader
		for _, field := range []string{"content", "prospective", "reader"} {
			staff.call(ctx, t, staff.legal, map[string]any{"kind": "produce", "request_id": requestId, field: true}, http.StatusBadRequest, nil)
		}
		production := &model.AbuseProduction{}
		copied := life3ContractsCopied(ctx, t, networkId, caseId)
		staff.call(ctx, t, staff.legal, produce, http.StatusOK, production)
		if production.LegalSignoffId != staff.legalId || production.EngineeringSignoffId != staff.engineerId {
			t.Fatal("the production names other signers")
		}
		journey.requireProduction(ctx, t, production, caseId, copied)
		journey.cut(ctx, t, 1)

		// Dana goes on writing under the hold, and a second production has nothing more of her store than the first
		journey.write(ctx, t, life3StoreLaterPath, laterBody)
		later := &model.AbuseProduction{}
		copied = life3ContractsCopied(ctx, t, networkId, caseId)
		staff.call(ctx, t, staff.legal, produce, http.StatusOK, later)
		journey.requireProduction(ctx, t, later, caseId, copied)
		staff.call(ctx, t, staff.legal, map[string]any{"kind": "close_legal_request", "request_id": requestId}, http.StatusOK, nil)
		staff.call(ctx, t, staff.legal, produce, http.StatusConflict, nil)
		holds.expire(ctx, t, hold)
		journey.cut(ctx, t, 2)

		// the hold moved nothing of hers to URnetwork, and took nothing from her
		for _, service := range []string{"evs", "gkm"} {
			if calls := world.Ingress.Calls("", service, ""); len(calls) != 0 {
				t.Errorf("a Community network's store went to the hosted %s: %+v", service, calls)
			}
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Errorf("api holds a log to %d", tip)
		}
		for path, text := range map[string]string{life3StoreFirstPath: body, life3StoreLaterPath: laterBody} {
			if file := userFindRead(ctx, t, world.Phone.app.GetEvs(), repoId, path, 0); string(file.Data) != text {
				t.Errorf("Dana reads another %s after the hold", path)
			}
		}
		privacy.Check(ctx, t)
		journey.arrangeClose(closing, body, laterBody)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Saves text at path in Dana's app, on the NAS.
func (self *life3Store) write(ctx context.Context, t testing.TB, path string, text string) {
	t.Helper()
	if result := userStore3AppWrite(ctx, t, self.world.Phone.app.GetEvs(), self.repoId, path, text, "on"); !result.Ok {
		t.Fatalf("Dana's app could not save %s on her NAS: %+v", path, result)
	}
}

// With chaos, the NAS goes off and comes back, where the seed picks, and Dana's phone reads her file from it again.
func (self *life3Store) cut(ctx context.Context, t testing.TB, at uint64) {
	t.Helper()
	if !self.run.Chaos || self.run.Seed%life3StoreCuts != at {
		return
	}
	self.world.Nas.Stop()
	self.world.Nas.Start(ctx, t)
	self.world.Nas.AwaitStorage(ctx, t, self.world.mode())
	repo := self.world.Phone.app.Core().EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
	awaitPassiveVaultWithinT3(t, ctx, life3StoreRedial, "the phone to read from the NAS again", func(ctx context.Context) (bool, error) {
		var text bytes.Buffer
		_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: life3StoreFirstPath, Fresh: true}, &text)
		return err == nil && 0 < text.Len(), nil
	})
	self.run.AddFaults(1)
}

// The fields a production may say of each kind of record (§21.9), the kinds a Community network of this case has.
var life3StoreFields = map[string][]string{
	"network":  {"kind", "network_id", "network_name", "admin_user_id", "create_time_ms", "tier", "verified"},
	"user":     {"kind", "user_id", "user_name", "auth_type", "user_auth", "role", "pending"},
	"sign_in":  {"kind", "user_id", "method", "auth_type", "identifier", "verified", "create_time_ms"},
	"identity": {"kind", "sidecar_id", "status", "create_time_ms", "revoke_time_ms"},
	"binding":  {"kind", "sidecar_id", "generation", "client_id", "create_time_ms"},
	"case": {
		"kind", "case_id", "category", "target_kind", "target", "reporter_class", "join_kind", "join_key", "state", "barred",
		"create_time_ms", "close_time_ms",
	},
	"contract": {"kind", "contract_id", "source_client_id", "destination_client_id", "byte_count", "create_time_ms", "close_time_ms"},
	"socket_registration": {
		"kind", "name", "name_token", "listener_client_id", "sidecar_id", "listen_id", "protocol", "version", "alpn", "app_mode",
		"store_genesis", "serving", "draining", "certified_names", "lease_expire_time_ms",
	},
}

// Whether the case's hold keeps copies of the network's contract rows, by the hold's own parts.
func life3ContractsCopied(ctx context.Context, t testing.TB, networkId server.Id, caseId server.Id) bool {
	t.Helper()
	for _, part := range userLife3HoldParts(t, ctx, networkId, caseId) {
		header, rows, err := model.ReadHoldCopyPart(part, model.DefaultAbuseHoldCopySettings())
		if err != nil {
			t.Fatal(err)
		}
		if header.Table == "transfer_contract" && len(rows) != 0 {
			return true
		}
	}
	return false
}

// Requires the production of a Community network: every section of the metadata list once, the store's five empty with
// the reason, and the others with allowed fields alone, of Dana's account, her two devices and her NAS's listener.
func (self *life3Store) requireProduction(ctx context.Context, t testing.TB, production *model.AbuseProduction, caseId server.Id, contractsCopied bool) {
	t.Helper()
	nasId, phoneId := self.world.Nas.Binding.SidecarId.String(), self.world.Phone.app.Core().Identity().SidecarId.String()
	kindCounts := map[string]int{}
	sidecarIds, storeListeners := []string{}, []string{}
	names := map[string]bool{}
	for _, section := range production.Sections {
		rows, known := userLife3DesignRowsKVs[section.Name]
		if !known || names[section.Name] || section.NetworkId != self.world.Network.NetworkId || !slices.Equal(section.Rows, rows) {
			t.Fatalf("the production's section %q is not one of the metadata list's for this network", section.Name)
		}
		names[section.Name] = true
		if slices.Contains([]string{"reach_graph", "push_history", "drops", "request_log", "group_membership"}, section.Name) {
			if section.State != model.AbuseProductionStateNoStoreHeld || section.Reason == "" || len(section.Records) != 0 {
				t.Errorf("section %s of a Community network says %s with %d records", section.Name, section.State, len(section.Records))
			}
			continue
		}
		if section.State != model.AbuseProductionStateExported {
			t.Errorf("section %s says %s: %s", section.Name, section.State, section.Reason)
		}
		if section.Name == "contracts" && (contractsCopied || section.Reason != "" && life3ContractsCopied(ctx, t, section.NetworkId, caseId)) {
			// the hold keeps copies of contract rows, from before this production or since, and the section says so
			if !strings.HasPrefix(section.Reason, "a hold of the network keeps copies of these rows") {
				t.Errorf("section %s says %q, though the hold keeps copies of its rows", section.Name, section.Reason)
			}
		} else if section.Reason != "" {
			t.Errorf("section %s says %s: %s", section.Name, section.State, section.Reason)
		}
		for _, record := range section.Records {
			fields, ok := record.(map[string]any)
			if !ok {
				t.Fatalf("section %s holds no object: %T", section.Name, record)
			}
			kind, _ := fields["kind"].(string)
			allowed := life3StoreFields[kind]
			for field := range fields {
				if !slices.Contains(allowed, field) {
					t.Errorf("section %s says %q of a %q, which the metadata list does not name for it", section.Name, field, kind)
				}
			}
			kindCounts[kind]++
			switch kind {
			case "network":
				if fields["tier"] != string(model.NetworkTierFree) || fields["network_name"] != self.world.Network.Name {
					t.Errorf("the production names network %v on %v", fields["network_name"], fields["tier"])
				}
			case "identity":
				sidecarId, _ := fields["sidecar_id"].(string)
				sidecarIds = append(sidecarIds, sidecarId)
			case "case":
				if fields["case_id"] != caseId.String() {
					t.Errorf("the production names case %v", fields["case_id"])
				}
			case "socket_registration":
				if fields["name"] == sidecar.SocketStoreName {
					sidecarId, _ := fields["sidecar_id"].(string)
					storeListeners = append(storeListeners, sidecarId)
				}
			}
		}
	}
	if len(names) != len(userLife3DesignRowsKVs) {
		t.Errorf("the production has %d of the metadata list's %d sections", len(names), len(userLife3DesignRowsKVs))
	}
	slices.Sort(sidecarIds)
	if want := slices.Sorted(slices.Values([]string{nasId, phoneId})); !slices.Equal(sidecarIds, want) {
		t.Errorf("the production names the devices %v, want %v", sidecarIds, want)
	}
	if len(storeListeners) == 0 || slices.ContainsFunc(storeListeners, func(id string) bool { return id != nasId }) {
		t.Errorf("the production names %v as holding the network's store, want %s alone", storeListeners, nasId)
	}
	if kindCounts["network"] != 1 || kindCounts["user"] != 1 || kindCounts["sign_in"] == 0 || kindCounts["case"] != 1 || kindCounts["binding"] < 2 {
		t.Errorf("the production holds %v", kindCounts)
	}
	// no name of a repo or a path of Dana's, under any field
	body, err := json.Marshal(production)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{life3StoreFirstPath, life3StoreLaterPath, self.repoId.String()} {
		if strings.Contains(string(body), path) {
			t.Errorf("the production holds %s", path)
		}
	}
}

// What the shared close reads: Dana's two files at one version each, by her phone, on her NAS alone.
func (self *life3Store) arrangeClose(closing *caseClose, body string, laterBody string) {
	world := self.world
	core := world.Phone.app.Core()
	repo := core.EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
	screens := closing.Screens()
	for path, text := range map[string]string{life3StoreFirstPath: body, life3StoreLaterPath: laterBody} {
		screens.Reads("phone", path, func(ctx context.Context) (string, error) {
			var content strings.Builder
			_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &content)
			return content.String(), err
		})
		screens.Says("phone", path, text)
	}
	closing.expect(&caseNetwork{
		network: world.Network, client: core.ConfigFollower().Client(), community: true,
		deviceNames: map[sidecar.Id]string{world.Nas.Binding.SidecarId: "nas", core.Identity().SidecarId: "phone"},
		files: []*caseRepoFile{
			{repo: repo, path: life3StoreFirstPath, versions: []*caseFileWrite{{"phone", len(body)}}},
			{repo: repo, path: life3StoreLaterPath, versions: []*caseFileWrite{{"phone", len(laterBody)}}},
		},
		statements: []string{"indexer_set by nas", "sidecar_admit by nas", "repo_create by phone", "repo_grant by phone"},
	})
}
