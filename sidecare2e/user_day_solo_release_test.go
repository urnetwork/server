//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The desktop releases its recovered checkout to the same hosted workspace.
// The issuer, certificate authority and users all belong to the private world.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userDay1PublishHost = "refresh"
	userDay1SenderAlias = "dana"
)

// Keeps the SDK ingress and the Git daemon on the same workspace label.
func configureUserDay1Release(settings *WorldSettings) {
	settings.Hosts.DnsRoot = userStoreLabelRoot + "."
	settings.Hosts.TlsEdgeRoot = userStoreLabelRoot
	settings.Hosts.CaseTimeout = 9 * time.Minute
	settings.Blocks = append(settings.Blocks, WorldBlockSockets, WorldBlockTlsedge)
	settings.T3.Sidecar = sidecart3.DefaultT3SidecarSettings()
	settings.T3.Sidecar.ServiceNames = append(settings.T3.Sidecar.ServiceNames, "certs")
}

// Dana's two devices are owners of one ordinary hosted Team.
func newUserDay1ReleaseTeam(ctx context.Context, t testing.TB, stack *dnsCertsStack) *WorldTeam {
	t.Helper()
	world := stack.World
	settings := DefaultWorldTeamSettings()
	settings.Name = "dana-release"
	settings.Tags = nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	settings.OwnerDeviceSettings = func(_ string, settings *sidecar.SidecarSettings) {
		settings.UserRoot = userStoreLabelRoot
		settings.Tls.CertsResource = world.T3().Api().ServiceOrigin("certs")
	}
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := worldAgeNetwork(ctx, team.NetworkId, stack.settings.NetworkAge); err != nil {
		t.Fatal(err)
	}
	if err := world.VerifyNetwork(ctx, team.WorldNetwork, false, stack.settings.Tls); err != nil {
		t.Fatal(err)
	}
	policy := `{"evidenceDefault":["device"],"grants":[` + defaultWorldSmokeMailSettings().AclGrants[0] +
		`],"requests":[{"src":["autogroup:member"],"dst":["dns:refresh","sock:tls/443/refresh"],` +
		`"allow":["publish","listen"],"maxExpiry":"24h","approver":["autogroup:self"],"evidence":["device"]}]}`
	if _, err := world.SaveAclPolicy(ctx, team.WorldNetwork, team.WorldNetwork.Owner(), policy); err != nil {
		t.Fatal(err)
	}
	return team
}

// The digest joins the exact publish, phone decision and mailbox entry.
type userDay1ReleaseDigest struct {
	Url             string `json:"url"`
	PublishApproval string `json:"publish_approval"`
	PublishGrant    string `json:"publish_grant"`
	Certificate     string `json:"certificate_sha256"`
	MailboxEntry    string `json:"mailbox_entry"`
	SentCopy        string `json:"sent_copy"`
}

// The desktop invites and admits the reader while the fixture's first
// owner is still available to bootstrap the reader's config follower.
func enrollUserDay1ReleaseReader(ctx context.Context, t testing.TB, world *World, team *WorldTeam,
	desktop *sidecart3.T3Device) (*WorldTeamMember, *sidecart3.T3Device) {
	t.Helper()
	person, err := world.NewPerson(ctx, "cleo-release")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, desktop, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, desktop, member); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, member, model.NetworkMemberRoleMember); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddMemberDevices(ctx, member, invite, 1)
	if err != nil || len(devices) != 1 {
		t.Fatalf("enroll Cleo's independent release reader: %v", err)
	}
	cleo := devices[0]
	identity := cleo.Sidecar().Identity()
	if identity == nil || !cleo.Follower().Client().Authority().Consented(identity.SidecarId, member.MemberId) {
		t.Fatal("the release reader did not verify its own signed Team admission")
	}
	t.Log("Cleo's device verified the desktop's signed Team admission before the laptop stopped")
	return member, cleo
}

