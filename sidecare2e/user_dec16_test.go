//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-16 (QD-1785, as §42.6 and CO-96 changed it): a run's strength is fixed when it starts, and its own record says
// which it is. A model's new measurement is for the runs that start after it. The records of earlier releases, whose
// runs did change strength, still reopen in the harness they name. Each run goes on in its own folder, with the files it
// had when the laptop stopped (§7.5, §24.7).
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The case's second model, the older entry it writes, its checkpoints and its effect.
const (
	// A second model of the seller's, strong until the last policy says it is weak.
	userDec16Steady = "steady-model"
	// The entry an earlier release wrote before it changed a run's strength (§7.4).
	userDec16TransitionType = "ur-harness-mode-transition"

	userDec16BeforeStop = "before the laptop stops"
	userDec16AfterStart = "after the laptop's runs reopened"
	userDec16Effect     = "a question in a run's record"
	// The file each run's folder holds as the laptop stops.
	userDec16File = "chairs.txt"
)

// The members a model_change has of the run's strength, by the release that wrote it. A current one names it in
// harnessStrength, an earlier one in harnessMode, and one before that not at all.
var userDec16StrengthMembers = []string{"harnessStrength", "harnessSource", "harnessMeasuredOn", "harnessSettings"}

// What a model_change entry says.
type userDec16Change struct {
	ModelId           string `json:"modelId"`
	PreviousModelId   string `json:"previousModelId"`
	ChangedBy         string `json:"changedBy"`
	HarnessStrength   string `json:"harnessStrength"`
	HarnessSource     string `json:"harnessSource"`
	HarnessMeasuredOn string `json:"harnessMeasuredOn"`
	HarnessMode       string `json:"harnessMode"`
}

// One model call of a run, rebuilt from its signed record.
type userDec16Call struct {
	Renderer string
	Request  string
	Model    string
}

// One run of Dana's.
type userDec16Run struct {
	name     string
	model    string
	strength sidecar.HarnessStrength
	agent    sidecar.HarnessAgent
	agentId  sidecar.Id
	runId    sidecar.Id
	// its private folder on the laptop
	folder string
	// what the model last read, and what it answered
	last      *sidecar.InferRequest
	answer    string
	callCount int
	// the ids of the entries an earlier release's form of the run holds, its model_change first and its end last
	older []string
	// the ids of a change in strength's entries, its transition first
	change []string
	// the run as the phone read it before the laptop stopped
	kept  []*userBot7Entry
	calls []*userDec16Call
}

// Dana's world, and the runs she opened in it.
type userDec16 struct {
	*userBot7Dana
	runs []*userDec16Run
}

