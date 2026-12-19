//go:build sidecar_pending

// The actual device outbox and the private feedback service share one TLS
// listener. A synthetic person decides one pending kind-27 request.
package feedback

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// All host facilities except the simulated approval use the enrolled device.
type testSupportApprover struct {
	*sidecar.Sidecar
	stateLock sync.Mutex
	id        sidecar.Id
	canonical []byte
	approved  bool
}

// Hold the exact submitted bytes until the operator acts. A different request cannot spend the decision.
func (self *testSupportApprover) Authorize(ctx context.Context, action *sidecar.SidecarAction, decision *bridge.Signed) error {
	if action.Kind != sidecar.SidecarActionSupportSend || decision != nil || len(action.Canonical) == 0 {
		return errors.New("unexpected approval")
	}
	approved := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.canonical == nil {
			self.canonical = bytes.Clone(action.Canonical)
		}
		return self.approved && bytes.Equal(self.canonical, action.Canonical)
	}()
	if !approved {
		return &sidecar.ApprovalPendingError{ApprovalId: self.id}
	}
	ref, err := action.Effect.Run(ctx, self.id[:])
	if err != nil {
		return err
	}
	action.Outcome = &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeDone, EffectRef: ref}
	return nil
}

// The fixture grants only the request the device presented.
func (self *testSupportApprover) approve() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.approved = true
}

// The native and test-hooks legs both exercise the full conversation.
func TestSupportEndToEnd(t *testing.T) {
	testSupportConversation(t, nil)
}

