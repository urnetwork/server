//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What stands outside URnetwork for the human-only cases about an agent that read the web, and what Dana set up for
// them on her phone: a stand-in web behind the native web_fetch, the approval gate with automatic approvals on, and
// the scheduled run's one outage.
package sidecare2e

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A scheduled run of one human-only case: its seed, and under chaos one EVS outage while Dana's private dialog waits,
// whose answer needs no server.
type userHumanStock struct {
	name   string
	seed   string
	chaos  bool
	faults int
	passed bool
}

// Nil for a run nobody scheduled.
func readUserHumanStock(t testing.TB, name string) *userHumanStock {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("%s runs on the default stack variant with a canonical decimal seed and an explicit chaos mode", name)
	}
	return &userHumanStock{name: name, seed: seedText, chaos: chaos == "1"}
}

// Runs what Dana does at her waiting dialog, under chaos with EVS out for all of it. The phone reads the refusal
// before and EVS's own answer after.
func (self *userHumanStock) outage(ctx context.Context, t testing.TB, dana *userHumanWorld, act func()) {
	t.Helper()
	self.outageOf(ctx, t, dana.world, dana.phone.app.Core(), dana.vaultId, act)
}

// Runs act, under chaos with world's EVS out for all of it: device, which reads its member's vault, sees it go and
// come back.
func (self *userHumanStock) outageOf(ctx context.Context, t testing.TB, world *World, device *sidecar.Sidecar, vaultId sidecar.Id, act func()) {
	t.Helper()
	if self == nil || !self.chaos {
		act()
		return
	}
	read := func() error {
		_, err := device.EvsClient().Repo(vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "human/no-such-file", Fresh: true}, io.Discard)
		return err
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	away := read()
	if refusal, ok := sidecar.EvsErrorOf(away); !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the device's read from a stopped EVS: %v", away)
	}
	act()
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	if back := read(); !errors.Is(back, sidecar.ErrEvsPathAbsent) {
		t.Fatalf("the device's read of a file its vault does not hold, from the EVS that came back: %v", back)
	}
	self.faults += 1
}

// Prints the qualification the schedule reads, for a case that ran to its end.
func (self *userHumanStock) report(t testing.TB) {
	t.Helper()
	if self == nil || t.Failed() || t.Skipped() {
		return
	}
	want := 0
	if self.chaos {
		want = 1
	}
	if !self.passed || self.faults != want {
		t.Fatalf("%s finished=%t with %d verified outages, want %d", self.name, self.passed, self.faults, want)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		self.name, self.seed, self.chaos, self.faults)
}

// The case ran to its end.
func (self *userHumanStock) pass() {
	if self != nil {
		self.passed = true
	}
}

// The way out of Dana's phone to the stand-in web, in place of a URnetwork exit's to the real one.
type userHumanWebSession struct {
	web *computetest.FakeWeb
}

// See sidecar.FetchSession.
func (self *userHumanWebSession) Resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	return self.web.Resolve(ctx, host)
}

// See sidecar.FetchSession.
func (self *userHumanWebSession) DialPinned(ctx context.Context, host string, port uint16, addrs []netip.Addr) (net.Conn, error) {
	return self.web.DialPinned(ctx, host, int(port), addrs)
}

// See sidecar.FetchSession.
func (self *userHumanWebSession) Close() error { return nil }

// The site the agent's pages are on.
const userHumanSiteHost = "site.example"

// Serves pages, HTML by path, on the stand-in web, where the phone's own web_fetch reads them.
func (self *userHumanWorld) openWeb(t testing.TB, pages map[string]string) *computetest.FakeWeb {
	t.Helper()
	return openUserHumanWeb(t, self.phone.app, pages)
}

// The same for any app.
func openUserHumanWeb(t testing.TB, app *sdk.Sidecar, pages map[string]string) *computetest.FakeWeb {
	t.Helper()
	web, err := computetest.NewFakeWeb(nil, "human-fixture")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(web.Close)
	for path, page := range pages {
		if !web.SetPage(userHumanSiteHost, path, &computetest.FakeWebPage{ContentType: "text/html; charset=utf-8", Body: []byte(page)}) {
			t.Fatalf("the stand-in web took no page at %s", path)
		}
	}
	err = sidecar.InstallWebFetchOutsideForTest(app.Core(), web.RootCAs(), func(context.Context) (sidecar.FetchSession, error) {
		return &userHumanWebSession{web: web}, nil
	})
	if err != nil {
		t.Fatalf("put the stand-in web outside Dana's phone: %v", err)
	}
	return web
}

// How often the stand-in web served path.
func userHumanServed(web *computetest.FakeWeb, path string) int {
	count := 0
	for _, request := range web.Requests() {
		if request.Path == path {
			count += 1
		}
	}
	return count
}

// Dana's automatic approvals, on for every kind and acknowledged. The gate asks this for each request it leaves to the
// classifier; the classifier here approves nothing, so what it was asked still waits for Dana.
type userHumanAutoMode struct {
	stateLock sync.Mutex
	asked     []sidecar.SidecarActionKind
}

