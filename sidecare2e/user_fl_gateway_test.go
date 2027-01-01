//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What FL-4 and FL-5 share: the mail their world adds,
// Chutes' answers and what they cost, the answers ur's tools gave a recorded session, and what
// the member's other device reads of both sessions in the vault.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userFlGatewayRemedy = "Start it with ur claude"
	userFlTeeAnswer     = "Recorded answer from the TEE model."
	// What Chutes' machine counts for each scripted answer.
	userFlTeeInputTokens  = 36
	userFlTeeOutputTokens = 6
)

// The blocks that a case with mail adds to the hosted world.
func configureUserFlGatewayWorld(settings *WorldSettings) {
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
	settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
}

// As many of the TEE model's answers as a session makes model calls.
func scriptUserFlTeeCalls(t testing.TB, world *teeComputeWorld, count int) {
	t.Helper()
	for range count {
		if err := world.chutes.Script(&computetest.FakeTeeTurn{Text: userFlTeeAnswer,
			Usage: &computetest.FakeInferenceUsage{InputTokens: userFlTeeInputTokens, OutputTokens: userFlTeeOutputTokens}}); err != nil {
			t.Fatal(err)
		}
	}
}

// One tool the session's model calls, with its arguments.
type userFlToolCall struct {
	name string
	args map[string]any
}

// Checks that ur refused the tool with the rule and the way out, and gave the
// session none of what it asked for.
func (self *userFlSession) toolRefused(t testing.TB, call *userFlToolCall, why, remedy string, secrets ...string) {
	t.Helper()
	self.wasRefused(t, call.name, self.tool(t, call.name, call.args), why, remedy, secrets...)
}

// The same for a resource that the person attaches to a turn.
func (self *userFlSession) resourceRefused(t testing.TB, uri, why, remedy string, secrets ...string) {
	t.Helper()
	self.wasRefused(t, uri, self.mention(t, uri), why, remedy, secrets...)
}

// Holds a reply to a refusal that names why and the way out, and the session to none of the secrets.
func (self *userFlSession) wasRefused(t testing.TB, asked string, reply *userFlHarnessReply, why, remedy string, secrets ...string) {
	t.Helper()
	if len(reply.Result) != 0 || !strings.Contains(reply.Refusal, "model_refused") || !strings.Contains(reply.Refusal, why) || !strings.Contains(reply.Refusal, remedy) {
		t.Fatalf("%s's %s was not refused naming %q and %q: %q %s", self.binary, asked, why, remedy, reply.Refusal, reply.Result)
	}
	for _, secret := range secrets {
		if strings.Contains(reply.Refusal, secret) || strings.Contains(self.transcript(t), secret) {
			t.Fatalf("%s was refused %s and still holds what it asked for", self.binary, asked)
		}
	}
}

// Checks that the resource the person attached came with what it holds, under its own URI.
func (self *userFlSession) resourceHolds(t testing.TB, uri, text string) {
	t.Helper()
	reply := self.mention(t, uri)
	var result struct {
		Contents []struct {
			Uri  string `json:"uri"`
			Text string `json:"text"`
		} `json:"contents"`
	}
	if reply.Refusal != "" || len(reply.Result) == 0 || json.Unmarshal(reply.Result, &result) != nil || len(result.Contents) != 1 ||
		result.Contents[0].Uri != uri || !strings.Contains(result.Contents[0].Text, text) {
		t.Fatalf("%s's %s did not bring what it holds: %q %s", self.binary, uri, reply.Refusal, reply.Result)
	}
}