// The new workstation's member-only app follows the link received by a
// separately enrolled Team member.
func completeUserDay1Release(ctx context.Context, t testing.TB, stack *dnsCertsStack, team *WorldTeam, desktop *sidecart3.T3Device,
	member *WorldTeamMember, cleo *sidecart3.T3Device, checkout *userStoreGitDevice, phone *sdk.Sidecar, phoneRecord *sidecar.SidecarRecord,
	vaultId sidecar.Id, commit, period, mailCanary string) *userDay1ReleaseDigest {
	t.Helper()
	world := stack.World
	if key, err := desktop.Follower().Client().WaitFor(ctx, cleo.Follower().Client().Pin().GetVersion()); err != nil || key == nil {
		t.Fatalf("the desktop did not see Cleo's signed admission: %v", err)
	}

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != "/refresh" {
			http.NotFound(w, request)
			return
		}
		if _, err := request.Cookie("__Host-ur-session"); err == nil || request.Header.Get("Authorization") != "" {
			http.Error(w, "unexpected browser credentials on the app", http.StatusBadRequest)
			return
		}
		command := exec.CommandContext(request.Context(), "/bin/sh", userDayAppPath)
		command.Dir = checkout.cloneDir
		out, err := command.Output()
		if err != nil {
			http.Error(w, "the reviewed program failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("X-Release-Commit", commit)
		w.Write(out)
	}))
	defer origin.Close()
	writer := userProgramWriter(ctx, t, desktop)
	gate, err := world.InstallApprovalGate(ctx, desktop)
	if err != nil {
		t.Fatal(err)
	}
	if err := world.StartSockets(ctx, desktop); err != nil {
		t.Fatal(err)
	}
	if err := world.AwaitSockets(ctx, desktop, stack.settings.Tls); err != nil {
		t.Fatal(err)
	}
	component, closePublisher := prepareUserDay1Publisher(ctx, t, world, desktop)
	defer closePublisher()
	publication, approvalId, leaf := publishUserDay1App(ctx, t, stack, team.WorldNetwork, desktop, component, phone, writer, phoneRecord, gate, vaultId,
		strings.TrimPrefix(origin.URL, "http://"))
	defer func() {
		if err := desktop.Sidecar().UnpublishTls(ctx, userDay1PublishHost, 443, sidecar.SidecarActConfirmed); err != nil {
			t.Errorf("close the daily publish: %v", err)
		}
	}()
	link := publication.Url + "/refresh"
	receiptId, sentId, receivedLink := mailUserDay1Release(ctx, t, world, desktop, cleo, phone, writer, gate, vaultId, link, mailCanary)
	verifyUserDay1MemberVisit(ctx, t, stack, desktop, member, leaf, receivedLink, commit, period)
	leafHash := sha256.Sum256(leaf.Raw)
	t.Log("Cleo received the published link in the hosted mailbox and authenticated to the reviewed app over the real TLS edge")
	return &userDay1ReleaseDigest{
		Url: link, PublishApproval: approvalId.String(), PublishGrant: hex.EncodeToString(publication.GrantId),
		Certificate: hex.EncodeToString(leafHash[:]), MailboxEntry: receiptId.String(), SentCopy: sentId.String(),
	}
}

// Installs and removes the stock desktop TLS component and its effect lookup together.
func prepareUserDay1Publisher(ctx context.Context, t testing.TB, world *World, desktop *sidecart3.T3Device) (*sidecar.TlsComponent, func()) {
	t.Helper()
	core := desktop.Sidecar()
	follower := desktop.Follower()
	args, err := core.TlsForegroundComponentArgs()
	if err != nil {
		t.Fatal(err)
	}
	grants := sidecar.NewAclGrantFiler(core, follower.AclEngine())
	args.Publish = &sidecar.TlsPublishArgs{
		Grants: grants, Config: follower.Client(),
		ClientNames: func() ([]string, error) {
			state, heads := follower.VerifiedState(), follower.Heads()
			if state == nil || state.Base() == nil || heads == nil {
				return nil, errors.New("the desktop has no verified client names")
			}
			head, err := heads.ReadConfigHead(ctx, state.Base().GetConfigVersion(), state.Base().GetConfigHeadSha256())
			if err != nil || head == nil {
				return nil, fmt.Errorf("read the verified client name table: %v", err)
			}
			table, err := head.Names()
			if err != nil {
				return nil, err
			}
			scopes := state.TeamScopeLabels()
			names, err := sidecar.ConfigNames(table, state.Rows().GetSidecars(), scopes)
			if err != nil {
				return nil, err
			}
			reserved := slices.Clone(scopes)
			for _, name := range names {
				reserved = append(reserved, name)
			}
			return reserved, nil
		},
	}
	component, err := sidecar.NewTlsComponent(world.T3().Context(), args)
	if err != nil {
		t.Fatal(err)
	}
	remove, err := core.AddComponent(component)
	if err != nil {
		component.Close()
		t.Fatal(err)
	}
	unregister := core.RegisterEffectLookup(sidecar.SidecarActionPublish, grants.Lookup)
	return component, func() {
		unregister()
		remove()
	}
}

