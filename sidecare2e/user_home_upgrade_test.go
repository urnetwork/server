//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// HOME-7 uses the normal Pro purchase, refund, quota and EVS paths. The
// scenario coordinates two disposable stores and their handoff because the
// Community storage routes, config adoption and migration wizard are pending.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

var errUserHomeUpgradePlan = errors.New("the destination plan is no longer active")

// Sam buys Pro through a signed synthetic App Store subscription. A refund
// interrupts the first move, then the hosted quota refuses the next attempt.
// After successful signed readback, each source hands off to hosted EVS.
func TestE2eUserHome7PrivateProStorageHandoff(t *testing.T) {
	runUserHomeUpgrade(t, false)
}

// Preserves acknowledged history through a graceful hosted interruption and
// continues the signed file from the phone after the source disks hand off.
func TestE2eUserHome7(t *testing.T) {
	runUserHomeUpgrade(t, true)
}

// Shares the local sources, synthetic purchase, and hosted handoff.
func runUserHomeUpgrade(t *testing.T, interrupted bool) {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatal("the private upgrade fixture requires a namespace with only loopback up")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		defer worldInstallTeamData(1024 * 1024 * 1024)()
		settings := DefaultWorldSettings()
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.Enforce = true
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		settings.ProSidecarLimits["config_bases_per_min"] = 6000
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
		settings.KeyResyncInterval = time.Second
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "sam-upgrade", 3, nil)
		if err != nil {
			world.FailProgress(t, "open Sam's personal network", err, nil)
		}
		if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
			t.Fatalf("before purchase the personal tier is %s", tier)
		}
		laptop, phone, nas := network.Clients[0], network.Clients[1], network.Clients[2]
		material := configureUserHomeStore(ctx, t, world, network, laptop, phone, nas)
		originalPin := laptop.Follower().VerifiedState().Pin()
		laptopId, phoneId, nasId := laptop.Sidecar().Identity().SidecarId, phone.Sidecar().Identity().SidecarId, nas.Sidecar().Identity().SidecarId
		laptopEvs, err := laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		phoneEvs, err := phone.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		hostedWriter, hostedPhone := laptopEvs.Repo(material.repoId), phoneEvs.Repo(material.repoId)
		ticketKeys := userHomeStoreTicketKeys(ctx, t, world)
		nasRoot := t.TempDir()
		holder := startUserHomeStoreHolder(ctx, t, world, nas, laptop, phone, ticketKeys, material.repoId, nasRoot)
		defer holder.close(t)
		laptopClient := newUserHomeStoreClient(laptop.Sidecar(), nas.Sidecar().Identity())
		defer laptopClient.CloseIdleConnections()

		const nasPath, phonePath = "planner.txt", "planner (phone).txt"
		nasText := strings.Repeat("Sam's signed first-store notebook belongs in the hosted plan.\n", 1800)
		phoneText := strings.Repeat("Sam's phone kept its own copy with different notebook entries.\n", 1750)
		nasObject := sealUserHomeStoreObject(t, material.laptopKey, nasText)
		phoneObject := sealUserHomeStoreObject(t, material.phoneKey, phoneText)
		requireUserHomeStorePut(ctx, t, laptopClient, nasObject, http.StatusCreated)
		phoneRoot := t.TempDir()
		phoneStore := server.NewLocalBlobStore(phoneRoot, userHomeStoreObjectPrefix)
		staged := filepath.Join(t.TempDir(), "sealed")
		if err := os.WriteFile(staged, phoneObject.sealed, 0o600); err != nil {
			t.Fatal(err)
		}
		if created, err := phoneStore.PutIfAbsent(ctx, userHomeUpgradeKey(phoneObject), staged, "application/octet-stream"); err != nil || !created {
			t.Fatalf("place the phone's sealed object on its own disk: %v", err)
		}
		assertUserHomeUpgradeAbsent(ctx, t, hostedPhone, nasPath)
		assertUserHomeUpgradeAbsent(ctx, t, hostedPhone, phonePath)

		storeSettings := computetest.DefaultFakeStoresSettings()
		stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Settings: storeSettings, Seed: t.Name(), Clock: sidecar.RealClock{}})
		if err != nil {
			t.Fatal(err)
		}
		defer stores.Close()
		const productId = "supporter_monthly_26"
		appStore := stores.AppStore
		appSettings := storeSettings.AppStore
		defer handlers.Testing_InstallAppleComputeVerifier(appStore.RootCertificate(), appSettings.BundleId, appSettings.AppAppleId, appSettings.Environment, productId)()
		api := world.T3().Api()
		root := "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, "sam-upgrade", false, false).Testing_Sign()
		buyPro := func() *computetest.FakeAppleTransaction {
			t.Helper()
			transaction, err := appStore.Subscribe(&computetest.FakeApplePurchase{
				ProductId: productId, SubscriptionGroupId: "fixture-pro", AppAccountToken: network.NetworkId.String(), Payer: "Sam fixture buyer", Price: 9990,
			})
			if err != nil {
				t.Fatal(err)
			}
			signed, err := appStore.SignedTransaction(transaction.TransactionId)
			if err != nil {
				t.Fatal(err)
			}
			status, body, err := api.Call(ctx, http.MethodPost, "/subscription/verify-apple-transaction", root, &controller.VerifyAppleTransactionArgs{SignedTransaction: signed})
			report := &controller.VerifyStorePurchaseResult{}
			if err != nil || status != http.StatusOK || json.Unmarshal(body, report) != nil || report.Status != controller.VerifyPurchaseStatusCredited {
				t.Fatalf("report the signed Pro subscription: HTTP %d, status %q, %v", status, report.Status, err)
			}
			if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierPro {
				t.Fatalf("the signed purchase did not activate Pro: %s", tier)
			}
			return transaction
		}

		first := buyPro()
		// Read the NAS over the real socket before the refund arrives at the API.
		stagedNas, err := openUserHomeUpgradePayload(material.laptopKey, nasObject, requireUserHomeStoreGet(ctx, t, laptopClient, nasObject))
		if err != nil || !bytes.Equal(stagedNas, []byte(nasText)) {
			t.Fatalf("stage the old store's authenticated payload: %v", err)
		}
		if err := appStore.Refund(first.TransactionId); err != nil {
			t.Fatal(err)
		}
		refund := appStore.Notifications().Last("REFUND")
		if refund == nil {
			t.Fatal("the fixture store did not send its signed refund")
		}
		status, _, err := api.Call(ctx, http.MethodPost, "/apple/notification", "", json.RawMessage(refund.Body))
		if err != nil || status != http.StatusOK || model.NetworkTierOfFresh(ctx, network.NetworkId) != model.NetworkTierFree {
			t.Fatalf("the real webhook did not end the refunded plan: HTTP %d, %v", status, err)
		}
		if _, err := writeUserHomeUpgrade(ctx, network.NetworkId, hostedWriter, nasPath, stagedNas); !errors.Is(err, errUserHomeUpgradePlan) {
			t.Fatalf("the staged transfer did not pause when the active plan ended: %v", err)
		}
		assertUserHomeUpgradeAbsent(ctx, t, hostedPhone, nasPath)
		requireUserHomeStoreDisk(ctx, t, holder.store, nasObject)
		requireUserHomeStoreDisk(ctx, t, phoneStore, phoneObject)
		t.Log("the signed store refund ended Pro during a staged transfer, and both source disks kept their sealed objects")

		buyPro()
		stored, err := worldNetworkStoredByteCount(ctx, network.NetworkId)
		if err != nil {
			t.Fatal(err)
		}
		limit := model.NetworkStorageLimitByteCount(ctx, network.NetworkId)
		if limit <= stored {
			t.Fatalf("the fixture has no unused initial hosted quota: %d of %d", stored, limit)
		}
		// This small fixture uses the nightly count input to represent the
		// other hosted bytes. The real EVS quota gate handles the write.
		if err := model.SetNetworkStoredByteCount(ctx, network.NetworkId, limit); err != nil {
			t.Fatal(err)
		}
		refusal, err := worldStorageOverLimit(ctx, network.NetworkId)
		if err != nil || refusal == nil {
			t.Fatalf("the hosted quota service did not list the full network: %v", err)
		}
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		_, err = writeUserHomeUpgrade(ctx, network.NetworkId, hostedWriter, nasPath, stagedNas)
		evsError, ok := sidecar.EvsErrorOf(err)
		if !ok || evsError.Code != protocol.EvsRefusalCode_EVS_REFUSAL_QUOTA_LIMIT || evsError.Quota == nil || evsError.Quota.GetLimit() != limit {
			t.Fatalf("the over-limit hosted write did not return the actual storage refusal: %v", err)
		}
		assertUserHomeUpgradeAbsent(ctx, t, hostedPhone, nasPath)
		requireUserHomeStoreDisk(ctx, t, holder.store, nasObject)
		requireUserHomeStoreDisk(ctx, t, phoneStore, phoneObject)
		if err := model.SetNetworkStoredByteCount(ctx, network.NetworkId, stored); err != nil {
			t.Fatal(err)
		}
		if refusal, err := worldStorageOverLimit(ctx, network.NetworkId); err != nil || refusal != nil {
			t.Fatalf("hosted quota did not clear after space returned: %v", err)
		}
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}

		ack, err := writeUserHomeUpgrade(ctx, network.NetworkId, hostedWriter, nasPath, stagedNas)
		if err != nil || ack == nil {
			t.Fatalf("publish the NAS file through the normal hosted EVS writer: %v", err)
		}
		if interrupted {
			block := world.Block(WorldBlockEvs)
			runs := block.RunCount()
			if err := world.Stop(WorldBlockEvs); err != nil {
				t.Fatalf("drain hosted EVS after the NAS write was acknowledged: %v", err)
			}
			if _, available := block.Status(); available {
				t.Fatal("hosted EVS remained available after the drain")
			}
			phoneNas := newUserHomeStoreClient(phone.Sidecar(), nas.Sidecar().Identity())
			defer phoneNas.CloseIdleConnections()
			original := requireUserHomeStoreGet(ctx, t, phoneNas, nasObject)
			requireUserHomeStoreContent(t, material.phoneKey, nasObject, original, nasText)
			requireUserHomeStoreDisk(ctx, t, holder.store, nasObject)
			requireUserHomeStoreDisk(ctx, t, phoneStore, phoneObject)
			if err := world.Start(WorldBlockEvs); err != nil || block.RunCount() != runs+1 {
				t.Fatalf("start a new hosted EVS run on the acknowledged store: %v", err)
			}
		}
		nasRead := assertUserHomeUpgradeFile(ctx, t, hostedPhone, nasPath, nasText, ack, laptopId)
		if interrupted {
			if nasRead.HeadVersion != ack.Version {
				t.Fatal("the recovered hosted head did not stand at the original acknowledgement")
			}
			t.Log("the phone read the old signed NAS socket through the hosted drain, then verified the exact pre-drain acknowledgement before retiring the source")
		}
		requireUserHomeStoreDisk(ctx, t, phoneStore, phoneObject)
		assertUserHomeUpgradeAbsent(ctx, t, hostedPhone, phonePath)
		// The old NAS can go away only after the phone verifies the new signed
		// write. The still-unmoved phone source lives on its separate disk.
		holder.close(t)
		if err := os.Remove(filepath.Join(nasRoot, filepath.FromSlash(userHomeUpgradeKey(nasObject)))); err != nil {
			t.Fatal(err)
		}
		requireUserHomeStoreOffline(ctx, t, laptopClient, nasObject)
		assertUserHomeUpgradeFile(ctx, t, hostedPhone, nasPath, nasText, ack, laptopId)

		sealedPhone, err := readUserHomeUpgradeLocal(ctx, phoneStore, phoneObject)
		if err != nil {
			t.Fatal(err)
		}
		stagedPhone, err := openUserHomeUpgradePayload(material.phoneKey, phoneObject, sealedPhone)
		if err != nil || !bytes.Equal(stagedPhone, []byte(phoneText)) {
			t.Fatalf("open the separate phone copy: %v", err)
		}
		// Both sources called this planner.txt. In the absence of the clash
		// UI, the scenario supplies Sam's explicit keep-both destination.
		phoneAck, err := writeUserHomeUpgrade(ctx, network.NetworkId, hostedPhone, phonePath, stagedPhone)
		if err != nil || phoneAck == nil || phoneAck.Version != ack.Version+1 {
			t.Fatalf("publish the phone copy without overwriting the first move: %v", err)
		}
		assertUserHomeUpgradeFile(ctx, t, hostedWriter, nasPath, nasText, ack, laptopId)
		assertUserHomeUpgradeFile(ctx, t, hostedWriter, phonePath, phoneText, phoneAck, phoneId)
		if err := os.Remove(filepath.Join(phoneRoot, filepath.FromSlash(userHomeUpgradeKey(phoneObject)))); err != nil {
			t.Fatal(err)
		}
		requireUserHomeStoreDisk(ctx, t, phoneStore)
		t.Log("after the storage refusal cleared, each source handed off only after independent signed readback, preserving both files")
		latestNas, latestNasText, latestNasSigner := ack, nasText, laptopId
		if interrupted {
			latestNasText += "Sam added the first shared notebook edit from the phone.\n"
			latestNas = writeUserHomeUpgradeDuringRestart(ctx, t, world, network.NetworkId, hostedPhone, nasPath, []byte(latestNasText))
			latestNasSigner = phoneId
			if latestNas.Version != phoneAck.Version+1 || latestNas.PathVersion != ack.PathVersion+1 || latestNas.PushId == ack.PushId {
				t.Fatal("the resumed phone edit did not extend the original file exactly once")
			}
			checkUserHomeUpgradeResumedHistory(ctx, t, hostedWriter, nasRead.RefId, nasPath, nasText, ack, laptopId,
				latestNasText, latestNas, latestNasSigner)
			otherRead := assertUserHomeUpgradeFile(ctx, t, hostedWriter, phonePath, phoneText, phoneAck, phoneId)
			if otherRead.RefId != nasRead.RefId || otherRead.HeadVersion != latestNas.Version {
				t.Fatal("the untouched phone copy is absent from the same ref after the resumed edit")
			}
			t.Log("the phone's ordinary edit resumed after the private hosted 503 and committed once. The laptop verified both signed revisions and the untouched phone copy")
		}

		// Verify the same signed policy through the hosted exchange. The NAS
		// may hold sealed socket objects, but it was never a reader of the repo.
		state := phone.Follower().VerifiedState()
		if !state.OnChain(originalPin) || state.Sidecar(laptopId) == nil || state.Sidecar(phoneId) == nil || state.Sidecar(nasId) == nil {
			t.Fatal("the hosted path lost the original verified member-device chain")
		}
		repoScope := "repo:" + material.repoId.String() + ":r"
		resource := api.ServiceOrigin("evs")
		if token, granted, err := phone.Sidecar().GrantedServiceToken(ctx, resource, []string{repoScope}); err != nil || token == "" || !slices.Contains(granted, repoScope) {
			t.Fatalf("the hosted exchange did not grant the approved phone its read scope: %v", err)
		}
		token, granted, err := nas.Sidecar().GrantedServiceToken(ctx, resource, []string{repoScope})
		var denial *sidecar.SidecarApiError
		if token != "" || slices.Contains(granted, repoScope) || !errors.As(err, &denial) || denial.Status != http.StatusBadRequest || denial.Code != "invalid_scope" {
			t.Fatalf("the hosted exchange did not enforce the signed NAS read restriction: %v", err)
		}

		status, body, err := api.Call(ctx, http.MethodPost, "/network/team-create", root, &model.CreateNetworkTeamArgs{NetworkName: worldTeamNetworkName("samteam")})
		team := &model.CreateNetworkTeamResult{}
		if err != nil || status != http.StatusOK || json.Unmarshal(body, team) != nil || team.Error != nil ||
			team.NetworkId == nil || team.MemberId == nil || *team.NetworkId == network.NetworkId {
			t.Fatalf("Sam could not create a separate Team through the real route: HTTP %d, %v", status, err)
		}
		member := model.GetNetworkMemberOfUser(ctx, *team.NetworkId, network.OwnerUserId)
		if member == nil || member.MemberId != *team.MemberId || member.Role != model.NetworkMemberRoleOwner {
			t.Fatal("Sam was not the new Team's persisted first Owner")
		}
		assertUserHomeUpgradeFile(ctx, t, hostedPhone, nasPath, latestNasText, latestNas, latestNasSigner)
		assertUserHomeUpgradeFile(ctx, t, hostedPhone, phonePath, phoneText, phoneAck, phoneId)
	})
}

