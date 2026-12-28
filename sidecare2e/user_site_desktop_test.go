//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SITE-3's desktop: a bot works on Sam's laptop, Sam picks the laptop from the harness list on ur.io's page and steers it
// there. The page reaches the laptop as it would anywhere, by its own window to the laptop's address in the network and
// the SSH its daemon answers there. The browser's page has no other way: it gets no loopback stand-in.
//
// The laptop is `ur daemon` with a local model the case scripts, UR_SITE3_UR (testdata/native_model/build.sh).

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userSite3DeskBinaryEnv = "UR_SITE3_UR"
	userSite3DeskAgent     = "sam-trip"
	userSite3DeskAsk       = "Plan the trip to the coast."
	userSite3DeskAnswer    = "I plan two days at the coast."
	userSite3DeskSteer     = "Make it three days, Rosa is free on Friday."
	userSite3DeskSteered   = "Three days then, with Rosa from Friday."
)

// Serves the script to the laptop's daemon, one call a connection (testdata/native_model/model.go).
func serveSiteDesktopModel(t testing.TB, model *computetest.ScriptedModel, socket string) {
	t.Helper()
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	userVariantCleanup(t, func() {
		cancel()
		listener.Close()
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go answerSiteDesktopModel(ctx, model, conn)
		}
	}()
}

// Answers one call of the page's from the model that runs on the desktop.
func answerSiteDesktopModel(ctx context.Context, model *computetest.ScriptedModel, conn net.Conn) {
	defer conn.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := bufio.NewReader(conn), json.NewEncoder(conn)
	call := &sidecar.InferCall{}
	asked, err := reader.ReadBytes('\n')
	if err == nil {
		err = json.Unmarshal(asked, call)
	}
	if err != nil {
		_ = writer.Encode(map[string]any{"error": &sidecar.InferError{Code: sidecar.InferErrorEngineFailed, Message: err.Error()}})
		return
	}
	go func() {
		// the daemon says no more, so this ends with the call
		_, _ = reader.ReadByte()
		cancel()
	}()
	err = model.Generate(ctx, call, func(event *sidecar.InferEvent) { _ = writer.Encode(map[string]any{"event": event}) })
	if err == nil {
		_ = writer.Encode(map[string]any{"end": true})
		return
	}
	refused := &sidecar.InferError{}
	if !errors.As(err, &refused) {
		refused = &sidecar.InferError{Code: sidecar.InferErrorEngineFailed, Message: err.Error()}
	}
	_ = writer.Encode(map[string]any{"error": refused})
}

// One operation of the page's remote harnesses. A refusal answers nil.
func (self *sitePage) Remote(ctx context.Context, t testing.TB, tab string, operation string, scope map[string]any, body any) *sidecar.HarnessRemoteReply {
	t.Helper()
	remote := map[string]any{"operation": operation}
	for name, value := range scope {
		remote[name] = value
	}
	if body != nil {
		remote["body"] = body
	}
	reply := self.Request(ctx, t, tab, sidecar.HarnessPageOpRemote, map[string]any{"remote": remote})
	view := struct {
		Harness *sidecar.HarnessRemoteReply `json:"harness"`
	}{}
	if !reply.Ok {
		return nil
	}
	reply.into(t, &view)
	if view.Harness == nil {
		return &sidecar.HarnessRemoteReply{}
	}
	return view.Harness
}

// See the file's comment.
func TestE2eUserSite3Desktop(t *testing.T) {
	run := newUserVariantRun(t, "SITE-3", "node")
	binary := os.Getenv(userSite3DeskBinaryEnv)
	if binary == "" {
		t.Skipf("not run: requires a ur whose local model a case scripts via %s (testdata/native_model/build.sh)", userSite3DeskBinaryEnv)
	}
	requireUserSdkFixture(t)
	closing := newUserSite3Close(t)
	t.Setenv(nativePublicTlsBinaryEnv, binary)
	e2eTestEnv().Run(t, func(t testing.TB) { runUserSite3Desktop(t, run, closing) })
	run.Complete()
}

