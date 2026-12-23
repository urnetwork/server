//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What Dana's agents read beside pages, and where they send word, at her desk (user_safe_desk_test.go): her mailbox,
// which the internet delivers to through the world's mxedge; an agent on her other computer whose run read untrusted
// text; and build1, an agents' enclave of hers.
//
// build1's admission, tags, settings in Dana's vault and agents are the product's own. No hardware attests it: it is a
// sidecar of this process, admitted by the sponsor's own act (sidecar.EnclaveAdmitter) as step 7 of a create does once
// step 6 verified the evidence, which other suites hold.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

const (
	safeMailSender = "flowers@florist.example"
	// build1's one agent, which Dana's others send word to
	safeEnclaveName  = "build1"
	safeEnclaveAgent = "checker"
)

// Turns Dana's mail on from her spare computer, a third one receiving it, before the desk's own gate stands, and opens
// her mailbox on the laptop, whose agents read it.
func (self *safeDesk) openMailbox(ctx context.Context, t testing.TB) {
	t.Helper()
	receivers := &WorldNetwork{T3Network: self.network.T3Network, Clients: self.network.Clients[1:]}
	smoke := defaultWorldSmokeSettings()
	smoke.Mail.ApproveAlias = self.approveAddress
	self.mailbox = worldSmokeMailInbound(t, self.world, smoke, receivers)
	settings := defaultWorldSmokeMailSettings().Mail
	mail, err := self.world.StartMail(ctx, self.laptop, false, settings)
	if err != nil {
		t.Fatal(err)
	}
	self.mailbox.Reader, self.mailbox.Mail = self.laptop, mail
}

// Dana reads on her phone that her spare computer asks for her mail address, and approves it there: the first decision
// her vault holds.
func (self *safeDesk) approveAddress(ctx context.Context, t testing.TB, gate *sidecar.ApprovalGate, approvalId sidecar.Id) {
	t.Helper()
	if err := self.spareRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := self.phoneRecord.Reader().Sync(ctx, self.vaultId); err != nil {
		t.Fatal(err)
	}
	approvals := self.phone.app.GetApprovals()
	if shown := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId); !strings.Contains(shown.Text, defaultWorldSmokeMailSettings().Alias) {
		t.Fatalf("Dana's phone asks for her address with %q", shown.Text)
	}
	pending, err := self.phoneRecord.Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Request == nil || pending[0].Request.ApprovalId() != approvalId {
		t.Fatalf("Dana's phone holds %d requests, not her address's alone", len(pending))
	}
	approveUserRecordAction(ctx, t, approvals, self.phoneRecord, self.spareRecord, gate, approvalId, sdk.SidecarDecisionApprove,
		self.phone.app.Core().Identity().SidecarId, pending[0].Request)
	self.addressApprovalId = approvalId
}

// Delivers a plain message to Dana's address from the internet; its id as mail_list and mail_read name it.
func (self *safeDesk) receiveMail(ctx context.Context, t testing.TB, subject string, body string) string {
	t.Helper()
	settings := defaultWorldSmokeMailSettings().Mail
	_, domain, _ := strings.Cut(self.mailbox.Address, "@")
	receiver := self.network.Clients[len(self.network.Clients)-1]
	key, err := receiver.Sidecar().TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	spki := key.SpkiSha256()
	dns, err := self.world.AwaitMailDns(ctx, domain, [][]byte{spki[:]}, nil)
	if err != nil {
		t.Fatal(err)
	}
	messageId := fmt.Sprintf("%x@florist.example", sha256.Sum256([]byte(subject)))
	if err := self.world.AwaitMailDelivery(ctx, &WorldMailDelivery{Dns: dns, From: safeMailSender, To: []string{self.mailbox.Address},
		Message: worldMailMessageBytes(safeMailSender, self.mailbox.Address, subject, messageId, body)}, settings); err != nil {
		self.world.FailProgress(t, "the delivery of "+subject, err, nil)
	}
	message, err := self.world.AwaitMailMessage(ctx, self.laptop, self.mailbox.Mail, subject, nil, settings)
	if err != nil {
		self.world.FailProgress(t, "Dana's mailbox", err, nil)
	}
	id, err := sidecar.IdFromBytes(message.Entry.Entry.GetId())
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s/%s", sidecar.MailYearMonthOf(message.Entry.Entry.GetTime()), id)
}

// Dana's agents repo, with her own inbox in it, held by her computers.
func (self *safeDesk) openAgents(ctx context.Context, t testing.TB) *sidecar.AgentMeRegistration {
	t.Helper()
	me, err := userBotAgentsClient(t, self.laptop).RegisterMe(ctx, nil)
	if err != nil {
		t.Fatalf("open Dana's agents repo: %v", err)
	}
	awaitWorldRepoKeys(t, ctx, self.world, self.network, me.AgentsRepoId, me.InboxRepoId)
	return me
}

