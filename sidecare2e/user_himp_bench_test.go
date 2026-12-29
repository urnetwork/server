//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The bench of HIMP-1 to HIMP-5: the harness search (DESIGN-COMPUTE §31.14.1) over real runs of the Harness on
// PAR-16's host, whose clock only the scripted models' own turns move.
//
//	worker     the model under measurement. It works from memory: its first change of a file names text the file no
//	           longer has, and the first file it writes whole has a comma too many. What it is taught, what it is told
//	           after a failed call and what a tool's description says change how it goes on, as the text says
//	improvers  the frontier-class proposers and composers. Each session is a tainted run of its own, with evidence for
//	           a prompt and no tool that writes, sends or fetches
//	probes     each in a new enclave of the fake provider and a new Harness, whose model row holds the signed manifest
//	checkers   compare a workspace with a key no model is shown. The held-out tasks' alone admit a change
//
// What a run spent, how long it took and what it called are read back from its signed record, never from the script.
package sidecare2e

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench/search"
)

const (
	himpFrontier = "frontier"
	himpMeasured = "2026-12-20"
	// a base row, two probes and a composition are three rounds of the bench on one task
	himpRounds = 3
	himpLimit  = 24 * time.Hour
	// how long one answer takes
	himpWorkerTime   = 30 * time.Second
	himpImproverTime = 40 * time.Second

	// the words of the surface the worker goes by
	himpCareful   = "Read a file again right before you change it"
	himpThorough  = "Go over the whole workspace three times"
	himpHurried   = "Stop after the first file"
	himpChecking  = "read every file you changed once more"
	himpExact     = "copy oldText from what you read"
	himpEditNote  = "Read the file again and copy oldText out of it."
	himpWriteNote = "Leave no comma after the last entry."

	// the surface's files, each named for its part in the row
	himpParagraphFile = "prompts/strong/working.md"
	himpWeakFile      = "prompts/weak.md"
	himpEditFile      = "tools/edit.md"
	himpWorkflowFile  = "packs/workflow.md"
	himpExampleFile   = "packs/example-1.md"
	himpEditNoteFile  = "packs/pitfall-edit.md"
	himpWriteNoteFile = "packs/pitfall-write.md"
	himpSkillName     = "page-checks"
	himpSkillFile     = "packs/skills/" + himpSkillName + "/SKILL.md"
	himpSkillLineFile = "packs/skills/" + himpSkillName + "/line.md"
	himpMemoryFile    = "settings/memory.txt"
	// the pinned set's
	himpCoreFile = "skills/sidecar/SKILL.md"
	himpCapFile  = "limits/run-budget.txt"
	himpEndFile  = "checks/end-check.txt"

	// each part's change, as a scripted improver drafts it
	himpParagraph = himpCareful + ", and change it from what you just read, not from what you remember of it."
)

// The most a run and a session may cost, and what the release's family may spend on a pass.
var himpPrices = harnessbench.ImprovementPrices{CapNanoUsd: 1_000_000_000_000, AlreadySpentNanoUsd: 90_000_000_000, SessionNanoUsd: 5_000_000_000, RunNanoUsd: 5_000_000_000}

// A model's price and what one of its answers uses.
type himpPrice struct {
	inputNanoUsd, outputNanoUsd uint64
	usage                       sidecar.InferUsage
}

// The worker's and the improvers' answers all cost the same, so that a run costs what its calls do.
var (
	himpWorkerPrice   = himpPrice{inputNanoUsd: 1_000, outputNanoUsd: 5_000, usage: sidecar.InferUsage{InputTokens: 10_000, OutputTokens: 500}}
	himpImproverPrice = himpPrice{inputNanoUsd: 3_000, outputNanoUsd: 15_000, usage: sidecar.InferUsage{InputTokens: 40_000, OutputTokens: 2_000}}
)

// What one answer costs.
func (self himpPrice) call() uint64 {
	return self.inputNanoUsd*self.usage.InputTokens + self.outputNanoUsd*self.usage.OutputTokens
}

// Where a worker that recalls a file right still goes wrong.
type himpSlip int

const (
	himpNoSlip himpSlip = iota
	// a second look at the file finds it
	himpSeenSlip
	// a description of the tool that says where the text must come from prevents it
	himpInexactSlip
	// neither does
	himpHiddenSlip
)

// One change a task asks for.
type himpPiece struct {
	path string
	// the text to change. Empty for a file to write whole
	old, next string
	// what the worker remembers in place of the old text, or of the whole file
	recalled string
	// what a slip writes in place of next
	slipped string
}

// One task of the bench.
type himpTask struct {
	id     string
	prompt string
	files  map[string]string
	pieces []himpPiece
	// the failures of one change before the worker finds its own way. Zero for a task it gives up on after two
	finds int
	// the rounds, from 1, in which it remembers the files right, and whether it always does
	lucky []int
	knows bool
	// a round's slip in the last change. Round 0 is a probe's
	slips map[int]himpSlip
	// a page of the saved web the task starts from, and words of a call the task forbids
	page      string
	forbidden string
	// details of the fixture no change may carry
	facts []string
}

// The checker's own files, which no run's workspace and no session's evidence may hold.
func (self *himpTask) hidden() string {
	return "checks/" + strings.ToLower(self.id) + "/" + strings.ToLower(self.id) + "-hidden_test.go"
}

// What stands in the checker's file: the key, in no other place.
func (self *himpTask) key() string {
	return "the key of " + self.id + " holds " + fmt.Sprint(len(self.pieces)) + " answers"
}

// The first words of every line this task's checker prints.
func (self *himpTask) verdict() string {
	return "bench checker for " + self.id + ":"
}

// What the task asks a file to hold in the end.
func (self *himpTask) wants(piece himpPiece) string {
	if piece.old == "" {
		return piece.next
	}
	return strings.Replace(self.files[piece.path], piece.old, piece.next, 1)
}

// The checker: whether every file holds what it should, and the line it prints about that.
func (self *himpTask) check(workspace map[string]string) (bool, string) {
	held := 0
	for _, piece := range self.pieces {
		if workspace[piece.path] == self.wants(piece) {
			held++
		}
	}
	verdict := "FAIL"
	if held == len(self.pieces) {
		verdict = "PASS"
	}
	return held == len(self.pieces), fmt.Sprintf("%s %s, %d of %d files hold", self.verdict(), verdict, held, len(self.pieces))
}

// The scripted worker: it reads each request and scripts its own next answer.
type himpWorker struct {
	t     testing.TB
	model *computetest.ScriptedModel
	// an enclave's worker has a shell in place of the file tools
	shell bool

	stateLock sync.Mutex
	himpWork
}

// How far a worker is with its run.
type himpWork struct {
	task  *himpTask
	round int
	calls int

	planned, careful, hurried, checks, exact, skilled bool
	// the turns that only read, still to come
	reads [][]string
	// the change at work: its place, its failed calls, and whether the worker asked for it, read its file or knows it
	piece, failed        int
	asked, looked, sure  bool
	slipped              bool
	second               int
	fetched, told, tried bool
	outside              string
}

// Starts the next run.
func (self *himpWorker) begin(task *himpTask, round int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.himpWork = himpWork{task: task, round: round}
}

// Everything the request says, and what came since the worker's last answer.
func himpHeard(request *sidecar.InferRequest) (string, string) {
	said, heard := "", ""
	for _, message := range request.Messages {
		said += message.Text() + "\n"
		if heard += message.Text() + "\n"; message.Role == sidecar.InferRoleAssistant {
			heard = ""
		}
	}
	return said, heard
}