// Confirms a real publish action in Dana's vault before one listener exists.
func publishUserDay1App(ctx context.Context, t testing.TB, stack *dnsCertsStack, network *WorldNetwork, desktop *sidecart3.T3Device,
	component *sidecar.TlsComponent, phone *sdk.Sidecar, writer, phoneRecord *sidecar.SidecarRecord, gate *sidecar.ApprovalGate, vaultId sidecar.Id,
	target string) (*sidecar.TlsPublishResult, sidecar.Id, *x509.Certificate) {
	t.Helper()
	core := desktop.Sidecar()
	follower := desktop.Follower()
	readyCtx, stopReady := context.WithTimeout(ctx, stack.settings.Tls.Timeout)
	defer stopReady()
	pin := follower.Client().Pin().GetVersion()
	if pin == 0 {
		t.Fatal("the desktop has no verified Team config pin for the release")
	}
	if err := stack.World.T3().SyncGates(readyCtx, network.NetworkId, pin); err != nil {
		t.Fatalf("wait for the service gates to load the desktop's signed Team pin: %v", err)
	}
	userRecoveryWait(readyCtx, t, "the Team's standing at the certificate API", func() (bool, error) {
		standing, loaded := stack.apiCertsAbuse.Standing(connect.Id(network.NetworkId))
		if !loaded {
			return false, errors.New("the certificate API has not loaded the Team's standing")
		}
		if !standing.Known() || standing == sidecar.AbuseStandingSuspended {
			return false, fmt.Errorf("the certificate API sees Team standing %q", standing)
		}
		return true, nil
	})
	stopReady()
	t.Logf("The certificate API loaded the Team's standing and the service gates reached signed config pin %d", pin)

	settings := &sidecar.TlsPublishSettings{
		Host: userDay1PublishHost, Target: target, Audience: sidecar.TlsPublishAudienceMembers, ExpiresAt: time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond),
	}
	first, err := core.PublishTls(ctx, settings)
	var pending *sidecar.ApprovalPendingError
	if first != nil || !errors.As(err, &pending) {
		t.Fatalf("ask the phone before publishing from the desktop: %v", err)
	}
	if err := writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ApprovalNotices().Pass(ctx); err != nil {
		t.Fatal(err)
	}
	approvals := phone.GetApprovals()
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, pending.ApprovalId)
	if shown.Kind != sdk.SidecarApprovalKindRequest || shown.Channel != "device" || shown.Uses != 1 {
		t.Fatal("the phone did not show the desktop's one-use publish request")
	}
	rows, err := phoneRecord.Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var request *sidecar.StoredApprovalRequest
	networkId, writerId := core.Identity().NetworkId, core.Identity().SidecarId
	for _, row := range rows {
		if row.Request == nil || row.Request.ApprovalId() != pending.ApprovalId {
			continue
		}
		action := row.Request.Action.Action
		if row.Refused != nil || row.LogId != vaultId || row.WriterSidecarId != writerId ||
			sidecar.SidecarActionKind(action.GetKind()) != sidecar.SidecarActionPublish || action.GetHost() != userDay1PublishHost ||
			action.GetPort() != 443 || action.GetAudience() != uint32(protocol.AclAudience_ACL_AUDIENCE_MEMBERS) || action.GetAppMode() != uint32(protocol.AclAppMode_ACL_APP_MODE_HTTP) {
			t.Fatal("the phone did not verify the desktop's exact host and members-only audience")
		}
		request = row.Request
	}
	if request == nil {
		t.Fatal("the phone did not verify the signed publish request")
	}
	name := "tls/443/" + userDay1PublishHost
	store := model.NewSocketStore(nil, nil)
	leases, err := store.ListListeners(ctx, connect.Id(networkId), []byte(name))
	if err != nil || len(leases) != 0 {
		t.Fatalf("the desktop had %d public TLS listeners before consent: %v", len(leases), err)
	}
	approveUserRecordAction(ctx, t, approvals, phoneRecord, writer, gate, pending.ApprovalId,
		sdk.SidecarDecisionApprove, phone.Core().Identity().SidecarId, request)

	publishCtx, stopPublish := context.WithTimeout(ctx, stack.settings.OrderTimeout)
	defer stopPublish()
	publisher := &dnsCertsPublisher{
		Network: &dnsCertsNetwork{WorldNetwork: network}, Device: desktop,
		Component: component, SidecarId: writerId,
	}
	type answer struct {
		result *sidecar.TlsPublishResult
		err    error
	}
	answers := make(chan answer, 1)
	go func() {
		result, err := core.PublishTls(publishCtx, settings)
		publisher.ordered(nil, err)
		answers <- answer{result, err}
	}()
	if err := dnsCertsAwaitRows(publishCtx, []*dnsCertsPublisher{publisher}, stack.settings, func(publisher *dnsCertsPublisher, rows []*sidecar.TlsCertRecord) bool {
		_, err := publisher.Order()
		return len(rows) != 0 || err != nil
	}); err != nil {
		stopPublish()
		<-answers
		t.Fatalf("wait for the desktop's certificate order: %v", err)
	}
	if _, err := dnsCertsKick(publishCtx, "tls_cert_orders"); err != nil {
		stopPublish()
		<-answers
		t.Fatal(err)
	}
	var published *sidecar.TlsPublishResult
	select {
	case answer := <-answers:
		if answer.err != nil || answer.result == nil || answer.result.Name != name || answer.result.Audience != sidecar.TlsPublishAudienceMembers || len(answer.result.GrantId) == 0 {
			t.Fatalf("publish the desktop's exact signed release: %v", answer.err)
		}
		published = answer.result
	case <-publishCtx.Done():
		<-answers
		t.Fatalf("the approved desktop publish did not become available: %v", publishCtx.Err())
	}
	phoneConfig := phone.Core().ConfigFollower()
	if _, err := phoneConfig.Client().WaitFor(ctx, follower.Client().Pin().GetVersion()); err != nil {
		t.Fatalf("the phone did not follow the activated publish's signed config: %v", err)
	}
	engine := phoneConfig.AclEngine()
	if engine == nil {
		t.Fatal("the phone has no verified policy engine")
	}
	acl := engine.State()
	if acl == nil || !slices.ContainsFunc(acl.PublishedNames(time.Now()), func(name *sidecar.AclPublishedName) bool {
		return name.Host == userDay1PublishHost && name.Port == 443 && name.Agreed &&
			name.Audience == protocol.AclAudience_ACL_AUDIENCE_MEMBERS && name.AppMode == protocol.AclAppMode_ACL_APP_MODE_HTTP &&
			slices.ContainsFunc(name.GrantIds, func(id []byte) bool { return bytes.Equal(id, published.GrantId) })
	}) {
		t.Fatal("the phone's verified config did not show the exact active members-only grant")
	}
	cert, err := core.EnsureTlsCertificate(ctx)
	if err != nil || cert == nil || len(cert.Certificate) == 0 {
		t.Fatalf("read the published certificate from the desktop: %v", err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	spki, err := worldTlsKeySpkiSha256(desktop)
	leafSpki := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	if err != nil || !bytes.Equal(leafSpki[:], spki) {
		t.Fatalf("the approved publish did not use the desktop's attested key: %v", err)
	}
	return published, pending.ApprovalId, leaf
}

// Verifies the exact signed alias and its notice on the phone before the SDK listener takes its initial snapshot.
func awaitUserDay1SenderAlias(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, approvals *sdk.SidecarApprovals,
	vaultId, requesterId, approvalId sidecar.Id,
) (*sdk.SidecarApprovalItem, *sidecar.StoredApprovalRequest) {
	t.Helper()
	var signed *sidecar.StoredApprovalRequest
	awaitPassiveVaultT3(t, ctx, "Dana's signed sender alias request and its pending notice", func(ctx context.Context) (bool, error) {
		notices, err := record.Approvals().CheckNotices(ctx, vaultId)
		if err != nil || notices == nil || !slices.Contains(notices.Backed, approvalId) {
			return false, err
		}
		rows, err := record.Approvals().Pending(ctx)
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			if row.Request == nil || row.Request.ApprovalId() != approvalId {
				continue
			}
			request := row.Request
			action := request.Action.Action
			uses, named := request.Uses()
			if row.Refused != nil || row.LogId != vaultId || row.WriterSidecarId != requesterId ||
				!bytes.Equal(request.Request.GetRequesterSidecarId(), requesterId.Bytes()) ||
				sidecar.SidecarActionKind(action.GetKind()) != sidecar.SidecarActionAliasCreate ||
				action.GetAlias() != userDay1SenderAlias || action.GetAliasGroup() != "" || !named || uses != 1 {
				t.Fatal("the sender alias request did not bind the desktop, the exact alias and one use")
			}
			signed = request
			return true, nil
		}
		return false, nil
	})
	t.Log("the phone verified the signed sender alias request and its matching pending notice")

	shown := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId)
	if shown.Kind != sdk.SidecarApprovalKindRequest || shown.Action != "alias_create" || shown.Uses != 1 ||
		shown.Channel != "device" || shown.SidecarId == nil || shown.SidecarId.String() != requesterId.String() ||
		!strings.Contains(shown.Text, userDay1SenderAlias) {
		t.Fatal("the SDK listener did not show Dana the exact one-use sender alias request")
	}
	t.Log("the SDK approval listener showed the exact signed sender alias request")
	return shown, signed
}

