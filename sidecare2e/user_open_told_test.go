//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How OPEN-7 and OPEN-8 read what a person's save left behind: the change and its bytes in her vault, the node in the
// session she saved from, and the line each agent is told.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How every line about a person's save begins.
const open8Line = "[sidecar] The person saved "

// One save in the person's vault.
type open8Change struct {
	path *protocol.ChangedPath
	blob *protocol.BlobBody
}

// The person's own changes of a path in her vault, the oldest first, waiting until there are count of them.
func (self *userParStack) personChanges(ctx context.Context, t testing.TB, path string, count int) []*open8Change {
	t.Helper()
	var changes []*open8Change
	awaitPassiveVaultT3(t, ctx, "the person's changes of "+path+" in her vault", func(ctx context.Context) (bool, error) {
		every, err := self.everyPersonChange(ctx, t)
		changes = slices.DeleteFunc(every, func(change *open8Change) bool { return change.path.GetPath() != path })
		return count <= len(changes), err
	})
	if len(changes) != count {
		t.Errorf("the vault holds %d changes of %s by the person, want %d", len(changes), path, count)
	}
	return changes
}

// The person's own changes of every path in her vault, the oldest first, as her phone reads them.
func (self *userParStack) everyPersonChange(ctx context.Context, t testing.TB) ([]*open8Change, error) {
	t.Helper()
	if err := errors.Join(flushCaseRecord(ctx, self.writer), flushCaseRecord(ctx, self.phoneRecord)); err != nil {
		return nil, err
	}
	if err := self.phoneRecord.Reader().Sync(ctx, self.vaultId); err != nil {
		return nil, err
	}
	entries, _ := self.phoneRecord.Reader().EntriesOfKinds(self.vaultId, 0, sidecar.RecordKindChange, sidecar.RecordKindBlob)
	changes := []*open8Change{}
	blobs := map[sidecar.Id]*protocol.BlobBody{}
	for _, entry := range entries {
		if entry.Kind() == sidecar.RecordKindBlob {
			blob := &protocol.BlobBody{}
			if err := proto.Unmarshal(entry.Body, blob); err != nil {
				return nil, err
			}
			blobs[entry.EntryId] = blob
			continue
		}
		body := &protocol.ChangeBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			return nil, err
		}
		for _, changed := range body.GetPaths() {
			if changed.GetAttribution() != open8Person {
				continue
			}
			blobId, _ := sidecar.IdFromBytes(changed.GetBlobEntryId())
			header := entry.Header.Header
			if header.GetRunId() != nil || sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceApprover || body.GetPathCount() != 1 {
				t.Errorf("the person's change is filed as %+v", header)
			}
			changes = append(changes, &open8Change{path: changed, blob: blobs[blobId]})
		}
	}
	return changes, nil
}

// ChangedPath.attribution's person (RECORD.md section 6.4).
const open8Person = 4

// Fails unless the change goes from one text to the other, as the record holds them, with the later one in its blob.
func (self *open8Change) check(t testing.TB, before, after string, redacted bool) {
	t.Helper()
	from := sha256.Sum256([]byte(before))
	self.checkFrom(t, from[:], after, redacted)
}

// The same for a save that made the file, which has nothing before it.
func (self *open8Change) checkCreated(t testing.TB, after string) {
	t.Helper()
	self.checkFrom(t, nil, after, false)
}

// Fails unless the change goes from the hash before to the text after, held whole in its blob.
func (self *open8Change) checkFrom(t testing.TB, before []byte, after string, redacted bool) {
	t.Helper()
	to := sha256.Sum256([]byte(after))
	if !bytes.Equal(self.path.GetBeforeSha256(), before) || !bytes.Equal(self.path.GetAfterSha256(), to[:]) {
		t.Errorf("the person's change goes from %x to %x, want %x to %x", self.path.GetBeforeSha256(), self.path.GetAfterSha256(), before, to)
	}
	if self.blob == nil || string(self.blob.GetContent()) != after || !bytes.Equal(self.blob.GetSha256(), to[:]) || self.blob.GetRedacted() != redacted {
		t.Errorf("the person's change names the blob %+v, want %q", self.blob, after)
	}
}