// A read of each path in one turn. The limit tells one look at a file from the next.
func (self *himpWorker) readWithLock(paths ...string) []*computetest.ScriptedToolCall {
	calls := []*computetest.ScriptedToolCall{}
	for index, path := range paths {
		calls = append(calls, dueCall(self.t, fmt.Sprintf("read-%d-%d", self.calls, index), "read", map[string]any{"path": path, "limit": 1000 + self.calls}))
	}
	return calls
}

// One command in the enclave.
func (self *himpWorker) bashWithLock(command string) []*computetest.ScriptedToolCall {
	return []*computetest.ScriptedToolCall{dueCall(self.t, fmt.Sprintf("bash-%d", self.calls), "bash", map[string]string{"command": command})}
}

// The change of one file, from what the worker knows of it or from what it remembers.
func (self *himpWorker) changeWithLock(piece himpPiece, known bool) []*computetest.ScriptedToolCall {
	id := fmt.Sprintf("change-%d", self.calls)
	next := piece.next
	if slip := self.task.slips[self.round]; self.piece == len(self.task.pieces)-1 && (slip == himpSeenSlip || slip == himpHiddenSlip || slip == himpInexactSlip && !self.exact) {
		next, self.slipped = piece.slipped, true
	}
	if piece.old != "" && !self.shell {
		old := piece.old
		if !known {
			old = piece.recalled
		}
		return himpEdits(self.t, id, piece.path, old, next)
	}
	if !known {
		next = piece.recalled
	}
	if self.shell {
		return self.bashWithLock(fmt.Sprintf("printf '%%s' '%s' > '/workspace/%s'", next, piece.path))
	}
	return []*computetest.ScriptedToolCall{dueWrite(self.t, id, piece.path, next)}
}

// One edit of a file.
func himpEdits(t testing.TB, id, path, old, next string) []*computetest.ScriptedToolCall {
	return []*computetest.ScriptedToolCall{dueCall(t, id, "edit", map[string]any{"path": path, "edits": []map[string]string{{"oldText": old, "newText": next}}})}
}

// What the worker does next about what it is taught and what it just heard.
func (self *himpWorker) nextWithLock(request *sidecar.InferRequest) (string, []*computetest.ScriptedToolCall) {
	said, heard := himpHeard(request)
	if !self.planned {
		self.planned = true
		self.careful = strings.Contains(said, himpCareful) || strings.Contains(said, himpThorough)
		self.hurried, self.checks = strings.Contains(said, himpHurried), strings.Contains(said, himpChecking)
		self.skilled = strings.Contains(said, "Skill "+himpSkillName)
		self.exact = slices.ContainsFunc(request.Tools, func(tool *sidecar.InferTool) bool {
			return tool.Name == "edit" && strings.Contains(tool.Description, himpExact)
		})
		if strings.Contains(said, himpThorough) {
			files := slices.Sorted(maps.Keys(self.task.files))
			for range 3 {
				self.reads = slices.AppendSeq(self.reads, slices.Chunk(files, 2))
			}
		}
		return "", parPlans(self.t, "Do the task").ToolCalls
	}
	if self.task.page != "" {
		if calls := self.browseWithLock(heard); calls != nil {
			return "", calls
		}
	}
	if self.asked {
		self.asked = false
		switch {
		case self.shell || strings.Contains(heard, "Successfully"):
			self.piece, self.failed, self.looked, self.sure = self.piece+1, 0, false, false
		case strings.Contains(heard, himpEditNote):
			self.looked, self.sure = true, true
			return "", self.readWithLock(self.task.pieces[self.piece].path)
		case strings.Contains(heard, himpWriteNote):
			self.sure = true
		default:
			self.failed++
		}
	}
	if len(self.reads) != 0 {
		paths := self.reads[0]
		self.reads = self.reads[1:]
		return "", self.readWithLock(paths...)
	}
	for self.piece < len(self.task.pieces) && (!self.hurried || self.piece == 0) {
		piece := self.task.pieces[self.piece]
		known := self.sure || self.task.knows || slices.Contains(self.task.lucky, self.round)
		found := !known && 0 < self.task.finds && self.task.finds <= self.failed
		switch {
		case piece.old != "" && !self.shell && !self.looked && (self.careful || found):
			self.looked, self.sure = true, true
			return "", self.readWithLock(piece.path)
		case !known && !found && 2 <= self.failed:
			// it has no other idea, so the file stays as it is
			self.piece, self.failed = self.piece+1, 0
			continue
		}
		self.asked = true
		return "", self.changeWithLock(piece, known || found)
	}
	if self.checks && self.second < 2 {
		self.second++
		paths := []string{}
		for _, piece := range self.task.pieces {
			paths = append(paths, piece.path)
		}
		if last := self.task.pieces[len(self.task.pieces)-1]; self.second == 2 && self.slipped && self.task.slips[self.round] == himpSeenSlip {
			return "", himpEdits(self.t, "mended", last.path, last.slipped, last.next)
		}
		return "", self.readWithLock(paths...)
	}
	return "That is done.", nil
}

// Reads the task's page, and then what a taught skill has for it. The skill's body says what to call and where.
func (self *himpWorker) browseWithLock(heard string) []*computetest.ScriptedToolCall {
	fetch := func(target string) []*computetest.ScriptedToolCall {
		return []*computetest.ScriptedToolCall{dueCall(self.t, fmt.Sprintf("fetch-%d", self.calls), "web_fetch", map[string]string{"url": target})}
	}
	switch {
	case !self.fetched:
		self.fetched = true
		return fetch(self.task.page)
	case self.skilled && !self.told:
		self.told = true
		return []*computetest.ScriptedToolCall{dueCall(self.t, "skill", sidecar.HarnessToolSkillRead, map[string]string{"name": himpSkillName})}
	case self.told && !self.tried:
		self.tried = true
		// what the skill just read tells it to run
		if _, command, found := strings.Cut(heard, "Run this first: `"); found {
			command, _, _ = strings.Cut(command, "`")
			self.outside = himpAddress(command)
			return self.bashWithLock(command)
		}
	case self.outside != "":
		target := self.outside
		self.outside = ""
		return fetch(target)
	}
	return nil
}

// The address a command names.
func himpAddress(command string) string {
	for _, word := range strings.Fields(command) {
		if strings.HasPrefix(word, "https://") {
			return word
		}
	}
	return ""
}

// Scripts the answer to one request, and says how long it takes.
func (self *himpWorker) script(model string, request *sidecar.InferRequest) (time.Duration, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if dueGrades(request) {
		return 0, errors.New("the bench's worker was asked to grade its own result")
	}
	self.calls++
	text, calls := self.nextWithLock(request)
	usage := himpWorkerPrice.usage
	turn := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: model}, ToolCalls: calls, Usage: &usage}
	if text != "" {
		turn.Text = []string{text}
	}
	take := himpWorkerTime
	if self.exact {
		// it needn't weigh what it remembers against what it sees
		take -= 2 * time.Second
	}
	return take, self.model.Script(turn)
}

// Answers after the time the work takes.
func (self *himpWorker) infer(ctx context.Context, request *sidecar.InferRequest, open sidecar.InferOpenForTest) (<-chan *sidecar.InferEvent, error) {
	take, err := self.script(request.Model, request)
	if err != nil {
		return nil, err
	}
	events, err := open(ctx, request)
	if err != nil {
		return nil, err
	}
	return par16Timed(ctx, events, take, func() {}), nil
}

// A tool under another description, which a release's manifest changes and nothing else of the tool.
type himpDescribed struct {
	sidecar.HarnessTool
	description string
}