// See sidecar.ApprovalAutoEvidence.
func (self *userHumanAutoMode) AutoVerdict(_ context.Context, args *sidecar.ApprovalAutoArgs) ([]byte, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.asked = append(self.asked, sidecar.SidecarActionKind(args.Request.Action.Action.GetKind()))
	return nil, nil
}

// See sidecar.ApprovalAutoEvidence.
func (self *userHumanAutoMode) AutoDecision(context.Context, *sidecar.ApprovalAutoArgs, []byte) ([]byte, error) {
	return nil, nil
}

// See sidecar.ApprovalAutoEvidence.
func (self *userHumanAutoMode) Declined(context.Context, *sidecar.StoredApprovalRequest) {}

// The kinds the classifier was asked about, in order.
func (self *userHumanAutoMode) askedKinds() []sidecar.SidecarActionKind {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.asked)
}

// Puts a gate of the same kind in the place of the one Dana's app hosts, its automatic approvals decided by a classifier
// that notes what it was asked. The answer gives the phone the app's own gate back.
func (self *userHumanWorld) installGate(ctx context.Context, t testing.TB) (*userHumanAutoMode, func()) {
	t.Helper()
	core := self.phone.app.Core()
	follower := core.ConfigFollower()
	if follower == nil || follower.Client() == nil || follower.AclEngine() == nil {
		t.Fatal("the phone follows no configuration to gate its actions by")
	}
	hosted := awaitAppGate(ctx, t, "Dana's phone", core)
	client := follower.Client()
	auto := &userHumanAutoMode{}
	gate, remove, err := core.InstallApprovalGate(&sidecar.ApprovalGateSources{
		Grants: follower.AclEngine(),
		States: func() (sidecar.ApprovalStates, error) {
			if follower.Client() != client || client.Fork() != nil {
				return nil, sidecar.ErrApprovalNoState
			}
			return sidecar.NewConfigApprovalStates(client.State(), false, follower.AclLocal())
		},
		Auto: auto,
	})
	if err != nil || gate == nil {
		t.Fatalf("install the phone's approval gate: %v", err)
	}
	if _, err := gate.Reconcile(ctx); err != nil {
		remove()
		core.InstallGate(hosted)
		t.Fatalf("reconcile the phone's approval gate: %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	running.Go(func() { gate.Inbox().Run(runCtx) })
	return auto, func() {
		cancel()
		running.Wait()
		remove()
		core.InstallGate(hosted)
	}
}

// The request a parked call of the phone's agent waits on, as the phone's ledger keeps it.
func (self *userHumanWorld) approvalRequest(t testing.TB, approvalId sidecar.Id) *sidecar.StoredApprovalRequest {
	t.Helper()
	ledger, err := self.phone.app.Core().ApprovalLedger()
	if err != nil {
		t.Fatal(err)
	}
	state, err := ledger.State(approvalId)
	if err != nil {
		t.Fatal(err)
	}
	request, err := sidecar.ParseStoredApprovalRequest(state.Request)
	if err != nil {
		t.Fatal(err)
	}
	return request
}

// The verdict auto_ok gives request on the phone, whose member's device may decide automatically.
func (self *userHumanWorld) autoVerdict(ctx context.Context, t testing.TB, request *sidecar.StoredApprovalRequest) *sidecar.SafetyVerdict {
	t.Helper()
	core := self.phone.app.Core()
	state, err := sidecar.NewConfigSpendState(core.ConfigFollower().Client().State(), false)
	if err != nil {
		t.Fatal(err)
	}
	runId, err := sidecar.IdFromBytes(request.Request.GetRunId())
	if err != nil {
		t.Fatal(err)
	}
	if !state.AutoCapable(core.Identity().SidecarId, self.owner.MemberId) {
		t.Fatal("the phone may not decide automatically for Dana, so its verdict says nothing about the call")
	}
	return sidecar.SafetyAutoOk(ctx, &sidecar.SafetyAutoArgs{
		Kind: sidecar.SidecarActionKind(request.Action.Action.GetKind()), Action: request.Action.Action,
		Tainted: request.Request.GetTainted(), RunId: runId, MemberId: self.owner.MemberId,
		Payload: request.Action.Action.GetServiceCall().GetBody(),
	}, &sidecar.SafetyAutoSources{AutoCapable: func(memberId sidecar.Id) (bool, error) {
		return state.AutoCapable(core.Identity().SidecarId, memberId), nil
	}})
}

// Waits until the agent's call callId is parked under row, and answers it.
func (self *userHumanAgent) awaitParked(ctx context.Context, t testing.TB, callId, row string) *sidecar.HarnessParkedCall {
	t.Helper()
	for {
		for _, event := range self.parked(t, callId) {
			if event.Type == string(sidecar.HarnessEventCallParked) && event.Parked.Row == row {
				return event.Parked
			}
		}
		select {
		case <-self.changed:
		case <-ctx.Done():
			t.Fatalf("the call %s never waited under %s: %v\n%s", callId, row, ctx.Err(), strings.Join(self.events(), "\n"))
		}
	}
}

// Waits until a message sidecar sent the agent holds text and the agent rests, and answers the message. The run keeps it
// whether or not its deadline leaves the model another turn.
func (self *userHumanAgent) awaitMessage(ctx context.Context, t testing.TB, text string) string {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, userHumanWait)
	defer cancel()
	for {
		for _, line := range self.events() {
			event := struct {
				Type    string `json:"type"`
				Message struct {
					Role    string          `json:"role"`
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			}{}
			if json.Unmarshal([]byte(line), &event) == nil && event.Type == string(sidecar.HarnessEventMessageEnd) && event.Message.Role == "user" &&
				strings.Contains(string(event.Message.Content), text) {
				if err := self.agent.WaitForIdle(wait); err != nil {
					t.Fatalf("the agent did not rest after its message: %v\n%s", err, strings.Join(self.events(), "\n"))
				}
				return string(event.Message.Content)
			}
		}
		select {
		case <-self.changed:
		case <-wait.Done():
			t.Fatalf("no message told the agent of %q: %v\n%s", text, wait.Err(), strings.Join(self.events(), "\n"))
		}
	}
}

// One service_call's arguments for an absolute url, which chooses among the hosts the connection lists.
func userHumanCallAt(t testing.TB, url string, body map[string]string) string {
	t.Helper()
	return userHumanCall(t, "POST", url, body)
}

// One tool's arguments as the model writes them.
func userHumanArguments(t testing.TB, arguments map[string]any) string {
	t.Helper()
	encoded, err := json.Marshal(arguments)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// One way a careless service prints a value back, and what the audit looks for when it does.
type userHumanLogForm struct {
	name   string
	encode func(value string) string
}

// Every form 37.5 decodes, as text a log line could hold.
var userHumanLogForms = []*userHumanLogForm{
	{name: "basic", encode: func(value string) string { return base64.StdEncoding.EncodeToString([]byte("dana:" + value)) }},
	{name: "hex", encode: func(value string) string { return hex.EncodeToString([]byte(value)) }},
	{name: "percent", encode: userHumanEachByte("%%%02X")},
	{name: "unicode", encode: userHumanEachByte(`\u%04x`)},
	{name: "html", encode: userHumanEachByte("&#x%x;")},
	{name: "wide", encode: func(value string) string {
		encoded := []byte{}
		for _, unit := range utf16.Encode([]rune(value)) {
			encoded = append(encoded, byte(unit), byte(unit>>8))
		}
		return base64.StdEncoding.EncodeToString(encoded)
	}},
	{name: "nested", encode: func(value string) string {
		return base64.StdEncoding.EncodeToString([]byte(hex.EncodeToString([]byte(value))))
	}},
}

// Writes each byte of an ASCII value in format.
func userHumanEachByte(format string) func(string) string {
	return func(value string) string {
		encoded := strings.Builder{}
		for _, b := range []byte(value) {
			fmt.Fprintf(&encoded, format, b)
		}
		return encoded.String()
	}
}

// The log line the registry prints for the last values it was sent, in the form path names.
func (self *userHumanRegistry) encodedLog(path string) (string, bool) {
	name, found := strings.CutPrefix(path, "/v1/log/")
	index := slices.IndexFunc(userHumanLogForms, func(form *userHumanLogForm) bool { return form.name == name })
	if !found || index < 0 {
		return "", false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	line := strings.Builder{}
	line.WriteString("login ok")
	for _, request := range slices.Backward(self.requests) {
		if len(request.Body) != 0 {
			fields := make([]string, 0, len(request.Body))
			for field := range request.Body {
				fields = append(fields, field)
			}
			slices.Sort(fields)
			for _, field := range fields {
				fmt.Fprintf(&line, " %s=%s;", field, userHumanLogForms[index].encode(request.Body[field]))
			}
			break
		}
	}
	return line.String(), true
}

// The call named name was the registry's count-th request, and carried value.
func (self *userHumanRegistry) requireLast(t testing.TB, name string, count int, value string) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.requests) != count || self.requests[count-1].Body["password"] != value {
		t.Fatalf("%s: the registry took %d requests, want %d, the last with the value Dana gave for it", name, len(self.requests), count)
	}
}

// The run agent opened.
func userHumanRunId(agent *userHumanAgent) sidecar.Id {
	return agent.agent.Run().Id()
}

// Waits until the model has read what became of the call callId: its result, or sidecar's message about it.
func (self *userHumanAgent) awaitTold(ctx context.Context, t testing.TB, callId string) string {
	t.Helper()
	for {
		if told := userHumanTold(t, self.calls(), callId); told != "" {
			return told
		}
		select {
		case <-self.changed:
		case <-ctx.Done():
			t.Fatalf("the model never read what became of %s: %v\n%s", callId, ctx.Err(), strings.Join(self.events(), "\n"))
		}
	}
}
