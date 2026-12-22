//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A phone's signed child binding is not a first owner's authority over a hosted
// network, whose genesis api holds. On an island the phone signs its own
// (user_start_island_test.go).
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// The phone of a network on a compute plan gets a bound child and reads the empty
// production log on each app open. It may not treat either fact as permission to create a
// recovery code or make itself an owner.
func TestStart1HostedSdkChildRemainsUnadmittedWithoutGenesis(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		mailbox := newUserStart1SignupMailbox(t)
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) { settings.NetworkCount = 0 })
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 2*time.Minute)
		defer cancel()
		network, credential := signUpUserStart1(ctx, t, world, space, mailbox)
		if model.NetworkTierOfFresh(ctx, network.NetworkId) != model.NetworkTierFree {
			t.Fatal("the newly verified account did not start on Community")
		}
		if err := sidecart3.GrantComputePlan(ctx, network.NetworkId, 30*24*time.Hour); err != nil {
			t.Fatalf("put the account on a compute plan: %v", err)
		}
		requireUserEnrollmentCount(ctx, t, network.NetworkId, userEnrollmentCount{})
		assertUserStart1NoAuthority(ctx, t, network.NetworkId)

		api := world.T3().Api()
		var configWrites atomic.Int64
		reads := observeUserStart1FirstUse(ctx, api, network, &configWrites)
		defer api.SetApiHook(nil)
		presence := &userStart1UnadmittedPresence{}
		openApp := func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocal(phone.space, phone.keyStore, presence, phone.settings)
			if err != nil {
				t.Fatal("open the native SDK app")
			}
			return app
		}
		phone := openUserSdkPhoneWithApp(ctx, t, space, credential, openApp, sdk.SidecarComponentEvs)
		defer phone.close(t)
		want := userEnrollmentCount{identities: 1, bindings: 1, children: 1}
		requireUserEnrollmentCount(ctx, t, network.NetworkId, want)
		first := checkUserStart1UnadmittedPhone(ctx, t, phone, reads)
		assertUserStart1NoAuthority(ctx, t, network.NetworkId)

		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the app before restart: %v", err)
		}
		// A fresh witness and the new core's own follower are both required.
		reads = observeUserStart1FirstUse(ctx, api, network, &configWrites)
		phone.app = openApp(t, phone)
		s12SdkResult(ctx, t, "unlock after restart", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
		reopened := checkUserStart1UnadmittedPhone(ctx, t, phone, reads)
		if reopened.NetworkId != first.NetworkId || reopened.SidecarId != first.SidecarId || reopened.ClientId != first.ClientId ||
			reopened.Generation != first.Generation || !bytes.Equal(reopened.IdentityPublicKey, first.IdentityPublicKey) ||
			!bytes.Equal(reopened.ClientPublicKey, first.ClientPublicKey) {
			t.Fatal("restart did not recover the same unadmitted phone and its generation")
		}
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the restarted app: %v", err)
		}
		phone.app = nil
		requireUserEnrollmentCount(ctx, t, network.NetworkId, want)
		assertUserStart1NoAuthority(ctx, t, network.NetworkId)
		if configWrites.Load() != 0 || presence.signs.Load() != 0 {
			t.Fatal("the unadmitted app attempted a config write or a presence signature")
		}
	})
}

// This presence sentinel records attempts, without signing or retaining input.
// The no-anchor refusal must happen before using it.
type userStart1UnadmittedPresence struct {
	signs atomic.Int64
}

// There is no platform key to attest on this path.
func (self *userStart1UnadmittedPresence) GetAttestation() string { return "" }

// Records the attempt without a platform prompt or any signed output.
func (self *userStart1UnadmittedPresence) SignWithPresence(string) string {
	self.signs.Add(1)
	return ""
}

// The successful read retains only the verified child's public ids.
type userStart1FirstUseRead struct {
	networkId      server.Id
	clientId       server.Id
	parentClientId server.Id
}

// Witness the actual production handler without altering its response.
func observeUserStart1FirstUse(ctx context.Context, api *sidecart3.T3Api, network *sidecart3.T3Network,
	configWrites *atomic.Int64) <-chan userStart1FirstUseRead {
	reads := make(chan userStart1FirstUseRead, 1)
	api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		if request.Method != http.MethodGet && strings.HasPrefix(request.URL.Path, "/network/config/") {
			configWrites.Add(1)
		}
		reply, err := serve()
		if err != nil || reply == nil || reply.StatusCode != http.StatusOK || request.Method != http.MethodGet ||
			request.URL.Path != "/network/config/projection" || request.URL.Query().Get("after") != "0" {
			return reply, err
		}
		bearer, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
		if !ok {
			return reply, err
		}
		claims, parseErr := session.ParseByJwt(ctx, bearer)
		if parseErr == nil && claims != nil && claims.NetworkId == network.NetworkId && claims.UserId == network.OwnerUserId &&
			claims.ClientId != nil && claims.RootClientId != nil && claims.StrictExp && claims.AdminRefused {
			select {
			case reads <- userStart1FirstUseRead{networkId: claims.NetworkId, clientId: *claims.ClientId, parentClientId: *claims.RootClientId}:
			default:
			}
		}
		return reply, err
	})
	return reads
}

