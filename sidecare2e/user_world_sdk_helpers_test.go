//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Shared SDK fixture helpers for tests with platform-specific hosts. The callers
// check the private loopback environment before opening a public SDK fixture.
package sidecare2e

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// The signed admission and the reader key must both be visible before the laptop
// forms a new group for content read by the phone.
func userFindAdmitPhone(ctx context.Context, t testing.TB, owner *sidecart3.T3Device, phone *sdk.Sidecar) {
	t.Helper()
	userAdmitCore(ctx, t, owner, phone.Core())
}

// Admits a device that has opened its member replica, whatever runs it, and waits until it holds the network's config
// and has signed its reader key.
func userAdmitCore(ctx context.Context, t testing.TB, owner *sidecart3.T3Device, phone *sidecar.Sidecar) {
	t.Helper()
	userAdmitCoreTold(ctx, t, owner, phone, nil)
}

// The same, where owner is told want of the approval: nil, or sidecar.ErrSidecarActPending where a chaos run loses api's
// answer to it. That decision is made too, and owner's device posts the same statements again on its own.
func userAdmitCoreTold(ctx context.Context, t testing.TB, owner *sidecart3.T3Device, phone *sidecar.Sidecar, want error) {
	t.Helper()
	identity := phone.Identity()
	if identity == nil || identity.SidecarId == owner.Sidecar().Identity().SidecarId ||
		identity.ClientId == owner.Sidecar().Identity().ClientId {
		t.Fatal("the phone has no independent identity")
	}
	approval, err := owner.Sidecar().OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: identity.SidecarId, MemberId: owner.MemberId, IdentityPublicKey: identity.IdentityPublicKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.Sidecar().DecideApproval(ctx, approval, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); !errors.Is(err, want) {
		t.Fatalf("approve the phone on the laptop: %v, want %v", err, want)
	}
	if _, err := phone.ConfigFollower().WaitStanding(ctx); err != nil {
		t.Fatalf("the phone's verified configuration did not stand: %v", err)
	}
	config := owner.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	state := config.State()
	configRepo, err := sidecar.IdFromBytes(state.Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	gkmArgs, err := owner.Sidecar().GkmApiArgs()
	if err != nil {
		t.Fatal(err)
	}
	gkm, err := sidecar.NewGkmApi(gkmArgs)
	if err != nil {
		t.Fatal(err)
	}
	gkm.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: configRepo, Role: sidecar.GkmScopeRoleRead}})
	awaitPassiveVaultT3(t, ctx, "the phone's signed reader key", func(ctx context.Context) (bool, error) {
		signed, err := gkm.ReaderKey(ctx, identity.SidecarId)
		if err != nil || signed == nil {
			return false, err
		}
		_, err = sidecar.GkmAdmittedReaderKey(state, signed, identity.SidecarId, time.Now().UnixMilli())
		return err == nil, err
	})
}

// The approval gate that core, an app's own, hosts over its network's config as ur daemon does on a computer, once it
// stands (DESIGN.md 5.4, 16.6; owner decision 1423). The core puts it in place, reads its answers and takes it down.
func awaitUserAppGate(ctx context.Context, t testing.TB, core *sidecar.Sidecar) *sidecar.ApprovalGate {
	t.Helper()
	var gate *sidecar.ApprovalGate
	userRecoveryWait(ctx, t, "the approval gate of the app's own core", func() (bool, error) {
		var err error
		gate, err = core.ApprovalGate()
		return err == nil, err
	})
	return gate
}