// Dana's runs keep the harness they started in, through a new measurement and through her laptop's restart.
func TestE2eUserDec16(t *testing.T) {
	schedule := readUserBotSchedule(t, "DEC-16", []string{"default"}, []string{userDec16BeforeStop, userDec16AfterStart})
	t.Cleanup(func() { schedule.report(t) })
	closing := newCaseClose(t, "DEC-16", nil)
	closing.leaveOut("the case compares the seller's own usage, Dana's balance and ur compute spend to the nano-USD (checkUserBot7Money)", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads each run's signed session on the phone: every model_change, the path its next question took, and each call's request rebuilt (checkRecord)", sidecartest.CaseCheckRecord)
	seller := userBot7TeeSettings(nil)
	seller.More = []string{userDec16Steady}
	seller.Direct.policy = func(policy *sidecar.ComputePolicy) {
		for _, row := range policy.Provider(userTeeProvider).Models {
			row.HarnessStrength, row.Measured, row.MeasuredOn = sidecar.HarnessStrengthWeak, true, userBot7Day
			if row.Model == userDec16Steady {
				row.HarnessStrength = sidecar.HarnessStrengthStrong
			}
		}
	}
	// a run's folder stands in the laptop's own state, so it is there after the restart only with a store on the disk
	runUserBot7(t, &userBot7Args{name: "dana-steady-runs", closing: closing, tee: seller, stores: t.TempDir()}, func(ctx context.Context, t testing.TB, dana *userBot7Dana) {
		self := &userDec16{userBot7Dana: dana}
		// Dana's phone may make her vault before the case does. The first one made is hers, and her laptop names it.
		vaultId, err := dana.desk.record.SessionReader().VaultId()
		if err != nil {
			t.Fatal(err)
		}
		dana.vaultId = vaultId
		opening, err := dana.client(dana.network.Owner()).Balance(ctx)
		if err != nil {
			t.Fatal(err)
		}
		model, steady := teeWorldModel, userTeeProvider+"-"+userDec16Steady+"-off"
		listed := map[string]*userBot7Listed{
			model:  {strength: sidecar.HarnessStrengthWeak, measuredOn: userBot7Day},
			steady: {strength: sidecar.HarnessStrengthStrong, measuredOn: userBot7Day},
		}
		checkUserBot7Catalog(ctx, t, dana, listed)

		// 1. A run's first model_change names the harness it started in, and so does each one after it: a run keeps its
		// harness on another model.
		weekly := self.open(ctx, t, "dana-weekly", model, sidecar.HarnessStrengthWeak)
		for _, next := range []string{steady, model} {
			if err := dana.desk.view.SetModel(weekly.agentId.String(), next); err != nil {
				t.Fatalf("take %s in the app: %v", next, err)
			}
			weekly.model = next
			self.ask(ctx, t, weekly, "How many chairs are there on "+next+"?", userDec16Continues(weekly, checkUserBot8Weak))
		}
		first := self.open(ctx, t, "dana-first-release", steady, sidecar.HarnessStrengthStrong)
		stopped := self.open(ctx, t, "dana-stopped", model, sidecar.HarnessStrengthWeak)
		moved := self.open(ctx, t, "dana-moved", model, sidecar.HarnessStrengthWeak)
		person := sidecar.HarnessModelChangedByPerson
		weeklyChanges := []userDec16Change{
			{ModelId: model, ChangedBy: person, HarnessStrength: "weak", HarnessSource: "measurement", HarnessMeasuredOn: userBot7Day},
			{ModelId: steady, PreviousModelId: model, ChangedBy: person, HarnessStrength: "weak"},
			{ModelId: model, PreviousModelId: steady, ChangedBy: person, HarnessStrength: "weak"},
		}
		self.checkChanges(ctx, t, weekly, weeklyChanges)
		self.checkChanges(ctx, t, first, []userDec16Change{
			{ModelId: steady, ChangedBy: person, HarnessStrength: "strong", HarnessSource: "measurement", HarnessMeasuredOn: userBot7Day}})

		// 2. The next policy measures each the other way. The open run's next call journals no model_change and reads the
		// same head: its tools and its system text stay. A run that starts now is strong.
		dana.release(ctx, t, model, sidecar.HarnessStrengthStrong)
		dana.release(ctx, t, steady, sidecar.HarnessStrengthWeak)
		listed[model] = &userBot7Listed{strength: sidecar.HarnessStrengthStrong, measuredOn: userBot8Day}
		listed[steady] = &userBot7Listed{strength: sidecar.HarnessStrengthWeak, measuredOn: userBot8Day}
		checkUserBot7Catalog(ctx, t, dana, listed)
		self.ask(ctx, t, weekly, "Which chairs are new since the bench?", userDec16Continues(weekly, checkUserBot8Weak))
		self.checkChanges(ctx, t, weekly, weeklyChanges)
		measured := self.open(ctx, t, "dana-measured", model, sidecar.HarnessStrengthStrong)
		self.checkChanges(ctx, t, measured, []userDec16Change{
			{ModelId: model, ChangedBy: person, HarnessStrength: "strong", HarnessSource: "measurement", HarnessMeasuredOn: userBot8Day}})

		// 3. The records of earlier releases: a run whose model_change says nothing of its strength, one that stopped
		// between a change's model_change and its system message, and one whose change is whole.
		self.rewrite(ctx, t, first, "")
		self.rewrite(ctx, t, stopped, "lean")
		self.rewrite(ctx, t, moved, "lean")
		head := self.head(ctx, t, measured, moved)
		self.move(ctx, t, stopped, head, false)
		self.move(ctx, t, moved, head, true)
		for _, run := range self.runs {
			run.kept, run.calls = self.recorded(ctx, t, run), self.rebuilt(ctx, t, run)
		}
		schedule.at(ctx, t, dana.World, userDec16BeforeStop, self.reread(stopped))

		self.keepFiles(t)
		self.restart(ctx, t)
		checkUserBot7Catalog(ctx, t, dana, listed)
		moved.strength = sidecar.HarnessStrengthStrong
		self.reopened(ctx, t)
		self.checkFiles(t)
		self.ask(ctx, t, weekly, "Who counted the chairs?", userDec16Continues(weekly, checkUserBot8Weak))
		self.ask(ctx, t, first, "Who wrote the first list?", userDec16Continues(first, checkUserBot8Strong))
		self.ask(ctx, t, stopped, "Who has the stopped list?", userDec16Continues(stopped, checkUserBot8Weak))
		self.ask(ctx, t, measured, "Who has the measured list?", userDec16Continues(measured, checkUserBot8Strong))
		self.askMoved(ctx, t, moved, measured)
		for _, run := range self.runs {
			self.checkRecord(ctx, t, run)
		}
		self.checkChanges(ctx, t, weekly, weeklyChanges)
		schedule.at(ctx, t, dana.World, userDec16AfterStart, self.reread(moved))

		closing.Effects().Read(userDec16Effect, self.questions)
		checkUserBot7Money(ctx, t, dana, opening, dana.client(dana.network.Owner()))
		screen := "the app's view of the reopened runs"
		closing.Screens().Showed("laptop", screen, dana.desk.events.shown())
		// only a turn that calls a tool has a meter, and a run with no budget of its own has a strong run's cap on it
		closing.Screens().Says("laptop", screen, "Answered: Who counted the chairs?", "Answered: Who wrote the first list?", "Answered: Who has the stopped list?",
			"Answered: Who has the measured list?", userBot7ShownMeter(1, 100), userBot7ShownMeter(2, 100), "Answered: Who moved the list?")
		closing.finish(ctx, t)
		schedule.finish(t)
	})
}

// Opens a run in the app and asks it a first question, which its model reads in a harness of strength.
func (self *userDec16) open(ctx context.Context, t testing.TB, name, model string, strength sidecar.HarnessStrength) *userDec16Run {
	t.Helper()
	agent, folder := self.userBot7Dana.open(t, map[string]any{"name": name, "model": model, "hedge": sidecar.HarnessHedgeOff})
	run := &userDec16Run{name: name, model: model, strength: strength, agent: agent, agentId: agent.Id(), runId: agent.Run().Id(), folder: folder}
	self.runs = append(self.runs, run)
	check := checkUserBot8Weak
	if strength == sidecar.HarnessStrengthStrong {
		check = checkUserBot8Strong
	}
	self.ask(ctx, t, run, "Remember that "+name+" holds the list of chairs.", check)
	return run
}

// Asks run in the app. Its model checks what it reads first, makes calls one after another, and answers. It returns
// what the app showed.
func (self *userDec16) ask(ctx context.Context, t testing.TB, run *userDec16Run, prompt string, check func(*sidecar.InferRequest) error,
	calls ...*computetest.ScriptedToolCall) []*sidecar.HarnessEvent {
	t.Helper()
	self.closing.Plant(self.closing.currentCapture(), "a question", prompt)
	script, answer := self.script(t, run.model, run.name), "Answered: "+prompt
	step := &userBot7Step{reads: []string{prompt}, check: check}
	for _, call := range calls {
		step.calls = []*computetest.ScriptedToolCall{call}
		script.then(step)
		step = &userBot7Step{after: call.Id}
	}
	step.text = answer
	script.then(step)
	shown := self.prompt(ctx, t, run.agent, prompt, sidecar.HarnessStopEnded)
	script.requireDone()
	_, run.last = script.requests()
	run.answer = answer
	run.callCount += len(calls) + 1
	self.closing.Effects().Did(userDec16Effect, prompt)
	return shown
}

// A check that a request holds all that run's last one held, byte for byte, then its answer, and passes check.
func userDec16Continues(run *userDec16Run, check func(*sidecar.InferRequest) error) func(*sidecar.InferRequest) error {
	before, answer := run.last, run.answer
	return func(request *sidecar.InferRequest) error {
		if err := userDec16SameMessages(before, answer, request, 0); err != nil {
			return err
		}
		if had, has := userDec16Json(before.Tools), userDec16Json(request.Tools); had != has {
			return fmt.Errorf("the run declares %v in %d bytes, where it declared %v in %d", userBot7Tools(request), len(has), userBot7Tools(before), len(had))
		}
		return check(request)
	}
}

// Holds request's messages to the ones of before past the first from, and the next one to answer.
func userDec16SameMessages(before *sidecar.InferRequest, answer string, request *sidecar.InferRequest, from int) error {
	if len(request.Messages) <= len(before.Messages)+1 {
		return fmt.Errorf("the model read %d messages, after %d and an answer", len(request.Messages), len(before.Messages))
	}
	for index := from; index < len(before.Messages); index += 1 {
		if had, has := userDec16Json(before.Messages[index]), userDec16Json(request.Messages[index]); had != has {
			return fmt.Errorf("message %d reads\n%s\nwhere it read\n%s", index, has[:min(len(has), 1500)], had[:min(len(had), 1500)])
		}
	}
	if next := request.Messages[len(before.Messages)]; next.Role != sidecar.InferRoleAssistant || next.Text() != answer {
		return fmt.Errorf("after what the run had read stands %s %q, not its answer", next.Role, next.Text())
	}
	return nil
}

// value's JSON, or what kept it from being written, which equals no value's.
func userDec16Json(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err.Error()
	}
	return string(encoded)
}