// An agent on Dana's spare computer whose run read untrusted text sends to the laptop's agent name. The message carries
// that taint, so whoever reads it is tainted by it.
func (self *safeDesk) sendFromSpare(ctx context.Context, t testing.TB, to string, body string) {
	t.Helper()
	client := userBotAgentsClient(t, self.spare)
	const scout = "scout"
	if _, err := client.Card(ctx, scout); err != nil {
		registration, err := client.Register(ctx, &sidecar.AgentRegisterArgs{Name: scout, Harness: "fixture", Model: "fixture", Host: "spare"})
		if err != nil {
			t.Fatalf("register the spare computer's agent: %v", err)
		}
		awaitWorldRepoKeys(t, ctx, self.world, self.network, registration.Card.AgentRepo)
	}
	repoId, err := client.AgentRepo(ctx, sidecar.AgentName(to))
	if err != nil {
		t.Fatalf("find %s's inbox from the spare computer: %v", to, err)
	}
	awaitWorldRepoKeys(t, ctx, self.world, self.network, repoId)
	tools, err := self.spare.Sidecar().AgentsTools()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tools.Send(ctx, &sidecar.AgentsToolCaller{
		Agent: scout, NameFixed: true, Tainted: func() bool { return true },
		TaintReasons: func() []sidecar.RunTaintReason { return []sidecar.RunTaintReason{"web_fetch"} },
	}, &sidecar.AgentSendToolArgs{To: to, Body: body}); err != nil {
		t.Fatalf("send from the spare computer's agent: %v", err)
	}
}

// Dana's agents' enclave and its one agent.
type safeEnclave struct {
	desk   *safeDesk
	device *sidecart3.T3Device
	id     sidecar.Id
	agents *sidecar.AgentsClient
	// the bodies of the messages its agent received, in order
	received []string
}

// Admits build1 as an agents' enclave of Dana's, writes its settings with egress and registers its agent, launched by one
// on her laptop. openAgents comes first.
func (self *safeDesk) addEnclave(ctx context.Context, t testing.TB, me *sidecar.AgentMeRegistration, egress sidecar.EnclaveEgressMode) *safeEnclave {
	t.Helper()
	enclave, guest := self.admitEnclave(ctx, t, me, egress)
	// Dana's agent on her laptop launched the one in build1, which a Harness registers as a child: it has no repo of its
	// own until it sends, and reads what comes to it in its parent's.
	const launcher = "launcher"
	parent, err := userBotAgentsClient(t, self.laptop).Register(ctx, &sidecar.AgentRegisterArgs{Name: launcher, Harness: "urnetwork", Model: "fixture", Host: "laptop"})
	if err != nil || parent.Name != launcher {
		t.Fatalf("register the laptop's agent: %+v, %v", parent, err)
	}
	for _, network := range []*WorldNetwork{self.network, guest} {
		awaitWorldRepoKeys(t, ctx, self.world, network, parent.InboxRepoId)
	}
	registration, err := enclave.agents.Register(ctx, &sidecar.AgentRegisterArgs{
		Name: safeEnclaveAgent, Harness: "urnetwork", Model: "fixture", Host: safeEnclaveName, Parent: launcher, ChildOfHarness: true,
	})
	if err != nil || registration.Name != safeEnclaveAgent || registration.InboxRepoId != parent.InboxRepoId {
		t.Fatalf("register %s's agent: %+v, %v", safeEnclaveName, registration, err)
	}
	return enclave
}

// addEnclave with an agent Dana opened in build1 herself: no agent of hers launched it, so what comes to it lands in a
// repo of its own, which the enclave creates and one of her devices forms the group of (DESIGN-COMPUTE 16.6).
func (self *safeDesk) addEnclaveAgent(ctx context.Context, t testing.TB, me *sidecar.AgentMeRegistration, egress sidecar.EnclaveEgressMode) *safeEnclave {
	t.Helper()
	enclave, guest := self.admitEnclave(ctx, t, me, egress)
	register := &sidecar.AgentRegisterArgs{Name: safeEnclaveAgent, Harness: "urnetwork", Model: "fixture", Host: safeEnclaveName}
	var registration *sidecar.AgentRegistration
	// one registration waits up to 20 s for the group, so the limit leaves room for a second
	awaitPassiveVaultWithinT3(t, ctx, 90*time.Second, safeEnclaveName+"'s agent to have a repo of its own", func(step context.Context) (bool, error) {
		registered, err := enclave.agents.Register(step, register)
		if err != nil {
			if churnLoadTransient(err) != "" {
				return false, nil
			}
			return false, err
		}
		registration = registered
		return registration.Card.AgentRepo != (sidecar.Id{}), nil
	})
	if registration.Name != safeEnclaveAgent || registration.InboxRepoId != registration.Card.AgentRepo || registration.InboxRepoId == me.InboxRepoId {
		t.Fatalf("register %s's agent: %+v", safeEnclaveName, registration)
	}
	for _, network := range []*WorldNetwork{self.network, guest} {
		awaitWorldRepoKeys(t, ctx, self.world, network, registration.InboxRepoId)
	}
	return enclave
}

