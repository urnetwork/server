//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-4 closes an ordinary hosted personal account while its phone is off.
// The restored app uses its old persistent profile to request a real refresh.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

const userLife4CloseChildEnv = "UR_LIFE4_ACCOUNT_CLOSE_CHILD"
const userLife4CloseStripeToken = "sk_test_life4_empty_account"

// A real public account delete denies the old app when it returns during the
// client retention window. Sam's signed source file has its own portable copy. With chaos the returning app's first
// refresh of its credential fails before it is refused.
func TestE2eUserLife4HostedColdReturnAfterDelete(t *testing.T) {
	requireUserSdkFixture(t)
	if os.Getenv(userLife4CloseChildEnv) != strconv.Itoa(os.Getppid()) {
		run := newUserVariantRun(t, "LIFE-4", userVariantHosted)
		runUserLife4CloseChild(t)
		run.ranInChild()
		return
	}
	run, _ := readUserVariantRun(t, "LIFE-4", userVariantHosted)
	closing := newLife4Close(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		defer server.Vault.PushSimpleResource("stripe.yml", []byte("api:\n  token: "+userLife4CloseStripeToken+"\n"))()
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			settings.KeyResyncInterval = time.Second
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()

		person, err := world.NewPerson(ctx, "sam-cold-account-close")
		if err != nil {
			t.Fatal(err)
		}
		// since entry 23 a hosted store takes a compute plan, which Sam's own account pays for until he closes it
		if err := sidecart3.GrantComputePlan(ctx, person.PersonalNetworkId, 30*24*time.Hour); err != nil {
			t.Fatalf("put Sam's own network on a compute plan: %v", err)
		}
		network, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
			Name: person.Name, NetworkId: person.PersonalNetworkId, OwnerUserId: person.UserId,
			OwnerMemberId: sidecar.Id(person.UserId), Root: person.PersonalRoot,
		})
		if err != nil {
			t.Fatal(err)
		}
		devices, err := network.AddSidecars(ctx, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		laptop := devices[0]
		if err := network.Bootstrap(ctx, laptop); err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, false, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("prepare the personal EVS fixture allowance: %v", err)
		}
		root := strings.TrimPrefix(person.PersonalRoot, "Bearer ")
		phone := openUserSdkPhoneWithRoot(ctx, t, space, root, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		oldPhone := phone.app.Core().Identity()
		writerIdentity := laptop.Sidecar().Identity()
		api := world.T3().Api()
		credential := api.ClientToken(oldPhone.ClientId)
		oldClaims, err := session.ParseByJwt(ctx, credential)
		clientId := server.Id(oldPhone.ClientId)
		if err != nil || oldClaims == nil || oldClaims.ClientId == nil || *oldClaims.ClientId != clientId ||
			oldClaims.NetworkId != person.PersonalNetworkId || oldClaims.UserId != person.UserId {
			t.Fatalf("the admitted SDK phone did not have this personal account's old client credential: %v", err)
		}
		if client := model.GetNetworkClient(ctx, clientId); client == nil || client.NetworkId != person.PersonalNetworkId {
			t.Fatal("the phone's active client did not belong to Sam's account")
		}
		requireUserLife4Identity(ctx, t, api, oldPhone.SidecarId, "Bearer "+credential, true)

		repo, err := network.CreateRepo(ctx, laptop, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		repoId := repo.RepoId()
		grant, err := network.Grant(ctx, laptop, repoId, network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
		if err != nil {
			t.Fatal(err)
		}
		state, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, grant.GetVersion())
		if err != nil || state == nil || !state.OnChain(grant) {
			t.Fatalf("the phone did not verify the signed personal read grant: %v", err)
		}
		const name = "field-notes.txt"
		content := strings.Repeat("Sam exported this signed personal notebook before closing the account.\n", 1000)
		ack, err := repo.Write(ctx, &sidecar.EvsWriteArgs{
			Path: name, Versioning: sidecar.EvsVersioningOn, ForceCheckpoint: true,
			Content: strings.NewReader(content), Size: int64(len(content)),
		})
		if err != nil || ack == nil || ack.PushId == (sidecar.Id{}) || ack.Version != 1 || ack.PathVersion != 1 {
			t.Fatalf("save the signed personal file: %v", err)
		}
		writeKey, err := laptop.Gkm.CurrentRepoKey(ctx, repoId)
		if err != nil || writeKey == nil {
			t.Fatalf("read the writer's signed personal generation: %v", err)
		}
		userRevokeWait(ctx, t, "the phone's independently delivered export key", func() (bool, error) {
			key := phone.app.Core().GkmHeldKey(repoId, writeKey.Generation())
			return key != nil && bytes.Equal(key.Commitment(), writeKey.Commitment()), nil
		})
		sdkRepo, err := sdk.ParseId(repoId.String())
		if err != nil {
			t.Fatal(err)
		}
		read := readUserRevokeFile(ctx, t, phone.app.GetEvs(), sdkRepo, name)
		checkUserRevokeFile(t, read, ack, writerIdentity.SidecarId, content)
		export := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(export, read.Data, 0o600); err != nil {
			t.Fatalf("save the authenticated read outside the app's state directory: %v", err)
		}
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("stop the app while keeping its enrolled profile: %v", err)
		}
		if err := phone.device.CloseAndWait(ctx); err != nil {
			t.Fatalf("stop the offline phone's separate device transport: %v", err)
		}
		before, active := userLife4ClientCounts(ctx, t, network.NetworkId)
		if before < 2 || active != before {
			t.Fatalf("Sam's original clients must remain registered while the phone is off, got %d/%d active", active, before)
		}
		deleteUserLife4ThroughHttp(ctx, t, api, person)
		requireUserLife4Identity(ctx, t, api, oldPhone.SidecarId, "Bearer "+credential, false)
		now := server.NowUtc()
		cleanup := model.RemoveDeletedNetworkData(ctx, &model.DeletedNetwork{
			NetworkId: person.PersonalNetworkId, UserIds: []server.Id{person.UserId},
		}, now, model.DefaultDeletedNetworkCleanupSettings())
		if cleanup.NetworkExists || cleanup.Complete || cleanup.NextClientDueTime == nil || !cleanup.NextClientDueTime.After(now) {
			t.Fatalf("initial cleanup did not keep the closed account's inactive clients until their deadline: %+v", cleanup)
		}
		if retired, active := userLife4ClientCounts(ctx, t, network.NetworkId); retired != before || active != 0 {
			t.Fatalf("cleanup did not retain the account's deactivated clients, got %d retained and %d active", retired, active)
		}
		requireUserLife4ColdClientRetained(ctx, t, person.PersonalNetworkId, clientId)

		if _, available := world.Block(WorldBlockEvs).Status(); !available {
			t.Fatal("the private EVS service must be running for the phone's return")
		}
		over := run.Disturb(t, world, 0, 1, sidecart3.T3ApiFault{Method: http.MethodGet, PathPrefix: "/auth/refresh", Status: run.faultStatus(1), Count: 1})
		patience := 25 * time.Second
		if run.Chaos {
			// the phone asks again once its next dial is refused, which connect holds for up to a minute
			patience += time.Minute + 15*time.Second
		}
		reopenUserLife4ClosedAccount(ctx, t, api, phone, oldClaims, patience)
		over()
		requireUserLife4Identity(ctx, t, api, oldPhone.SidecarId, "Bearer "+credential, false)
		requireUserLife4ColdClientRetained(ctx, t, person.PersonalNetworkId, clientId)
		if retained, active := userLife4ClientCounts(ctx, t, network.NetworkId); retained != before || active != 0 {
			t.Fatalf("the returning phone changed the inactive client census, got %d retained and %d active", retained, active)
		}
		saved, err := os.ReadFile(export)
		if err != nil || string(saved) != content {
			t.Fatalf("reopen the signed source's separate exported copy after the account closes: %v", err)
		}
		lifePlant(world, "Sam's phone", "exported file", string(saved))
		t.Log("the same profile returned and its hosted refresh was refused while its inactive client row was retained. The separately exported copy remained readable")
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Cleanup keeps the exact phone client inactive during its retention window.
func requireUserLife4ColdClientRetained(ctx context.Context, t testing.TB, networkId, clientId server.Id) {
	t.Helper()
	var active bool
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT active FROM network_client WHERE network_id = $1 AND client_id = $2
		`, networkId, clientId).Scan(&active))
	})
	if active {
		t.Fatal("the old phone client is active during the retention window")
	}
}

// Keeps the stock Stripe token cache private to this fixture even when the
// surrounding test command selects payment scenarios too.
func runUserLife4CloseChild(t *testing.T) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	timeout := defaultE2eHostsSettings().CaseTimeout
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	command := exec.CommandContext(ctx, executable, "-test.run=^"+t.Name()+"$", "-test.timeout="+timeout.String(), "-test.v")
	command.SysProcAttr = daemonSession()
	command.Env = append(os.Environ(), userLife4CloseChildEnv+"="+strconv.Itoa(os.Getpid()))
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("isolated account closure: %v\n%s", err, output)
	}
	t.Logf("%s", output)
}

// The public route normally searches exact Stripe metadata even with no
// active subscription. This private fixture answers only that one read.
func deleteUserLife4ThroughHttp(ctx context.Context, t testing.TB, api *sidecart3.T3Api, person *WorldPerson) {
	t.Helper()
	networkId := person.PersonalNetworkId
	snapshot := model.GetRemoveNetworkStoreSnapshot(ctx, networkId)
	if len(snapshot.AppleTransactionIds) != 0 || len(snapshot.PlayPurchaseTokens) != 0 {
		t.Fatal("the private fresh account unexpectedly had an app-store subscription")
	}
	wantQuery := fmt.Sprintf("metadata['network_id']:'%s'", networkId)
	var calls, searches atomic.Int32
	stripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		query := request.URL.Query()
		if request.Method != http.MethodGet || request.URL.Path != "/v1/subscriptions/search" || len(query) != 2 ||
			query.Get("query") != wantQuery || query.Get("limit") != "100" ||
			request.Header.Get("Authorization") != "Bearer "+userLife4CloseStripeToken {
			http.Error(w, "unexpected private Stripe request", http.StatusBadRequest)
			return
		}
		searches.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"object":"search_result","data":[],"has_more":false}`)
	}))
	defer stripe.Close()
	restoreOrigin, err := controller.Testing_UseLoopbackStripeOrigin(stripe.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer restoreOrigin()
	status, body, err := api.Call(ctx, http.MethodPost, "/auth/network-delete", person.PersonalRoot, nil)
	var result controller.NetworkRemoveResult
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &result) != nil || result.Error != nil {
		t.Fatalf("the account's ordinary delete route did not succeed: HTTP %d, %v", status, err)
	}
	if calls.Load() != 1 || searches.Load() != 1 {
		t.Fatal("the account delete did not use exactly the expected no-subscription provider lookup")
	}
	if !model.IsNetworkDeleted(ctx, networkId) || model.GetNetworkUser(ctx, person.UserId) != nil {
		t.Fatal("the acknowledged public deletion left the persona's sign-in or account active")
	}
	t.Log("the authorized public delete route closed the personal account after the private Stripe search found no subscriptions")
}