// Asks the run whose change in strength is whole: it has the strong harness's skill and tools, and still every tool it
// had, and one of each answers.
func (self *userDec16) askMoved(ctx context.Context, t testing.TB, run, strong *userDec16Run) {
	t.Helper()
	before, answer := run.last, run.answer
	strongTools := userBot7Tools(strong.last)
	shown := self.ask(ctx, t, run, "Who moved the list?", func(request *sidecar.InferRequest) error {
		if err := userDec16SameMessages(before, answer, request, 1); err != nil {
			return err
		}
		tools := userBot7Tools(request)
		for _, name := range slices.Concat(userBot7FirstTools, strongTools) {
			if !slices.Contains(tools, name) {
				return fmt.Errorf("the run declares %v, without %s", tools, name)
			}
		}
		system := request.Messages[0].Text()
		if strings.Contains(system, userBot7WeakLead) || !strings.Contains(system, userBot8FullSkill) {
			return errors.New("the run that changed to a strong harness reads without its skill section")
		}
		had, _ := sidecar.InferCacheSaltCut(before.Messages[0].Text())
		if has, _ := sidecar.InferCacheSaltCut(system); has == "" || has != had {
			return errors.New("the run's salt changed")
		}
		return nil
	}, userBot7Ur(t, "weak-tool", "ur ls"), userBot7Call(t, "strong-tool", "ls", map[string]any{"path": "."}))
	answered := []string{}
	for _, event := range shown {
		var id string
		var failed bool
		if event.Type != sidecar.HarnessEventToolExecutionEnd || !event.Decode("toolCallId", &id) || !event.Decode("isError", &failed) {
			continue
		}
		if failed {
			t.Errorf("%s failed in the run that has both harnesses' tools: %s", id, event.Field("result"))
		}
		if id == "strong-tool" && !strings.Contains(string(event.Field("result")), userDec16File) {
			t.Errorf("the run lists its folder after the restart without the file it had: %s", event.Field("result"))
		}
		answered = append(answered, id)
	}
	if !slices.Equal(answered, []string{"weak-tool", "strong-tool"}) {
		t.Errorf("the run's tools answered %v", answered)
	}
}

