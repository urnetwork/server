//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Where Dana works in REC-1, REC-2 and REC-4: her network on hosted, on a NAS or on the laptop alone, and a laptop with
// Claude Code and Codex on it (user_inst_7_laptop_test.go), whose daemon runs from the start as ur's own unit has it, and
// is started again by her commands and hooks once it died. No case here makes her vault: the laptop does, once a session
// of hers has something to write.

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A credential the laptop's own redaction has to know by its shape.
const userRecSecret = "ur_sk_b485dc1335f685833f011c697b86d13c"

// Dana's laptop in the variant's network, and what the case says at its close.
type userRecDesk struct {
	*userVariantWorld
	closing *caseClose
	privacy *userVariantPrivacy
	laptop  *inst7Laptop
	exports int
	// the bodies open read, by their entry's id
	opened map[string]map[string]any
	// a further device the case let in, by its id, for the close
	others map[sidecar.Id]string
	// the least each meter beside evs drew on her network, by its name
	draws map[string]int64
	// the repos the case made beside her vault, which on Community no service may hold
	repoIds []sidecar.Id
}

// What a case asks of the desk beyond its variant.
type userRecDeskSettings struct {
	// How long the whole case may take.
	Timeout time.Duration
	// Further changes to the world before it opens, nil for none.
	Configure func(settings *userVariantSettings)
	// What the case adds to the world once it stands, before Dana signs up, nil for nothing.
	Opened func(t testing.TB, desk *userRecDesk)
	// How the case closes, nil for the default.
	Close func(caseId string) *caseCloseSettings
}

// What a case runs with unless it says otherwise.
func DefaultUserRecDeskSettings() *userRecDeskSettings {
	return &userRecDeskSettings{Timeout: 5 * time.Minute}
}

// Runs a case with Dana signed in on her laptop, and closes it. An island is the laptop alone.
func runUserRecDesk(t *testing.T, run *userVariantRun, settings *userRecDeskSettings, act func(ctx context.Context, t testing.TB, desk *userRecDesk)) {
	t.Helper()
	var closeSettings *caseCloseSettings
	if settings.Close != nil {
		closeSettings = settings.Close(run.Case)
	}
	closing := newCaseClose(t, run.Case, closeSettings)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		variant := DefaultUserVariantSettings(run.Variant)
		variant.Laptop, variant.Phone = false, run.Variant != userVariantIsland
		variant.Configure = append(variant.Configure, closing.join)
		if settings.Configure != nil {
			settings.Configure(variant)
		}
		desk := &userRecDesk{userVariantWorld: newUserVariantBase(t, variant), closing: closing, privacy: privacy,
			others: map[sidecar.Id]string{}, draws: map[string]int64{}, opened: map[string]map[string]any{}}
		if settings.Opened != nil {
			settings.Opened(t, desk)
		}
		defer installSite1DeviceGrant(t)()
		ctx, cancel := desk.World.StepContext(t.Context(), settings.Timeout)
		defer cancel()
		desk.SignUp(ctx, t)
		desk.OpenDevices(ctx, t)
		desk.laptop = desk.openLaptop(ctx, t, userVariantLaptop)
		desk.Laptop = desk.laptop.userVariantNative
		act(ctx, t, desk)
		privacy.Check(ctx, t)
		closing.finish(ctx, t)
	})
	run.Complete()
}