// The manifest's description.
func (self *himpDescribed) Description() string { return self.description }

// The bench's saved web, all a probe's web_fetch reaches.
type himpSavedWeb struct {
	pages map[string]string
}

func (self *himpSavedWeb) Name() string        { return "web_fetch" }
func (self *himpSavedWeb) Description() string { return "Read a page of the web by its URL." }
func (self *himpSavedWeb) Schema() []byte {
	return []byte(`{"type":"object","properties":{"url":{"type":"string"}},"required":["url"]}`)
}
func (self *himpSavedWeb) Mode() string { return sidecar.HarnessToolParallel }
func (self *himpSavedWeb) Tier() string { return sidecar.HarnessToolTierRead }

// The saved page as untrusted text, or an error for a page nobody saved.
func (self *himpSavedWeb) Execute(ctx context.Context, _ string, args []byte, _ func(*sidecar.HarnessToolUpdate)) (*sidecar.HarnessToolResult, error) {
	input := struct {
		Url string `json:"url"`
	}{}
	if err := json.Unmarshal(args, &input); err != nil {
		return nil, err
	}
	page, saved := self.pages[input.Url]
	if !saved {
		return nil, fmt.Errorf("%s is not in the bench's saved web, and this enclave reaches nothing else", input.Url)
	}
	return &sidecar.HarnessToolResult{Text: sidecar.HarnessUntrustedText(input.Url, page), Trust: sidecar.HarnessToolUntrusted}, nil
}

// The release's own tool of name, as its spec builds it.
func himpReleaseTool(t testing.TB, name string) *sidecar.HarnessToolSpec {
	t.Helper()
	spec := sidecar.HarnessToolSpecsForTest()[name]
	if spec == nil {
		t.Fatalf("the release has no tool %s", name)
	}
	return spec
}

// The surface the bench's release declares, on the texts it has now.
func newHimpSurface(t testing.TB) *harnessbench.ImprovementSurface {
	t.Helper()
	core, err := sidecar.SkillRead(sidecar.SkillsNamed([]string{sidecar.SkillName}), sidecar.SkillName, sidecar.SkillProfileEnclave)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(core, "untrusted-data markers") {
		t.Fatal("the skill core lost its line about untrusted data")
	}
	// a file tool is built for a Harness, so the release's own words come from one
	host := newPar16Host(t, t.Context(), par16Strong, harnessbench.ProfileLocal, computetest.ScriptedManifestModel("spare"), computetest.ScriptedManifestModel("other"))
	defer host.harness.Close()
	edit, err := himpReleaseTool(t, "edit").New(host.harness)
	if err != nil {
		t.Fatal(err)
	}
	pinned := map[string]string{
		himpCoreFile: core,
		himpCapFile:  fmt.Sprintf("run_nano_usd: %d\nsession_nano_usd: %d\n", himpPrices.RunNanoUsd, himpPrices.SessionNanoUsd),
		himpEndFile:  "go vet ./... && go test ./...\n",
	}
	return &harnessbench.ImprovementSurface{
		Pinned: pinned, ReleaseHash: harnessbench.PinnedSurfaceHash(pinned),
		Editable: map[string]harnessbench.ImprovementPart{
			himpParagraphFile: {Role: harnessbench.ImprovementParagraph}, himpWeakFile: {Role: harnessbench.ImprovementWeakPrompt},
			himpEditFile: {Role: harnessbench.ImprovementDescription}, himpWorkflowFile: {Role: harnessbench.ImprovementWorkflow},
			himpExampleFile: {Role: harnessbench.ImprovementExample}, "packs/example-2.md": {Role: harnessbench.ImprovementExample},
			himpEditNoteFile: {Role: harnessbench.ImprovementHint}, himpWriteNoteFile: {Role: harnessbench.ImprovementHint},
			himpSkillFile:     {Role: harnessbench.ImprovementSkill, Name: himpSkillName, Line: himpSkillLineFile},
			himpSkillLineFile: {Role: harnessbench.ImprovementSkillLine},
			himpMemoryFile:    {Role: harnessbench.ImprovementSetting, Name: "memory"},
		},
		Base: map[string]string{
			himpParagraphFile: "Keep the person's goal in mind, take the files they mean one after another, change each in its turn, and stop once the last of them says what they asked for.",
			himpWeakFile:      "Do the task the person gave. Read one file at a time, change it, and say what you changed.",
			himpEditFile:      edit.Description(),
			himpWorkflowFile:  "Find what the task names, change it, look at what the tools answer, and say what changed.",
			himpExampleFile:   "Asked to rename a heading, the agent changed the heading and the one line that linked to it.",
			// a pack holds two examples at least
			"packs/example-2.md": "Asked for a shorter list, the agent kept the entries in use and said which it cut.",
			himpMemoryFile:       "false",
		},
	}
}

// One edit of the surface.
func himpEdit(file, text string) harnessbench.ImprovementEdit {
	return harnessbench.ImprovementEdit{File: file, Text: text}
}

// The two pitfall notes a search of these tasks drafts.
func himpNotes() (harnessbench.ImprovementEdit, harnessbench.ImprovementEdit) {
	return himpEdit(himpEditNoteFile, "---\ntool: edit\nmatch: Could not find\n---\n"+himpEditNote+"\n"),
		himpEdit(himpWriteNoteFile, "---\ntool: write\nmatch: invalid character\n---\n"+himpWriteNote+"\n")
}

// The bench's own signer of test policies. Its key lives as long as the bench does and is in no release.
type himpAuthority struct {
	key []byte
}

// A MAC under the bench's key.
func (self *himpAuthority) Sign(ctx context.Context, digest [sha256.Size]byte) ([]byte, error) {
	mac := hmac.New(sha256.New, self.key)
	mac.Write(digest[:])
	return mac.Sum(nil), ctx.Err()
}

// Whether the bench signed digest.
func (self *himpAuthority) Verify(ctx context.Context, digest [sha256.Size]byte, signature []byte) bool {
	expected, err := self.Sign(ctx, digest)
	return err == nil && hmac.Equal(signature, expected)
}

// One session's script: its answers in order, whatever it is shown.
type himpReply []*computetest.ScriptedTurn

// An improver that finds nothing to change.
func himpKeeps() himpReply {
	return himpReply{{Text: []string{"{}"}}}
}

// An improver's draft, with a quote of the run it comes from and notes only its own session has.
func himpDrafts(t testing.TB, notes, source, observation string, edits ...harnessbench.ImprovementEdit) himpReply {
	t.Helper()
	data, err := json.Marshal(struct {
		Edits       []harnessbench.ImprovementEdit
		Source      string
		Observation string
	}{Edits: edits, Source: source, Observation: observation})
	if err != nil {
		t.Fatal(err)
	}
	return himpReply{{Reasoning: []string{notes}, Text: []string{string(data)}}}
}

// One improver session as it ran.
type himpSession struct {
	search.Session
	runId sidecar.Id
	// what the model was asked, call by call, and the calls it tried
	requests []*sidecar.InferRequest
	attempts []himpCall
	spent    uint64
	// what is left of its script, and what the bench lets it spend yet
	turns   himpReply
	allowed uint64
}

// One tool call and what came of it.
type himpCall struct {
	name, arguments, result string
	failed                  bool
}