// The run's signed entries as the phone reads them, once it holds all the laptop has written.
func (self *userDec16) recorded(ctx context.Context, t testing.TB, run *userDec16Run) []*userBot7Entry {
	t.Helper()
	userBot4Flush(ctx, t, self.desk.record)
	written, err := readUserBot7Session(ctx, self.desk.record.SessionReader(), self.vaultId, run.runId)
	if err != nil || len(written) == 0 {
		t.Fatalf("read %s on the laptop: %d entries, %v", run.name, len(written), err)
	}
	last := written[len(written)-1].entry.Id()
	var entries []*userBot7Entry
	awaitPassiveVaultT3(t, ctx, "the phone to read all of "+run.name, func(ctx context.Context) (bool, error) {
		var err error
		entries, err = readUserBot7Session(ctx, self.phoneRecord.SessionReader(), self.vaultId, run.runId)
		return len(entries) == len(written) && entries[len(entries)-1].entry.Id() == last, err
	})
	return entries
}

// What the phone reads of run afresh, for the schedule's outage.
func (self *userDec16) reread(run *userDec16Run) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		entries, err := readUserBot7Session(ctx, self.phoneRecord.SessionReader(), self.vaultId, run.runId)
		if err != nil || len(entries) == 0 {
			return "", errors.Join(err, errors.New("the phone has not read the session"))
		}
		return fmt.Sprintf("%d entries to %s", len(entries), entries[len(entries)-1].entry.Id()), nil
	}
}