// The child presented on the wire is the same device the SDK holds. The
// public recovery call then reaches the no-anchor guard, not a feature gate.
func checkUserStart1UnadmittedPhone(ctx context.Context, t testing.TB, phone *userSdkPhone,
	reads <-chan userStart1FirstUseRead) *sidecar.SidecarIdentity {
	t.Helper()
	var read userStart1FirstUseRead
	select {
	case read = <-reads:
	case <-ctx.Done():
		t.Fatal("the phone did not complete an authenticated first-use projection read")
	}
	core := phone.app.Core()
	if core == nil {
		t.Fatal("the SDK app has no native core")
	}
	identity := core.Identity()
	publicId, parentId := phone.app.GetSidecarId(), phone.device.GetClientId()
	if identity == nil || identity.Generation != 1 || !core.Paired() ||
		read.networkId != server.Id(identity.NetworkId) || read.clientId != server.Id(identity.ClientId) ||
		publicId == nil || publicId.String() != identity.SidecarId.String() || parentId == nil ||
		parentId.String() != read.parentClientId.String() || read.parentClientId == read.clientId {
		t.Fatal("the first-use read did not come from the verified account's bound phone child")
	}
	view := model.GetSidecarIdentityByClient(ctx, read.networkId, read.clientId)
	if view == nil || view.Status != model.SidecarIdentityStatusActive || view.NetworkId != read.networkId ||
		view.SidecarId != server.Id(identity.SidecarId) {
		t.Fatal("the server did not hold the child's identity binding")
	}
	binding, err := sidecar.VerifySidecarIdentityBinding(view.Binding)
	if err != nil || binding == nil || binding.NetworkId != identity.NetworkId || binding.SidecarId != identity.SidecarId ||
		binding.ClientId != identity.ClientId || binding.Generation != identity.Generation ||
		!bytes.Equal(binding.IdentityPublicKey, identity.IdentityPublicKey) || !bytes.Equal(binding.ClientPublicKey, identity.ClientPublicKey) {
		t.Fatal("the stored generation-one signatures did not bind the phone's two public keys")
	}
	// An in-flight request from the closed app cannot report the result in
	// this core. Wait for this instance's own follower to process no genesis.
	userRecoveryWait(ctx, t, "this app's first-use follower to see no genesis", func() (bool, error) {
		if follower := core.ConfigFollower(); follower != nil {
			status := follower.Status()
			return status.State == sidecar.SidecarConfigFollowerAnchoring && status.Reason == "api serves no genesis yet", nil
		}
		return false, nil
	})
	if follower := core.ConfigFollower(); follower == nil || follower.Client() != nil || core.Admitted() {
		t.Fatal("the bound child's real follower must have no standing or installed admission")
	}
	anchorNetworkId, genesis, anchorErr := core.RecoveryAnchor()
	if anchorNetworkId != (sidecar.Id{}) || len(genesis) != 0 || !errors.Is(anchorErr, sidecar.ErrRecoveryBindingNotReady) {
		t.Fatal("the online child had a recovery anchor or did not reach the no-anchor guard")
	}
	approvals := phone.app.GetApprovals()
	if approvals == nil {
		t.Fatal("the SDK app has no approvals surface")
	}
	refused := make(chan bool, 1)
	approvals.CreateRecoveryCode(s12SdkCallback(func(result *sdk.SidecarResult, err error) {
		correct := err == nil && result != nil && !result.Ok && result.Code == sdk.SidecarCodeFailedPrecondition &&
			result.Value == "" && result.Message == anchorErr.Error()
		if result != nil {
			result.Value = ""
		}
		refused <- correct
	}))
	select {
	case correct := <-refused:
		if !correct {
			t.Fatal("the recovery-code call did not refuse for lack of a genesis anchor without returning words")
		}
	case <-ctx.Done():
		t.Fatal("the SDK recovery-code call did not answer")
	}
	if anchor, err := core.Anchor(); anchor != nil || !errors.Is(err, sidecar.ErrSidecarStoreAbsent) || core.Admitted() {
		t.Fatal("the child's recovery call left an anchor or signed standing")
	}
	return identity
}

// Read authoritative hosted stores independently of the SDK's local answers.
func assertUserStart1NoAuthority(ctx context.Context, t testing.TB, networkId server.Id) {
	t.Helper()
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		t.Fatal("the fixture's production sequencer is unavailable")
	}
	read, err := sequencer.Read(ctx, networkId, 0)
	if err != nil || read == nil || len(read.SignedGenesis) != 0 || len(read.Entries) != 0 || len(read.Rows) != 0 ||
		read.Tip != nil || read.More {
		t.Fatal("the child's flow did not leave the authoritative config log empty")
	}
	head, err := model.GetNetworkAclHead(ctx, networkId)
	if err != nil || head != nil {
		t.Fatal("the child's flow did not leave the authoritative ACL absent")
	}
}
