//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What FL-4 and FL-5 share: a world with mail, the hosted compute broker and
// signed file formats, the answers ur's tools gave a recorded session, and what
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
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userFlGatewayRemedy = "Start it with ur claude"
	userFlTeeAnswer     = "Recorded answer from the TEE model."
)

// Runs one case over a world whose networks store where the variant says.
func runUserFlGatewayWorld(t *testing.T, store string, run func(context.Context, testing.TB, *directComputeWorld)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge}
		settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 60
		if store == "store" {
			settings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
		}
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		configureComputeLedgerWorld(settings, "")
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer world.Close()
		if err := world.Start(worldBlockComputeLedger); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		run(ctx, t, newDirectComputeWorld(t, ctx, world))
	})
}

// As many of the TEE model's turns as a session makes model calls.
func userFlTeeTurns(count int) []*computetest.ScriptedTurn {
	turns := []*computetest.ScriptedTurn{}
	for range count {
		turns = append(turns, &computetest.ScriptedTurn{Text: []string{userFlTeeAnswer},
			Usage: &sidecar.InferUsage{InputTokens: 36, OutputTokens: 6}})
	}
	return turns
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
	reply := self.tool(t, call.name, call.args)
	if len(reply.Result) != 0 || !strings.Contains(reply.Refusal, "model_refused") || !strings.Contains(reply.Refusal, why) || !strings.Contains(reply.Refusal, remedy) {
		t.Fatalf("%s's %s was not refused naming %q and %q: %q %s", self.binary, call.name, why, remedy, reply.Refusal, reply.Result)
	}
	for _, secret := range secrets {
		if strings.Contains(reply.Refusal, secret) || strings.Contains(self.transcript(t), secret) {
			t.Fatalf("%s was refused %s and still holds what it asked for", self.binary, call.name)
		}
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
}

func newUserFlMail(t testing.TB, message *WorldMailMessage) *userFlMail {
	t.Helper()
	entry := message.Entry.Entry
	messageId, err := sidecar.IdFromBytes(entry.GetId())
	if err != nil {
		t.Fatal(err)
	}
	id := sidecar.MailYearMonthOf(entry.GetTime()).String() + "/" + messageId.String()
	return &userFlMail{repoId: message.Read.RepoId, id: id, read: &userFlToolCall{name: "mail_read", args: map[string]any{"id": id}}}
}

// Checks that the session read this message, fenced as another's words, and
// returns its text inside the fence.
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
	if read.Trust != mcp.McpTrustUntrusted || read.Data.Id != self.id || read.Data.Repo != self.repoId.String() || !began || !ended {
		t.Fatalf("mail_read did not give the fenced message %s: trust %s, message %s", self.id, read.Trust, read.Data.Id)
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
// run for each, with its tool calls as the daemon saw them, once each and in
// order, and one model call for each answer the TEE model gave.
func (self *userFlMember) checkSessions(t testing.TB, ctx context.Context, writer, reader int, teeCalls int, sessions ...*userFlSession) {
	t.Helper()
	if err := self.records[writer].Flush(ctx); err != nil {
		t.Fatalf("upload the laptop's record: %v", err)
	}
	record, laptopId := self.records[reader].Reader(), self.devices[writer].Sidecar().Identity().SidecarId
	if err := record.Sync(ctx, self.vaultId); err != nil {
		t.Fatalf("read the member's record: %v", err)
	}
	if _, err := record.FetchBodies(ctx, self.vaultId, nil); err != nil {
		t.Fatalf("open the member's record: %v", err)
	}
	runs, tools, modelCalls := map[string]string{}, map[string][]string{}, 0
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
			if name, ok := strings.CutPrefix(body.GetToolName(), "ur/"); ok && sidecar.RecordSource(header.GetSource()) == sidecar.RecordSourceObserved {
				tools[runId] = append(tools[runId], name)
			}
		case sidecar.RecordKindModelCall:
			body := &protocol.ModelCallBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			if body.GetModel() != userPolicyTee || body.GetRoute() != sidecar.RecordModelCallRouteTee {
				t.Fatalf("the record holds a model call to %s by %s", body.GetModel(), body.GetRoute())
			}
			modelCalls++
		}
	}
	for _, session := range sessions {
		runId, recorded := runs[session.sessionId]
		if !recorded || !slices.Equal(tools[runId], session.tools) {
			t.Fatalf("the record holds %v of session %s's tool calls %v (run recorded: %t)", tools[runId], session.sessionId, session.tools, recorded)
		}
	}
	if modelCalls != teeCalls {
		t.Fatalf("the record holds %d model calls, want the TEE model's %d", modelCalls, teeCalls)
	}
}

// How many sessions `ur status` names under a model rule, each with its cause
// and its fix, and with none of what they asked for.
func (self *userFlLaptop) checkStatus(t testing.TB, ctx context.Context, binary, why, remedy string, want int, secrets ...string) {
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

// Checks that every one of the session's model calls was answered by the TEE
// model, which saw what the tools gave it.
func (self *userFlTeePath) checkSession(t testing.TB, session *userFlSession, saw ...string) {
	t.Helper()
	if calls := self.count(); calls != session.asks || self.model.Remaining() != 0 {
		t.Fatalf("the TEE model took %d of the session's %d calls, with %d turns left", calls, session.asks, self.model.Remaining())
	}
	for _, text := range saw {
		if !self.model.Saw([]byte(text)) {
			t.Fatal("the TEE model never saw what the tools answered")
		}
	}
	for _, call := range self.model.Calls() {
		if call.Err != nil || call.Name != userPolicyTee {
			t.Fatalf("a gateway call ran as %s: %v", call.Name, call.Err)
		}
	}
}

// The arguments of the setting that names one tier's model.
func userFlTierArgs(harness, tier string) []string {
	return []string{fmt.Sprintf("--harness=%s", harness), fmt.Sprintf("--tier=%s", tier), userPolicyTee}
}