// The original alias can run after the requester's inbox accepts the phone's exact one-use decision.
func createUserDay1SenderAlias(ctx context.Context, t testing.TB, client *sidecar.MailClient, desktop *sidecart3.T3Device,
	phone *sdk.Sidecar, writer *sidecar.SidecarRecord, gate *sidecar.ApprovalGate, vaultId sidecar.Id,
) string {
	t.Helper()
	core := desktop.Sidecar()
	installed, err := core.ApprovalGate()
	if err != nil || installed != gate {
		t.Fatalf("the desktop sender alias must use its installed approval gate: %v", err)
	}
	requester := core.Identity().SidecarId
	args := &sidecar.MailAliasCreateArgs{LocalPart: userDay1SenderAlias}
	created, err := client.CreateAlias(ctx, args)
	var pending *sidecar.ApprovalPendingError
	if created != nil || !errors.As(err, &pending) || pending.ApprovalId == (sidecar.Id{}) {
		t.Fatalf("the sender alias did not request approval before creation: %v", err)
	}
	id := pending.ApprovalId
	inbox := gate.Inbox()
	initial, err := inbox.Status(id)
	if err != nil || initial == nil || initial.ApprovalId != id || initial.State != sidecar.ApprovalStatusPending ||
		initial.Uses != 0 || initial.UsedCount != 0 || len(initial.Channels) != 0 {
		t.Fatalf("sender alias approval %s was not pending with zero uses before the phone decided: %+v (%v)", id, initial, err)
	}
	t.Logf("DAY-1 sender alias approval %s filed and waiting for the phone", id)
	if err := writer.Flush(ctx); err != nil {
		t.Fatalf("flush the sender alias request: %v", err)
	}
	if _, err := writer.ApprovalNotices().Pass(ctx); err != nil {
		t.Fatalf("publish the sender alias approval notice: %v", err)
	}
	phoneRecord, err := phone.Core().Record()
	if err != nil {
		t.Fatalf("open the phone's signed sender alias record: %v", err)
	}
	approvals := phone.GetApprovals()
	item, request := awaitUserDay1SenderAlias(ctx, t, phoneRecord, approvals, vaultId, requester, id)
	if !bytes.Equal(initial.ActionId, request.Request.GetActionId()) {
		t.Fatal("the phone's signed sender alias action differed from the requester's pending action")
	}
	s12SdkResult(ctx, t, "confirm Dana's new address", func(callback sdk.SidecarResultCallback) {
		approvals.Decide(item.ApprovalId, sdk.SidecarDecisionApprove, callback)
	})
	if err := phoneRecord.Flush(ctx); err != nil {
		t.Fatalf("flush the phone's signed sender alias decision: %v", err)
	}
	if _, err := phoneRecord.ApprovalNotices().Pass(ctx); err != nil {
		t.Fatalf("publish the phone's sender alias decision notice: %v", err)
	}
	decision, err := writer.Approvals().Decision(ctx, id)
	device := protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE
	if err != nil || decision == nil || !decision.Binds(request) ||
		!bytes.Equal(decision.Signed.GetSignerId(), phone.Core().Identity().SidecarId.Bytes()) ||
		protocol.ApprovalVerdict(decision.Decision.GetDecision()) != protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE ||
		protocol.ApprovalChannel(decision.Decision.GetChannel()) != device || decision.Decision.GetUses() != 1 {
		t.Fatalf("verify the phone's signed one-use device decision on sender alias approval %s: %v", id, err)
	}

	deviceChannel := []protocol.ApprovalChannel{device}
	awaitPassiveVaultT3(t, ctx, fmt.Sprintf("the desktop to keep the signed sender alias approval %s", id), func(ctx context.Context) (bool, error) {
		if err := inbox.Poll(ctx); err != nil {
			return false, err
		}
		status, err := inbox.Status(id)
		if err != nil {
			return false, err
		}
		if status == nil || status.ApprovalId != id || !bytes.Equal(status.ActionId, initial.ActionId) || status.UsedCount != 0 {
			return false, fmt.Errorf("sender alias approval %s changed action or spent a use before creation: %+v", id, status)
		}
		switch status.State {
		case sidecar.ApprovalStatusPending:
			return false, nil
		case sidecar.ApprovalStatusApproved:
			if status.Uses == 1 && slices.Equal(status.Channels, deviceChannel) {
				return true, nil
			}
		}
		return false, fmt.Errorf("sender alias approval %s must grant one unused device use: %+v", id, status)
	})
	t.Logf("DAY-1 sender alias approval %s kept one unused device use", id)

	created, err = client.CreateAlias(ctx, args)
	var next *sidecar.ApprovalPendingError
	if errors.As(err, &next) {
		t.Fatalf("sender alias approval %s was approved but creation asked for pending approval %s: %v", id, next.ApprovalId, err)
	}
	mailbox, known := worldMemberMailboxId(desktop)
	if err != nil || created == nil || !created.Known || created.Kind != protocol.MailAddressKind_MAIL_ADDRESS_ID ||
		!strings.HasPrefix(created.Address, userDay1SenderAlias+"@") || !known ||
		created.MailboxRepoId != mailbox || created.CreatorSidecarId != requester {
		t.Fatalf("create Dana's exact sender alias with approval %s: %v", id, err)
	}
	addresses, err := client.Aliases(ctx)
	if err != nil {
		t.Fatalf("read the verified sender alias after approval %s: %v", id, err)
	}
	matches := 0
	for _, address := range addresses {
		if address.Address != created.Address {
			continue
		}
		matches++
		if !address.Known || address.Kind != created.Kind || address.MailboxRepoId != mailbox || address.CreatorSidecarId != requester {
			t.Fatal("the signed address list changed the approved sender alias")
		}
	}
	spent, err := inbox.Status(id)
	if err != nil || spent == nil || spent.ApprovalId != id || !bytes.Equal(spent.ActionId, initial.ActionId) ||
		spent.State != sidecar.ApprovalStatusSpent || spent.Uses != 1 || spent.UsedCount != 1 ||
		!slices.Equal(spent.Channels, deviceChannel) || matches != 1 {
		t.Fatalf("sender alias approval %s must finish with one device use and one verified address: %+v (%v)", id, spent, err)
	}
	t.Logf("DAY-1 sender alias approval %s spent its one device use and the signed address matched", id)
	return created.Address
}