// Admits build1 as an agents' enclave of Dana's that reads her agents repo and writes its settings with egress. It has no
// agent yet. Answers its own device beside it.
func (self *safeDesk) admitEnclave(ctx context.Context, t testing.TB, me *sidecar.AgentMeRegistration, egress sidecar.EnclaveEgressMode) (*safeEnclave, *WorldNetwork) {
	t.Helper()
	laptop := self.laptop.Sidecar()
	devices, err := self.network.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: safeEnclaveName, Count: 1, Settings: self.device})
	if err != nil {
		t.Fatalf("enroll %s's sidecar: %v", safeEnclaveName, err)
	}
	enclave := &safeEnclave{desk: self, device: devices[0], id: sidecar.NewId()}
	identity := enclave.device.Sidecar().Identity()
	payloadRoot := sha256.Sum256([]byte("a fixture's payload root"))
	bootstrap, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.EnclaveBootstrap{
		EnclaveId: enclave.id.Bytes(), Incarnation: 1, NetworkId: identity.NetworkId.Bytes(), SidecarId: identity.SidecarId.Bytes(),
		Role: protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, ImageVersion: "fixture", PayloadRootSha256: payloadRoot[:],
		BrokerUrl: "https://broker.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	follower := self.laptop.Follower()
	admitter, err := sidecar.NewEnclaveAdmitter(&sidecar.EnclaveAdmitterArgs{Sidecar: laptop, State: func() (*sidecar.ConfigState, error) {
		return follower.Client().State(), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	admission, err := admitter.Admit(ctx, &sidecar.EnclaveAdmitArgs{
		Bootstrap: bootstrap, SidecarId: identity.SidecarId, IdentityPublicKey: identity.IdentityPublicKey,
		ProfileExpiresMs: time.Now().Add(24 * time.Hour).UnixMilli(), Origin: sidecar.SidecarActConfirmed,
	})
	if err != nil || len(admission.ProposalId) != 0 {
		t.Fatalf("admit %s: %+v, %v", safeEnclaveName, admission, err)
	}
	if err := self.network.Follow(ctx, devices); err != nil {
		t.Fatalf("follow the network's log in %s: %v", safeEnclaveName, err)
	}
	store, err := laptop.EnclaveSettingsStore()
	if err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(ctx, enclave.id)
	if err != nil {
		t.Fatalf("read %s's settings: %v", safeEnclaveName, err)
	}
	if _, err := store.Write(ctx, read, &sidecar.EnclaveSettingsFile{
		Version: 1, EnclaveId: enclave.id, Name: safeEnclaveName, Shape: "cpu-4", Role: "agents", Provider: "reference", Label: string(sidecar.ComputeLabelAp),
		Egress: string(egress), Incarnations: []*sidecar.EnclaveProvisionState{{
			Incarnation: 1, Step: sidecar.EnclaveStepRunning, Tries: 1, Bootstrap: bootstrap, SidecarId: &identity.SidecarId,
			StepMs: time.Now().UnixMilli(),
		}},
	}); err != nil {
		t.Fatalf("write %s's settings: %v", safeEnclaveName, err)
	}
	guest := &WorldNetwork{T3Network: self.network.T3Network, Clients: devices}
	enclave.agents = userBotAgentsClient(t, enclave.device)
	awaitWorldRepoKeys(t, ctx, self.world, guest, me.AgentsRepoId)
	return enclave, guest
}

// What the enclave's agent received by now, in order, each message once.
func (self *safeEnclave) messages(ctx context.Context, t testing.TB) []string {
	t.Helper()
	deliveries, refusals := readUserBotAgentDeliveries(ctx, t, self.agents, safeEnclaveAgent, sidecar.NewAgentWakeLimiter(self.device.Settings.Skill))
	if len(refusals) != 0 {
		t.Fatalf("%s's agent refused %d wakes", safeEnclaveName, len(refusals))
	}
	bodies := []string{}
	for _, delivery := range deliveries {
		bodies = append(bodies, delivery.Message.Message.Body)
	}
	if len(bodies) < len(self.received) || !slices.Equal(bodies[:len(self.received)], self.received) {
		bodies = append(slices.Clone(self.received), bodies...)
	}
	self.received = bodies
	return slices.Clone(bodies)
}