// The exact immutable source path for the sealed object.
func userHomeUpgradeKey(object *userHomeStoreObject) string {
	return userHomeStoreObjectPrefix + hex.EncodeToString(object.id[:])
}

// Reads the phone's disposable local store independently of the NAS socket.
func readUserHomeUpgradeLocal(ctx context.Context, store server.BlobStore, object *userHomeStoreObject) ([]byte, error) {
	file, err := store.Get(ctx, userHomeUpgradeKey(object))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, int64(len(object.sealed))+1))
}

// Opens the actual source ciphertext before it is written to hosted EVS.
func openUserHomeUpgradePayload(key *sidecar.EvsRepoKey, object *userHomeStoreObject, sealed []byte) ([]byte, error) {
	if sha256.Sum256(sealed) != object.id {
		return nil, errors.New("the source seal did not match the selected object")
	}
	manifest, err := sidecar.NewEvsManifestKey(key)
	if err != nil {
		return nil, err
	}
	fek, err := sidecar.NewEvsFekKey(key)
	if err != nil {
		return nil, err
	}
	segment, err := sidecar.NewEvsSegmentReader(bytes.NewReader(sealed), uint64(len(sealed)), fek)
	if err != nil {
		return nil, err
	}
	header, body, err := segment.OpenRecord(manifest, object.place, object.fileId, nil)
	if err != nil {
		return nil, err
	}
	if header.RecordId != object.recordId || header.Generation != key.Generation() {
		return nil, errors.New("the source carried a different record or generation")
	}
	return io.ReadAll(body)
}