// Holds the model_change entries the phone reads of run to want, the first right after the run's system messages.
func (self *userDec16) checkChanges(ctx context.Context, t testing.TB, run *userDec16Run, want []userDec16Change) {
	t.Helper()
	entries, changes := self.recorded(ctx, t, run), []userDec16Change{}
	for index, each := range entries {
		if each.entry.Type() != sidecar.HarnessPiEntryModelChange {
			continue
		}
		var change userDec16Change
		if err := json.Unmarshal([]byte(userDec16Json(each.entry)), &change); err != nil {
			t.Fatal(err)
		}
		if parent, _ := each.entry.ParentId(); len(changes) == 0 && (index == 0 || parent != entries[index-1].entry.Id() || !userDec16IsSystem(entries[index-1].entry)) {
			t.Errorf("%s's first model_change, entry %d, does not stand on its system message", run.name, index)
		}
		changes = append(changes, change)
	}
	if !slices.Equal(changes, want) {
		t.Errorf("%s's record holds the changes\n%+v\nnot\n%+v", run.name, changes, want)
	}
}

// Whether entry is one of a run's system messages.
func userDec16IsSystem(entry *sidecar.HarnessPiEntry) bool {
	message := entry.Message()
	return message != nil && message.Role() == sidecar.HarnessPiRoleSystem
}

// An entry's members, to write it again as another release did.
func userDec16Members(t testing.TB, entry *sidecar.HarnessPiEntry) map[string]any {
	t.Helper()
	raw := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(userDec16Json(entry)), &raw); err != nil {
		t.Fatal(err)
	}
	members := map[string]any{}
	for name, value := range raw {
		members[name] = value
	}
	return members
}

// The entry of members.
func userDec16Entry(t testing.TB, members map[string]any) *sidecar.HarnessPiEntry {
	t.Helper()
	entry := &sidecar.HarnessPiEntry{}
	if err := json.Unmarshal([]byte(userDec16Json(members)), entry); err != nil {
		t.Fatal(err)
	}
	return entry
}

// Journals entries to run as the laptop's Harness journals its own.
func (self *userDec16) journal(ctx context.Context, t testing.TB, run *userDec16Run, entries ...*sidecar.HarnessPiEntry) {
	t.Helper()
	journal, err := self.desk.core.SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		session, node, err := sidecar.SessionNodeOfHarness(&sidecar.HarnessJournalNode{RunId: run.runId, AgentId: run.agentId, Entry: entry}, nil)
		if err == nil {
			_, err = journal.Journal(ctx, session, node)
		}
		if err != nil {
			t.Fatalf("journal %s's %s: %v", run.name, entry.Type(), err)
		}
	}
}

// Writes run again beside itself as an earlier release wrote it: the same system message, a model_change that names the
// strength by mode alone, or not at all where mode is empty, and the same conversation. It is where the run now ends.
func (self *userDec16) rewrite(ctx context.Context, t testing.TB, run *userDec16Run, mode string) {
	t.Helper()
	entries := map[string]*sidecar.HarnessPiEntry{}
	end := ""
	for _, each := range self.recorded(ctx, t, run) {
		entries[each.entry.Id()] = each.entry
		if message := each.entry.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && message.Text() == run.answer {
			end = each.entry.Id()
		}
	}
	path := []*sidecar.HarnessPiEntry{}
	for id := end; id != "" && entries[id] != nil && !userDec16IsSystem(entries[id]); {
		path = append(path, entries[id])
		id, _ = entries[id].ParentId()
	}
	slices.Reverse(path)
	if len(path) < 3 || path[0].Type() != sidecar.HarnessPiEntryModelChange {
		t.Fatalf("%s's conversation is %d entries after its system message", run.name, len(path))
	}
	parent, _ := path[0].ParentId()
	for _, entry := range path {
		members := userDec16Members(t, entry)
		members["id"], members["parentId"] = sidecar.NewHarnessPiEntryId(), parent
		if entry.Type() == sidecar.HarnessPiEntryModelChange {
			for _, name := range userDec16StrengthMembers {
				delete(members, name)
			}
			if mode != "" {
				members["harnessMode"] = mode
			}
		}
		written := userDec16Entry(t, members)
		self.journal(ctx, t, run, written)
		run.older, parent = append(run.older, written.Id()), written.Id()
	}
}