// See the file's comment.
func runUserSite3Desktop(t testing.TB, run *userVariantRun, closing *caseClose) {
	desk, err := computetest.NewScriptedModel(nil)
	if err != nil {
		t.Fatal(err)
	}
	// the page reaches the laptop over its own socket to the platform, which takes it once an environment names its origin
	self, ctx, pageSettings := openUserSite3(t, run, closing, func(settings *userVariantSettings) {
		settings.Configure = append(settings.Configure, admitSitePageOrigin)
	})
	laptop := self.Laptop

	// the laptop's daemon again, with its model
	device, err := desk.Capabilities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	described, err := json.Marshal(device)
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(laptop.dir, "model.sock")
	serveSiteDesktopModel(t, desk, socket)
	laptop.Stop()
	laptop.profile.env = append(slices.Clone(laptop.profile.env), "UR_E2E_MODEL_SOCKET="+socket, "UR_E2E_MODEL_DEVICE="+string(described))
	laptop.env = laptop.profile.env
	laptop.Start(ctx, t)
	laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)

	// Sam gives the laptop an address of the network, at which their other devices find it.
	block := awaitNet1Address(ctx, t, laptop, "the network's block", func(shown *net1Address) bool { return shown.Block.IsValid() }).Block
	if words, err := laptop.run(ctx, "tun", "ip", net1AddressAt(block, 0x0533).String()); err != nil {
		t.Fatalf("the laptop claims an address: %v %q\n%s", err, words, laptop.recentLogs())
	}

	self.openPage(ctx, t, pageSettings)
	target := "device:" + laptop.Binding.SidecarId.String()
	scope := map[string]any{"harness": target}
	if refused := self.page.Remote(ctx, t, "chat", "manage", scope, nil); refused != nil {
		t.Fatal("the page reached a laptop whose person let nobody in")
	}

	// Sam lets their own devices reach the laptop's Harness, on the laptop, and lets the page's key in on the page.
	registering := laptop.Terminal(ctx, t, "harness", "register-key")
	registering.Await("[y/N] ")
	registering.Answer("yes")
	registering.Finish()
	var key *sidecar.HarnessRemoteReply
	if err := self.page.await(ctx, func() bool {
		key = self.page.Remote(ctx, t, "chat", "register_key_preview", nil, nil)
		return key != nil && key.Key != nil
	}); err != nil {
		t.Fatalf("the page shows no key of its own: %v\n%s", err, self.page.diagnosis())
	}
	if key.Key.Device != self.pageId.String() || key.Key.Reference == "" {
		t.Fatalf("the page asks Sam about the key %+v", key.Key)
	}
	if done := self.page.Remote(ctx, t, "chat", "register_key", nil, map[string]any{"reference": key.Key.Reference, "confirmed": true}); done == nil {
		t.Fatalf("the page's key is not filed: %s", self.page.diagnosis())
	}

	// The laptop's bot begins, and Sam finds it from the browser, whose first word to the store after this may be lost.
	undisturb := run.DisturbDevice(t, self.userVariantWorld, 0, 1, userVariantFault{Device: pageSettings.Name, Service: "evs"})
	stall := computetest.NewScriptedStall(1)
	if err := desk.Script(
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: userSite3DeskAsk}, Text: []string{userSite3DeskAnswer, " I look for a train."}, Stall: stall},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: userSite3DeskSteer}, Text: []string{userSite3DeskSteered}},
	); err != nil {
		t.Fatal(err)
	}
	terminal := laptop.Terminal(ctx, t, "harness", "--agent="+userSite3DeskAgent, "--model="+computetest.ScriptedModelDefaultName)
	terminal.Await("Type to prompt")
	terminal.Answer(userSite3DeskAsk)
	select {
	case <-stall.Reached():
	case <-ctx.Done():
		t.Fatalf("the laptop's bot did not begin: %s", terminal.screen())
	}
	if err := self.page.await(ctx, func() bool {
		listed := struct {
			Harness *sidecar.RemoteHarnessList `json:"harness"`
		}{}
		reply := self.page.Request(ctx, t, "chat", sidecar.HarnessPageOpRemoteList, nil)
		if !reply.Ok {
			return false
		}
		reply.into(t, &listed)
		return listed.Harness != nil && slices.ContainsFunc(listed.Harness.Harnesses, func(entry *sidecar.RemoteHarnessListEntry) bool { return entry.Id == target })
	}); err != nil {
		t.Fatalf("the page's harness list does not name the laptop: %v\n%s", err, self.page.diagnosis())
	}
	var managed *sidecar.HarnessRemoteReply
	if err := self.page.await(ctx, func() bool {
		managed = self.page.Remote(ctx, t, "chat", "manage", scope, nil)
		return managed != nil
	}); err != nil {
		t.Fatalf("the page does not reach the laptop: %v\n%s\n%s", err, self.page.diagnosis(), laptop.recentLogs())
	}
	at := slices.IndexFunc(managed.Agents, func(agent sidecar.HarnessManageAgent) bool { return agent.Name == userSite3DeskAgent })
	if at < 0 {
		t.Fatalf("the laptop shows the page the bots %+v", managed.Agents)
	}
	agent := managed.Agents[at].Id.String()
	view := map[string]any{"harness": target, "view": managed.View}
	if watching := self.page.Remote(ctx, t, "chat", "watch", view, map[string]any{"agents": []string{agent}, "level": "all"}); watching == nil {
		t.Fatalf("the page may not watch the laptop's bot: %s", self.page.diagnosis())
	}

	// Sam steers it while it works.
	if steered := self.page.Remote(ctx, t, "chat", "command", view, map[string]any{"agent": agent, "mode": "steer", "text": userSite3DeskSteer}); steered == nil {
		t.Fatalf("the laptop's bot takes no steering from the page: %s", self.page.diagnosis())
	}
	stall.Release()
	heard := []json.RawMessage{}
	if err := self.page.await(ctx, func() bool {
		if read := self.page.Remote(ctx, t, "chat", "events", view, map[string]any{}); read != nil {
			heard = append(heard, read.Events...)
		}
		return slices.ContainsFunc(heard, func(event json.RawMessage) bool {
			return bytes.Contains(event, []byte(userSite3DeskSteered)) && bytes.Contains(event, []byte(`"assistant"`))
		})
	}); err != nil {
		t.Fatalf("the page does not hear the steered bot: %v\n%s\n%s", err, bytes.Join(rawSiteEvents(heard), []byte("\n")), laptop.recentLogs())
	}
	terminal.Await(userSite3DeskSteered)
	undisturb()
	closing.Screens().Showed("browser", "the laptop's bot", string(bytes.Join(rawSiteEvents(heard), []byte("\n"))))
	closing.Screens().Says("browser", "the laptop's bot", userSite3DeskSteered)
	closing.Screens().Showed(userVariantLaptop, "the bot's terminal", terminal.screen())
	closing.Screens().Says(userVariantLaptop, "the bot's terminal", userSite3DeskSteered)
	if left := desk.Remaining(); left != 0 {
		t.Errorf("the laptop's bot left %d turns", left)
	}
	if calls := self.browser.Calls(); len(calls) != 0 {
		t.Errorf("the page's own bot answered %d times for the laptop's", len(calls))
	}

	// The page leaves the laptop, and once Sam takes the browser out it reaches it no more.
	if left := self.page.Remote(ctx, t, "chat", "unmanage", view, map[string]any{}); left == nil {
		t.Errorf("the page does not let the laptop go: %s", self.page.diagnosis())
	}
	revoking := laptop.Terminal(ctx, t, "devices", "revoke", self.pageId.String())
	revoking.AnswerOrdinaryRemoval()
	revoking.Await("Revoke it?")
	revoking.Answer("yes")
	revoking.Finish()
	if err := self.page.await(ctx, func() bool {
		reply := self.page.Call(ctx, t, "chat", "admissionStatus")
		return !reply.Ok || reply.Admission == nil || reply.Admission.State != "admitted"
	}); err != nil {
		t.Fatalf("the page still shows itself admitted after Sam revoked it: %v", err)
	}
	if again := self.page.Remote(ctx, t, "chat", "manage", scope, nil); again != nil {
		t.Errorf("a revoked browser reaches the laptop's bots %+v", again.Agents)
	}
	terminal.Answer("/quit")
	terminal.End()

	capture := closing.currentCapture()
	closing.Plant(capture, "what Sam asked", userSite3DeskAsk)
	closing.Plant(capture, "what Sam asked", userSite3DeskSteer)
	self.finish(ctx, t, "bridge_address by laptop", "sidecar_admit by laptop", "owner_confirm by laptop", "key_register by browser", "key_register by laptop", "key_register by browser",
		"repo_create(agents) by laptop", "repo_create(agent) by laptop", "sidecar_revoke by laptop")
}

// The events' own bytes.
func rawSiteEvents(events []json.RawMessage) [][]byte {
	raw := [][]byte{}
	for _, event := range events {
		raw = append(raw, event)
	}
	return raw
}