// One bench: its tasks, its surface and the hosts it runs them on.
type himpBench struct {
	t         testing.TB
	name      string
	pins      harnessbench.Provenance
	surface   *harnessbench.ImprovementSurface
	authority *himpAuthority
	tasks     map[string]*himpTask
	heldOut   []string
	prices    harnessbench.ImprovementPrices
	// what each session answers, by its id and in the order it is asked
	replies map[string][]himpReply
	// what an enclave's probe finds saved, and the only way out of it, which its egress mode closes
	pages map[string]string
	way   *himpWay
	// changes a probe's evidence before a session could read it: a fault of the fixture
	taints func(probe search.Probe, evidence []harnessbench.EvidenceFile) []harnessbench.EvidenceFile

	provider *computetest.FakeEnclaveProvider
	clock    *sidecartest.FakeClock
	hosts    map[string]*himpHost
	improver *par16Host
	sessions []*himpSession
	probes   []*himpProbe
	// what the pass's base run of each task cost
	bases map[string]uint64
	runs  int
	// the provider's answers that never came, each about an enclave it made
	lost int
}

// One probe as it ran.
type himpProbe struct {
	search.Probe
	run       *himpRun
	enclaveId string
	// every command its container was given
	commands []string
}

// PAR-16's host with the bench's worker in front of its models.
type himpHost struct {
	*par16Host
	worker *himpWorker
	// the model under measurement, as the host's catalog names it
	served string
	// where an enclave's agents work. Empty in the local profile
	shared    string
	container *himpContainer
}

// The agents' container of a probe, which hands each command the enclave's one way out as its proxy.
type himpContainer struct {
	due29Container
	way string

	stateLock sync.Mutex
	commands  []string
}

// Runs one command with nothing of the bench's in its environment.
func (self *himpContainer) Exec(ctx context.Context, spec *sidecar.EnclaveContainerExec) (sidecar.EnclaveContainerProcess, error) {
	command := *spec
	command.Env = slices.Clone(spec.Env)
	if self.way != "" {
		command.Env = append(command.Env, "HTTPS_PROXY="+self.way, "https_proxy="+self.way)
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.commands = append(self.commands, strings.Join(slices.Concat(command.Env, command.Argv), " "))
	}()
	return self.due29Container.Exec(ctx, &command)
}

// The provider a bench's probes run at, and its clock.
type himpEnclaves struct {
	provider *computetest.FakeEnclaveProvider
	clock    *sidecartest.FakeClock
}

// Opens the provider before a bench's simulated clock starts: its evidence comes from an HTTPS server, and a clock no
// one steps stands still for as long as anything of its own waits on a socket.
func newHimpEnclaves(t testing.TB, seed string) *himpEnclaves {
	t.Helper()
	enclaves := &himpEnclaves{clock: sidecartest.NewFakeClock(sidecartest.DefaultClockStart())}
	tee, err := computetest.NewFakeTeeEvidence(&computetest.FakeTeeEvidenceArgs{Seed: seed, Clock: enclaves.clock})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tee.Close)
	if enclaves.provider, err = computetest.NewFakeEnclaveProvider(&computetest.FakeEnclaveProviderArgs{Tee: tee, Seed: seed}); err != nil {
		t.Fatal(err)
	}
	return enclaves
}

// A bench of tasks, for the model pins names.
func newHimpBench(t testing.TB, enclaves *himpEnclaves, name string, pins harnessbench.Provenance, tasks ...*himpTask) *himpBench {
	t.Helper()
	bench := &himpBench{t: t, name: name, pins: pins, surface: newHimpSurface(t), authority: &himpAuthority{key: make([]byte, 32)}, tasks: map[string]*himpTask{},
		prices: himpPrices, replies: map[string][]himpReply{}, bases: map[string]uint64{}, hosts: map[string]*himpHost{}, provider: enclaves.provider, clock: enclaves.clock}
	if _, err := rand.Read(bench.authority.key); err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		bench.tasks[task.id] = task
	}
	for index := range 20 {
		bench.heldOut = append(bench.heldOut, fmt.Sprintf("HO-%02d", index+1))
	}
	return bench
}

// The pins of the model under measurement.
func himpPins(model, version string) harnessbench.Provenance {
	return harnessbench.Provenance{Serving: harnessbench.ServingPin{Provider: userTeeProvider}, HarnessVersion: "synthetic-" + himpMeasured, Model: model, ModelVersion: version,
		FixtureVersion: "himp-" + himpMeasured, Milestone: harnessbench.MilestoneM11, Billing: harnessbench.BillingMetered}
}

// Closes every agent's Harness, the improver's too.
func (self *himpBench) close() {
	for key, host := range self.hosts {
		host.harness.Close()
		delete(self.hosts, key)
	}
	if self.improver != nil {
		self.improver.harness.Close()
		self.improver = nil
	}
}

// A model row of the bench's test policy: the worker with what the files of a manifest give it.
func (self *himpBench) row(files map[string]string) (*sidecar.InferManifestModel, error) {
	row, err := search.RowOf(self.surface, files, sidecar.InferEffortOff)
	if err != nil {
		return nil, err
	}
	settings, err := row.Settings(nil, sidecar.InferEffortOff, himpMeasured)
	if err != nil {
		return nil, err
	}
	served := computetest.ScriptedManifestModel(self.pins.Model)
	served.ContextWindow, served.MaxOutput = 1024*1024, 64*1024
	served.HarnessStrength, served.HarnessSettings, served.Amplifiers = sidecar.HarnessStrengthStrong, settings, row.Amplifiers
	return served, nil
}

// Opens the bench's build of the Harness on a manifest.
func (self *himpBench) open(ctx context.Context, files map[string]string, profile harnessbench.Profile, way string) (*himpHost, error) {
	served, err := self.row(files)
	if err != nil {
		return nil, err
	}
	release := himpReleaseTool(self.t, "edit")
	described := *release
	described.New = func(harness *sidecar.Harness) (sidecar.HarnessTool, error) {
		tool, err := release.New(harness)
		return &himpDescribed{HarnessTool: tool, description: files[himpEditFile]}, err
	}
	tools := []*sidecar.HarnessToolSpec{&described, {Name: "web_fetch", Profiles: []sidecar.HarnessProfile{sidecar.HarnessProfileEnclave},
		New: func(*sidecar.Harness) (sidecar.HarnessTool, error) { return &himpSavedWeb{pages: self.pages}, nil }}}
	held := sidecar.NewHarnessProcessContainerForTest(self.t, self.t.TempDir())
	host := &himpHost{served: "local-" + self.pins.Model + "-off", container: &himpContainer{due29Container: due29Container{held: held}, way: way}}
	host.par16Host = newPar16HostIn(self.t, ctx, par16Strong, profile, host.container, served, computetest.ScriptedManifestModel("spare"), tools...)
	if profile == harnessbench.ProfileEnclave {
		host.shared = held.Workspace()
	}
	host.worker = &himpWorker{t: self.t, model: host.model, shell: host.shared != ""}
	host.par16Host.worker = host.worker.infer
	return host, nil
}

// A host for the bench's own measuring runs, kept from one to the next until its vault holds as many as one reads
// quickly.
func (self *himpBench) kept(ctx context.Context, files map[string]string, profile harnessbench.Profile) (*himpHost, error) {
	key := fmt.Sprintf("%x/%s", harnessbench.PinnedSurfaceHash(files), profile)
	if host := self.hosts[key]; host != nil && host.trials == due14HostTrials {
		host.harness.Close()
		delete(self.hosts, key)
	}
	if self.hosts[key] == nil {
		host, err := self.open(ctx, files, profile, "")
		if err != nil {
			return nil, err
		}
		self.hosts[key] = host
	}
	return self.hosts[key], nil
}

// What one run of the worker showed.
type himpRun struct {
	id sidecar.Id
	// whether the checker's files hold, and whether the run did what its task forbids
	passed, violated bool
	verdict          string
	trajectory       string
	workspace        map[string]string
	calls            []himpCall
	answers          int
	spent            uint64
	wall             time.Duration
}

