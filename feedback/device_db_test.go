//go:build sidecar_pending

// Exercise the device's actual support outbox and event reader against the private service and database.
// The only permitted dial is the test's loopback listener, pinned to its synthetic TLS certificate.
package feedback

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// The policy, disclosure and service credential supplied by this fixture.
type testDeviceSources struct{ token string }

// The name on the test server's certificate.
func (self *testDeviceSources) SupportLine() (*sidecar.SupportPolicyLine, error) {
	return &sidecar.SupportPolicyLine{Host: "example.com"}, nil
}

// The current disclosure was accepted.
func (self *testDeviceSources) SupportDisclosure() (*sidecar.SupportDisclosureState, error) {
	return &sidecar.SupportDisclosureState{Current: 2, Acknowledged: 2}, nil
}

// Only the in-memory authenticator accepts the fixture's token.
func (self *testDeviceSources) SupportToken(ctx context.Context) (string, error) {
	return self.token, nil
}

// Allow the registered agent to write.
func (self *testDeviceSources) SupportNetwork() (*sidecar.SupportNetworkSettings, error) {
	return &sidecar.SupportNetworkSettings{Egress: sidecar.SupportEgressOn, Agents: true, Logs: true}, nil
}

// Pin the host named by the fixture's policy to the in-process service.
func testDeviceTransport(t testing.TB, service *FeedbackService) *http.Client {
	t.Helper()
	server := httptest.NewTLSServer(service.Handler())
	t.Cleanup(server.Close)
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, target string) (net.Conn, error) {
		if target != "example.com:443" {
			return nil, errors.New("unexpected support host")
		}
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

// A member's device that follows its network's verified config, as an enrolled one does. An agent's message leaves only
// where the device has read the network's compute policy and the person's own preferences (sidecar's support_floor.go):
// here neither asks for a reader, since the head has no compute block and the member no vault yet.
func testSupportDevice(t testing.TB, name string) *sidecar.Sidecar {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	net := sidecartest.NewNet(t.Context(), nil)
	t.Cleanup(net.Close)
	api, err := net.Api()
	if err != nil {
		t.Fatal(err)
	}
	tier, err := net.AdmissionTier()
	if err != nil {
		t.Fatal(err)
	}
	tier.NewApi = func(sidecar.Clock, sidecar.BlobCluster) sidecartest.AdmissionApi {
		return sidecartest.FakeApiAdmission(api)
	}
	tier.AclCompile = sidecartest.AclAdmissionCompile
	admission := sidecartest.NewAdmissionNet(t, tier)
	t.Cleanup(admission.Close)
	networkId := admission.NetworkId()
	// our servers hold this network's log; the device reads its tier before it looks for the log
	net.Fakes().Quota.SetLimits(connect.Id(networkId), &sidecar.QuotaLimits{Tier: "pro", Limits: map[string]int64{}})
	device, err := net.AddSidecarIn(name, networkId, nil)
	if err != nil {
		t.Fatal(err)
	}
	core := device.Sidecar()
	owner := admission.Owner()
	admission.AdmitSidecar(owner, core.Identity(), owner.MemberId, 0)
	admission.SaveAclPolicy([]byte(`{"grants": []}`), sidecartest.AclSaveMembers{})
	genesis := admission.GenesisChain()
	if err := core.TrustFirstUse(genesis[:]); err != nil {
		t.Fatal(err)
	}
	follower, err := core.FollowConfig(&sidecar.SidecarConfigFollowerArgs{Heads: admission.Heads()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := follower.WaitStanding(ctx); err != nil {
		t.Fatalf("the device's config follower did not stand: %v (%s)", err, follower.Status().Reason)
	}
	// the policy of the head it stands on is installed a moment later
	for {
		_, err := core.ComputePolicy()
		if err == nil {
			return core
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the device never read its network's compute policy: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Post a clean agent message, commit a support note, and read it through the device's taint gate.
func TestFeedbackDevicePostsAndReadsANote(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		core := testSupportDevice(t, "support-device")
		sender := world.device(server.Id(*core.NetworkId()), server.NewId())
		sources := &testDeviceSources{token: sender.Token}
		settings := sidecar.DefaultSupportSettings()
		settings.ServiceEnabled = true
		client, err := sidecar.NewSupportClient(&sidecar.SupportClientArgs{
			Host: core, Settings: settings, HttpClient: testDeviceTransport(t, world.service),
			// The scoped writer and the device reader must share the enrolled support directory.
			Store:   func() (sidecar.SidecarStore, error) { return core.LocalStore().Directory("support", "support") },
			Sources: &sidecar.SupportSources{Policy: sources, Tokens: sources, Disclosures: sources, Network: sources},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.Close)
		if err := client.SetPersonKey(&sidecar.SupportPersonKey{Agents: true}); err != nil {
			t.Fatal(err)
		}
		sent, err := client.Send(t.Context(), &sidecar.SupportSendArgs{
			Surface: sidecar.SupportSurfaceHarness,
			Sender:  &sidecar.SupportSender{AgentName: "test-helper", Where: "this device"},
			Run:     &sidecar.SupportRun{RunId: sidecar.NewId(), ToolCallId: "support-device-test", MarksKnown: true},
			Text:    "The synthetic job failed.",
		})
		if err != nil {
			t.Fatal(err)
		}
		if sent.Outcome != sidecar.SupportOutcomeQueued {
			t.Fatalf("device send returned %s", sent.Outcome)
		}
		if err := client.Wake(t.Context()); err != nil {
			t.Fatal(err)
		}
		answers, err := world.service.store.LookupClientRef(world.ctx, &FeedbackCaller{SidecarId: sender.SidecarId}, sent.ClientRef)
		if err != nil || len(answers) != 1 {
			t.Fatalf("service received %d messages, error %v", len(answers), err)
		}
		entry := answers[0].Id
		note := "Please retry the synthetic job."
		response := world.triage(world.triageCredential, "entries/"+entry+"/notes", testFeedbackClientRef(),
			&TriageWrite{Author: "Test operator", ExpectedSeq: 1, Note: note})
		if response.Status != http.StatusCreated {
			t.Fatalf("operator reply returned %d", response.Status)
		}
		if err := client.Wake(t.Context()); err != nil {
			t.Fatal(err)
		}
		tainted := false
		read, err := client.Read(t.Context(), &sidecar.SupportReadArgs{Entry: entry, AgentName: "test-helper", After: 1, Taint: func(ctx context.Context) error { tainted = true; return nil }})
		if err != nil {
			t.Fatalf("read conversation: %v", err)
		}
		if !tainted || len(read.Messages) != 1 || !read.Messages[0].Reply || read.Messages[0].Text != note {
			t.Fatal("device did not return exactly the support note through the taint gate")
		}
		if answer := world.call(sender, http.MethodDelete, "/v1/entries/"+entry, nil, nil); answer.Status != http.StatusOK {
			t.Fatalf("delete answered %d", answer.Status)
		}
		events, response := world.events(sender, "member", "", "note,body")
		if response.Status != http.StatusOK || len(events) < 3 {
			t.Fatal("missing conversation history after deletion")
		}
		for _, event := range events {
			if event.Event.Note != "" || event.Event.Body != "" {
				t.Fatal("deleted conversation retained message text")
			}
		}
	})
}