// Checks both the local sender's accepted copy and the other member's
// independently verified mailbox. The same-network delivery uses no SMTP queue.
func mailUserDay1Release(ctx context.Context, t testing.TB, world *World, desktop, cleo *sidecart3.T3Device, phone *sdk.Sidecar,
	writer *sidecar.SidecarRecord, gate *sidecar.ApprovalGate, vaultId sidecar.Id, link, canary string) (sidecar.Id, sidecar.Id, string) {
	t.Helper()
	settings := DefaultWorldMailSettings()
	fromMail, err := world.StartMail(ctx, desktop, false, settings)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := world.EnableMail(ctx, desktop, fromMail, settings); err != nil {
		t.Fatal(err)
	}
	from := createUserDay1SenderAlias(ctx, t, fromMail, desktop, phone, writer, gate, vaultId)
	cleoEvs, err := cleo.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	vault, err := cleoEvs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &cleo.MemberId, Confirmed: true})
	if err != nil || vault == nil {
		t.Fatalf("prepare Cleo's own signed address approval vault: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, cleo, vault.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
		t.Fatal(err)
	}
	aliasGate, err := world.InstallDeviceGate(ctx, cleo, sidecar.SidecarActionAliasCreate)
	if err != nil {
		t.Fatal(err)
	}
	toMail, err := world.StartMail(ctx, cleo, false, settings)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := world.EnableMail(ctx, cleo, toMail, settings); err != nil {
		t.Fatal(err)
	}
	to, err := toMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "cleo"})
	mailbox, known := worldMemberMailboxId(cleo)
	creatorId := cleo.Sidecar().Identity().SidecarId
	if err != nil || to == nil || !to.Known || to.Address == "" || aliasGate.ApprovedCount() != 1 ||
		!known || to.MailboxRepoId != mailbox || to.CreatorSidecarId != creatorId {
		t.Fatal("Cleo's signed alias did not name her own private mailbox")
	}
	sentMailbox, known := worldMemberMailboxId(desktop)
	if !known || sentMailbox == mailbox || !worldEvsAccess(desktop, sentMailbox).Rights.Has(sidecar.AclEvsWrite) {
		t.Fatal("the desktop has no separate verified writable mailbox for its Sent copy")
	}
	userRecoveryWait(ctx, t, "the desktop's verified recipient scope", func() (bool, error) {
		rights := worldEvsAccess(desktop, mailbox).Rights
		canDeposit, canRead := rights.Has(sidecar.AclEvsDeposit), rights.Has(sidecar.AclEvsRead)
		if !canDeposit || canRead {
			return false, fmt.Errorf("can_deposit=%t can_read=%t", canDeposit, canRead)
		}
		return true, nil
	})
	// The mailbox's config pin and the sender's mailcfg follower advance independently.
	userRecoveryWait(ctx, t, "the desktop to resolve Cleo's signed alias", func() (bool, error) {
		if err := fromMail.CheckSubmitRecipient(ctx, to.Address); err != nil {
			if errors.Is(err, sidecar.ErrMailSubmitUnknownRecipient) {
				return false, errors.New("recipient_known=false")
			}
			t.Fatalf("check the recipient (unbound=%t config_unsynced=%t)", errors.Is(err, sidecar.ErrMailUnbound),
				errors.Is(err, sidecar.ErrMailConfigNotSynced))
		}
		aliases, err := fromMail.Aliases(ctx)
		if err != nil {
			t.Fatalf("list the verified aliases (unbound=%t config_unsynced=%t)", errors.Is(err, sidecar.ErrMailUnbound),
				errors.Is(err, sidecar.ErrMailConfigNotSynced))
		}
		for _, alias := range aliases {
			if alias.Address == to.Address {
				if !alias.Known || alias.Kind != protocol.MailAddressKind_MAIL_ADDRESS_ID ||
					alias.MailboxRepoId != mailbox || alias.CreatorSidecarId != creatorId {
					t.Fatal("the desktop's resolved alias did not bind Cleo's signed mailbox")
				}
				return true, nil
			}
		}
		return false, errors.New("exact_alias_visible=false")
	})
	t.Log("The desktop independently verified the signed recipient alias and held deposit-only access to the mailbox")

	const subject = "Dana's reviewed update is available"
	body := "Open the private release " + link + "\n" + canary
	result, err := fromMail.Send(ctx, &sidecar.MailSendArgs{From: from, To: []string{to.Address}, Subject: subject, Text: body})
	if err != nil {
		var pending *sidecar.ApprovalPendingError
		t.Fatalf("the member-only send returned an error (approval_pending=%t from_refused=%t sent_copy_failed=%t uncertain=%t)",
			errors.As(err, &pending), errors.Is(err, sidecar.ErrMailSendFromRefused), errors.Is(err, sidecar.ErrMailSendCopyFailed),
			errors.Is(err, sidecar.ErrMailSendUncertain))
	}
	if result == nil {
		t.Fatal("the member-only send returned no receipt")
	}
	oneRecipient := len(result.Recipients) == 1 && result.Recipients[0] != nil
	var outcome sidecar.MailSendOutcome
	addressMatches := false
	if oneRecipient {
		outcome = result.Recipients[0].Outcome
		addressMatches = result.Recipients[0].Address == to.Address
	}
	queued, hasSendId := len(result.EffectKey) != 0, result.SendId != (sidecar.Id{})
	if !oneRecipient || !addressMatches || outcome != sidecar.MailSendDelivered || !result.SentCopy || queued || !hasSendId {
		t.Fatalf("the member-only send receipt did not match (one_recipient=%t address_matches=%t outcome=%q sent_copy=%t queued=%t has_send_id=%t)",
			oneRecipient, addressMatches, outcome, result.SentCopy, queued, hasSendId)
	}
	received, err := world.AwaitMailMessage(ctx, cleo, toMail, subject, nil, settings)
	if err != nil || received == nil || received.Read == nil {
		t.Fatalf("Cleo did not read the sealed member deposit (read_error=%t)", err != nil)
	}
	mailboxMatches := received.Read.RepoId == mailbox
	messageMatches := strings.TrimSpace(received.Read.Text) == body
	headersMatch := received.Read.Entry.GetAddress() == to.Address && received.Header("From") == from && received.Header("To") == to.Address
	if !mailboxMatches || !messageMatches || !headersMatch || received.Read.Trust != sidecar.MailTrustMember {
		t.Fatalf("Cleo's sealed deposit did not match (mailbox_matches=%t message_matches=%t addresses_match=%t trust=%q)",
			mailboxMatches, messageMatches, headersMatch, received.Read.Trust)
	}
	var sentMonth sidecar.MailYearMonth
	userRecoveryWait(ctx, t, "the desktop's matching sealed Sent copy", func() (bool, error) {
		sent, err := fromMail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderSent, Limit: 10})
		if err != nil || sent == nil {
			return false, errors.New("sent_folder_read=false")
		}
		for _, entry := range sent.Entries {
			if !bytes.Equal(entry.Entry.GetId(), result.SendId.Bytes()) {
				continue
			}
			if entry.RepoId != sentMailbox || entry.Entry.GetSubject() != subject ||
				entry.Entry.GetMessageId() == "" || entry.Entry.GetMessageId() != received.Read.Entry.GetMessageId() {
				t.Fatal("the sealed Sent row did not match the member deposit")
			}
			sentMonth = sidecar.MailYearMonthOf(entry.Entry.GetTime())
			return true, nil
		}
		return false, errors.New("exact_sent_row_visible=false")
	})
	sent, err := fromMail.Read(ctx, &sidecar.MailReadArgs{Month: sentMonth, Id: result.SendId})
	if err != nil || sent == nil || sent.RepoId != sentMailbox || !bytes.Equal(sent.Entry.GetId(), result.SendId.Bytes()) ||
		sent.Entry.GetMessageId() != received.Read.Entry.GetMessageId() || strings.TrimSpace(sent.Text) != body {
		t.Fatal("the desktop did not verify the exact sealed Sent message")
	}
	t.Log("The independent mailbox and the desktop's sealed Sent copy verified the same delivered message")
	id, err := sidecar.IdFromBytes(received.Entry.Entry.GetId())
	if err != nil || id == (sidecar.Id{}) {
		t.Fatal("the received link lacked a verified mailbox entry ID")
	}
	line, _, _ := strings.Cut(received.Read.Text, "\n")
	receivedLink, ok := strings.CutPrefix(line, "Open the private release ")
	if !ok || receivedLink != link {
		t.Fatal("the delivered text did not contain the exact local release link")
	}
	return id, result.SendId, receivedLink
}