// Lets core, a device and member's first, in by link, the whole invitation that person made in inviter's app, shown as
// shownOn's: the device asks to join, and they compare its number on the app that made the link and approve it there. No
// other device lets a member's first one in (DESIGN.md 7.5, 8.5; owner decision 1126).
func letInUserByInvite(ctx context.Context, t testing.TB, person *casePerson, shownOn string, inviter *sdk.Sidecar, link string, member *WorldTeamMember, core *sidecar.Sidecar) {
	t.Helper()
	invite, err := sidecar.ParseMemberInvite(link, nil)
	if err != nil {
		t.Fatalf("%s's invitation: %v", member.Name, err)
	}
	if err := core.AskToJoin(ctx, invite, member.MemberId, false); err != nil {
		t.Fatalf("%s's device asks to join: %v", member.Name, err)
	}
	approveUserJoin(ctx, t, person, shownOn, inviter, core.Identity().IdentityPublicKey)
}

// The person who made an invitation approves the device that asks to join by it, whose identity key is identityPublicKey,
// once the app that made it shows the device's own number.
func approveUserJoin(ctx context.Context, t testing.TB, person *casePerson, shownOn string, inviter *sdk.Sidecar, identityPublicKey []byte) *sdk.SidecarApprovalItem {
	t.Helper()
	anchor, err := inviter.Core().LogAnchor()
	if err != nil {
		t.Fatal(err)
	}
	number, err := sidecar.SafetyNumber(anchor.GenesisSha256, bridge.SigningKeyHash(identityPublicKey))
	if err != nil {
		t.Fatal(err)
	}
	return person.approve(ctx, t, shownOn, inviter, &casePersonCard{Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{number}})
}

// An SDK EVS read returns the exact path version the person opened.
func userFindRead(ctx context.Context, t testing.TB, evs *sdk.SidecarEvs, repo *sdk.Id, path string, version int64) *sdk.SidecarBytes {
	t.Helper()
	type result struct {
		file *sdk.SidecarBytes
		err  error
	}
	answer := make(chan result, 1)
	callback := userFindBytesCallback(func(file *sdk.SidecarBytes, err error) {
		answer <- result{file: file, err: err}
	})
	if version > 0 {
		evs.ReadVersion(repo, path, version, callback)
	} else {
		evs.ReadHead(repo, path, callback)
	}
	select {
	case reply := <-answer:
		if reply.err != nil || reply.file == nil {
			t.Fatalf("read %s on the phone: %v", path, reply.err)
		}
		if !reply.file.Ok {
			t.Fatalf("read %s on the phone: %s (%s)", path, reply.file.Message, reply.file.Code)
		}
		return reply.file
	case <-ctx.Done():
		t.Fatalf("read %s on the phone: %v", path, ctx.Err())
		return nil
	}
}

// Carries the app's one terminal EVS reply to the test.
type userFindBytesCallback func(*sdk.SidecarBytes, error)

// Forwards a terminal EVS callback to the awaiting read.
func (self userFindBytesCallback) Result(file *sdk.SidecarBytes, err error) {
	self(file, err)
}

// Attach the SDK to a temporary daemon that serves this test's local methods.
func net6SdkApp(t testing.TB, ctx context.Context, running *sidecar.Sidecar, methods []*sidecar.DaemonMethod) *sdk.Sidecar {
	t.Helper()
	directory, err := os.MkdirTemp("", "net6-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	const instance = "dev-listeners"
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, StateDirectory: directory, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, sidecar.DaemonAppGroupSocketName(instance)),
		Local:      sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close %s daemon: %v", instance, err)
		}
	})
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		t.Fatal(err)
	}
	for _, method := range methods {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance, settings.DaemonSocketDir = instance, directory
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return app
}

// A private vault read can be refused at the EVS scope gate or earlier when
// the client asks OAuth for the GKM/EVS service token for that read.
func userCloudVaultReadScopeRefused(err error) bool {
	if sidecar.IsEvsRefusal(err, protocol.EvsRefusalCode_EVS_REFUSAL_SCOPE) {
		return true
	}
	var exchangeErr *sidecar.SidecarApiError
	return errors.As(err, &exchangeErr) && exchangeErr.Route == "POST /oauth/token" &&
		exchangeErr.Status == http.StatusBadRequest && exchangeErr.Code == "invalid_scope"
}