// One more laptop with Claude Code and Codex, signed in by its person and let into the variant's network.
func (self *userRecDesk) openLaptop(ctx context.Context, t testing.TB, name string) *inst7Laptop {
	t.Helper()
	laptop := newInst7Laptop(t, self.userVariantWorld, name, inst7Claude(), inst7Codex())
	// the daemon ur's own unit runs, whose log the close looks through: one a command or a hook starts later keeps none
	daemon := startUserStartSelectionDaemon(context.WithoutCancel(ctx), t, laptop.profile)
	laptop.profile.log = daemon.log
	self.World.T3().Net().Capture().AddSource(func() []*sidecartest.PrivacyItem {
		return []*sidecartest.PrivacyItem{{Class: sidecartest.PrivacyClassLog, Name: name + "'s `ur` daemon", Open: func() (io.ReadCloser, error) {
			return os.Open(daemon.log)
		}}}
	})
	userVariantCleanup(t, func() {
		laptop.stopDaemons(t)
		<-daemon.done
		self.closing.readHeldStores("the "+name, laptop.state)
	})
	if err := daemon.waitReady(ctx); err != nil {
		t.Fatalf("the %s's daemon did not start: %v\n%s", name, err, laptop.recentLog())
	}
	self.LoginNative(ctx, t, laptop.userVariantNative)
	switch self.Settings.Variant {
	case userVariantHosted:
		approveUserStartSelectionDevice(ctx, t, self.Owner, laptop.Binding, self.Network.MemberId())
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	case userVariantStore:
		self.JoinNative(ctx, t, laptop.userVariantNative)
	default:
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
	}
	return laptop
}

// A text of Dana's no server may hold, which one of her screens shows.
func (self *userRecDesk) canary(kind string) string {
	return self.World.T3().Net().Capture().CanaryText("rec " + kind)
}

// The names of the devices the network may have admitted, for the close.
func (self *userRecDesk) deviceNames() map[sidecar.Id]string {
	names := map[sidecar.Id]string{self.laptop.Binding.SidecarId: self.laptop.Name}
	if self.Owner != nil {
		names[self.Owner.Sidecar().Identity().SidecarId] = "first device"
	}
	if self.Nas != nil {
		names[self.Nas.Binding.SidecarId] = self.Nas.Name
	}
	if self.Phone != nil {
		names[self.Phone.app.Core().Identity().SidecarId] = "phone"
	}
	maps.Copy(names, self.others)
	return names
}

// The device that lets Dana's others in, by its name in the network's log.
func (self *userRecDesk) admits() string {
	if self.Nas != nil {
		return self.Nas.Name
	}
	return "first device"
}

// Tells the close what the network's log has to hold beside the admissions of the variant, and that evs moved the bytes
// of what was recorded. An island's log is on the laptop alone, which the services never see.
func (self *userRecDesk) expect(t testing.TB, byteCount int, statements ...string) {
	t.Helper()
	ledger := self.closing.transferLedger(self.Network)
	for meter, byteCount := range self.draws {
		ledger.DrawsAtLeast(meter+" "+self.Network.Name, self.Network.Name, byteCount)
	}
	if self.Phone == nil {
		self.closing.leaveOut("the island's log is on the laptop's `ur` alone, which verified it, and the store variant reads one from a second device",
			sidecartest.CaseCheckRecord)
		self.closing.keepsItsOwnStore(self.Network, []sidecar.Id{self.laptop.Binding.SidecarId}, sidecar.Id{})
		ledger.MovesNothing(sidecar.QuotaMeterEvs+" "+self.Network.Name, self.Network.Name)
		return
	}
	if self.Nas == nil {
		ledger.DrawsAtLeast(sidecar.QuotaMeterEvs+" "+self.Network.Name, self.Network.Name, int64(byteCount))
	} else {
		self.closing.keepsItsOwnStore(self.Network, slices.Collect(maps.Keys(self.deviceNames())), self.repoIds...)
		ledger.MovesNothing(sidecar.QuotaMeterEvs+" "+self.Network.Name, self.Network.Name)
		ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+self.Network.Name, self.Network.Name, self.closing.settings.RelayMostByteCount)
	}
	record := self.closing.authorityRecord("Dana's network", self.Phone.app.Core().ConfigFollower().Client(), self.deviceNames())
	if self.Nas != nil {
		record.Holds("indexer_set", "by "+self.Nas.Name)
	}
	for range 2 {
		record.Holds("sidecar_admit", "by "+self.admits())
	}
	for _, statement := range statements {
		kind, by, _ := strings.Cut(statement, " ")
		record.Holds(kind, by)
	}
}