// The system messages an earlier release gave to, a weak run that became strong: the strong harness's sections under
// to's own salt, and the tools to has not declared, in the groups from, a strong run on the same model, declares them in.
// The sections go with the first group, as every head's do.
func (self *userDec16) head(ctx context.Context, t testing.TB, from, to *userDec16Run) []*sidecar.HarnessPiMessage {
	t.Helper()
	salt, _ := sidecar.InferCacheSaltCut(to.last.Messages[0].Text())
	sections, groups := map[string]string{}, [][]*sidecar.HarnessPiTool{}
	had := userBot7Tools(to.last)
	for _, each := range self.recorded(ctx, t, from) {
		if !userDec16IsSystem(each.entry) {
			continue
		}
		message, added := each.entry.Message(), []*sidecar.HarnessPiTool{}
		if raw := message.Field("sections"); raw != nil {
			if err := json.Unmarshal(raw, &sections); err != nil {
				t.Fatal(err)
			}
		}
		if raw := message.Field("toolsAdded"); raw != nil {
			if err := json.Unmarshal(raw, &added); err != nil {
				t.Fatal(err)
			}
		}
		added = slices.DeleteFunc(added, func(tool *sidecar.HarnessPiTool) bool { return slices.Contains(had, tool.Name) })
		if len(added) != 0 {
			groups = append(groups, added)
		}
	}
	_, skill := sidecar.InferCacheSaltCut(sections["skill"])
	if salt == "" || skill == sections["skill"] || !strings.Contains(skill, userBot8FullSkill) || len(groups) == 0 {
		t.Fatalf("%s declares no strong head: a salt of %d bytes, a skill of %d, %d groups of tools", from.name, len(salt), len(skill), len(groups))
	}
	sections["skill"] = salt + "\n" + skill
	listed := []*sidecar.HarnessPiSection{}
	for _, name := range slices.Sorted(maps.Keys(sections)) {
		listed = append(listed, &sidecar.HarnessPiSection{Name: name, Text: sections[name]})
	}
	head := []*sidecar.HarnessPiMessage{}
	for _, tools := range groups {
		head = append(head, sidecar.NewHarnessPiSystemMessage(listed, tools, time.Now().UnixMilli()))
		listed = nil
	}
	return head
}

// Journals the change from weak to strong an earlier release made of run when a policy measured its model again: what
// says which system message ends it, the model_change by the policy, and, where whole, head's messages to that one.
func (self *userDec16) move(ctx context.Context, t testing.TB, run *userDec16Run, head []*sidecar.HarnessPiMessage, whole bool) {
	t.Helper()
	now := time.Now().UTC()
	tail := sidecar.NewHarnessPiEntryId()
	transition := sidecar.NewHarnessPiCustomEntry(sidecar.NewHarnessPiEntryId(), run.older[len(run.older)-1], now, userDec16TransitionType,
		json.RawMessage(userDec16Json(tail)))
	members := userDec16Members(t, sidecar.NewHarnessPiModelChangeEntry(sidecar.NewHarnessPiEntryId(), transition.Id(), now,
		&sidecar.HarnessPiModelChange{Provider: userTeeProvider, ModelId: run.model, PreviousModelId: run.model, ChangedBy: "policy"}))
	members["harnessMode"] = "guided"
	entries := []*sidecar.HarnessPiEntry{transition, userDec16Entry(t, members)}
	for index, message := range head {
		if !whole {
			break
		}
		id := tail
		if index != len(head)-1 {
			id = sidecar.NewHarnessPiEntryId()
		}
		entries = append(entries, sidecar.NewHarnessPiMessageEntry(id, entries[len(entries)-1].Id(), now, message))
	}
	self.journal(ctx, t, run, entries...)
	for _, entry := range entries {
		run.change = append(run.change, entry.Id())
	}
}

// What a run's file says, which stays on the laptop.
func userDec16Chairs(run *userDec16Run) string {
	return "Counted by " + run.name + ": four of oak, two of pine.\n"
}

