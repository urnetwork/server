//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// START-4 exercises a person revoking an enrolled device from the laptop app
// against real hosted config, sockets, GKM, EVS, and push services.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"google.golang.org/protobuf/proto"
)

// What a removal does to the keys and records behind the app, on the same enrolled-device fixture as the native
// confirmation test. TestE2eUserStart4 is Dana's own journey.
func TestE2eUserStart4RemovesTheGeneration(t *testing.T) {
	runUserHostedRevoke(t)
}

// A real applicant remains pending until the lost phone attempts its ordinary
// approval action.
type userStart4Approval struct {
	applicant    *sidecar.Sidecar
	approvals    *sdk.SidecarApprovals
	approvalId   *sdk.Id
	closeReplica func()
}

// Supplies a genuine personal admission request and checks that the enrolled
// phone could see and approve it before removal.
func prepareUserStart4Approval(ctx context.Context, t testing.TB, network *WorldNetwork, phone *sdk.Sidecar) *userStart4Approval {
	t.Helper()
	devices, err := network.AddSidecars(ctx, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	applicant := devices[0].Sidecar()
	anchor, err := network.Owner().Sidecar().Anchor()
	if err != nil {
		t.Fatal(err)
	}
	if err := applicant.TrustFirstUse(anchor.GenesisSha256); err != nil {
		t.Fatal(err)
	}
	replica, err := applicant.OpenMemberReplica(ctx)
	if err != nil {
		t.Fatal(err)
	}
	prepared := false
	defer func() {
		if !prepared {
			replica.Close()
		}
	}()
	identity := applicant.Identity()
	safetyNumber, err := applicant.SafetyNumber()
	if identity == nil || err != nil || safetyNumber == "" || applicant.Admitted() {
		t.Fatalf("the fixture applicant was not waiting for admission: %v", err)
	}
	approvalId, err := phone.Core().OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: identity.SidecarId, MemberId: network.MemberId(), IdentityPublicKey: identity.IdentityPublicKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	approvals := phone.GetApprovals()
	pending := approvals.GetPending()
	if pending != nil {
		for i := range pending.Len() {
			item := pending.Get(i)
			if item.ApprovalId != nil && item.ApprovalId.String() == approvalId.String() &&
				item.Kind == sdk.SidecarApprovalKindAdmission && item.SidecarId != nil &&
				item.SidecarId.String() == identity.SidecarId.String() && item.SafetyNumber == safetyNumber &&
				item.Decisions != nil && item.Decisions.Contains(sdk.SidecarDecisionApprove) {
				prepared = true
				return &userStart4Approval{
					applicant: applicant, approvals: approvals, approvalId: item.ApprovalId,
					closeReplica: func() { replica.Close() },
				}
			}
		}
	}
	t.Fatal("the enrolled phone could not see the applicant's authentic pending decision")
	return nil
}

// Tries the same valid pending decision through the retained phone view and
// checks independently that no admission was signed.
func (self *userStart4Approval) checkRevocation(ctx context.Context, t testing.TB, witness *sidecar.ConfigClient, networkId server.Id) {
	t.Helper()
	before, err := model.ConfigTip(ctx, networkId)
	if err != nil {
		t.Fatal(err)
	}
	callback, results := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	decideListedApproval(self.approvals, self.approvalId, sdk.SidecarDecisionApprove, callback)
	select {
	case result := <-results:
		if result.Error != nil || result.Result == nil || result.Result.Ok {
			t.Fatalf("the removed phone did not produce an approval refusal: %v", result.Error)
		}
		switch result.Result.Code {
		case sdk.SidecarCodeApprovalNotEligible, sdk.SidecarCodeApprovalAuthority, sdk.SidecarCodeApprovalUnknown, sdk.SidecarCodeUnavailable:
		default:
			t.Fatalf("the removed phone returned an unexpected approval code %q", result.Result.Code)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	after, err := model.ConfigTip(ctx, networkId)
	if err != nil || !proto.Equal(before, after) {
		t.Fatalf("the removed phone changed the signed config through approval: %v", err)
	}
	if _, err := witness.WaitFor(ctx, after.GetVersion()); err != nil {
		t.Fatal(err)
	}
	if self.applicant.Admitted() || witness.State().SidecarRow(self.applicant.Identity().SidecarId) != nil {
		t.Fatal("the removed phone admitted the applicant")
	}
}

// Commits the laptop app's unsigned preview and observes the resulting signed
// entry through a separate enrolled device.
func confirmUserStart4Revoke(ctx context.Context, t testing.TB, cli *userRevokeCli, owner *sidecar.Sidecar, witness *sidecar.ConfigClient, lostId sidecar.Id, before *bridge.AuthPin) (uint64, time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	t.Setenv("XDG_RUNTIME_DIR", cli.dir)
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = "revoke"
	socketPath, err := sidecar.DaemonSocketPath(settings.Instance)
	if err != nil || socketPath != filepath.Join(cli.dir, "ur", "revoke.sock") {
		t.Fatalf("the SDK would use another laptop control socket: %v", err)
	}
	identity := owner.Identity()
	err = cli.daemon.RegisterMethod(&sidecar.DaemonMethod{
		Name: "status",
		Handler: func(_ context.Context, _ *sidecar.DaemonCall) (any, error) {
			status := owner.Status()
			network := map[string]any{
				"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId,
				"state": status.State, "reason": status.Reason, "generation": status.Generation,
			}
			return map[string]any{
				"state": status.State, "reason": status.Reason, "generation": status.Generation,
				"networks": []map[string]any{network},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := app.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close the laptop app: %v", err)
		}
	}()
	awaitUserSdkState(ctx, t, app, sidecar.SidecarStateOnline, "")
	if id := app.GetSidecarId(); id == nil || id.String() != identity.SidecarId.String() {
		t.Fatal("the laptop app did not open the already enrolled daemon")
	}
	approvals := app.GetApprovals()
	devices := approvals.GetDevices()
	var lostDevice *sdk.SidecarDevice
	if devices != nil {
		for i := range devices.Len() {
			device := devices.Get(i)
			if device.SidecarId != nil && device.SidecarId.String() == lostId.String() {
				lostDevice = device
				break
			}
		}
	}
	if lostDevice == nil || lostDevice.This || lostDevice.State != sdk.SidecarDeviceLive {
		t.Fatal("the laptop's device list did not show the live lost phone")
	}
	callback, plans := connect.NewBlockingApiCallback[*sdk.SidecarRevokePlan](ctx)
	approvals.PreviewRevokeDevice(lostDevice.SidecarId, sdk.SidecarRevokeLost, 0, 0, callback)
	var plan *sdk.SidecarRevokePlan
	select {
	case result := <-plans:
		if result.Error != nil || result.Result == nil {
			t.Fatalf("preview removal in the laptop app: %v", result.Error)
		}
		plan = result.Result
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if plan.Code != "" || plan.PlanId == nil || plan.SidecarId == nil || plan.SidecarId.String() != lostId.String() ||
		plan.Name != lostDevice.Name || plan.Reason != sdk.SidecarRevokeLost || plan.Signatures != 1 || plan.Presence || plan.SinceN != 0 {
		t.Fatalf("the preview did not identify the same phone and single-app lost-device decision: %s", plan.Code)
	}
	if tip, err := model.ConfigTip(ctx, server.Id(identity.NetworkId)); err != nil || !proto.Equal(tip, before) {
		t.Fatalf("previewing the plan changed the signed config: %v", err)
	}
	entries := make(chan *sidecar.SidecarAuthorityEntry, 1)
	unsubscribe := witness.AddEntryCallback(func(entry *sidecar.SidecarAuthorityEntry) {
		if !entry.Applied || entry.Signed.GetType() != uint32(bridge.SignedType_SIGNED_SIDECAR_REVOKE) {
			return
		}
		revoke := &bridge.SidecarRevoke{}
		if proto.Unmarshal(entry.Signed.GetBody(), revoke) == nil && bytes.Equal(revoke.GetSidecarId(), lostId.Bytes()) {
			select {
			case entries <- entry:
			default:
			}
		}
	})
	defer unsubscribe()
	answer, results := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	confirmedAt := time.Now()
	approvals.RevokeDevice(plan.PlanId, nil, answer)
	var position uint64
	select {
	case result := <-results:
		if result.Error != nil || result.Result == nil || !result.Result.Ok {
			t.Fatalf("the laptop app did not confirm the previewed removal: %v", result.Error)
		}
		position, err = strconv.ParseUint(result.Result.Value, 10, 64)
		if err != nil || position <= before.GetVersion() {
			t.Fatalf("the laptop app did not report a new signed revoke position: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := witness.WaitFor(ctx, position); err != nil {
		t.Fatalf("the witness did not read app-confirmed removal: %v", err)
	}
	select {
	case entry := <-entries:
		revoke := &bridge.SidecarRevoke{}
		if err := proto.Unmarshal(entry.Signed.GetBody(), revoke); err != nil || entry.Pin.GetVersion() != position ||
			revoke.GetReason() != bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST || revoke.GetSinceN() != 0 ||
			len(entry.Signers) != 1 || entry.Signers[0].SidecarId != identity.SidecarId {
			t.Fatalf("the independently verified statement differs from the confirmed lost-device preview: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return position, confirmedAt
}

// Verifies the hosted rotation record and derives the exact signed holder set.
func checkUserStart4Generation(ctx context.Context, t testing.TB, owner *sidecar.Sidecar, repoId sidecar.Id, previous, current *sidecar.EvsRepoKey, lostId, witnessId sidecar.Id) {
	t.Helper()
	args, err := owner.GkmApiArgs()
	if err != nil {
		t.Fatal(err)
	}
	api, err := sidecar.NewGkmApi(args)
	if err != nil {
		t.Fatal(err)
	}
	api.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: repoId, Role: sidecar.GkmScopeRoleRead}})
	reply, err := api.Generations(ctx, repoId, current.GroupId(), previous.Generation())
	if err != nil || len(reply.GetGenerations()) != 1 || current.Generation() != previous.Generation()+1 {
		t.Fatalf("the hosted group did not serve exactly one fresh removal generation: %v", err)
	}
	config := owner.ConfigFollower().Client()
	if _, err := config.WaitFor(ctx, current.Auth().GetVersion()); err != nil {
		t.Fatal(err)
	}
	view, err := config.State().At(current.Auth())
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := proto.Marshal(reply.GetGenerations()[0])
	if err != nil {
		t.Fatal(err)
	}
	generation, err := sidecar.ParseGenRotate(encoded, current.GroupId(), current.Generation(), sidecar.GkmIdentityKeys(view))
	if err != nil {
		t.Fatal(err)
	}
	rotate := generation.Rotate
	if !bytes.Equal(rotate.GetRepoId(), repoId.Bytes()) || !proto.Equal(rotate.GetAuth(), current.Auth()) ||
		rotate.GetCause() != uint32(sidecar.GkmCauseRemove) || !bytes.Equal(rotate.GetCommitment(), current.Commitment()) ||
		!bytes.Equal(rotate.GetParentCommitment(), previous.Commitment()) {
		t.Fatal("the hosted rotation did not bind the new key to the previous key and signed removal")
	}
	holders, err := sidecar.KeyHolders(view, repoId, time.UnixMilli(rotate.GetTimeMs()))
	if err != nil || !bytes.Equal(holders.Sha256(), rotate.GetHoldersSha256()) ||
		holders.Contains(sidecar.GkmHolderLeaf, lostId.Bytes()) ||
		!holders.Contains(sidecar.GkmHolderLeaf, witnessId.Bytes()) ||
		!holders.Contains(sidecar.GkmHolderLeaf, owner.Identity().SidecarId.Bytes()) {
		t.Fatalf("the signed removal generation did not hold precisely the authorized surviving scope: %v", err)
	}
}

const (
	userStart4LaptopSocket = "app/start4-laptop"
	userStart4PhoneSocket  = "app/start4-phone"
)

// The open stream, the registered listener and the two independently issued
// service tokens stay alive across the revocation.
type userStart4Sockets struct {
	owner              *sidecar.Sidecar
	phone              *sdk.Sidecar
	phoneSockets       *sdk.SidecarSockets
	lostListener       *sdk.SidecarSocketListener
	laptopListener     *sidecar.SocketListener
	lostStream         *sdk.Socket
	laptopStream       *sidecar.SocketConn
	lostToken          string
	lostTokenExpiresAt time.Time
	witnessToken       string
	origin             string
	transport          http.RoundTripper
}

// Starts ordinary app sockets with a signed socket policy and an encrypted key.
func openUserStart4Sockets(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, lost, witness *sdk.Sidecar) *userStart4Sockets {
	t.Helper()
	laptop := network.Owner()
	owner := laptop.Sidecar()
	flow := &userStart4Sockets{
		owner: owner, phone: lost, origin: world.T3().Api().ServiceOrigin("sockets"), transport: world.T3().Api().Transport(),
	}
	ready := false
	defer func() {
		if !ready {
			flow.close()
		}
	}()
	writer := laptop.Follower().Client().ConfirmedWriter()
	if writer == nil {
		t.Fatal("the laptop has no verified config writer")
	}
	key := sidecar.NewSocketKeyFile()
	defer clear(key.GetCurrentKey())
	encoded, err := sidecar.MarshalSocketKeyFile(key)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(encoded)
	keyPin := saveWorldSocketKey(ctx, t, world, writer, encoded)
	if err := network.Sync(ctx, keyPin.GetVersion()); err != nil {
		t.Fatalf("observe the signed socket key base: %v", err)
	}
	policy, err := json.Marshal(map[string]any{"grants": []map[string]any{{
		"src": []string{"sidecar:" + owner.Identity().SidecarId.String(), "sidecar:" + lost.Core().Identity().SidecarId.String(),
			"sidecar:" + witness.Core().Identity().SidecarId.String()},
		"dst": []string{"sock:" + userStart4LaptopSocket, "sock:" + userStart4PhoneSocket}, "allow": []string{"dial", "listen"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	pin, err := world.SaveAclPolicy(ctx, network, laptop, string(policy))
	if err != nil {
		t.Fatalf("publish the confirmed socket ACL base: %v", err)
	}
	if pin.GetVersion() <= keyPin.GetVersion() {
		t.Fatalf("the socket ACL base %d did not advance past the socket key base %d", pin.GetVersion(), keyPin.GetVersion())
	}
	t.Logf("the hosted sequencer published the socket key at %d and the socket ACL at %d", keyPin.GetVersion(), pin.GetVersion())
	for _, app := range []*sdk.Sidecar{lost, witness} {
		if _, err := app.Core().ConfigFollower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatalf("observe the signed socket policy on the phone: %v", err)
		}
	}
	if err := world.StartSockets(ctx, laptop); err != nil {
		t.Fatal(err)
	}
	flow.laptopListener, err = world.Listen(ctx, laptop, userStart4LaptopSocket, nil, nil)
	if err != nil {
		t.Fatalf("the laptop could not register its application listener: %v", err)
	}
	userRevokeWait(ctx, t, "the enrolled phone's socket listener", func() (bool, error) {
		flow.phoneSockets = lost.GetSockets()
		if flow.phoneSockets == nil {
			return false, nil
		}
		flow.lostListener, err = flow.phoneSockets.Listen(userStart4PhoneSocket, 0)
		return err == nil, err
	})
	checkUserStart4PhoneListener(ctx, t, owner, flow.lostListener)
	flow.lostStream, err = flow.phoneSockets.Dial(userStart4LaptopSocket, 5000)
	if err != nil {
		t.Fatalf("the enrolled phone could not open the laptop's application socket: %v", err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	flow.laptopStream, err = flow.laptopListener.AcceptSocket(probeCtx)
	if err != nil {
		t.Fatal(err)
	}
	deadline, _ := probeCtx.Deadline()
	if err := flow.lostStream.SetWriteDeadlineMillis(deadline.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := flow.laptopStream.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	const challenge = "private phone-to-laptop socket before removal"
	if n, err := flow.lostStream.Write([]byte(challenge)); err != nil || n != len(challenge) {
		t.Fatalf("the enrolled phone did not write its socket probe: %v", err)
	}
	received := make([]byte, len(challenge))
	if _, err := io.ReadFull(flow.laptopStream, received); err != nil || string(received) != challenge {
		t.Fatalf("the laptop did not read the enrolled phone's stream probe: %v", err)
	}

	for _, device := range []struct {
		app   *sdk.Sidecar
		token *string
	}{
		{lost, &flow.lostToken},
		{witness, &flow.witnessToken},
	} {
		core := device.app.Core()
		identity := core.Identity()
		token, err := core.ServiceToken(ctx, flow.origin, nil)
		if err != nil {
			t.Fatalf("get the enrolled device's ordinary sockets credential: %v", err)
		}
		claims, err := world.T3().ServiceTokens().Verify(token, "sockets")
		if err != nil || claims == nil || claims.IssuedAt == nil || claims.ExpiresAt == nil ||
			claims.NetworkId != server.Id(identity.NetworkId) || claims.ClientId != server.Id(identity.ClientId) ||
			claims.SidecarId == nil || *claims.SidecarId != server.Id(identity.SidecarId) {
			t.Fatal("the sockets credential is not bound to the enrolled device in this fixture")
		}
		if lifetime := claims.ExpiresAt.Sub(claims.IssuedAt.Time); lifetime <= 0 || 15*time.Minute < lifetime {
			t.Fatalf("the issued sockets credential has a lifetime of %v", lifetime)
		}
		*device.token = token
		if device.app == lost {
			flow.lostTokenExpiresAt = claims.ExpiresAt.Time
		}
		if status, err := flow.list(ctx, token); err != nil || status != http.StatusOK {
			t.Fatalf("the enrolled device could not list its socket network: HTTP %d, %v", status, err)
		}
	}
	ready = true
	return flow
}

// Establishes the positive control for reaching the phone's app listener.
func checkUserStart4PhoneListener(ctx context.Context, t testing.TB, owner *sidecar.Sidecar, listener *sdk.SidecarSocketListener) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stream, err := owner.Dial(ctx, userStart4PhoneSocket, nil)
	if err != nil {
		t.Fatalf("the laptop could not reach the enrolled phone's application listener: %v", err)
	}
	defer stream.Close()
	accepted, err := listener.Accept(5000)
	if err != nil {
		t.Fatalf("the enrolled phone did not accept the laptop's stream: %v", err)
	}
	defer accepted.Close()
}

// Ends any stream and listener opened before the hosted fixture shuts down.
func (self *userStart4Sockets) close() {
	if self.laptopStream != nil {
		self.laptopStream.Close()
	}
	if self.lostStream != nil {
		self.lostStream.Close()
	}
	if self.lostListener != nil {
		self.lostListener.Close()
	}
	if self.laptopListener != nil {
		self.laptopListener.Close()
	}
	self.lostToken = ""
	self.witnessToken = ""
}

// Exercises the same read-only service route before and after removal.
func (self *userStart4Sockets) list(ctx context.Context, token string) (int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, self.origin+"/socket/list", nil)
	if err != nil {
		return 0, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := self.transport.RoundTrip(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
		var result sidecar.SocketListResult
		if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
			return response.StatusCode, fmt.Errorf("cannot read admitted socket listing: %w", err)
		}
		if result.Error != nil || len(result.Names) == 0 {
			return response.StatusCode, errors.New("admitted socket listing did not include its active listeners")
		}
	case http.StatusUnauthorized:
		var body [1]byte
		if n, err := io.ReadFull(response.Body, body[:]); n != 0 || !errors.Is(err, io.EOF) {
			return response.StatusCode, errors.New("unauthorized socket listing did not return a bare status")
		}
	}
	return response.StatusCode, nil
}

// Checks the original credential's signed expiry after the hosted route answers.
func (self *userStart4Sockets) listRemoved(ctx context.Context, t testing.TB) (int, error) {
	t.Helper()
	status, err := self.list(ctx, self.lostToken)
	if !time.Now().Before(self.lostTokenExpiresAt) {
		t.Fatalf("the removed phone's original sockets credential had expired before the listing verdict (HTTP %d)", status)
	}
	return status, err
}

// Proves socket denial using the same credentials and live stream as before.
func (self *userStart4Sockets) checkRevocation(ctx context.Context, t testing.TB, deadline time.Time, revokedAt uint64) {
	t.Helper()
	closeCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	userRevokeWait(closeCtx, t, "the sockets service to refuse the removed device's existing credential", func() (bool, error) {
		status, err := self.listRemoved(closeCtx, t)
		if err == nil && status == http.StatusUnauthorized {
			return true, nil
		}
		return false, fmt.Errorf("socket listing returned HTTP %d: %v", status, err)
	})
	if status, err := self.list(closeCtx, self.witnessToken); err != nil || status != http.StatusOK {
		t.Fatalf("the independent surviving device lost its sockets service: HTTP %d, %v", status, err)
	}
	if err := self.laptopStream.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	var data [1]byte
	n, err := self.laptopStream.Read(data[:])
	var reset *sidecar.SocketCodeError
	if n != 0 || !(errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) ||
		errors.As(err, &reset) && reset.ResetCode == protocol.StreamResetCode_RST_REVOKED) {
		t.Fatalf("the phone-to-laptop stream did not close within 90 seconds of confirmed revocation: %v", err)
	}
	if err := self.lostStream.SetReadDeadlineMillis(deadline.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	result, err := self.lostStream.Read(1)
	if result == nil || len(result.Data) != 0 || !(result.Eof && err == nil ||
		errors.Is(err, net.ErrClosed) || errors.As(err, &reset) && reset.ResetCode == protocol.StreamResetCode_RST_REVOKED) {
		t.Fatalf("the phone's open stream did not close after revocation: %v", err)
	}
	if time.Now().After(deadline) {
		t.Fatal("both socket endpoints must be observed closed within 90 seconds of confirmation")
	}
	t.Log("both open socket endpoints closed within 90 seconds of confirmation")
	self.checkRetainedListen(ctx, t, revokedAt)
}

// Uses fresh bounds for the SDK probe and the independent hosted checks.
func (self *userStart4Sockets) checkRetainedListen(ctx context.Context, t testing.TB, revokedAt uint64) {
	t.Helper()
	verifiedCtx, stopVerified := context.WithTimeout(ctx, 15*time.Second)
	defer stopVerified()
	userRevokeWait(verifiedCtx, t, "the removed phone to verify the signed removal in its local config", func() (bool, error) {
		pin, localRevokedAt := self.phoneConfig()
		if pin >= revokedAt && localRevokedAt == revokedAt {
			return true, nil
		}
		return false, fmt.Errorf("phone config tip %d, own removal %d, witness removal %d", pin, localRevokedAt, revokedAt)
	})
	stopVerified()

	listenCtx, stopListen := context.WithTimeout(ctx, 5*time.Second)
	listener, listenErr := self.phoneSockets.ListenContext(listenCtx, userStart4PhoneSocket)
	stopListen()
	if listener != nil {
		listener.Close()
		t.Fatal("the removed phone's retained SDK view opened an app listener")
	}
	hostCtx, stopHost := context.WithTimeout(ctx, 5*time.Second)
	defer stopHost()
	lostStatus, err := self.listRemoved(hostCtx, t)
	if err != nil || lostStatus != http.StatusUnauthorized {
		t.Fatalf("the fresh hosted sockets probe did not refuse the removed phone's credential: HTTP %d, %v", lostStatus, err)
	}
	if status, err := self.list(hostCtx, self.witnessToken); err != nil || status != http.StatusOK {
		t.Fatalf("the fresh hosted sockets probe did not accept the surviving credential: HTTP %d, %v", status, err)
	}
	if stream, err := self.owner.Dial(hostCtx, userStart4PhoneSocket, nil); stream != nil || !errors.Is(err, sidecar.ErrSocketNoListener) {
		if stream != nil {
			stream.Close()
		}
		t.Fatalf("a fresh dial from the authorized laptop did not report that the phone's listener was gone: %v", err)
	}
	var opError *net.OpError
	if !errors.Is(listenErr, sidecar.ErrSocketDenied) || !errors.As(listenErr, &opError) || opError.Op != "listen" || opError.Net != "ur" {
		t.Fatalf("the hosted service returned HTTP %d and the laptop found no listener, but the SDK did not return its typed refusal after verifying removal %d: %v",
			lostStatus, revokedAt, listenErr)
	}
	t.Logf("the phone verified its signed removal at %d and its SDK listen returned ErrSocketDenied. Hosted sockets returned bare HTTP %d and the authorized laptop found no listener",
		revokedAt, lostStatus)
}

// Reads the phone's own verified row in the laptop's signed network.
func (self *userStart4Sockets) phoneConfig() (pin uint64, revokedAt uint64) {
	core := self.phone.Core()
	if core == nil {
		return 0, 0
	}
	identity, owner := core.Identity(), self.owner.Identity()
	follower := core.ConfigFollower()
	if identity == nil || owner == nil || identity.NetworkId != owner.NetworkId || follower == nil {
		return 0, 0
	}
	client := follower.Client()
	if client == nil {
		return 0, 0
	}
	state := client.State()
	if state == nil || state.NetworkId() != identity.NetworkId {
		return 0, 0
	}
	return state.Pin().GetVersion(), state.SidecarRow(identity.SidecarId).GetRevokedAt()
}