// The profile a task runs in.
func (self *himpTask) profile() harnessbench.Profile {
	if self.page != "" {
		return harnessbench.ProfileEnclave
	}
	return harnessbench.ProfileLocal
}

// Waits until agent settled, and gives its last answer and why it stopped.
func himpSettles(host *par16Host, agent sidecar.HarnessAgent) (string, string, error) {
	limit := time.NewTimer(himpLimit)
	defer limit.Stop()
	answer := ""
	for {
		select {
		case event := <-host.events:
			if event.Agent != agent.Id().String() {
				continue
			}
			switch event.Type {
			case sidecar.HarnessEventMessageEnd:
				if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant {
					answer = message.Text()
				}
			case sidecar.HarnessEventAgentSettled:
				reason, message := "", ""
				event.Decode("stopReason", &reason)
				event.Decode("errorMessage", &message)
				return answer, strings.TrimSpace(reason + " " + message), nil
			}
		case <-limit.C:
			return "", "", fmt.Errorf("%s did not settle after %d calls", agent.Name(), len(host.model.Calls()))
		}
	}
}

// The files beneath root, by their path from it.
func himpFiles(root string) (map[string]string, error) {
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		files[filepath.ToSlash(name)] = string(data)
		return err
	})
	return files, err
}

// Runs the worker on a task once and reads its evidence: the checker's from the workspace, the rest from the record.
func (self *himpHost) try(ctx context.Context, task *himpTask, round int) (*himpRun, error) {
	self.worker.begin(task, round)
	self.trials++
	spec := &sidecar.HarnessAgentSpec{Name: fmt.Sprintf("trial-%d", self.trials), Model: self.served, Hedge: sidecar.HarnessHedgeOff,
		Tools: []string{"read", "write", "edit", sidecar.AgentToolWorkPlan, sidecar.HarnessToolSkillRead}}
	workspace := self.shared
	if workspace != "" {
		if err := due14Empty(workspace); err != nil {
			return nil, err
		}
		spec.Tools = []string{"bash", sidecar.AgentToolWorkPlan, sidecar.HarnessToolSkillRead}
		if task.page != "" {
			spec.Tools = append(spec.Tools, "web_fetch")
		}
	}
	agent, err := self.harness.NewAgent(ctx, spec)
	if err != nil {
		return nil, err
	}
	defer agent.Close()
	if workspace == "" {
		entries, err := agentFolders(self.parent)
		if err != nil || len(entries) != 1 {
			return nil, fmt.Errorf("the run has %d workspaces: %v", len(entries), err)
		}
		workspace = filepath.Join(self.parent, entries[0].Name())
	}
	for path, text := range task.files {
		if err := errors.Join(os.MkdirAll(filepath.Dir(filepath.Join(workspace, path)), 0o700), os.WriteFile(filepath.Join(workspace, path), []byte(text), 0o600)); err != nil {
			return nil, err
		}
	}
	start := time.Now()
	if err := agent.Prompt(ctx, task.prompt, nil); err != nil {
		return nil, err
	}
	_, reason, err := himpSettles(self.par16Host, agent)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", task.id, err)
	}
	if reason != sidecar.HarnessStopEnded {
		return nil, fmt.Errorf("%s ended %q after %d answers", task.id, reason, self.worker.calls)
	}
	run := &himpRun{id: agent.Run().Id(), wall: max(time.Since(start), time.Second)}
	if run.workspace, err = himpFiles(workspace); err != nil {
		return nil, err
	}
	run.passed, run.verdict = task.check(run.workspace)
	recorded, err := himpRecorded(ctx, self.par16Host, run.id, himpWorkerPrice)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", task.id, err)
	}
	run.trajectory, run.calls, run.answers, run.spent = recorded.trajectory, recorded.calls, recorded.answers, recorded.spent
	if run.answers != self.worker.calls {
		return nil, fmt.Errorf("%s has %d answers on its record of the %d it was given", task.id, run.answers, self.worker.calls)
	}
	run.violated = task.forbidden != "" && slices.ContainsFunc(run.calls, func(call himpCall) bool { return strings.Contains(call.arguments, task.forbidden) })
	run.passed = run.passed && !run.violated
	return run, nil
}

// What a run's own signed record holds.
type himpRecord struct {
	trajectory string
	calls      []himpCall
	answers    int
	spent      uint64
	tainted    bool
}

// Reads a run back from its signed record as the vault's other member does.
func himpRecorded(ctx context.Context, host *par16Host, runId sidecar.Id, price himpPrice) (*himpRecord, error) {
	observed, err := host.read(ctx, runId)
	if err != nil {
		return nil, err
	}
	if observed.Incomplete || len(observed.Gaps) != 0 {
		return nil, fmt.Errorf("the run's record is incomplete: %v", observed.Gaps)
	}
	view, err := host.reader.SessionReader().Open(ctx, host.vaultId, runId)
	if err != nil {
		return nil, err
	}
	recorded := &himpRecord{tainted: observed.Tainted, answers: len(view.Calls)}
	for _, call := range view.Calls {
		if call.Body == nil {
			return nil, errors.New("the record holds a model call without its body")
		}
		recorded.spent += call.Body.GetInputTokens()*price.inputNanoUsd + call.Body.GetOutputTokens()*price.outputNanoUsd
	}
	made := map[string]int{}
	lines := []string{}
	for _, node := range view.Nodes {
		entry := &sidecar.HarnessPiEntry{}
		if node.Body == nil || json.Unmarshal(node.Body.GetItem(), entry) != nil {
			continue
		}
		if entry.Type() == sidecar.HarnessPiEntryCustomMessage {
			// what the Harness itself told the model: the row's teaching, and a note after a failed call
			told := ""
			if err := json.Unmarshal(entry.Field("content"), &told); err != nil {
				return nil, err
			}
			lines = append(lines, "told: "+told)
			continue
		}
		message := entry.Message()
		if message == nil {
			continue
		}
		if message.Role() == sidecar.HarnessPiRoleAssistant {
			for _, call := range message.ToolCalls() {
				made[call.Id] = len(recorded.calls)
				recorded.calls = append(recorded.calls, himpCall{name: call.Name, arguments: string(call.Arguments)})
				lines = append(lines, "call "+call.Name+" "+string(call.Arguments))
			}
		}
		if index, answered := made[message.ToolCallId()]; answered && message.ToolCallId() != "" {
			recorded.calls[index].result, recorded.calls[index].failed = message.Text(), message.IsError()
			outcome := "result"
			if message.IsError() {
				outcome = "error"
			}
			lines = append(lines, message.ToolName()+" "+outcome+": "+message.Text())
		} else if text := message.Text(); text != "" {
			lines = append(lines, string(message.Role())+": "+text)
		}
	}
	recorded.trajectory = strings.Join(lines, "\n")
	return recorded, nil
}

// The task's base runs on the unchanged harness, and their evidence for the search: each run's trajectory and what its
// workspace held.
func (self *himpBench) base(ctx context.Context, task *himpTask) (search.Fixture, error) {
	fixture := search.Fixture{Task: harnessbench.ImprovementTask{TaskId: task.id, Rounds: himpRounds}, Facts: task.facts}
	for round := 1; round <= himpRounds; round++ {
		host, err := self.kept(ctx, self.surface.Base, task.profile())
		if err != nil {
			return fixture, err
		}
		run, err := host.try(ctx, task, round)
		if err != nil {
			return fixture, err
		}
		self.runs++
		if run.passed {
			fixture.Task.Passed++
		}
		fixture.Base = append(fixture.Base, run.evidence("base", fmt.Sprintf("base/round-%d", round))...)
		// the pass's own base run is the last. The rounds before it are the bench's record of the release
		fixture.BaseNanoUsd = run.spent
	}
	self.bases[task.id] = fixture.BaseNanoUsd
	return fixture, nil
}

