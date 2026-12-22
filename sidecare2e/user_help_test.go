//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Exercises the member's support conversation without contacting a live workspace.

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
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userHelpHost       = "example.com"
	userHelpEntry      = "100171"
	userHelpSecret     = "fixture-sensitive-strawberry-sample-0914"
	userHelpPersonText = "My synthetic build panel stops at the final step."
	userHelpBuildText  = "The synthetic build failed. The enclosed log has its event codes."
	userHelpMcpText    = "The harness saw the synthetic compiler failure."
	userHelpFileText   = "The harness can attach its synthetic compiler output."
	userHelpFile       = "sample compiler output: unexpected end of fixture\n"
	userHelpReply      = "We reproduced the sample build failure and fixed it."
)

var userHelpReplies = []string{
	"We received the report about the synthetic build panel.",
	"The event codes identify the failed synthetic build step.",
	userHelpReply,
}

// The SDK and MCP use the Sidecar client against a private stand-in for the
// feedback workspace. The member vault and the phone's decision are hosted.
func TestE2eUserHelp1(t *testing.T) {
	stock := readUserHelpStock(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()
		if stock != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) { stock.storeFaults.Add(1) })
		}
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "sam-support", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		laptop, phone := network.Owner(), network.Clients[1]
		if _, err := world.SaveAclPolicy(ctx, network, laptop, `{"evidenceDefault":["device"]}`); err != nil {
			t.Fatal(err)
		}
		for _, device := range network.Clients {
			if _, err := device.EvsClient(); err != nil {
				t.Fatal(err)
			}
		}
		vault, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		writer := bindUserMailApprovalRecord(ctx, t, laptop, vault)
		phoneRecord := bindUserMailApprovalRecord(ctx, t, phone, vault)
		gate, err := world.InstallApprovalGate(ctx, laptop)
		if err != nil {
			t.Fatal(err)
		}
		policy, registry := userHelpPolicy(t)
		service, httpClient := openUserHelpService(t)
		_, laptopCheck := userHelpDisclosure(t, laptop, registry)
		phoneAcks, phoneCheck := userHelpDisclosure(t, phone, registry)
		laptopClient, log := openUserHelpClient(t, ctx, laptop.Sidecar(), policy, laptopCheck, httpClient, "laptop")
		defer laptopClient.Close()
		phoneClient, _ := openUserHelpClient(t, ctx, phone.Sidecar(), policy, phoneCheck, httpClient, "phone")
		defer phoneClient.Close()
		app := openUserHelpApp(t, ctx, phone.Sidecar(), phoneClient, registry, phoneAcks, phoneCheck)

		if answer := userHelpPersonSend(t, app, userHelpPersonText); answer.Refusal != sidecar.SupportRefusalDisclosureRequired {
			t.Fatalf("the phone sent without reading and acknowledging the support disclosure: %+v", answer)
		}
		views, err := app.Disclosures()
		if err != nil || !strings.Contains(views, "Synthetic review provider") || !strings.Contains(views, "Support reads messages and selected attachments") {
			t.Fatalf("the phone did not show the signed support disclosure: %v, %s", err, views)
		}
		if err := app.AckDisclosure(sidecar.SupportDisclosureId); err != nil {
			t.Fatal(err)
		}
		awaitUserHelp(t, ctx, "read Sam's hosted acknowledgment on the laptop", func() bool {
			view, err := laptopCheck.Check(ctx, sidecar.SupportDisclosureId)
			return err == nil && view != nil && view.Covered && view.Version == 1
		})

		// The first HTTP response is lost after storage, so the same queued
		// message must survive a service outage without adding a second entry.
		answer := userHelpPersonSend(t, app, userHelpPersonText)
		if answer.Result == nil || answer.Result.Outcome != sidecar.SupportOutcomeQueued {
			t.Fatalf("the phone did not queue Sam's message: %+v", answer)
		}
		awaitUserHelp(t, ctx, "retry the offline message under its original id", func() bool {
			_ = phoneClient.Wake(ctx)
			return service.attemptCount(answer.Result.ClientRef) >= 2
		})
		person := service.message(answer.Result.ClientRef)
		if person == nil || person.Entry != userHelpEntry || !person.Body.Sender.Person || person.Tier != sidecar.SupportTierHuman || person.Body.Text != userHelpPersonText {
			t.Fatalf("the service did not keep one human submission of Sam's exact message: %+v", person)
		}
		if err := laptopClient.Wake(ctx); err != nil {
			t.Fatal(err)
		}

		log.Event(sidecar.SupportLogCodeDaemonStarted, sidecar.SupportLogFieldRelease(userHelpSecret))
		preview, err := log.Bundle(&sidecar.SupportLogBundleArgs{})
		if err != nil {
			t.Fatal(err)
		}
		userHelpCheckBundle(t, laptopClient.Settings(), preview.Bytes)
		build, err := laptopClient.Send(ctx, &sidecar.SupportSendArgs{
			Surface: sidecar.SupportSurfaceHarness, Run: &sidecar.SupportRun{RunId: sidecar.NewId(), ToolCallId: "report-build", MarksKnown: true},
			Sender: &sidecar.SupportSender{AgentName: "builder", Where: "harness"}, Entry: userHelpEntry,
			Kind: "bug", Text: userHelpBuildText, Logs: true,
		})
		if err != nil || build.Outcome != sidecar.SupportOutcomeQueued || build.ApprovalId != nil || build.Manifest == nil {
			t.Fatalf("the clean build report did not queue with a sanitized log manifest: %+v, %v", build, err)
		}
		awaitUserHelp(t, ctx, "post the build report and its log", func() bool {
			_ = laptopClient.Wake(ctx)
			return len(service.attachment(build.ClientRef+"-0")) != 0
		})
		buildPost := service.message(build.ClientRef)
		if buildPost == nil || buildPost.Entry != userHelpEntry || buildPost.Body.Sender.Agent != "builder" || buildPost.Body.Text != userHelpBuildText || buildPost.Tier != sidecar.SupportTierAgent {
			t.Fatalf("the workspace did not receive the clean build report in Sam's conversation: %+v", buildPost)
		}
		sentLog, err := laptopClient.SentBundle(build.ClientRef)
		if err != nil || !bytes.Equal(sentLog, service.attachment(build.ClientRef+"-0")) {
			t.Fatalf("the sending device could not reopen the log it actually shipped: %v", err)
		}
		userHelpCheckBundle(t, laptopClient.Settings(), sentLog)

		workspace := t.TempDir()
		if err := os.WriteFile(filepath.Join(workspace, "sample.txt"), []byte(userHelpFile), 0600); err != nil {
			t.Fatal(err)
		}
		session := openUserHelpMcp(t, ctx, laptop, laptopClient, workspace)
		secret := refuseUserHelpMcp(t, ctx, session, "Fixture secret "+userHelpSecret, sidecar.SupportRefusalSecretInMessage)
		if strings.Contains(secret, userHelpSecret) {
			t.Fatal("the MCP send did not refuse the secret without echoing it")
		}
		if err := laptopClient.Wake(ctx); err != nil {
			t.Fatal(err)
		}
		if pending, err := writer.Approvals().Pending(ctx); err != nil || len(pending) != 0 || service.messageCount() != 2 {
			t.Fatalf("a refused secret reached the approval queue or service: %d, %v", len(pending), err)
		}
		items, err := laptopClient.List(&sidecar.SupportListArgs{AgentName: "build-helper"})
		if err != nil || len(items) != 0 {
			t.Fatalf("the refused secret left a queued draft: %+v, %v", items, err)
		}

		fileRef, fileApproval := queueUserHelpMcp(t, ctx, session, writer, userHelpFileText, []string{"sample.txt"})
		if service.attemptCount(fileRef) != 0 || len(service.attachment(fileRef+"-1")) != 0 {
			t.Fatal("MCP message or file reached the service before Sam approved it")
		}
		// The generic approval card still withholds file approvals until the
		// support conversation can show the entire file to the person.
		decideUserHelpDraft(t, ctx, app, writer, phoneRecord, gate, phone.Sidecar(), vault, fileApproval, userHelpFileText, true)
		if err := laptopClient.Wake(ctx); err != nil {
			t.Fatal(err)
		}
		if service.attemptCount(fileRef) != 0 || len(service.attachment(fileRef+"-1")) != 0 {
			t.Fatal("a refused file or its message reached the service")
		}

		mcpRef, mcpApproval := queueUserHelpMcp(t, ctx, session, writer, userHelpMcpText, nil)
		if service.attemptCount(mcpRef) != 0 {
			t.Fatal("the separate MCP message reached the service before Sam approved it")
		}
		mcpRun := decideUserHelpDraft(t, ctx, app, writer, phoneRecord, gate, phone.Sidecar(), vault, mcpApproval, userHelpMcpText, false)
		awaitUserHelp(t, ctx, "send the separately approved MCP message", func() bool {
			_ = laptopClient.Wake(ctx)
			return service.message(mcpRef) != nil
		})
		mcpPost := service.message(mcpRef)
		if mcpPost == nil || mcpPost.Entry != userHelpEntry || mcpPost.Body.Text != userHelpMcpText || mcpPost.Body.Sender.Agent != "build-helper" ||
			mcpPost.Tier != sidecar.SupportTierReleased || mcpPost.Approved != sidecar.SupportApprovedPerson {
			t.Fatalf("the provider did not record the file under the phone's release and exact agent name: %+v", mcpPost)
		}
		if stock != nil {
			status, err := gate.Inbox().Status(mcpApproval)
			if err != nil || status == nil || status.State != sidecar.ApprovalStatusSpent || status.Uses != 1 || status.UsedCount != 1 {
				t.Fatalf("the released support report did not spend its signed approval once: %+v, %v", status, err)
			}
			stock.checkApprovedReport(ctx, t, world, laptop, phone, writer, phoneRecord.Reader(), vault, mcpApproval, mcpRun, mcpPost)
		}

		updates := make(chan *sidecar.SupportNotification, 12)
		defer phoneClient.AddListener(func(update *sidecar.SupportUpdate) {
			if notification, ok := sidecar.SupportNotificationOf(update); ok {
				select {
				case updates <- notification:
				default:
					t.Error("support emitted more notifications than the case allows")
				}
			}
		})()
		service.reply()
		if err := phoneClient.Wake(ctx); err != nil {
			t.Fatal(err)
		}
		if err := laptopClient.Wake(ctx); err != nil {
			t.Fatal(err)
		}
		raw, err := app.Support().Conversation("")
		if err != nil {
			t.Fatal(err)
		}
		userHelpCheckConversation(t, raw)
		other, err := world.AddNetwork(ctx, "cleo-support", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		otherClient, _ := openUserHelpClient(t, ctx, other.Owner().Sidecar(), policy, nil, httpClient, "cleo")
		defer otherClient.Close()
		if err := otherClient.Wake(ctx); err != nil {
			t.Fatal(err)
		}
		if items, err := otherClient.List(nil); err != nil || len(items) != 0 {
			t.Fatalf("Sam's support conversation appeared in the unrelated member's view: %d items, %v", len(items), err)
		}
		if _, err := otherClient.Read(ctx, &sidecar.SupportReadArgs{Entry: userHelpEntry}); sidecar.SupportRefusalOf(err) != sidecar.SupportRefusalNotFound {
			t.Fatalf("an unrelated member could open Sam's support entry: %v", err)
		}
		phoneReplyNotices := map[uint32]bool{}
		for len(updates) > 0 {
			notice := <-updates
			wire, err := json.Marshal(notice)
			if err != nil {
				t.Fatal(err)
			}
			for _, reply := range userHelpReplies {
				if bytes.Contains(wire, []byte(reply)) {
					t.Fatal("a support notification carried the reply's text")
				}
			}
			if notice.Kind == sidecar.SupportNotificationReply && notice.Entry == userHelpEntry {
				if phoneReplyNotices[notice.Seq] {
					t.Fatalf("phone emitted a duplicate notification for reply %d", notice.Seq)
				}
				phoneReplyNotices[notice.Seq] = true
			}
		}
		if len(phoneReplyNotices) != len(userHelpReplies) {
			t.Fatalf("phone emitted %d notifications for %d replies", len(phoneReplyNotices), len(userHelpReplies))
		}
		stubs := callUserHelpMcp(t, ctx, session, "support_list", map[string]any{})
		if stubs.IsError || strings.Contains(userHelpMcpWire(t, stubs), userHelpReply) || !strings.Contains(userHelpMcpWire(t, stubs), userHelpEntry) {
			t.Fatal("the MCP stub did not expose just the agent's conversation metadata")
		}
		runs, err := laptop.Sidecar().Runs()
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(runs.TaintReasons(mcpRun), sidecar.RunTaintUntrustedData) {
			t.Fatal("a support notice or stub tainted the MCP run for reading reply text")
		}
		reply := callUserHelpMcp(t, ctx, session, "support_read", map[string]any{"entry": userHelpEntry, "after": 5})
		replyWire := userHelpMcpWire(t, reply)
		if reply.IsError || !strings.Contains(replyWire, userHelpReply) || !strings.Contains(replyWire, mcp.McpUntrustedBegin) ||
			!slices.Contains(runs.TaintReasons(mcpRun), sidecar.RunTaintUntrustedData) {
			t.Fatal("the private MCP session did not retrieve the reply when it asked to read")
		}

		report, err := laptopClient.Report(ctx, &sidecar.SupportReportArgs{Surface: sidecar.SupportSurfacePerson, Code: "daemon.started"})
		if err != nil || report.Outcome != sidecar.SupportOutcomeQueued {
			t.Fatalf("the explicit report of the sidecar event code did not queue: %+v, %v", report, err)
		}
		awaitUserHelp(t, ctx, "post the closed-field report", func() bool {
			_ = laptopClient.Wake(ctx)
			return service.message(report.ClientRef) != nil
		})
		reportPost := service.message(report.ClientRef)
		var closed sidecar.SupportReportBody
		if err := json.Unmarshal(reportPost.Raw, &closed); err != nil || closed.Report == nil || (closed.Report.Component != "daemon" || closed.Report.Code != "started") ||
			closed.Tier != sidecar.SupportTierAuto || bytes.Contains(reportPost.Raw, []byte(userHelpSecret)) || bytes.Contains(reportPost.Raw, []byte(`"text"`)) {
			t.Fatalf("the workspace did not receive the closed-field report: %v, %s", err, reportPost.Raw)
		}
		if err := laptopClient.SetPersonKey(&sidecar.SupportPersonKey{Agents: false, AgentLogs: false}); err != nil {
			t.Fatal(err)
		}
		refuseUserHelpMcp(t, ctx, session, "Another synthetic build report", sidecar.SupportRefusalSupportOff)
		if service.messageCount() != 4 {
			t.Fatal("Sam's agent-off setting did not refuse a further report")
		}
		if stock != nil {
			stock.completed = true
		}
	})
}