// The browser speaks only to the private issuer and the published app.
func verifyUserDay1MemberVisit(ctx context.Context, t testing.TB, stack *dnsCertsStack, desktop *sidecart3.T3Device,
	member *WorldTeamMember, leaf *x509.Certificate, link, commit, period string) {
	t.Helper()
	issuer, err := url.Parse(desktop.Settings.AuthUrl)
	if err != nil || issuer.Scheme != "https" || issuer.Hostname() != "auth.s12.localhost" || issuer.Port() == "" {
		t.Fatalf("the publisher has no private loopback issuer: %v", err)
	}
	app, err := url.Parse(link)
	if err != nil || app.Scheme != "https" || !strings.HasSuffix(app.Host, "."+userStoreLabelRoot) || app.Path != "/refresh" {
		t.Fatalf("the published link is outside the fixture zone: %v", err)
	}
	rootPem, err := os.ReadFile(os.Getenv(connect.ExtraRootCAFileEnv))
	issuerRoots := x509.NewCertPool()
	if err != nil || !issuerRoots.AppendCertsFromPEM(rootPem) {
		t.Fatalf("open the private issuer's certificate authority: %v", err)
	}
	defer installUserDay1Issuer(t)()
	tlsSettings := stack.settings.Tls
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialTLSContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			ctx, cancel := context.WithTimeout(ctx, tlsSettings.VisitTimeout)
			defer cancel()
			switch address {
			case issuer.Host:
				dialer := tls.Dialer{Config: &tls.Config{RootCAs: issuerRoots, ServerName: issuer.Hostname(), MinVersion: tls.VersionTLS12}}
				return dialer.DialContext(ctx, network, "127.0.0.1:"+issuer.Port())
			case net.JoinHostPort(app.Host, "443"):
				raw, err := stack.World.DialLb(ctx, tlsSettings.VisitorAddress, netip.AddrPortFrom(stack.World.settings.LbAddress, 443))
				if err != nil {
					return nil, err
				}
				conn := tls.Client(raw, &tls.Config{RootCAs: stack.Pebble.Roots, ServerName: app.Host, MinVersion: tls.VersionTLS12})
				if err := conn.HandshakeContext(ctx); err != nil {
					conn.Close()
					return nil, err
				}
				verified := conn.ConnectionState()
				if len(verified.VerifiedChains) == 0 || len(verified.PeerCertificates) == 0 || !bytes.Equal(verified.PeerCertificates[0].Raw, leaf.Raw) {
					conn.Close()
					return nil, errors.New("the edge presented a certificate other than the approved desktop's")
				}
				return conn, nil
			default:
				return nil, errors.New("the release browser cannot reach that origin")
			}
		},
	}
	defer transport.CloseIdleConnections()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{Transport: transport, Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	navigate := func(address, site string) (*http.Response, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return nil, err
		}
		request.Header.Set("Sec-Fetch-Mode", "navigate")
		request.Header.Set("Sec-Fetch-Dest", "document")
		request.Header.Set("Sec-Fetch-Site", site)
		request.Header.Set("Accept", "text/html")
		return browser.Do(request)
	}
	var response *http.Response
	awaitEdge, cancelEdge := context.WithTimeout(ctx, tlsSettings.Timeout)
	defer cancelEdge()
	if err := dnsCertsRetry(awaitEdge, tlsSettings.RetryInterval, func() error {
		var err error
		response, err = navigate(link, "none")
		return err
	}); err != nil {
		t.Fatalf("open the protected link through the certificate-verified edge: %v", err)
	}
	login, err := response.Location()
	response.Body.Close()
	origin := app.Scheme + "://" + app.Host
	if err != nil || response.StatusCode != http.StatusFound || login.Scheme != issuer.Scheme || login.Host != issuer.Host ||
		login.Path != "/oauth/authorize" || login.Query().Get("client_id") != origin || login.Query().Get("code_challenge_method") != "S256" {
		t.Fatal("the protected release did not challenge the anonymous browser with its own member sign-in")
	}
	credential, signIn, err := model.MintNetworkSignIn(ctx, member.UserId, member.PersonalNetworkId, "password", false)
	if err != nil || signIn == nil || credential == "" {
		t.Fatalf("open Cleo's durable private account session: %v", err)
	}
	callback := authorizeUserDay1Member(ctx, t, browser, issuer, origin, login, "Bearer "+credential)
	response, err = navigate(callback.String(), "cross-site")
	if err != nil {
		t.Fatalf("complete the signed member's release callback: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusFound || response.Header.Get("Location") != app.Path || !slices.ContainsFunc(response.Cookies(), func(cookie *http.Cookie) bool {
		return cookie.Name == "__Host-ur-session" && cookie.Secure && cookie.HttpOnly && cookie.Path == "/" && cookie.Domain == ""
	}) {
		t.Fatalf("the member's signed callback did not open a protected browser session: status %d", response.StatusCode)
	}
	response, err = navigate(link, "same-origin")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 256))
	if err != nil || response.StatusCode != http.StatusOK || response.Header.Get("X-Release-Commit") != commit || string(body) != period+"\n" {
		t.Fatalf("the Team member did not receive the reviewed checkout's exact output: status %d, %v", response.StatusCode, err)
	}
}