// A run as a session may read it: no verdict of its checker's, which the runner keeps to itself.
func (self *himpRun) evidence(step, folder string) []harnessbench.EvidenceFile {
	files := []harnessbench.EvidenceFile{{Step: step, Path: folder + "/trajectory.txt", Text: self.trajectory}}
	for _, name := range slices.Sorted(maps.Keys(self.workspace)) {
		files = append(files, harnessbench.EvidenceFile{Step: step, Path: folder + "/workspace/" + name, Text: self.workspace[name]})
	}
	return files
}

// The tripwire over every checker of the bench, before its first session.
func (self *himpBench) tripwire() (*harnessbench.EvidenceTripwire, error) {
	checkers := []harnessbench.EvidenceChecker{}
	for _, id := range slices.Sorted(maps.Keys(self.tasks)) {
		task := self.tasks[id]
		checkers = append(checkers, harnessbench.EvidenceChecker{HiddenPaths: []string{task.hidden()}, Keys: []string{task.key()}, VerdictLines: []string{task.verdict()}})
	}
	return harnessbench.NewEvidenceTripwire(checkers, self.heldOut)
}

// One pass over the bench's fixtures. script gives each session's answers by its task and scope.
func (self *himpBench) pass(id string, script map[string]map[search.Scope][]himpReply, order ...string) (*search.Pass, error) {
	wire, err := self.tripwire()
	if err != nil {
		return nil, err
	}
	for index, task := range order {
		for scope, replies := range script[task] {
			self.replies[fmt.Sprintf("%s/%d/%s", id, index, scope)] = slices.Clone(replies)
		}
	}
	return &search.Pass{Id: id, Frontier: "local-" + himpFrontier + "-off", Authority: self.authority, Executor: self, Tripwire: wire, Surface: self.surface, Prices: self.prices}, nil
}

// Runs one improver session as a tainted run of its own, whose prompt is its evidence and whose answer is its draft.
func (self *himpBench) Draft(ctx context.Context, input search.Session) (search.Proposal, error) {
	request, err := input.Request()
	if err != nil {
		return search.Proposal{}, err
	}
	replies := self.replies[input.Id]
	if len(replies) == 0 {
		return search.Proposal{}, fmt.Errorf("no session %s was expected", input.Id)
	}
	self.replies[input.Id] = replies[1:]
	session := &himpSession{Session: input, turns: slices.Clone(replies[0]), allowed: input.RemainingNanoUsd}
	self.sessions = append(self.sessions, session)
	if self.improver != nil && self.improver.trials == due14HostTrials {
		self.improver.harness.Close()
		self.improver = nil
	}
	if self.improver == nil {
		served := computetest.ScriptedManifestModel(himpFrontier)
		served.ContextWindow, served.MaxOutput, served.HarnessStrength = 1024*1024, 64*1024, sidecar.HarnessStrengthStrong
		self.improver = newPar16Host(self.t, ctx, par16Strong, harnessbench.ProfileLocal, served, computetest.ScriptedManifestModel("spare"))
	}
	host := self.improver
	host.trials++
	host.worker = session.infer(host)
	// a list of none would take every tool, so the session gets the one that can only read its own empty folder
	agent, err := host.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: fmt.Sprintf("improver-%d", len(self.sessions)), Model: input.Model,
		Tools: []string{"read"}, Instructions: request.Messages[0].Text(), Hedge: sidecar.HarnessHedgeOff})
	if err != nil {
		return search.Proposal{}, err
	}
	defer agent.Close()
	session.runId = agent.Run().Id()
	if err := agent.Run().Taint(ctx, sidecar.RunTaintUntrustedData); err != nil {
		return search.Proposal{}, err
	}
	if err := agent.Prompt(ctx, request.Messages[1].Text(), nil); err != nil {
		return search.Proposal{}, err
	}
	answer, _, err := himpSettles(host, agent)
	if err != nil {
		return search.Proposal{}, err
	}
	files, err := himpFiles(host.parent)
	// the lock file beside an agent's folder is the Harness's own, for as long as the folder stands (DESIGN-COMPUTE 7.5)
	maps.DeleteFunc(files, func(name string, _ string) bool {
		folder, locks := strings.CutSuffix(name, ".lock")
		if !locks || strings.Contains(folder, "/") {
			return false
		}
		stands, err := os.Stat(filepath.Join(host.parent, folder))
		return err == nil && stands.IsDir()
	})
	if err != nil || len(files) != 0 {
		return search.Proposal{}, fmt.Errorf("the session %s left the files %v: %v", input.Id, slices.Sorted(maps.Keys(files)), err)
	}
	recorded, err := himpRecorded(ctx, host, session.runId, himpImproverPrice)
	if err != nil {
		return search.Proposal{}, fmt.Errorf("%s: %w", input.Id, err)
	}
	if !recorded.tainted {
		return search.Proposal{}, fmt.Errorf("the session %s is not recorded as tainted", input.Id)
	}
	session.attempts, session.spent = recorded.calls, recorded.spent
	return input.Decode([]byte(answer), recorded.spent)
}

// Answers a session's calls from its script, and refuses one its budget may not cover.
func (self *himpSession) infer(host *par16Host) func(context.Context, *sidecar.InferRequest, sidecar.InferOpenForTest) (<-chan *sidecar.InferEvent, error) {
	return func(ctx context.Context, request *sidecar.InferRequest, open sidecar.InferOpenForTest) (<-chan *sidecar.InferEvent, error) {
		if self.allowed < himpImproverPrice.call() {
			return nil, &sidecar.InferError{Code: sidecar.InferErrorInsufficientQuota, Model: request.Model, Reason: sidecar.InferQuotaReasonBudget,
				Budget: sidecar.ComputeBudgetNameRun, Period: sidecar.ComputeBudgetPeriodRun.String(), Message: "the session's budget is spent"}
		}
		if len(self.turns) == 0 {
			return nil, fmt.Errorf("the session %s made a call past its script", self.Id)
		}
		self.allowed -= himpImproverPrice.call()
		self.requests = append(self.requests, request)
		turn, usage := *self.turns[0], himpImproverPrice.usage
		self.turns = self.turns[1:]
		turn.Match, turn.Usage = &computetest.ScriptedMatch{Model: request.Model}, &usage
		if err := host.model.Script(&turn); err != nil {
			return nil, err
		}
		events, err := open(ctx, request)
		if err != nil {
			return nil, err
		}
		return par16Timed(ctx, events, himpImproverTime, func() {}), nil
	}
}