func awaitUserHelp(t testing.TB, ctx context.Context, phase string, ready func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("%s: %v", phase, ctx.Err())
		}
	}
}

func userHelpCheckBundle(t testing.TB, settings *sidecar.SupportSettings, compressed []byte) {
	t.Helper()
	doc, err := sidecar.SupportLogBundleOpen(compressed, settings.BundleMaxByteCount)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(doc)
	hasCode := false
	for _, event := range doc.Events {
		hasCode = hasCode || (event.Component == "daemon" && event.Code == "started")
	}
	if err != nil || !hasCode || bytes.Contains(raw, []byte(userHelpSecret)) {
		t.Fatalf("the diagnostic bundle lost its event code or exposed a planted string: %v", err)
	}
}

func userHelpCheckConversation(t testing.TB, raw string) {
	t.Helper()
	var view struct {
		Items []struct {
			Stub     *sidecar.SupportItemStub      `json:"stub"`
			Messages []*sidecar.SupportReadMessage `json:"messages"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &view); err != nil || len(view.Items) != 1 {
		t.Fatalf("the phone did not receive one conversation from both devices: %v, %s", err, raw)
	}
	item := view.Items[0]
	if item.Stub == nil || item.Stub.Entry != userHelpEntry || item.Stub.Status != "fixed" || item.Stub.FixedIn != "2026.12.03+1" ||
		len(item.Messages) != 4+len(userHelpReplies) {
		t.Fatalf("the phone did not see all three submissions and the fixed reply: %s", raw)
	}
	want := []struct{ from, text string }{
		{"you", userHelpPersonText}, {"builder", userHelpBuildText}, {"build-helper", userHelpMcpText},
	}
	for i, msg := range item.Messages[:len(want)] {
		if msg == nil || msg.From != want[i].from || msg.Text != want[i].text || msg.Reply {
			t.Fatalf("phone message %d lost the exact sender or text: %+v", i, msg)
		}
	}
	for i, text := range userHelpReplies {
		msg := item.Messages[len(want)+i]
		if msg == nil || msg.From != "support" || msg.Text != text || !msg.Reply {
			t.Fatalf("phone reply %d lost the sender, text or reply mark: %+v", i, msg)
		}
	}
	if status := item.Messages[len(item.Messages)-1]; status == nil || status.Seq != uint32(len(item.Messages)) ||
		status.From != "support" || !status.Reply || status.Text != "" {
		t.Fatalf("the fixed status did not preserve its place after the reply: %+v", status)
	}
}

func userHelpPolicy(t testing.TB) (*sidecar.ComputePolicyStore, *sidecar.ComputeDisclosureRegistry) {
	t.Helper()
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: "user-help", Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	policy := release.NewPolicy(1)
	disclosure := policy.Disclosure(sidecar.SupportDisclosureId)
	disclosure.GraceDays = 0
	words := disclosure.Locales[0]
	words.Summary = "Support reads messages and selected attachments."
	words.Exposed = []string{"Synthetic review provider reads the selected submission."}
	words.Private = []string{"Other synthetic workspace data stays on the device."}
	policy.Support, err = json.Marshal(sidecar.SupportPolicyLine{
		Host: userHelpHost, Subprocessors: []*sidecar.SupportSubprocessor{{Name: "Synthetic review provider", Purpose: "test triage", Retention: "no retention"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := release.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	device, err := release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: signed})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := sidecar.NewComputeDisclosureRegistry(&sidecar.ComputeDisclosureRegistryArgs{Source: device.Store})
	if err != nil {
		t.Fatal(err)
	}
	return device.Store, registry
}

func userHelpDisclosure(t testing.TB, device *sidecart3.T3Device, registry *sidecar.ComputeDisclosureRegistry) (*sidecar.ComputeDisclosureAcks, *sidecar.ComputeDisclosureCheck) {
	t.Helper()
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	return userHelpCoreDisclosure(t, device.Sidecar(), evs, device.Follower(), registry)
}

// The same on any device's core, by its own vault client and follower.
func userHelpCoreDisclosure(t testing.TB, core *sidecar.Sidecar, evs *sidecar.EvsClient, follower *sidecar.SidecarConfigFollower, registry *sidecar.ComputeDisclosureRegistry) (*sidecar.ComputeDisclosureAcks, *sidecar.ComputeDisclosureCheck) {
	t.Helper()
	store, err := sidecar.NewMemberHarnessConfig(&sidecar.MemberHarnessConfigArgs{
		Self: func() (sidecar.Id, error) { return core.Identity().SidecarId, nil },
		Authority: func() (sidecar.MemberHarnessConfigAuthority, error) {
			return sidecar.NewMemberHarnessConfigAuthority(follower.VerifiedState())
		},
		Vault: func(id sidecar.Id) sidecar.MemberHarnessConfigVault { return evs.Repo(id) },
	})
	if err != nil {
		t.Fatal(err)
	}
	acks, err := sidecar.NewComputeDisclosureAcks(&sidecar.ComputeDisclosureAcksArgs{
		Store: func() (*sidecar.MemberHarnessConfig, error) { return store, nil }, Registry: registry,
	})
	if err != nil {
		t.Fatal(err)
	}
	check, err := sidecar.NewComputeDisclosureCheck(&sidecar.ComputeDisclosureCheckArgs{Registry: registry, Acks: acks})
	if err != nil {
		t.Fatal(err)
	}
	return acks, check
}

type userHelpSources struct {
	ctx   context.Context
	check *sidecar.ComputeDisclosureCheck
	token string
}

func (self *userHelpSources) SupportDisclosure() (*sidecar.SupportDisclosureState, error) {
	if self.check == nil {
		return &sidecar.SupportDisclosureState{}, nil
	}
	ctx, cancel := context.WithTimeout(self.ctx, 5*time.Second)
	defer cancel()
	verdict, err := self.check.Check(ctx, sidecar.SupportDisclosureId)
	if err != nil {
		return nil, err
	}
	return &sidecar.SupportDisclosureState{Current: verdict.Version, Acknowledged: verdict.Acknowledged}, nil
}

func (self *userHelpSources) SupportToken(context.Context) (string, error) { return self.token, nil }

func (self *userHelpSources) SupportSecrets() [][]byte { return [][]byte{[]byte(userHelpSecret)} }

func openUserHelpClient(t testing.TB, ctx context.Context, core *sidecar.Sidecar, policy *sidecar.ComputePolicyStore, check *sidecar.ComputeDisclosureCheck,
	httpClient *http.Client, name string, configure ...func(*sidecar.SupportClientArgs)) (*sidecar.SupportClient, *sidecar.SupportLog) {
	t.Helper()
	settings := sidecar.DefaultSupportSettings()
	settings.ServiceEnabled = true
	settings.LoopInterval = 30 * time.Second
	settings.RetryFirstInterval = time.Second
	settings.RetryMaxInterval = 2 * time.Second
	settings.PostTimeout = 4 * time.Second
	log, err := sidecar.OpenSupportLog(&sidecar.SupportLogArgs{Directory: t.TempDir(), Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(log.Close)
	sources := &userHelpSources{ctx: ctx, check: check, token: "fixture-" + name}
	args := &sidecar.SupportClientArgs{
		Host: core, Settings: settings, Log: log, HttpClient: httpClient,
		// the directory the running client is given (support_component.go), where what it keeps for its member goes
		Store:   func() (sidecar.SidecarStore, error) { return core.LocalStore().Directory("support", "support") },
		Sources: &sidecar.SupportSources{Policy: policy, Tokens: sources, Disclosures: sources, Secrets: sources},
	}
	for _, setup := range configure {
		setup(args)
	}
	client, err := sidecar.NewSupportClient(args)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	if err := client.SetPersonKey(&sidecar.SupportPersonKey{Agents: true, AgentLogs: true}); err != nil {
		t.Fatal(err)
	}
	return client, log
}

// The release's default Support client does not expose its private HTTPS
// transport. These app handlers forward to the enabled test Client.
func openUserHelpApp(t testing.TB, ctx context.Context, core *sidecar.Sidecar, client *sidecar.SupportClient, registry *sidecar.ComputeDisclosureRegistry,
	acks *sidecar.ComputeDisclosureAcks, check *sidecar.ComputeDisclosureCheck, extra ...*sidecar.DaemonMethod) *sdk.Sidecar {
	t.Helper()
	methods := append(extra, sidecar.DaemonApprovalsAppMethods()...)
	methods = append(methods, sidecar.DaemonComputeDisclosureMethods(&sidecar.DaemonComputeDisclosureBackends{
		List: func(ctx context.Context, _ *sidecar.Sidecar, locale string) (*sidecar.ComputeDisclosureList, error) {
			list, err := registry.List(locale)
			if err != nil {
				return nil, err
			}
			verdict, err := check.Check(ctx, sidecar.SupportDisclosureId)
			if err != nil {
				return nil, err
			}
			for _, view := range list.Disclosures {
				if view.Id == sidecar.SupportDisclosureId {
					view.Covered, view.Acknowledged, view.Scope = verdict.Covered, verdict.Acknowledged, verdict.Scope
				}
			}
			return list, nil
		},
		Ack: func(ctx context.Context, _ *sidecar.Sidecar, args *sidecar.ComputeDisclosureAckArgs) error {
			return acks.Ack(ctx, args)
		},
	})...)
	methods = append(methods,
		&sidecar.DaemonMethod{Name: "approvals.list", Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
			// The SDK reads native membership approvals before the Record's
			// separate action requests, as it does with ur's CLI daemon.
			items, err := core.PendingApprovals()
			return map[string]any{"items": items}, err
		}},
		&sidecar.DaemonMethod{Name: "support.send", Network: true, Confirm: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			var draft struct {
				Text            string                 `json:"text"`
				Entry           string                 `json:"entry"`
				Kind            string                 `json:"kind"`
				Logs            bool                   `json:"logs"`
				Files           []*sidecar.SupportFile `json:"files"`
				SecretConfirmed bool                   `json:"secret_confirmed"`
			}
			if err := json.Unmarshal(call.Params, &draft); err != nil {
				return nil, err
			}
			answer, err := client.Send(ctx, &sidecar.SupportSendArgs{
				Surface: sidecar.SupportSurfacePerson, Text: draft.Text, Entry: draft.Entry, Kind: draft.Kind, Logs: draft.Logs,
				Files: draft.Files, SecretConfirmed: draft.SecretConfirmed,
			})
			var refused *sidecar.SupportRefusalError
			if errors.As(err, &refused) {
				return &userHelpSendAnswer{Refusal: refused.Refusal, Detail: refused.Error()}, nil
			}
			return &userHelpSendAnswer{Result: answer}, err
		}},
		&sidecar.DaemonMethod{Name: "support.ls", Network: true, Handler: func(_ context.Context, call *sidecar.DaemonCall) (any, error) {
			var filter struct {
				Status string `json:"status"`
			}
			if err := json.Unmarshal(call.Params, &filter); err != nil {
				return nil, err
			}
			items, err := client.List(&sidecar.SupportListArgs{Scope: "member", Status: filter.Status})
			return map[string]any{"items": items}, err
		}},
		&sidecar.DaemonMethod{Name: "support.show", Network: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			var request struct {
				Entry string `json:"entry"`
			}
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			return client.Read(ctx, &sidecar.SupportReadArgs{Entry: request.Entry})
		}},
		&sidecar.DaemonMethod{Name: "support.delete", Network: true, Confirm: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			var request struct {
				Entry string `json:"entry"`
			}
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			return nil, client.Delete(ctx, request.Entry)
		}},
		// the second act after a delete, as ur daemon answers it (cmd_support_erase.go)
		&sidecar.DaemonMethod{Name: "support.erase", Network: true, Confirm: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			var request struct {
				Entry string `json:"entry"`
			}
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			eraser, err := client.RecordEraser(core.Record)
			if err != nil {
				return nil, err
			}
			return eraser.Erase(ctx, &sidecar.SupportEraseRecordArgs{Entry: request.Entry, Confirmed: call.Confirmed})
		}},
		&sidecar.DaemonMethod{Name: "support.erase_progress", Network: true, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
			var request struct {
				ErasureId string `json:"erasure_id"`
			}
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			erasureId, err := sidecar.ParseId(request.ErasureId)
			if err != nil {
				return nil, sidecar.ErrSupportEraseUnknown
			}
			eraser, err := client.RecordEraser(core.Record)
			if err != nil {
				return nil, err
			}
			return eraser.Progress(ctx, erasureId)
		}},
	)
	return net6SdkApp(t, ctx, core, methods)
}

type userHelpSendAnswer struct {
	Result  *sidecar.SupportSendResult `json:"result,omitempty"`
	Refusal sidecar.SupportRefusal     `json:"refusal,omitempty"`
	Detail  string                     `json:"detail,omitempty"`
}

func userHelpPersonSend(t testing.TB, app *sdk.Sidecar, text string) *userHelpSendAnswer {
	t.Helper()
	request, err := json.Marshal(map[string]string{"text": text, "kind": "bug"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := app.Support().Send(string(request))
	if err != nil {
		t.Fatal(err)
	}
	answer := &userHelpSendAnswer{}
	if err := json.Unmarshal([]byte(raw), answer); err != nil {
		t.Fatal(err)
	}
	return answer
}

// Submits a draft over MCP and flushes the actual approval request into the member vault.
func queueUserHelpMcp(t testing.TB, ctx context.Context, session *mcpclient.ClientSession, writer *sidecar.SidecarRecord, text string,
	files []string) (string, sidecar.Id) {
	t.Helper()
	args := map[string]any{"text": text, "entry": userHelpEntry}
	if len(files) != 0 {
		args["files"] = files
	}
	result := callUserHelpMcp(t, ctx, session, "support_send", args)
	queued := &struct {
		Outcome    string `json:"outcome"`
		ClientRef  string `json:"client_ref"`
		ApprovalId string `json:"approval_id"`
	}{}
	decodeUserHelpMcp(t, result, queued)
	approvalId, err := sidecar.ParseId(queued.ApprovalId)
	if err != nil || queued.Outcome != sidecar.SupportOutcomeApprovalPending || queued.ClientRef == "" {
		t.Fatalf("MCP did not ask Sam before sending the draft: %+v, %v", queued, err)
	}
	if err := writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	return queued.ClientRef, approvalId
}

// Uses the stock phone card, which approves complete drafts and may deny those it cannot show whole.
func decideUserHelpDraft(t testing.TB, ctx context.Context, app *sdk.Sidecar, writer, phoneRecord *sidecar.SidecarRecord, gate *sidecar.ApprovalGate,
	phone *sidecar.Sidecar, vault, id sidecar.Id, text string, withheldFile bool) sidecar.Id {
	t.Helper()
	written := userHelpPendingRequest(t, ctx, writer, vault, id, "the requester's hosted vault")
	if request := written.Request.Action.Action.GetSupport(); request.GetText() != text || request.GetEntry() != userHelpEntry {
		t.Fatal("the signed support request did not bind the exact text and conversation")
	}
	if _, err := writer.ApprovalNotices().Pass(ctx); err != nil {
		t.Fatalf("publish the support request's notice: %v", err)
	}
	notice := readUserRecordApprovalNotice(ctx, t, phone.EvsClient().Repo(vault), id)
	if notice.SignerSidecarId != written.WriterSidecarId {
		t.Fatal("the phone did not verify the notice's push as the support requester's")
	}
	read := userHelpPendingRequest(t, ctx, phoneRecord, vault, id, "the phone's shared vault reader")
	if !bytes.Equal(read.Request.Action.Bytes, written.Request.Action.Bytes) {
		t.Fatal("the phone read a different support draft from what the requester wrote")
	}
	if checked, err := phoneRecord.Approvals().CheckNotices(ctx, vault); err != nil || !slices.Contains(checked.Backed, id) {
		t.Fatalf("the phone could not bind the notice to its signed support request: %v", err)
	}
	approvals := app.GetApprovals()
	if approvals == nil || approvals.GetPending() == nil {
		t.Fatal("the SDK could not read the phone's approval view")
	}
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, id)
	if shown.Action != "support_send" || shown.Channel != "device" || shown.Uses != 1 || !strings.Contains(shown.Text, text) {
		t.Fatalf("the phone did not show a one-use device decision for the exact support draft: %+v", shown)
	}
	verdict := sdk.SidecarDecisionApprove
	if withheldFile {
		if shown.Decisions == nil || shown.Decisions.Contains(sdk.SidecarDecisionApprove) || !shown.Decisions.Contains(sdk.SidecarDecisionDeny) ||
			!strings.Contains(shown.Text, "support conversation's card") {
			t.Fatalf("the phone offered approval without displaying the file: %+v", shown)
		}
		verdict = sdk.SidecarDecisionDeny
	}
	if withheldFile {
		files := read.Request.Action.Action.GetSupport().GetFiles()
		if len(files) != 1 || files[0].GetName() != "sample.txt" {
			t.Fatalf("the signed draft did not bind the missing file preview: %+v", files)
		}
	}
	approveUserRecordAction(ctx, t, approvals, phoneRecord, writer, gate, id, verdict, phone.Identity().SidecarId, read.Request)
	run, err := sidecar.IdFromBytes(read.Request.Request.GetRunId())
	if err != nil {
		t.Fatalf("the request did not identify the actual MCP run: %v", err)
	}
	return run
}

// Reads the exact approval request from one enrolled device's verified record projection.
func userHelpPendingRequest(t testing.TB, ctx context.Context, record *sidecar.SidecarRecord, vault, id sidecar.Id, phase string) *sidecar.RecordPendingApproval {
	t.Helper()
	requests, err := record.Approvals().Pending(ctx)
	if err != nil {
		t.Fatalf("read %s: %v", phase, err)
	}
	var refused []error
	for _, row := range requests {
		if row.Refused != nil {
			refused = append(refused, row.Refused)
		}
		if row.LogId == vault && row.Request != nil && row.Request.ApprovalId() == id {
			return row
		}
	}
	t.Fatalf("%s did not contain the exact support request (%d rows, refused %v)", phase, len(requests), refused)
	return nil
}

type userHelpMcpNetwork struct {
	mcp.McpToolNetwork
	core   *sidecar.Sidecar
	client *sidecar.SupportClient
}

func (self *userHelpMcpNetwork) Support() (*sidecar.SupportClient, error) { return self.client, nil }

func (self *userHelpMcpNetwork) Runs() (*sidecar.RunStore, error) { return self.core.Runs() }

// The replacement HTTPS service supplies no exception to a live read floor.
func (self *userHelpMcpNetwork) McpModelFloor(ctx context.Context, id sidecar.Id) (sidecar.ComputeModelRule, error) {
	return self.core.McpModelFloor(ctx, id)
}

func (self *userHelpMcpNetwork) McpReadGrant(process sidecar.ProcessIdentity, harness string) (sidecar.Id, error) {
	return self.core.McpReadGrant(process, harness)
}

func (self *userHelpMcpNetwork) ResolveAgentId(label string) (sidecar.Id, error) {
	return self.core.ResolveAgentId(label)
}

func openUserHelpMcp(t testing.TB, ctx context.Context, device *sidecart3.T3Device, client *sidecar.SupportClient, workspace string) *mcpclient.ClientSession {
	t.Helper()
	core := device.Sidecar()
	daemon := &agentsMcpDaemon{
		networkId: core.Identity().NetworkId,
		network:   &userHelpMcpNetwork{McpToolNetwork: mcp.McpNetworkOf(core, device.Follower().AclEngine()), core: core, client: client},
	}
	settings := mcp.NewMcpServerSettings(device.Settings, sidecar.Version)
	settings.Support = client.Settings()
	server := mcp.NewMcpServer(daemon, settings)
	mcp.NewDaemonMcpCatalog(server, nil).Install(server)
	remote, local := net.Pipe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		defer remote.Close()
		_ = server.Serve(ctx, &sidecar.DaemonHello{Mode: sidecar.DaemonModeMcp, Version: sidecar.Version, Harness: "test-harness", Agent: "build-helper", Cwd: workspace}, remote)
	}()
	t.Cleanup(func() {
		local.Close()
		<-served
	})
	cli := mcpclient.NewClient(&mcpclient.Implementation{Name: "support-e2e", Version: "1"}, nil)
	session, err := cli.Connect(ctx, &mcpclient.IOTransport{Reader: local, Writer: local}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func callUserHelpMcp(t testing.TB, ctx context.Context, session *mcpclient.ClientSession, name string, args map[string]any) *mcpclient.CallToolResult {
	t.Helper()
	result, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s through MCP: %v", name, err)
	}
	return result
}

// Checks a refusal whether the MCP transport reports an RPC error or a tool error result.
func refuseUserHelpMcp(t testing.TB, ctx context.Context, session *mcpclient.ClientSession, text string, expected sidecar.SupportRefusal) string {
	t.Helper()
	result, err := session.CallTool(ctx, &mcpclient.CallToolParams{
		Name: "support_send", Arguments: map[string]any{"text": text, "entry": userHelpEntry},
	})
	refusal := ""
	switch {
	case err != nil:
		refusal = err.Error()
	case result != nil && result.IsError:
		refusal = userHelpMcpWire(t, result)
	}
	if !strings.Contains(refusal, string(expected)) {
		t.Fatalf("MCP did not refuse the draft with %s", expected)
	}
	return refusal
}

func decodeUserHelpMcp(t testing.TB, result *mcpclient.CallToolResult, dst any) {
	t.Helper()
	if result.IsError {
		t.Fatalf("MCP refused the support call: %s", userHelpMcpWire(t, result))
	}
	wire, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	reply := &struct {
		Source string `json:"source"`
		Data   any    `json:"data"`
	}{Data: dst}
	if err := json.Unmarshal(wire, reply); err != nil || reply.Source != sidecar.SupportDisclosureId {
		t.Fatalf("MCP did not return a support result: %v, %s", err, wire)
	}
}

func userHelpMcpWire(t testing.TB, result *mcpclient.CallToolResult) string {
	t.Helper()
	wire, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return string(wire)
}

// The provider is a loopback TLS fixture. Its two credentials distinguish
// Sam's devices, and its event cursor belongs to the authenticated member.
type userHelpService struct {
	mu             sync.Mutex
	failAfterStore bool
	attempts       map[string]int
	messages       map[string]*userHelpPost
	attachments    map[string][]byte
	events         []*sidecar.SupportServiceEvent
	seq            map[string]uint32
}

type userHelpPost struct {
	Body     *sidecar.SupportBody
	Raw      []byte
	Entry    string
	Seq      uint32
	Tier     sidecar.SupportTier
	Approved string
}

func openUserHelpService(t testing.TB) (*userHelpService, *http.Client) {
	t.Helper()
	service := &userHelpService{
		failAfterStore: true, attempts: map[string]int{}, messages: map[string]*userHelpPost{},
		attachments: map[string][]byte{}, seq: map[string]uint32{},
	}
	srv := httptest.NewTLSServer(service)
	t.Cleanup(srv.Close)
	transport := srv.Client().Transport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != userHelpHost+":443" {
			return nil, fmt.Errorf("unexpected support fixture destination %q", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	t.Cleanup(transport.CloseIdleConnections)
	return service, &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

func (self *userHelpService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.TLS == nil || r.Host != userHelpHost {
		http.NotFound(w, r)
		return
	}
	auth := r.Header.Get("Authorization")
	if auth != "Bearer fixture-laptop" && auth != "Bearer fixture-phone" && auth != "Bearer fixture-cleo" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	self.mu.Lock()
	defer self.mu.Unlock()
	if r.Method == http.MethodGet && r.URL.Path == "/v1/events" && r.URL.Query().Get("scope") == "member" {
		w.Header().Set("Content-Type", "text/event-stream")
		if auth == "Bearer fixture-cleo" {
			return
		}
		cursor, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
		for index, event := range self.events {
			if index+1 > cursor {
				encoded, err := json.Marshal(event)
				if err != nil {
					http.Error(w, "invalid event", http.StatusInternalServerError)
					return
				}
				fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", index+1, event.Type, encoded)
			}
		}
		return
	}
	if auth == "Bearer fixture-cleo" {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/v1/entries" {
		if post := self.messages[r.URL.Query().Get("client_ref")]; post != nil {
			json.NewEncoder(w).Encode(map[string]any{"entries": []any{map[string]any{"id": post.Entry, "seq": post.Seq}}})
		} else {
			http.NotFound(w, r)
		}
		return
	}
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 5<<20))
	if key == "" || err != nil {
		http.Error(w, "missing idempotency key or body", http.StatusBadRequest)
		return
	}
	if r.URL.Path == "/v1/entries/"+userHelpEntry+"/attachments" {
		if previous := self.attachments[key]; previous != nil && !bytes.Equal(previous, data) {
			http.Error(w, "different attachment under the existing key", http.StatusConflict)
			return
		}
		self.attachments[key] = data
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte("{}"))
		return
	}
	body := &sidecar.SupportBody{}
	if err := json.Unmarshal(data, body); err != nil || body.Sender == nil || body.ClientRef != key || body.Product != sidecar.SupportProductUrnetwork {
		http.Error(w, "invalid message", http.StatusBadRequest)
		return
	}
	entry, eventType := userHelpEntry, "followup"
	switch {
	case r.URL.Path == "/v1/entries" && body.Entry == "":
		eventType = "submitted"
		if 0 < self.seq[userHelpEntry] && self.messages[key] == nil {
			entry = "100172"
		}
	case r.URL.Path == "/v1/entries/"+userHelpEntry+"/followups" && body.Entry == userHelpEntry && self.seq[entry] != 0:
	default:
		http.NotFound(w, r)
		return
	}
	self.attempts[key]++
	post := self.messages[key]
	replayed := post != nil
	if replayed && !bytes.Equal(post.Raw, data) {
		http.Error(w, "different message under the existing key", http.StatusConflict)
		return
	}
	if !replayed {
		self.seq[entry]++
		post = &userHelpPost{
			Entry: entry, Seq: self.seq[entry], Body: body, Raw: data,
			Tier: sidecar.SupportTier(r.Header.Get("Support-Tier")), Approved: r.Header.Get("Support-Approved"),
		}
		self.messages[key] = post
		self.events = append(self.events, &sidecar.SupportServiceEvent{
			Entry: entry, Seq: post.Seq, Type: eventType, Status: "received", Body: body.Text,
			Agent: body.Sender.Agent, Tier: post.Tier, ClientRef: body.ClientRef, At: time.Now().UTC(),
		})
	}
	if self.failAfterStore {
		self.failAfterStore = false
		http.Error(w, "fixture lost response", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]any{"id": post.Entry, "seq": post.Seq, "status": "received", "replayed": replayed})
}

func (self *userHelpService) message(key string) *userHelpPost {
	self.mu.Lock()
	defer self.mu.Unlock()
	return self.messages[key]
}

func (self *userHelpService) messageCount() int {
	self.mu.Lock()
	defer self.mu.Unlock()
	return len(self.messages)
}

func (self *userHelpService) attemptCount(key string) int {
	self.mu.Lock()
	defer self.mu.Unlock()
	return self.attempts[key]
}

func (self *userHelpService) attachment(key string) []byte {
	self.mu.Lock()
	defer self.mu.Unlock()
	return self.attachments[key]
}

func (self *userHelpService) reply() {
	self.mu.Lock()
	defer self.mu.Unlock()
	for _, reply := range userHelpReplies {
		self.seq[userHelpEntry]++
		self.events = append(self.events, &sidecar.SupportServiceEvent{
			Entry: userHelpEntry, Seq: self.seq[userHelpEntry], Type: "note", Note: reply, By: "support", At: time.Now().UTC(),
		})
	}
	self.seq[userHelpEntry]++
	self.events = append(self.events, &sidecar.SupportServiceEvent{
		Entry: userHelpEntry, Seq: self.seq[userHelpEntry], Type: "status", Status: "fixed", FixedIn: "2026.12.03+1", Final: true, At: time.Now().UTC(),
	})
}