// The test-hooks leg also reads these same messages through the SDK on the same enrolled store.
func testSupportConversation(t *testing.T, readApp func(testing.TB, *sidecar.Sidecar, []string)) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		net := sidecartest.NewNet(t.Context(), nil)
		t.Cleanup(net.Close)
		device, err := net.AddSidecar("support-integration", nil)
		if err != nil {
			t.Fatal(err)
		}
		core := device.Sidecar()
		sender := world.device(server.Id(*core.NetworkId()), server.NewId())
		sources := &testDeviceSources{token: sender.Token}
		settings := sidecar.DefaultSupportSettings()
		settings.ServiceEnabled = true
		ring, err := sidecar.OpenSupportLog(&sidecar.SupportLogArgs{Directory: t.TempDir(), Settings: settings})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(ring.Close)
		host := &testSupportApprover{Sidecar: core, id: sidecar.NewId()}
		client, err := sidecar.NewSupportClient(&sidecar.SupportClientArgs{
			Host: host, Settings: settings, Log: ring, BundleHost: &sidecar.SupportLogBundleHost{Version: "1.2.3"},
			HttpClient: testDeviceTransport(t, world.service),
			Store:      func() (sidecar.SidecarStore, error) { return core.LocalStore().Directory("support", "support") },
			Sources:    &sidecar.SupportSources{Policy: sources, Tokens: sources, Disclosures: sources, Network: sources},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.Close)
		if err := client.SetPersonKey(&sidecar.SupportPersonKey{Agents: true, AgentLogs: true}); err != nil {
			t.Fatal(err)
		}
		messages := []string{"The task stopped.", "I found a log event.", "I read a web page.", "Please try again."}
		wake := func() {
			t.Helper()
			if err := client.Wake(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		lookup := func(sent *sidecar.SupportSendResult) string {
			t.Helper()
			entries, err := world.service.store.LookupClientRef(world.ctx, &FeedbackCaller{SidecarId: sender.SidecarId}, sent.ClientRef)
			if err != nil || len(entries) > 1 {
				t.Fatalf("lookup returned %d entries and error %v", len(entries), err)
			}
			if len(entries) == 0 {
				return ""
			}
			return entries[0].Id
		}
		person, err := client.Send(t.Context(), &sidecar.SupportSendArgs{Surface: sidecar.SupportSurfacePerson, Text: messages[0]})
		if err != nil || person.Outcome != sidecar.SupportOutcomeQueued {
			t.Fatalf("person send failed: %v", err)
		}
		wake()
		if entry := lookup(person); entry == "" || testFeedbackColumn(t, world.ctx, entry, "tier") != string(sidecar.SupportTierHuman) {
			t.Fatal("person's submission missing")
		}

		agent := &sidecar.SupportSender{AgentName: "test-helper", Where: "this device"}
		clean, err := client.Send(t.Context(), &sidecar.SupportSendArgs{
			Surface: sidecar.SupportSurfaceHarness, Sender: agent, Text: messages[1], Logs: true,
			Run: &sidecar.SupportRun{RunId: sidecar.NewId(), ToolCallId: "clean", MarksKnown: true},
		})
		if err != nil || clean.Outcome != sidecar.SupportOutcomeQueued || clean.Manifest == nil {
			t.Fatalf("clean send failed: %v", err)
		}
		wake()
		entry := lookup(clean)
		view := world.triage(world.triageCredential, "entries/"+entry, "", nil)
		if entry == "" || view.Status != http.StatusOK || world.blobs.count() != 1 || !bytes.Contains(view.Body, []byte(hex.EncodeToString(clean.Manifest.Sha256))) {
			t.Fatal("the operator did not receive the declared log bundle")
		}
		pending, err := client.Send(t.Context(), &sidecar.SupportSendArgs{
			Surface: sidecar.SupportSurfaceHarness, Sender: agent, Text: messages[2],
			Run: &sidecar.SupportRun{RunId: sidecar.NewId(), ToolCallId: "tainted", MarksKnown: true, Tainted: true, TaintReasons: []string{"web_tool"}},
		})
		if err != nil || pending.Outcome != sidecar.SupportOutcomeApprovalPending || pending.ApprovalId == nil || *pending.ApprovalId != host.id {
			t.Fatalf("missing approval request: %v", err)
		}
		wake()
		if lookup(pending) != "" {
			t.Fatal("a tainted message left before approval")
		}
		host.approve()
		wake()
		wake()
		if released := lookup(pending); released == "" || testFeedbackColumn(t, world.ctx, released, "tier") != string(sidecar.SupportTierReleased) ||
			testFeedbackColumn(t, world.ctx, released, "approved") != sidecar.SupportApprovedPerson {
			t.Fatal("approved message missing or sent under the wrong tier")
		}

		updates := make(chan *sidecar.SupportUpdate, 1)
		remove := client.AddListener(func(update *sidecar.SupportUpdate) {
			if update.Type == "note" {
				select {
				case updates <- update:
				default:
				}
			}
		})
		defer remove()
		world.hints()
		write := &TriageWrite{Author: "Synthetic operator", Note: messages[3], ExpectedSeq: 2}
		response := world.triage(world.triageCredential, "entries/"+entry+"/notes", testFeedbackClientRef(), write)
		if response.Status != http.StatusCreated {
			t.Fatalf("triage reply returned %d", response.Status)
		}
		hints := world.hints()
		if len(hints) != 1 || testFeedbackHintOf(t, hints[0].Hint).Seq != 3 {
			t.Fatal("missing reply hint")
		}
		wake()
		select {
		case update := <-updates:
			payload, err := json.Marshal(update)
			if err != nil || update.Entry != entry || update.Seq != 3 || !slices.Contains(update.Agents, agent.AgentName) ||
				bytes.Contains(payload, []byte(messages[3])) || bytes.Contains(payload, []byte(write.Author)) {
				t.Fatal("notice had content or missed its agent")
			}
		default:
			t.Fatal("reply did not wake the agent")
		}
		readArgs := &sidecar.SupportReadArgs{Entry: entry, AgentName: agent.AgentName, After: 2, Taint: func(context.Context) error { return errors.New("read-only run") }}
		if result, err := client.Read(t.Context(), readArgs); err == nil || result != nil {
			t.Fatal("reply escaped a failed taint write")
		}
		tainted := false
		readArgs.Taint = func(context.Context) error { tainted = true; return nil }
		result, err := client.Read(t.Context(), readArgs)
		if err != nil || !tainted || len(result.Messages) != 1 || !result.Messages[0].Reply || result.Messages[0].Text != messages[3] {
			t.Fatal("the agent read the wrong reply")
		}
		if readApp != nil {
			readApp(t, core, messages)
		}
	})
}