// The scenario's coordinator rechecks the real paid entitlement at the
// transfer boundary, then uses the production signed writer and quota gate.
func writeUserHomeUpgrade(ctx context.Context, networkId server.Id, repo *sidecar.EvsRepo, path string, body []byte) (*sidecar.EvsWriteResult, error) {
	if model.NetworkTierOfFresh(ctx, networkId) != model.NetworkTierPro {
		return nil, errUserHomeUpgradePlan
	}
	return repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: bytes.NewReader(body), Size: int64(len(body))})
}

// The independent hosted client sees no committed file after a blocked move.
func assertUserHomeUpgradeAbsent(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string) {
	t.Helper()
	var body bytes.Buffer
	info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
	if !errors.Is(err, sidecar.ErrEvsPathAbsent) || info != nil || body.Len() != 0 {
		t.Fatalf("hosted file %q was visible before its valid move: %v", path, err)
	}
}

// The other device reads the exact bytes, signed writer and commit identity.
func assertUserHomeUpgradeFile(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string, want string, ack *sidecar.EvsWriteResult, signer sidecar.Id) *sidecar.EvsFileInfo {
	t.Helper()
	var body bytes.Buffer
	file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
	if err != nil || file == nil || file.CommitVersion != ack.Version || file.Version != ack.PathVersion ||
		file.PushId != ack.PushId || file.SignerSidecarId != signer || body.String() != want {
		t.Fatalf("independent signed readback of %s at commit %d: %v", path, ack.Version, err)
	}
	return file
}