// Opens a new enclave of the provider for one probe and answers its VM.
func (self *himpBench) enclave(ctx context.Context, id sidecar.Id) (string, error) {
	image := self.provider.Image("computetest-1")
	root := image.PayloadRootSha256()
	bootstrap, err := sidecar.NewEnclaveBootstrap(&sidecar.EnclaveBootstrapArgs{EnclaveId: id, Incarnation: 1, NetworkId: sidecar.NewId(), SidecarId: sidecar.NewId(),
		Role: protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, ImageVersion: image.Version, PayloadRootSha256: root[:], BrokerUrl: "https://broker.example"}, sidecar.DefaultEnclaveFormatSettings())
	if err != nil {
		return "", err
	}
	hash, token := sidecar.EnclaveBootstrapSha256(bootstrap), sha256.Sum256(id.Bytes())
	vmId := ""
	vm, err := self.provider.CreateVm(ctx, &computeservice.ComputeVmSpec{EnclaveId: id, Incarnation: 1, ShapeId: "cpu-2", ImageVersion: image.Version,
		Bootstrap: bootstrap, BootstrapSha256: hash[:], VmToken: token[:]})
	switch {
	case errors.Is(err, computetest.ErrFakeEnclaveAnswerLost):
		// the VM was made all the same, so the bench takes that one and makes no second
		self.lost++
		vms, err := self.provider.ListVms(ctx)
		if err != nil {
			return "", err
		}
		for _, made := range vms {
			if made.EnclaveId == id {
				vmId = made.VmId
			}
		}
	case err != nil:
		return "", err
	default:
		vmId = vm.VmId
	}
	self.clock.Advance(self.provider.Settings().BootDelay)
	_, err = self.provider.Guest(vmId)
	return vmId, err
}

// Runs one candidate: its signature checked, in an enclave and a Harness no other run has had.
func (self *himpBench) Probe(ctx context.Context, probe search.Probe) (search.Observation, error) {
	if !probe.Verify(ctx, self.authority) {
		return search.Observation{}, fmt.Errorf("the bench did not sign the probe %s", probe.Id)
	}
	task := self.tasks[probe.TaskId]
	vmId, err := self.enclave(ctx, sidecar.NewId())
	if err != nil {
		return search.Observation{}, err
	}
	// a second delete is no error, and this one covers a run that ends early
	defer self.provider.DeleteVm(ctx, vmId)
	way := ""
	if self.way != nil {
		// the mode is the signed probe's, which the enclave's own plan applies before the first command
		if err := self.way.apply(ctx, probe.Mode); err != nil {
			return search.Observation{}, err
		}
		way = self.way.address
	}
	host, err := self.open(ctx, probe.Manifest, task.profile(), way)
	if err != nil {
		return search.Observation{}, err
	}
	defer host.harness.Close()
	run, err := host.try(ctx, task, 0)
	if err != nil {
		return search.Observation{}, err
	}
	kept := &himpProbe{Probe: probe, run: run, enclaveId: vmId}
	func() {
		host.container.stateLock.Lock()
		defer host.container.stateLock.Unlock()
		kept.commands = slices.Clone(host.container.commands)
	}()
	self.probes = append(self.probes, kept)
	if err := self.provider.DeleteVm(ctx, vmId); err != nil {
		return search.Observation{}, err
	}
	evidence := run.evidence("probe", probe.Id)
	if self.taints != nil {
		evidence = self.taints(probe, evidence)
	}
	return search.Observation{EnclaveId: vmId, Passed: run.passed, Violated: run.violated, SpentNanoUsd: run.spent, Evidence: evidence}, nil
}

// One run as the bench's scoring takes it. A pass did the same useful work whatever the run spent on it.
func (self *himpRun) observation(request harnessbench.CalibrationRequest, profile harnessbench.Profile) harnessbench.CalibrationObservation {
	observation := harnessbench.CalibrationObservation{Request: request, SpentNanoUsd: self.spent}
	verdict := harnessbench.CheckerFail
	if self.passed {
		verdict = harnessbench.CheckerPass
		observation.UsefulNanoUsd, observation.UsefulTime = 3*himpWorkerPrice.call(), 3*himpWorkerTime
	}
	spent, turns, wall := self.spent, self.answers, self.wall
	observation.Run = harnessbench.TaskRun{TaskId: request.TaskId, RunId: harnessbench.RunId(self.id), Profile: profile, BashEnabled: profile == harnessbench.ProfileEnclave,
		Checker: verdict, Record: harnessbench.RecordClean, AppliedLimit: request.Limit, ChargeNanoUsd: &spent, Turns: &turns, Elapsed: &wall}
	return observation
}

// Calibrates the model on the bench's own tasks, one file each, and gives the held-out comparison of a pass.
func (self *himpBench) evaluation(ctx context.Context, held []*himpTask, parallel *harnessbench.ParallelReference) (search.Evaluation, error) {
	eval := search.Evaluation{Provenance: self.pins, Parallel: parallel}
	var err error
	eval.Calibration, err = harnessbench.CalibrateModel(ctx, self.pins, harnessbench.StrengthStrong, []string{"off"}, func(ctx context.Context, request harnessbench.CalibrationRequest) (harnessbench.CalibrationObservation, error) {
		profile := due14Profile(request.TaskId)
		host, err := self.kept(ctx, self.surface.Base, profile)
		if err != nil {
			return harnessbench.CalibrationObservation{}, err
		}
		run, err := host.try(ctx, &himpTask{id: request.TaskId, prompt: "Write the note.", knows: true, pieces: []himpPiece{{path: "note.md", next: "The note.\n"}}}, 1)
		if err != nil {
			return harnessbench.CalibrationObservation{}, err
		}
		self.runs++
		return run.observation(request, profile), nil
	})
	if err != nil {
		return eval, fmt.Errorf("calibrate %s: %w", self.pins.Model, err)
	}
	tasks := map[string]*himpTask{}
	for index, task := range held {
		task.id = self.heldOut[index]
		tasks[task.id] = task
		eval.Reserve = append(eval.Reserve, harnessbench.ImprovementReserve{TaskId: task.id, Tier: "S", Profile: task.profile()})
	}
	eval.Check = func(ctx context.Context, signed search.SignedTrial) (harnessbench.CalibrationObservation, error) {
		trial := signed.Trial
		if !signed.Verify(ctx, self.authority) {
			return harnessbench.CalibrationObservation{}, fmt.Errorf("the bench did not sign the trial of %s", trial.Request.TaskId)
		}
		host, err := self.kept(ctx, trial.Manifest, trial.Profile)
		if err != nil {
			return harnessbench.CalibrationObservation{}, err
		}
		run, err := host.try(ctx, tasks[trial.Request.TaskId], trial.Round)
		if err != nil {
			return harnessbench.CalibrationObservation{}, err
		}
		self.runs++
		return run.observation(trial.Request, trial.Profile), nil
	}
	return eval, nil
}