// One entry of Dana's record, as `ur record export` writes it. A transcript's and a tool call's fields are there once
// open read them.
type userRecLine struct {
	Entry   string               `json:"entry"`
	Writer  string               `json:"writer"`
	Run     string               `json:"run"`
	Seq     uint64               `json:"seq"`
	Kind    string               `json:"kind"`
	Source  sidecar.RecordSource `json:"source"`
	State   string               `json:"state"`
	Tainted bool                 `json:"tainted"`
	Fields  map[string]any       `json:"fields"`
	raw     string
}

// A field that is text, or "".
func (self *userRecLine) text(name string) string {
	text, _ := self.Fields[name].(string)
	return text
}

// A field of bytes, which the export writes as hex.
func (self *userRecLine) bytes(t testing.TB, name string) []byte {
	t.Helper()
	if self.Fields == nil && self.kept() && self.State == string(sidecar.RecordEntryLive) {
		t.Fatalf("the case reads the %s of a %s it did not open", name, self.Kind)
	}
	data, err := hex.DecodeString(self.text(name))
	if err != nil {
		t.Fatalf("the %s of a %s is not hex: %v", name, self.Kind, err)
	}
	return data
}

// A field that repeats text.
func (self *userRecLine) texts(name string) []string {
	texts := []string{}
	values, _ := self.Fields[name].([]any)
	for _, value := range values {
		if text, ok := value.(string); ok {
			texts = append(texts, text)
		}
	}
	return texts
}

// Whether the entry is of a kind whose body stays in the vault where it names a file (DESIGN-COMPUTE §39.9). The export
// refuses to write one that does, so no case asks it for any.
func (self *userRecLine) kept() bool {
	return self.Kind == sidecar.RecordKindTranscript.String() || self.Kind == sidecar.RecordKindToolCall.String()
}

// Dana's whole record on the laptop, in the log's order: each entry's header, and by her yes at its terminal the body of
// each kind that can name no file.
func (self *userRecDesk) export(ctx context.Context, t testing.TB, laptop *inst7Laptop) []*userRecLine {
	t.Helper()
	lines, err := self.tryExport(ctx, t, laptop)
	if err != nil {
		t.Fatal(err)
	}
	return lines
}

// export, an error while the laptop's daemon has just started and has not read the network's config, or the record's keys
// are not there yet: what an export says of itself in the record has to land before its first line.
func (self *userRecDesk) tryExport(ctx context.Context, t testing.TB, laptop *inst7Laptop) ([]*userRecLine, error) {
	t.Helper()
	early := func(output string) bool {
		return strings.Contains(output, "an entry waits unsealed in the spool") || strings.Contains(output, sidecar.ErrRecordLogUnread.Error())
	}
	self.exports += 1
	path := func(name string) string {
		return filepath.Join(laptop.profile.dir, fmt.Sprintf("record-%d-%s.jsonl", self.exports, name))
	}
	headers := path("headers")
	if output, err := laptop.run(ctx, "record", "export", "--log=vault", "--out="+headers); err != nil {
		if early(output) {
			return nil, err
		}
		t.Fatalf("ur record export: %v\n%s\n%s", err, output, self.recentCalls(laptop.Name))
	}
	kinds := []string{}
	for _, kind := range sidecar.RecordKinds() {
		switch kind {
		case sidecar.RecordKindTranscript, sidecar.RecordKindToolCall, sidecar.RecordKindSessionEntry, sidecar.RecordKindSessionBlob,
			sidecar.RecordKindCopy, sidecar.RecordKindDisclosure:
		default:
			if !kind.Derived() {
				kinds = append(kinds, kind.String())
			}
		}
	}
	bodies := path("bodies")
	terminal := laptop.Terminal(ctx, t, "record", "export", "--log=vault", "--bodies", "--kind="+strings.Join(kinds, ","), "--out="+bodies)
	terminal.Await(inst7YesOrNo)
	terminal.Answer("y")
	if words, err := terminal.End(); err != nil {
		if early(words) {
			return nil, fmt.Errorf("%w: %s", err, words)
		}
		t.Fatalf("ur record export --bodies: %v\n%s\n%s", err, words, self.recentCalls(laptop.Name))
	}
	// the later export has every entry of the earlier one
	whole := map[string]*userRecLine{}
	for _, line := range readUserRecLines(t, bodies) {
		whole[line.Entry] = line
	}
	lines := readUserRecLines(t, headers)
	for index, line := range lines {
		if held := whole[line.Entry]; held != nil {
			lines[index] = held
		} else if kind, _ := sidecar.RecordKindNamed(line.Kind); slices.Contains(kinds, kind.String()) {
			t.Fatalf("the export with bodies has no %s %s", line.Kind, line.Entry)
		}
	}
	return lines, nil
}