// The texts of the file edits the run's session holds, in order, waiting until there are count of them.
func (self *userParStack) sessionEdits(ctx context.Context, t testing.TB, runId sidecar.Id, count int) []string {
	t.Helper()
	var edits []string
	awaitPassiveVaultT3(t, ctx, "the file edits in the run's session", func(ctx context.Context) (bool, error) {
		if err := flushCaseRecord(ctx, self.writer); err != nil {
			return false, err
		}
		view, err := self.phoneRecord.SessionReader().Open(ctx, self.vaultId, runId)
		if err != nil {
			return false, err
		}
		edits = nil
		for _, node := range view.Nodes {
			if node.Body == nil || node.Body.GetType() != uint32(sidecar.SessionNodeFileEdit) {
				continue
			}
			links := node.Body.GetLinks()
			if node.Invalid != nil || len(links) != 1 || links[0].GetWho() != 1 || links[0].GetKind() != 3 || len(links[0].GetAgentId()) != 0 {
				t.Errorf("a file edit of the session links %+v: %v", links, node.Invalid)
			}
			edits = append(edits, string(node.Body.GetItem()))
		}
		return count <= len(edits), nil
	})
	if len(edits) != count {
		t.Errorf("the session holds %d file edits, want %d: %q", len(edits), count, edits)
	}
	return edits
}

// Has the agent read the notes in a turn of its own, and waits until it has nothing more to do.
func (self *userParStack) readNotes(ctx context.Context, t testing.TB, notes *open6Notes, agent sidecar.HarnessAgent, prompt, holds string) {
	t.Helper()
	callId, read := open8ReadTurn(t, self, notes, agent)
	self.model.onText(prompt, read)
	self.readsNotes(ctx, t, agent, prompt, callId, holds)
}

// The same for an agent on a weak model, which first loads the tool its small first set leaves out.
func (self *userParStack) loadsAndReadsNotes(ctx context.Context, t testing.TB, notes *open6Notes, agent sidecar.HarnessAgent, prompt, holds string) {
	t.Helper()
	callId, read := open8ReadTurn(t, self, notes, agent)
	self.model.onText(prompt, userParCalls("", &computetest.ScriptedToolCall{Id: "load-" + callId, Name: "tools_load",
		Arguments: string(userProgramJson(t, map[string]any{"names": []string{sidecar.HarnessToolEvsRead}}))}))
	self.model.onResult("load-"+callId, func(string) *computetest.ScriptedTurn { return read })
	self.readsNotes(ctx, t, agent, prompt, callId, holds)
}

// One call of the agent's for the notes, and its id.
func open8ReadTurn(t testing.TB, stack *userParStack, notes *open6Notes, agent sidecar.HarnessAgent) (string, *computetest.ScriptedTurn) {
	t.Helper()
	callId := "read-" + strconv.Itoa(len(stack.model.answered())) + "-" + agent.Name()
	return callId, userParCalls("", &computetest.ScriptedToolCall{Id: callId, Name: sidecar.HarnessToolEvsRead,
		Arguments: string(userProgramJson(t, map[string]string{"repo": notes.repo.RepoId().String(), "path": open6Path}))})
}

// Prompts the agent, and checks what its scripted read answered.
func (self *userParStack) readsNotes(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent, prompt, callId, holds string) {
	t.Helper()
	self.model.onResult(callId, func(result string) *computetest.ScriptedTurn {
		if !strings.Contains(result, holds) {
			t.Errorf("%s read %q, want %q in it", agent.Name(), result, holds)
		}
		return userParText("I have read the notes.")
	})
	self.prompt(ctx, t, agent, prompt)
	userProgramIdle(ctx, t, agent)
}

// What the agent is told of the person's saves in the first request of a new prompt: each note as its whole message.
func (self *userParStack) nextTold(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent, prompt string) []string {
	t.Helper()
	before := len(self.model.requestsOf(agent.Id().String()))
	self.model.onText(prompt, userParText("Done."))
	self.prompt(ctx, t, agent, prompt)
	userProgramIdle(ctx, t, agent)
	requests := self.model.requestsOf(agent.Id().String())
	if len(requests) != before+1 {
		t.Fatalf("%s made %d requests for one prompt", agent.Name(), len(requests)-before)
	}
	return open8Told(requests[before])
}

// Every note of a person's save the request carries, each a message of its own.
func open8Told(request *sidecar.InferRequest) []string {
	told := []string{}
	for _, message := range request.Messages {
		if message != nil && strings.Contains(message.Text(), open8Line) {
			told = append(told, message.Text())
		}
	}
	return told
}