// The structured answer the session's model was given.
func (self *userFlSession) toolAnswer(t testing.TB, call *userFlToolCall, out any) {
	t.Helper()
	reply := self.tool(t, call.name, call.args)
	var result struct {
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	if reply.Refusal != "" || len(reply.Result) == 0 || json.Unmarshal(reply.Result, &result) != nil || result.IsError || len(result.StructuredContent) == 0 {
		t.Fatalf("%s's %s gave no answer: %q %s", self.binary, call.name, reply.Refusal, reply.Result)
	}
	if err := json.Unmarshal(result.StructuredContent, out); err != nil {
		t.Fatalf("%s's %s answer does not read: %v", self.binary, call.name, err)
	}
}

// One message in the laptop's mailbox and what mail_read names it by.
type userFlMail struct {
	repoId sidecar.Id
	id     string
	read   *userFlToolCall
	// The same message as a resource.
	resource string
	// Whose words ur says they are: a sender's outside the network come fenced.
	trust mcp.McpTrust
}

// A message in the mailbox, with the call that reads it.
func newUserFlMail(t testing.TB, repoId sidecar.Id, entry *protocol.IndexEntry, trust mcp.McpTrust) *userFlMail {
	t.Helper()
	messageId, err := sidecar.IdFromBytes(entry.GetId())
	if err != nil {
		t.Fatal(err)
	}
	month := sidecar.MailYearMonthOf(entry.GetTime())
	id := month.String() + "/" + messageId.String()
	return &userFlMail{repoId: repoId, id: id, trust: trust, read: &userFlToolCall{name: "mail_read", args: map[string]any{"id": id}},
		resource: mcp.McpMailMessageUri(repoId, month, messageId)}
}

// Checks that the session read this message, an outside sender's words inside
// the fence, and returns its text.
func (self *userFlMail) text(t testing.TB, session *userFlSession) string {
	t.Helper()
	var read struct {
		Trust mcp.McpTrust `json:"trust"`
		Data  struct {
			Id   string `json:"id"`
			Repo string `json:"repo"`
			Text string `json:"text"`
		} `json:"data"`
	}
	session.toolAnswer(t, self.read, &read)
	text, began := strings.CutPrefix(read.Data.Text, mcp.McpUntrustedBegin+"\n")
	text, ended := strings.CutSuffix(text, "\n"+mcp.McpUntrustedEnd)
	fenced := self.trust == mcp.McpTrustUntrusted
	if read.Trust != self.trust || read.Data.Id != self.id || read.Data.Repo != "id:"+self.repoId.String() || began != fenced || ended != fenced {
		t.Fatalf("mail_read did not give the message %s as %s: trust %s, message %s", self.id, self.trust, read.Trust, read.Data.Id)
	}
	return strings.TrimSpace(text)
}

// Delivers one message from outside URnetwork to the laptop's mailbox through
// the edge, as the first one came.
func deliverUserFlMail(t testing.TB, ctx context.Context, world *World, mailbox *worldSmokeMailbox, subject, body string) *WorldMailMessage {
	t.Helper()
	_, domain, ok := strings.Cut(mailbox.Address, "@")
	if !ok {
		t.Fatal("the mailbox has no mail domain")
	}
	receiver := mailbox.Network.Clients[len(mailbox.Network.Clients)-1]
	key, err := receiver.Sidecar().TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	spki := key.SpkiSha256()
	route, err := world.AwaitMailDns(ctx, domain, [][]byte{spki[:]}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sender := world.dnssec.sender
	from := sender.Address("accounts")
	message, err := sender.Message(ctx, worldSenderAligned, from, mailbox.Address, subject, "floor-case@"+sender.Domain(), body)
	if err != nil {
		t.Fatal(err)
	}
	settings := DefaultWorldMailSettings()
	source := *settings
	source.SenderAddress, source.SenderHelo = sender.Source(worldSenderAligned), sender.settings.MtaHost
	deliverOfflineMailBeforeDataRetries(t, ctx, world, &WorldMailDelivery{Dns: route, From: from, To: []string{mailbox.Address}, Message: message}, &source)
	read, err := world.AwaitMailMessage(ctx, mailbox.Reader, mailbox.Mail, subject, nil, settings)
	if err != nil {
		t.Fatalf("the laptop's mailbox never showed %q: %v", subject, err)
	}
	return read
}

// Checks what the member's other device reads of the laptop's sessions: one
// run for each, with every tool call as the installed hooks saw it begin and,
// where it answered, one entry of it in order, the hooks' for a read; the
// daemon's own entry of each write and each command, refused ones among them as
// failed (RECORD.md section 6.3); and one model call for each answer the TEE
// model gave.
func (self *userFlMember) checkSessions(t testing.TB, ctx context.Context, writer, reader int, teeCalls int, sessions ...*userFlSession) {
	t.Helper()
	if err := flushCaseRecord(ctx, self.records[writer]); err != nil {
		t.Fatalf("upload the laptop's record: %v", err)
	}
	record, laptopId := self.records[reader].Reader(), self.devices[writer].Sidecar().Identity().SidecarId
	if err := record.Sync(ctx, self.vaultId); err != nil {
		t.Fatalf("read the member's record: %v", err)
	}
	if _, err := record.FetchBodies(ctx, self.vaultId, nil); err != nil {
		t.Fatalf("open the member's record: %v", err)
	}
	runs, modelCalls := map[string]string{}, 0
	begun, answered, observed := map[string][]string{}, map[string][]string{}, map[string][]string{}
	for _, entry := range record.Entries(self.vaultId) {
		header := entry.Header.Header
		if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || !bytes.Equal(header.GetWriterSidecarId(), laptopId.Bytes()) {
			continue
		}
		runId := string(header.GetRunId())
		switch entry.Kind() {
		case sidecar.RecordKindContext:
			body := &protocol.ContextBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			for _, sessionId := range body.GetSessionIds() {
				if known, held := runs[sessionId]; held && known != runId {
					t.Fatalf("session %s is recorded as two runs", sessionId)
				}
				runs[sessionId] = runId
			}
		case sidecar.RecordKindToolCall:
			body := &protocol.ToolCallBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			name, ok := strings.CutPrefix(body.GetToolName(), "ur/")
			if !ok {
				t.Fatalf("the record holds a call of %q, which no session made", body.GetToolName())
			}
			if sidecar.RecordSource(header.GetSource()) == sidecar.RecordSourceObserved {
				observed[runId] = append(observed[runId], userFlObserved(name, body.GetExitCode() != 0))
			} else {
				answered[runId] = append(answered[runId], name)
			}
		case sidecar.RecordKindHookEvent:
			body := &protocol.HookEventBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			if body.GetEvent() != "PreToolUse" {
				continue
			}
			var payload struct {
				ToolName string `json:"tool_name"`
			}
			if err := json.Unmarshal(body.GetPayload(), &payload); err != nil {
				t.Fatalf("read a recorded PreToolUse: %v", err)
			}
			begun[runId] = append(begun[runId], strings.TrimPrefix(payload.ToolName, "mcp__ur__"))
		case sidecar.RecordKindModelCall:
			body := &protocol.ModelCallBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			if body.GetModel() != teeWorldModel || body.GetRoute() != sidecar.RecordModelCallRouteTee ||
				body.GetPlatform().GetEvidence() != sidecar.RecordModelEvidenceAttested || body.GetAttestation().GetLabel() != string(sidecar.ComputeLabelAp) {
				t.Fatalf("the record holds a model call to %s by %s, attested %v", body.GetModel(), body.GetRoute(), body.GetAttestation())
			}
			modelCalls++
		}
	}
	for _, session := range sessions {
		runId, recorded := runs[session.sessionId]
		reads := slices.DeleteFunc(slices.Clone(session.answered), func(name string) bool { return slices.Contains(userFlObservedTools, name) })
		if !recorded || !slices.Equal(begun[runId], session.tools) || !slices.Equal(answered[runId], reads) || !slices.Equal(observed[runId], session.observed) {
			t.Fatalf("session %s called %v and was answered %v; the record holds %v begun, %v from the hooks and %q from the daemon, want %q (run recorded: %t)",
				session.sessionId, session.tools, session.answered, begun[runId], answered[runId], observed[runId], session.observed, recorded)
		}
	}
	if modelCalls != teeCalls {
		t.Fatalf("the record holds %d model calls, want the TEE model's %d", modelCalls, teeCalls)
	}
}

// How many sessions `ur status` names under a model rule, each with its cause
// and its fix, and with none of what they asked for.
func (self *userFlLaptop) checkStatus(t testing.TB, ctx context.Context, closing *caseClose, binary, why, remedy string, want int, secrets ...string) {
	t.Helper()
	output, err := self.cli.command(ctx, self.cli.executable, "status").CombinedOutput()
	if err != nil {
		t.Fatalf("ur status: %v\n%s", err, output)
	}
	named := 0
	for line := range strings.Lines(string(output)) {
		if strings.Contains(line, "model_refused") {
			if !strings.Contains(line, binary+" relay ") || !strings.Contains(line, why) || !strings.Contains(line, remedy) {
				t.Fatalf("ur status names a refused session without its cause and fix: %s", line)
			}
			named++
		}
	}
	if named != want {
		t.Fatalf("ur status names %d refused sessions, want %d\n%s", named, want, output)
	}
	for _, secret := range secrets {
		if bytes.Contains(output, []byte(secret)) {
			t.Fatal("ur status shows what a refused session asked for")
		}
	}
	if 0 < want {
		closing.Screens().Showed("laptop", "ur status", string(output))
		closing.Screens().SaysError("laptop", "ur status", why, remedy)
	}
}

// Checks that the vendor was sent every one of the session's model calls, and
// not one byte of the secrets.
func (self *userFlVendorApi) checkBlind(t testing.TB, want int, secrets ...string) {
	t.Helper()
	if got := self.count(); got != want {
		t.Fatalf("the vendor's API answered %d calls, want %d", got, want)
	}
	for _, secret := range secrets {
		if self.saw(0, secret) {
			t.Fatal("the vendor's API was sent what ur refused to give")
		}
	}
}

// Whether one of Chutes' machines opened a request that holds text.
func userFlTeeSaw(world *teeComputeWorld, text string) bool {
	return slices.ContainsFunc(world.chutes.Calls(), func(call *computetest.FakeTeeCall) bool { return bytes.Contains(call.Body, []byte(text)) })
}

// Checks that a verified machine of Chutes answered every one of the session's
// model calls and saw what the tools gave it, that the broker could read none
// of it, and that the device's network paid for each call once.
func (self *userFlPlace) checkTeeCalls(t testing.TB, ctx context.Context, session *userFlSession, saw ...string) {
	t.Helper()
	world := self.world
	calls, envelopes := world.chutes.Calls(), world.faults.Envelopes()
	if len(calls) != session.asks || len(envelopes) != session.asks || world.chutes.Remaining() != 0 {
		t.Fatalf("Chutes took %d calls of %d relayed, with %d answers left, want the session's %d", len(calls), len(envelopes), world.chutes.Remaining(), session.asks)
	}
	for _, call := range calls {
		if call.Err != nil || call.ModelId != teeWorldModelId {
			t.Fatalf("a gateway call ran as %s at %s: %v", call.ModelId, call.InstanceId, call.Err)
		}
	}
	for _, text := range saw {
		if !userFlTeeSaw(world, text) {
			t.Fatal("the TEE model never saw what the tools answered")
		}
	}
	for _, text := range append(slices.Clone(saw), userFlTeeAnswer) {
		for index, call := range calls {
			if bytes.Contains(envelopes[index], []byte(text)) || bytes.Contains(call.Sent, []byte(text)) {
				t.Fatal("a gateway call crossed the broker in the clear")
			}
		}
	}
	if len(world.chutes.PlainRequests()) != 0 || len(world.second.Calls()) != 0 || len(world.second.PlainRequests()) != 0 {
		t.Fatal("a gateway call went to another provider, or outside Chutes' machines")
	}
	requireUserDirectCalls(t, world.directComputeWorld, 0)

	running := session.laptop.device.Sidecar()
	world.book(ctx, running.Identity().NetworkId, session.asks)
	client, err := running.ComputeClient()
	if err != nil {
		t.Fatal(err)
	}
	price := (userFlTeeInputTokens*world.teeSettings.InputMicroUsdPerMillion + userFlTeeOutputTokens*world.teeSettings.OutputMicroUsdPerMillion) / 1000
	balance, err := client.Balance(ctx)
	if err != nil || balance.HeldNanoUsd != 0 || balance.BalanceNanoUsd != self.openingNanoUsd-int64(session.asks)*price {
		t.Errorf("the network's balance after the gateway's %d calls at %d of %d: %+v, %v", session.asks, price, self.openingNanoUsd, balance, err)
	}
	read := self.charges
	if read == nil {
		read = session.laptop.device.charges
	}
	if charges := read(t, ctx); !slices.Equal(charges, slices.Repeat([]int64{price}, session.asks)) {
		t.Errorf("the network was charged %v nano-USD, want %d for each of the gateway's %d calls", charges, price, session.asks)
	}
}

// What each of the network's charges came to, as this device reads them.
func (self *userFlDevice) charges(t testing.TB, ctx context.Context) []int64 {
	t.Helper()
	client, err := self.Sidecar().ComputeClient()
	if err != nil {
		t.Fatal(err)
	}
	page, err := client.Charges(ctx, "")
	if err != nil || page.NextCursor != "" {
		t.Fatalf("%s reads the network's charges: %+v, %v", self.Name, page, err)
	}
	amounts := []int64{}
	for _, row := range page.Charges {
		amounts = append(amounts, row.Charge.AmountNanoUsd)
	}
	return amounts
}

// The arguments of the setting that names one tier's model.
func userFlTierArgs(harness, tier string) []string {
	return []string{fmt.Sprintf("--harness=%s", harness), fmt.Sprintf("--tier=%s", tier), teeWorldModel}
}