// The lines of a harness's session file.
func readUserRecLines(t testing.TB, path string) []*userRecLine {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := []*userRecLine{}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(nil, len(data)+1)
	for scanner.Scan() {
		line := &userRecLine{raw: scanner.Text()}
		if err := json.Unmarshal(scanner.Bytes(), line); err != nil {
			t.Fatalf("the export's line does not parse: %v: %.200s", err, line.raw)
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return lines
}

// Reads the transcripts and tool calls among lines on the laptop, through ur's own server and each by its entry.
func (self *userRecDesk) open(ctx context.Context, t testing.TB, lines []*userRecLine) {
	t.Helper()
	var session *mcpclient.ClientSession
	for _, line := range lines {
		if !line.kept() || line.State != string(sidecar.RecordEntryLive) || line.Fields != nil {
			continue
		}
		fields, held := self.opened[line.Entry]
		if !held {
			if session == nil {
				client := mcpclient.NewClient(&mcpclient.Implementation{Name: "dana-reader", Version: "1"}, nil)
				var err error
				if session, err = client.Connect(ctx, &mcpclient.CommandTransport{Command: self.laptop.command(ctx, "mcp")}, nil); err != nil {
					t.Fatalf("open the laptop's ur mcp: %v\n%s", err, self.recentCalls(self.laptop.Name))
				}
				defer session.Close()
			}
			var page struct {
				Rows []struct {
					EntryId  string         `json:"entry_id"`
					Body     map[string]any `json:"body"`
					Withheld string         `json:"withheld"`
				} `json:"rows"`
			}
			readUserRecordMcp(ctx, t, session, "record_query", map[string]any{"log": "vault", "entry": line.Entry, "untrusted": "include"}, &page)
			if len(page.Rows) != 1 || page.Rows[0].EntryId != sidecar.ToolIdTextOf(line.Entry) || page.Rows[0].Body == nil {
				t.Fatalf("the laptop reads the %s %s as %+v", line.Kind, line.Entry, page.Rows)
			}
			fields = page.Rows[0].Body
			for name, value := range fields {
				if text, ok := value.(string); ok {
					fields[name] = userRecUnfenced(text)
				}
			}
			self.opened[line.Entry] = fields
		}
		body, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		line.Fields = fields
		line.raw += string(body)
	}
}

// A text as the record has it, without the marks ur's server puts around what another wrote.
func userRecUnfenced(text string) string {
	return strings.TrimSuffix(strings.TrimPrefix(text, mcp.McpUntrustedBegin+"\n"), "\n"+mcp.McpUntrustedEnd)
}

// What one harness session left in Dana's record.
type userRecRun struct {
	id    string
	lines []*userRecLine
}

// The entries of one kind, in order.
func (self *userRecRun) of(kind sidecar.RecordKind) []*userRecLine {
	found := []*userRecLine{}
	for _, line := range self.lines {
		if line.Kind == kind.String() {
			found = append(found, line)
		}
	}
	return found
}

// The person's prompts, in order and each once: a context entry repeats none.
func (self *userRecRun) prompts() []string {
	prompts := []string{}
	for _, line := range self.of(sidecar.RecordKindContext) {
		prompts = append(prompts, line.texts("prompts")...)
	}
	return prompts
}

// The harness's own transcript.
func (self *userRecRun) transcript(t testing.TB) string {
	t.Helper()
	var text strings.Builder
	for _, line := range self.of(sidecar.RecordKindTranscript) {
		text.Write(line.bytes(t, "lines"))
	}
	return text.String()
}

// The gaps the run's coverage names, by code and count.
func (self *userRecRun) gaps() map[string]uint64 {
	gaps := map[string]uint64{}
	for _, line := range self.of(sidecar.RecordKindCoverage) {
		for _, gap := range line.texts("gaps") {
			if code, count, valid := sidecar.RecordCoverageGapParse(gap); valid {
				gaps[code] = max(gaps[code], uint64(count))
			}
		}
	}
	return gaps
}

// Each hook event's name with the tool it names, in order.
func (self *userRecRun) events(t testing.TB) []string {
	t.Helper()
	events := []string{}
	for _, line := range self.of(sidecar.RecordKindHookEvent) {
		events = append(events, line.text("event"))
	}
	return events
}

// The run a session of the laptop's opened, or nil while the record has none.
func userRecRunOf(lines []*userRecLine, sessionId string) *userRecRun {
	runId := ""
	for _, line := range lines {
		if line.Kind == sidecar.RecordKindContext.String() && line.Run != "" && slices.Contains(line.texts("session_ids"), sessionId) {
			runId = line.Run
		}
	}
	if runId == "" {
		return nil
	}
	run := &userRecRun{id: runId}
	for _, line := range lines {
		if line.Run == runId {
			run.lines = append(run.lines, line)
		}
	}
	return run
}

// Waits until the record on the laptop holds the session whole enough for holds, which says what is missing.
func (self *userRecDesk) awaitRun(ctx context.Context, t testing.TB, laptop *inst7Laptop, sessionId string, holds func(run *userRecRun) error) *userRecRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var found *userRecRun
	if err := s5Wait(ctx, func() error {
		lines, err := self.tryExport(ctx, t, laptop)
		if err != nil {
			return err
		}
		if found = userRecRunOf(lines, sessionId); found == nil {
			return fmt.Errorf("the record's %d entries name no session %s", len(lines), sessionId)
		}
		return holds(found)
	}); err != nil {
		kinds := []string{}
		if found != nil {
			for _, line := range found.lines {
				kinds = append(kinds, fmt.Sprintf("%d %s by source %d", line.Seq, line.Kind, line.Source))
			}
		}
		t.Fatalf("the record does not hold the session %s: %v\n%s\n%s", sessionId, err, strings.Join(kinds, "\n"), self.recentCalls(laptop.Name))
	}
	return found
}

// Holds once the run has a coverage entry later than every event of its own, which the session's end writes.
func userRecClosed(run *userRecRun) error {
	coverage := run.of(sidecar.RecordKindCoverage)
	if len(coverage) == 0 {
		return errors.New("the run has no coverage")
	}
	if last := run.lines[len(run.lines)-1]; coverage[len(coverage)-1].Seq != last.Seq {
		return fmt.Errorf("a %s follows the run's coverage", last.Kind)
	}
	return nil
}

// Fails the case where any entry of the record holds text.
func requireUserRecWithout(t testing.TB, lines []*userRecLine, what string, text string) {
	t.Helper()
	spelled := hex.EncodeToString([]byte(text))
	for _, line := range lines {
		if strings.Contains(line.raw, text) || strings.Contains(line.raw, spelled) {
			t.Errorf("a %s of the record holds %s", line.Kind, what)
		}
	}
}

// The person's vault as the network's signed log has it on her phone, once there is one.
func (self *userRecDesk) vault(ctx context.Context, t testing.TB) sidecar.Id {
	t.Helper()
	client := self.Phone.app.Core().ConfigFollower().Client()
	vaultId := sidecar.Id{}
	if err := s5Wait(ctx, func() error {
		id, ok := sidecar.NewRecordAuthView(client.State()).Vault(self.Network.MemberId())
		if !ok {
			return errors.New("the network's log has no vault of Dana's")
		}
		vaultId = id
		return nil
	}); err != nil {
		t.Fatalf("Dana's first recorded session made no vault: %v\n%s", err, self.recentCalls(self.laptop.Name))
	}
	return vaultId
}

// What Dana's phone reads of one session on the laptop: its prompts, each tool's output and the newest gaps.
type userRecPhoneRun struct {
	runId   sidecar.Id
	prompts []string
	tools   []string
	outputs string
	// the harness's own transcript
	lines string
	gaps  []string
	count int
}

// Waits until the phone reads the session from the store, whole enough for holds.
func (self *userRecDesk) awaitPhoneRun(ctx context.Context, t testing.TB, sessionId string, holds func(run *userRecPhoneRun) error) *userRecPhoneRun {
	t.Helper()
	vaultId := self.vault(ctx, t)
	record, err := self.Phone.app.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	reader := record.Reader()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var found *userRecPhoneRun
	if err := s5Wait(ctx, func() error {
		if err := reader.Sync(ctx, vaultId); err != nil {
			return err
		}
		if _, err := reader.FetchBodies(ctx, vaultId, nil); err != nil {
			return err
		}
		if found = readUserRecPhoneRun(t, reader.Entries(vaultId), sessionId); found == nil {
			return errors.New("the vault has no such session")
		}
		return holds(found)
	}); err != nil {
		t.Fatalf("Dana's phone does not read the session %s: %v\n%s", sessionId, err, self.recentCalls(self.laptop.Name))
	}
	return found
}

// A session as the phone reads it from the record: its prompts, its calls and what became of them.
func readUserRecPhoneRun(t testing.TB, entries []*sidecar.RecordReadEntry, sessionId string) *userRecPhoneRun {
	t.Helper()
	read := func(entry *sidecar.RecordReadEntry, body proto.Message) {
		t.Helper()
		if entry.BodyInvalid {
			t.Fatalf("a %s does not verify on the phone", entry.Kind())
		}
		if bytes.Contains(entry.Body, []byte(userRecSecret)) {
			t.Fatalf("a %s on the phone holds the planted secret", entry.Kind())
		}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatalf("read a %s on the phone: %v", entry.Kind(), err)
		}
	}
	var run *userRecPhoneRun
	for _, entry := range entries {
		if entry.State != sidecar.RecordEntryLive || entry.Kind() != sidecar.RecordKindContext {
			continue
		}
		body := &protocol.ContextBody{}
		read(entry, body)
		runId, err := sidecar.IdFromBytes(entry.Header.Header.GetRunId())
		if err == nil && slices.Contains(body.GetSessionIds(), sessionId) {
			run = &userRecPhoneRun{runId: runId}
		}
	}
	if run == nil {
		return nil
	}
	for _, entry := range entries {
		if entry.State != sidecar.RecordEntryLive || !bytes.Equal(entry.Header.Header.GetRunId(), run.runId.Bytes()) {
			continue
		}
		run.count += 1
		switch entry.Kind() {
		case sidecar.RecordKindContext:
			body := &protocol.ContextBody{}
			read(entry, body)
			run.prompts = append(run.prompts, body.GetPrompts()...)
		case sidecar.RecordKindToolCall:
			body := &protocol.ToolCallBody{}
			read(entry, body)
			run.tools = append(run.tools, body.GetToolName())
			run.outputs += string(body.GetInput()) + "\n" + string(body.GetOutput()) + "\n"
		case sidecar.RecordKindTranscript:
			body := &protocol.TranscriptBody{}
			read(entry, body)
			run.lines += string(body.GetLines())
		case sidecar.RecordKindCoverage:
			body := &protocol.Coverage{}
			read(entry, body)
			run.gaps = body.GetGaps()
		}
	}
	return run
}