// Reopens the same on-disk SDK profile. The observer records the ordinary
// API decision for this profile and forwards each request unchanged.
func reopenUserLife4ClosedAccount(ctx context.Context, t testing.TB, api *sidecart3.T3Api, phone *userSdkPhone, old *session.ByJwt, patience time.Duration) {
	t.Helper()
	phase, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	refresh := make(chan int, 1)
	api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		var matches bool
		if request.Method == http.MethodGet && request.URL.Path == "/auth/refresh" {
			bearer, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
			if ok {
				claims, err := session.ParseByJwt(request.Context(), bearer)
				matches = err == nil && claims != nil && claims.ClientId != nil && *claims.ClientId == *old.ClientId &&
					claims.NetworkId == old.NetworkId && claims.UserId == old.UserId
			}
		}
		reply, err := serve()
		if matches && err == nil && reply != nil {
			select {
			case refresh <- reply.StatusCode:
			default:
			}
		}
		return reply, err
	})
	defer api.SetApiHook(nil)
	phone.app = openUserSdkApp(t, phone)
	s12SdkResult(phase, t, "unlock the returned phone's original keychain", func(callback sdk.SidecarResultCallback) {
		phone.app.Unlock("", callback)
	})
	select {
	case status := <-refresh:
		if status != http.StatusUnauthorized && status != http.StatusForbidden {
			t.Fatalf("the reopened phone's actual credential refresh returned HTTP %d", status)
		}
	case <-phase.Done():
		t.Fatalf("the reopened phone did not refresh its original credential: %v", phase.Err())
	}
}