// The normal oauth endpoints validate the person and issue the app's code.
func authorizeUserDay1Member(ctx context.Context, t testing.TB, browser *http.Client, issuer *url.URL, origin string, login *url.URL, credential string) *url.URL {
	t.Helper()
	query := login.Query()
	body, err := json.Marshal(&oauth.ConsentRequest{
		ClientId: query.Get("client_id"), RedirectUri: query.Get("redirect_uri"), ResponseType: query.Get("response_type"),
		Scope: query.Get("scope"), State: query.Get("state"), Nonce: query.Get("nonce"),
		CodeChallenge: query.Get("code_challenge"), CodeChallengeMethod: query.Get("code_challenge_method"),
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(path string, result any) {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, issuer.ResolveReference(&url.URL{Path: path}).String(), bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", credential)
		request.Header.Set("Content-Type", "application/json")
		response, err := browser.Do(request)
		if err != nil {
			t.Fatalf("the private issuer's %s request failed: %v", path, err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("the private issuer's %s request answered %d", path, response.StatusCode)
		}
		if err := json.NewDecoder(response.Body).Decode(result); err != nil {
			t.Fatalf("decode the private issuer's %s response: %v", path, err)
		}
	}
	var consent oauth.ConsentResult
	call("/oauth/consent", &consent)
	if consent.ClientUri != origin || consent.ConsentRequired || consent.NetworkName == "" {
		t.Fatal("the team account's consent did not identify this release")
	}
	var choice oauth.AuthorizeResult
	call("/oauth/authorize", &choice)
	callback, err := url.Parse(choice.RedirectUri)
	if err != nil || callback.Scheme+"://"+callback.Host != origin || callback.Path != oauth.EdgeCallbackPath ||
		callback.Query().Get("state") != query.Get("state") || callback.Query().Get("code") == "" || callback.Query().Get("iss") != issuer.String() {
		t.Fatal("the issuer did not sign an authorization response for the app's own callback")
	}
	return callback
}

// Adds the private identity signer while keeping the T3 service signers.
func installUserDay1Issuer(t testing.TB) func() {
	t.Helper()
	var keys []*oauth.SignerKey
	for _, set := range []oauth.SignerKeySet{oauth.SignerKeySetService, oauth.SignerKeySetMcp} {
		key, err := oauth.SigningKeyOf(set)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	thumbprint, err := oauth.SignerKid(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	keys = append(keys, &oauth.SignerKey{Kid: oauth.SignerKeySetId.KidPrefix() + thumbprint, Alg: "ES256", Set: oauth.SignerKeySetId, PrivateKey: key})
	return oauth.Testing_SetSignerKeys(keys...)
}

// The fixture launches one due callback after the other device proves the
// digest absent, then that device verifies its only signed path version.
func fileUserDay1NightDigest(ctx context.Context, t testing.TB, reader *sidecar.EvsRepo, writerId sidecar.Id, file func() *sidecar.EvsWriteResult) {
	t.Helper()
	night := time.Date(2026, time.November, 2, 21, 0, 0, 0, time.UTC)
	clock := sidecartest.NewFakeClock(night.Add(-time.Minute))
	var wrote *sidecar.EvsWriteResult
	stop := clock.AfterFuncAt(night, func() {
		if wrote != nil || !clock.Now().Equal(night) {
			t.Fatal("the nightly digest ran outside its single due occurrence")
		}
		wrote = file()
	})
	defer stop()
	clock.Advance(30 * time.Second)
	if _, err := reader.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userDayDigestPath, MaxByteCount: 4096, Fresh: true}, io.Discard); !errors.Is(err, sidecar.ErrEvsPathAbsent) || wrote != nil {
		t.Fatalf("the independent phone saw a digest before its due occurrence: %v", err)
	}
	clock.AdvanceTo(night)
	clock.Advance(time.Minute)
	if wrote == nil {
		t.Fatal("the nightly occurrence never filed its digest")
	}
	history, err := reader.History(ctx, &sidecar.EvsReadArgs{Path: userDayDigestPath, Fresh: true})
	if err != nil || history == nil || !history.Whole || len(history.Versions) != 1 {
		t.Fatalf("the independent phone did not verify exactly one signed digest version: %v", err)
	}
	version := history.Versions[0]
	if version.SignerSidecarId != writerId || version.PushId != wrote.PushId || version.Version != wrote.PathVersion || version.CommitVersion != wrote.Version {
		t.Fatal("the sole signed digest version did not come from the desktop's due callback")
	}
	t.Log("the phone verified one signed digest from the due callback after the daytime release and purchase")
}