// Reads one page of an answer a session's tool gave, whose data is whole.
func readUserRecTool(t testing.TB, reply *userFlHarnessReply, result any) {
	t.Helper()
	if reply.Refusal != "" {
		t.Fatalf("the session's tool was refused: %s", reply.Refusal)
	}
	var answer struct {
		IsError           bool `json:"isError"`
		StructuredContent struct {
			Data      json.RawMessage `json:"data"`
			Truncated bool            `json:"truncated"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(reply.Result, &answer); err != nil {
		t.Fatal(err)
	}
	if answer.IsError || answer.StructuredContent.Truncated || len(answer.StructuredContent.Data) == 0 {
		t.Fatalf("the session's tool answered no whole result: %s", reply.Result)
	}
	if err := json.Unmarshal(answer.StructuredContent.Data, result); err != nil {
		t.Fatalf("read the tool's answer: %v: %s", err, answer.StructuredContent.Data)
	}
}

// Keeps every daemon of the laptop's from starting, as a broken install or a full disk would: the instance's lock is
// held, so each one a command spawns leaves again. The function it answers lets them start.
func (self *inst7Laptop) keepDaemonsOut(t testing.TB) func() {
	t.Helper()
	self.stopDaemons(t)
	lock, err := os.OpenFile(filepath.Join(self.profile.dir, "ur", "s5", "lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		t.Fatalf("hold the instance's lock: %v", err)
	}
	let := func() { lock.Close() }
	t.Cleanup(let)
	return let
}

// How many notes of events that reached no daemon the laptop's hooks left and no daemon has taken.
func (self *inst7Laptop) hookNotes(t testing.TB) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(self.profile.dir, "ur", "s5", "hook-notes"))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			count++
		}
	}
	return count
}

// Fails the case for each hook that held its session up longer than ur allows, past what one start of `ur` costs here.
// Answers how many hooks the session has run.
func requireUserRecHooks(ctx context.Context, t testing.TB, laptop *inst7Laptop, session *userFlSession) int {
	t.Helper()
	began := time.Now()
	if output, err := laptop.command(ctx, "version").CombinedOutput(); err != nil {
		t.Fatalf("ur version: %v: %s", err, output)
	}
	// the container is shared, so one start is measured beside the hooks and a slow moment gets a second one's time
	start := 2*time.Since(began) + 100*time.Millisecond
	ingest := sidecar.DefaultSidecarSettings().Ingest
	hooks := session.call(t, &userFlHarnessCall{Op: "hooks"}).Hooks
	if len(hooks) == 0 {
		t.Fatal("the session ran no hook")
	}
	for _, hook := range hooks {
		bound := ingest.HookExitTimeout
		switch hook.Event {
		case "PreToolUse":
			// a tool that names paths waits for its first bytes to be kept
			bound = ingest.HookPathTimeout
		case "PermissionRequest":
			bound = ingest.PermissionHookTimeout
		case "SessionStart":
			if session.binary == userFlClaude || session.binary == userFlCodex {
				// it waits for the open threads of the session's folder, which these two take from it as context
				bound = ingest.HookContextTimeout
			}
		}
		if took := time.Duration(hook.TookMillis) * time.Millisecond; bound+start < took {
			t.Errorf("the %s hook held the session for %s, past %s and %s for its start", hook.Event, took, bound, start)
		}
	}
	return len(hooks)
}