// Leaves a file in each run's folder, as a run that is cut off at its work does.
func (self *userDec16) keepFiles(t testing.TB) {
	t.Helper()
	for _, run := range self.runs {
		self.closing.Plant(self.closing.currentCapture(), "a run's file", userDec16Chairs(run))
		if err := os.WriteFile(filepath.Join(run.folder, userDec16File), []byte(userDec16Chairs(run)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// Holds each run's folder to the file it had.
func (self *userDec16) checkFiles(t testing.TB) {
	t.Helper()
	for _, run := range self.runs {
		if had, err := os.ReadFile(filepath.Join(run.folder, userDec16File)); err != nil || string(had) != userDec16Chairs(run) {
			t.Errorf("%s was taken up again without its file: %q, %v", run.name, had, err)
		} else {
			self.closing.Screens().Showed("laptop", run.name+"'s folder", string(had))
		}
	}
}

// Stops Dana's laptop in order and starts it again on its own store, its terminal and its app with it.
func (self *userDec16) restart(ctx context.Context, t testing.TB) {
	t.Helper()
	desk, laptop := self.desk, self.network.Owner()
	screen := "the app's view of the runs"
	self.closing.Screens().Showed("laptop", screen, desk.events.shown())
	self.closing.Screens().Says("laptop", screen, "Answered: Which chairs are new since the bench?", "Answered: Remember that dana-measured holds the list of chairs.")
	desk.model.check(t)
	desk.app.Close()
	desk.daemon.Close()
	// as ur daemon stops its networks: each run's session is given back while the store still answers
	if err := desk.core.CloseAndWait(ctx); err != nil {
		t.Fatalf("stop the laptop: %v", err)
	}
	// a build pins the release's keys and the build machine's (owner decisions 1199, 1217, 1225), so the restarted laptop
	// drops the policy and ticket the case signed, until attachUserFlPolicy gives it the case's key again
	for _, held := range []string{"compute policy", "freshness ticket"} {
		if err := self.closing.Surprises().Expect("the restarted laptop's build pins the release's keys, and not the case's own", sidecartest.CaseSurpriseError,
			`^\[attest\]the `+held+` held is refused by this build, and is dropped: compute policy refused: not signed by both keys of one signer$`, 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := laptop.Restart(ctx); err != nil {
		t.Fatalf("restart the laptop: %v", err)
	}
	// its Harness takes up the open runs as it opens, so the way to their models stands before it
	attachUserFlPolicy(t, ctx, self.tee, nil, userFlDevicesOf(t, laptop)...)
	self.desk = openUserToolDeskIn(ctx, t, self.World, laptop, desk.cli.executable, desk.workspaces, sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: t.Context()})...)
	if self.desk.core == desk.core {
		t.Fatal("the laptop's sidecar did not stop")
	}
}

// Waits until the laptop has every run again, under its own agent, and opens each in the app, which says how strong its
// harness is.
func (self *userDec16) reopened(ctx context.Context, t testing.TB) {
	t.Helper()
	missing := func() []string {
		names := []string{}
		for _, run := range self.runs {
			if _, open := self.desk.harness.Agent(run.agentId); !open {
				names = append(names, run.name)
			}
		}
		return names
	}
	func() {
		wait, cancel := context.WithTimeout(ctx, 35*time.Second)
		defer cancel()
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for len(missing()) != 0 {
			select {
			case <-tick.C:
			case <-wait.Done():
				left := missing()
				// asked again only to say why
				_, err := self.desk.harness.Reopen(ctx)
				t.Fatalf("the laptop did not take up %v again: %v", left, err)
			}
		}
	}()
	for _, run := range self.runs {
		run.agent = userBotFileAgent(t, self.desk.core, run.agentId.String())
		if run.agent.Run().Id() != run.runId || run.agent.Name() != run.name {
			t.Fatalf("%s came back as %s, run %s", run.name, run.agent.Name(), run.agent.Run().Id())
		}
		if id, err := self.desk.view.NewAgent(userDec16Json(map[string]string{"name": run.name})); err != nil || id != run.agentId.String() {
			t.Fatalf("open %s in the restarted app: %s, %v", run.name, id, err)
		}
	}
	raw, err := self.desk.view.Agents()
	if err != nil {
		t.Fatal(err)
	}
	shown := []struct {
		Name     string                  `json:"name"`
		Strength sidecar.HarnessStrength `json:"harness"`
	}{}
	if err := json.Unmarshal([]byte(raw), &shown); err != nil {
		t.Fatal(err)
	}
	strengths := map[string]sidecar.HarnessStrength{}
	for _, agent := range shown {
		strengths[agent.Name] = agent.Strength
	}
	for _, run := range self.runs {
		if strengths[run.name] != run.strength {
			t.Errorf("the app shows %s in a harness it calls %q, want %q", run.name, strengths[run.name], run.strength)
		}
	}
	screen := "the app's list of the reopened runs"
	self.closing.Screens().Showed("laptop", screen, raw)
	parts := []string{`"harness":"weak"`, `"harness":"strong"`}
	for _, run := range self.runs {
		parts = append(parts, run.name)
	}
	self.closing.Screens().Says("laptop", screen, parts...)
}

// Every call of run as the phone rebuilds it from the signed session.
func (self *userDec16) rebuilt(ctx context.Context, t testing.TB, run *userDec16Run) []*userDec16Call {
	t.Helper()
	reader := self.phoneRecord.SessionReader()
	view, err := reader.Open(ctx, self.vaultId, run.runId)
	if err != nil {
		t.Fatalf("open %s on the phone: %v", run.name, err)
	}
	if len(view.Calls) != run.callCount {
		t.Fatalf("%s's record holds %d calls, and its model answered %d", run.name, len(view.Calls), run.callCount)
	}
	calls := []*userDec16Call{}
	for index, call := range view.Calls {
		if call.Body == nil || call.Body.GetRoute() != sidecar.RecordModelCallRouteTee {
			t.Fatalf("call %d of %s has no receipt of the seller's machine", index+1, run.name)
		}
		rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: view, Call: call})
		if err != nil {
			t.Fatalf("rebuild call %d of %s: %v", index+1, run.name, err)
		}
		if rebuilt.Check != sidecar.SessionCheckVerified || !rebuilt.Exact || !bytes.Equal(rebuilt.RequestSha256[:], rebuilt.CallSha256) {
			t.Errorf("call %d of %s rebuilt as %s, exact %t, fault %q, %s", index+1, run.name, rebuilt.Check, rebuilt.Exact, rebuilt.Fault, rebuilt.Why)
		}
		calls = append(calls, &userDec16Call{Renderer: rebuilt.Renderer, Request: hex.EncodeToString(rebuilt.RequestSha256[:]), Model: call.Body.GetModel()})
	}
	return calls
}

// Holds what the phone reads of run after the restart to what it read before: every entry and call as it was, one path
// from the new question back through the entries that say how strong the harness is, and no new change in strength.
func (self *userDec16) checkRecord(ctx context.Context, t testing.TB, run *userDec16Run) {
	t.Helper()
	entries, byId := self.recorded(ctx, t, run), map[string]*userBot7Entry{}
	for _, each := range entries {
		byId[each.entry.Id()] = each
	}
	if len(entries) <= len(run.kept) {
		t.Fatalf("%s's record has %d entries, and had %d", run.name, len(entries), len(run.kept))
	}
	for index, kept := range run.kept {
		if now := entries[index]; now.node.EntryId != kept.node.EntryId || userDec16Json(now.entry) != userDec16Json(kept.entry) ||
			!bytes.Equal(now.node.Body.GetChainSha256(), kept.node.Body.GetChainSha256()) {
			t.Errorf("%s's entry %d, a %s, is not the one it had", run.name, index, kept.entry.Type())
		}
	}
	for _, each := range entries[len(run.kept):] {
		if each.entry.Type() == sidecar.HarnessPiEntryModelChange || userDec16IsSystem(each.entry) {
			added := userDec16Json(each.entry)
			t.Errorf("%s's record has a new %s after the restart: %s", run.name, each.entry.Type(), added[:min(len(added), 600)])
		}
	}

	path := map[string]bool{}
	for id := entries[len(entries)-1].entry.Id(); byId[id] != nil && !path[id]; {
		path[id] = true
		id, _ = byId[id].entry.ParentId()
	}
	whole := run.strength == sidecar.HarnessStrengthStrong
	for _, id := range run.older {
		if !path[id] {
			t.Errorf("%s went on from beside the earlier release's entry %s", run.name, id)
		}
	}
	for _, id := range run.change {
		if path[id] != whole {
			t.Errorf("%s's path holds the change's entry %s: %t, want %t", run.name, id, path[id], whole)
		}
	}

	calls := self.rebuilt(ctx, t, run)
	for index, had := range run.calls {
		if *calls[index] != *had {
			t.Errorf("call %d of %s rebuilds to %+v, and was %+v", index+1, run.name, *calls[index], *had)
		}
	}
	for index, call := range calls {
		if call.Renderer != sidecar.SessionRendererHarness3 {
			t.Errorf("call %d of %s names the renderer %q", index+1, run.name, call.Renderer)
		}
	}
}

// The questions the phone reads in the runs, each where the run went on, not where an earlier release's form repeats it.
func (self *userDec16) questions(ctx context.Context) ([]string, error) {
	questions := []string{}
	for _, run := range self.runs {
		entries, err := readUserBot7Session(ctx, self.phoneRecord.SessionReader(), self.vaultId, run.runId)
		if err != nil {
			return nil, err
		}
		for _, each := range entries {
			message := each.entry.Message()
			if message == nil || message.Role() != sidecar.HarnessPiRoleAssistant || slices.Contains(run.older, each.entry.Id()) {
				continue
			}
			if question, answered := strings.CutPrefix(message.Text(), "Answered: "); answered {
				questions = append(questions, question)
			}
		}
	}
	return questions, nil
}