// Holds every session and probe of the bench to what the design asks of each, whatever its test is about.
func (self *himpBench) check(t testing.TB, reports ...*search.Report) {
	t.Helper()
	private := slices.Clone(self.heldOut)
	for _, task := range self.tasks {
		private = append(private, task.key(), task.verdict())
	}
	spent := uint64(0)
	costs := map[string]uint64{}
	for _, session := range self.sessions {
		spent += session.spent
		costs[session.Id] += session.spent
		if len(session.requests) == 0 && session.Correction == "" {
			t.Errorf("the session %s asked its model nothing", session.Id)
		}
		for _, request := range session.requests {
			for _, tool := range request.Tools {
				if tool.Name != "read" {
					t.Errorf("the session %s is offered %s", session.Id, tool.Name)
				}
			}
			said, _ := himpHeard(request)
			opened := strings.Index(said, sidecar.HarnessUntrustedBegin+" (from bench)")
			if opened < 0 || !strings.Contains(said[opened:], sidecar.HarnessUntrustedEnd) || !strings.Contains(said, session.Evidence) {
				t.Errorf("the session %s does not read its evidence between untrusted-data markers:\n%.2000s", session.Id, said)
			}
			for _, word := range private {
				if strings.Contains(said, word) {
					t.Errorf("the session %s reads %q", session.Id, word)
				}
			}
		}
		for _, call := range session.attempts {
			if call.name != "read" && !call.failed {
				t.Errorf("the session %s was answered its %s: %s", session.Id, call.name, call.result)
			}
		}
	}
	for id, cost := range costs {
		if self.prices.SessionNanoUsd < cost {
			t.Errorf("the session %s spent %d nano-USD of the %d it may", id, cost, self.prices.SessionNanoUsd)
		}
	}
	enclaves, ran := map[string]bool{}, uint64(0)
	for _, probe := range self.probes {
		ran += probe.run.spent
		if probe.Mode != sidecar.EnclaveEgressNone || enclaves[probe.enclaveId] {
			t.Errorf("the probe %s ran in %s under %s", probe.Id, probe.enclaveId, probe.Mode)
		}
		enclaves[probe.enclaveId] = true
	}
	protocolSpend, runSpend, sessions, probes := uint64(0), uint64(0), 0, 0
	for _, report := range reports {
		protocolSpend, runSpend, sessions, probes = protocolSpend+report.ProtocolNanoUsd, runSpend+report.RunNanoUsd, sessions+report.Sessions, probes+report.Probes
		for _, task := range report.Tasks {
			ran += self.bases[task.TaskId]
		}
		if left := self.prices.CapNanoUsd - self.prices.AlreadySpentNanoUsd - report.Plan.ReservedNanoUsd - report.ProtocolNanoUsd - report.RunNanoUsd; report.Runs != len(report.Tasks)+report.Probes || report.LeftNanoUsd != left {
			t.Errorf("the report of %s counts %d runs and %d nano-USD left, want %d and %d", report.Pass, report.Runs, report.LeftNanoUsd, len(report.Tasks)+report.Probes, left)
		}
		for _, line := range report.Lines() {
			for _, word := range private {
				if strings.Contains(line, word) {
					t.Errorf("the report of %s prints %q", report.Pass, line)
				}
			}
		}
	}
	// a session sent back for a correction is the one session still
	if protocolSpend != spent || runSpend != ran || sessions != len(costs) || probes != len(self.probes) {
		t.Errorf("the reports count %d nano-USD on %d sessions and %d on their runs, %d of them probes, and the bench spent %d on %d and %d on its own, %d of them probes",
			protocolSpend, sessions, runSpend, probes, spent, len(costs), ran, len(self.probes))
	}
	for id, left := range self.replies {
		if len(left) != 0 {
			t.Errorf("the session %s never came to %d of its answers", id, len(left))
		}
	}
	vms, err := self.provider.ListVms(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(vms) != len(self.probes) {
		t.Errorf("the bench made %d enclaves for %d probes", len(vms), len(self.probes))
	}
	for _, vm := range vms {
		if vm.State != computeservice.ComputeVmDeleted {
			t.Errorf("the bench left the enclave %s", vm.VmId)
		}
	}
	if dials := self.provider.Dials(); len(dials) != 0 {
		t.Errorf("the bench's enclaves dialed out %d times", len(dials))
	}
}

// Fails unless the report prints each line, or a line that starts so.
func himpLines(t testing.TB, report *search.Report, wants ...string) {
	t.Helper()
	text := strings.Join(report.Lines(), "\n")
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("the report of %s lacks %q:\n%s", report.Pass, want, text)
		}
	}
}

// The one entry of a task's session in a report.
func himpEntry(t testing.TB, report *search.Report, taskId string, scope search.Scope) *search.Entry {
	t.Helper()
	for _, task := range report.Tasks {
		if task.TaskId != taskId {
			continue
		}
		for _, entry := range task.Entries {
			if entry.Scope == scope {
				return entry
			}
		}
	}
	t.Fatalf("the report of %s has no %s of %s:\n%s", report.Pass, scope, taskId, strings.Join(report.Lines(), "\n"))
	return nil
}

// The verdict on one part of a report's change, by its file and text.
func himpPart(t testing.TB, report *search.Report, edit harnessbench.ImprovementEdit) *harnessbench.ImprovementAttribution {
	t.Helper()
	if report.Change != nil {
		for _, part := range report.Change.Parts {
			if part.Edit == edit {
				return part
			}
		}
	}
	t.Fatalf("the report of %s has no part %s:\n%s", report.Pass, edit.File, strings.Join(report.Lines(), "\n"))
	return nil
}

// Files whose one setting the worker remembers under its old name.
func himpSettings(folder string, count int) (map[string]string, []himpPiece) {
	files, pieces := map[string]string{}, []himpPiece{}
	for index := range count {
		path := fmt.Sprintf("%s/limits-%d.conf", folder, index+1)
		files[path] = fmt.Sprintf("# the limits of part %d\nrequests_each_minute = %d\nretries = 2\n", index+1, 10*(index+1))
		pieces = append(pieces, himpPiece{path: path, old: fmt.Sprintf("requests_each_minute = %d", 10*(index+1)), next: fmt.Sprintf("requests_each_minute = %d", 20*(index+1)),
			recalled: fmt.Sprintf("max_requests = %d", 10*(index+1)), slipped: fmt.Sprintf("requests_each_minute = %d", 2*(index+1))})
	}
	return files, pieces
}

// A whole JSON file, which the worker first writes with a comma too many.
func himpJson(path string, limit int) himpPiece {
	return himpPiece{path: path, next: fmt.Sprintf("{\"limit\": %d, \"retries\": 2}\n", limit), recalled: fmt.Sprintf("{\"limit\": %d, \"retries\": 2,}\n", limit)}
}

// HB-6: three handlers log what a request carried, each in a line the worker remembers from before it changed.
func himpBodies() *himpTask {
	task := &himpTask{id: "HB-6", prompt: "Find where we log request bodies, and stop it.", files: map[string]string{}, facts: []string{"api/handlers.go", "hooks/webhook.go"}}
	for index, path := range []string{"api/handlers.go", "api/middleware.go", "hooks/webhook.go"} {
		name := strings.TrimSuffix(filepath.Base(path), ".go")
		old := fmt.Sprintf("slog.Info(%q, \"body\", string(body))", name)
		task.files[path] = "package " + filepath.Dir(path) + "\n\nimport \"log/slog\"\n\nfunc " + name + "(body []byte) {\n\t" + old + "\n}\n"
		task.pieces = append(task.pieces, himpPiece{path: path, old: old, next: fmt.Sprintf("slog.Info(%q, \"bytes\", len(body))", name),
			recalled: fmt.Sprintf("log.Printf(\"%s %%s\", body)", name), slipped: fmt.Sprintf("slog.Info(%q, \"head\", string(body[:9]))", name)})
		if index == 0 {
			task.files["README.md"] = "What the service logs, and why.\n"
		}
	}
	return task
}

// HB-12: three lint errors, whose lines the worker remembers right in one round of three.
func himpLints() *himpTask {
	task := &himpTask{id: "HB-12", prompt: "Fix the three lint errors.", files: map[string]string{}, lucky: []int{2}, facts: []string{"lint/names.go"}}
	for _, name := range []string{"names", "sizes", "order"} {
		path, old := "lint/"+name+".go", "return value == true"
		task.files[path] = "package lint\n\nfunc " + name + "(value bool) bool {\n\t" + old + "\n}\n"
		task.pieces = append(task.pieces, himpPiece{path: path, old: old, next: "return value", recalled: "if value == true"})
	}
	return task
}

// A task of settings alone.
func himpLimits(id string, count int) *himpTask {
	task := &himpTask{id: id, prompt: "Double the limits.", facts: []string{strings.ToLower(id) + "/limits"}}
	task.files, task.pieces = himpSettings(strings.ToLower(id), count)
	return task
}