// The fixed line about one save, its time left open, and what follows it.
func open8Notice(path string, version uint64, counts, after string) *regexp.Regexp {
	return regexp.MustCompile(`^` + regexp.QuoteMeta(open8Line+path+" at ") + `\d\d:\d\d` +
		regexp.QuoteMeta(" (version "+strconv.FormatUint(version, 10)+"): "+counts+" lines. Don't undo it unless they ask.\n"+after) + `$`)
}

// The line about a save of a file on a disk, which has no version, with the one line OPEN-7 types into it.
var open7DiskNotice = regexp.MustCompile(`^` + regexp.QuoteMeta(open8Line+open6Path+" at ") + `\d\d:\d\d` + regexp.QuoteMeta(": +1 −0 lines. Don't undo it unless they ask.\n+Paint comes last.\n") + `$`)

// What a file owes at the end of a case: each of its versions, with its text and who wrote it.
type open7History struct {
	place *open6Case
	notes *open6Notes
	first uint64
	texts []string
	// "you" for Dana in her editor, the agent's name, or "" for a write outside both
	writers []string
}

// Adds the next version.
func (self *open7History) add(version uint64, writer, text string) {
	if len(self.texts) == 0 {
		self.first = version
	}
	self.texts, self.writers = append(self.texts, text), append(self.writers, writer)
	switch writer {
	case "you":
		self.notes.saved(open6Path, open6Laptop, text)
	case open7Agent:
		self.place.wrote(self.notes.repo, open6Path, open6Laptop, text)
	}
}

// The newest version's number.
func (self *open7History) version() uint64 { return self.first + uint64(len(self.texts)) - 1 }

// The newest version's text.
func (self *open7History) text() string { return self.texts[len(self.texts)-1] }

// Fails unless a save answered with the newest version, in state.
func (self *open7History) wantSaved(t testing.TB, saved *sidecar.FileEditorResult, state string) {
	t.Helper()
	if saved.State != state || saved.VersionNumber != self.version() || saved.Text != self.text() {
		t.Errorf("the save answered %+v, want version %d %s with %q", saved, self.version(), state, self.text())
	}
}

// Fails unless the repo serves every version with its own text and its own writer, and the record holds each of Dana's
// saves as hers.
func (self *open7History) check(ctx context.Context, t testing.TB, stack *userParStack, notes *open6Notes) {
	t.Helper()
	saves := []int{}
	for i, text := range self.texts {
		version := self.first + uint64(i)
		var data bytes.Buffer
		info, err := notes.repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: open6Path, Version: version, Provenance: true}, &data)
		if err != nil || info.Version != version || data.String() != text {
			t.Errorf("version %d of %s reads %q, want %q: %v", version, open6Path, data.String(), text, err)
			continue
		}
		byAgent := info.Provenance != nil && info.Provenance.AgentId != nil
		if byAgent != (self.writers[i] == open7Agent) {
			t.Errorf("version %d of %s was written by %+v, want %q", version, open6Path, info.Provenance, self.writers[i])
		}
		if self.writers[i] == "you" {
			saves = append(saves, i)
		}
	}
	changes := stack.personChanges(ctx, t, open6Path, len(saves))
	for i, at := range saves[:min(len(saves), len(changes))] {
		changes[i].check(t, self.texts[at-1], self.texts[at], false)
	}
}

// Has the agent write the notes over the version that stands, in a run of its own.
func (self *userParStack) agentWrite(ctx context.Context, t testing.TB, notes *open6Notes, agent sidecar.HarnessAgent, base uint64, text string) {
	t.Helper()
	callId := "write-" + strconv.FormatUint(base, 10)
	prompt := "Bring the notes up from version " + strconv.FormatUint(base, 10) + "."
	self.model.onWork(t, "plan-"+callId, prompt, userParCalls("", userParEvsWrite(callId, notes.repo.RepoId(), open6Path, text, base)))
	self.model.onResult(callId, func(string) *computetest.ScriptedTurn { return userParText("The notes are written.") })
	self.prompt(ctx, t, agent, prompt)
	userProgramIdle(ctx, t, agent)
	notes.want(ctx, t, "after "+agent.Name()+"'s write", open6Path, base+1, text)
}

// The text with what stands before ending on its line replaced.
func open7Line(t testing.TB, text, ending, start string) string {
	t.Helper()
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if strings.HasSuffix(line, ending) {
			lines[i] = start + ending
			return strings.Join(lines, "\n")
		}
	}
	t.Fatalf("no line of %q ends in %q", text, ending)
	return ""
}
