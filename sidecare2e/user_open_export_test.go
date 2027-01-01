//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Share and Export of a file (DESIGN-COMPUTE.md §39.19): the platform's sheet or folder picker beside the editor, and
// what the person's vault holds of each. OPEN-10 reads them.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// What an export's file link says of it, and where the file went (record.proto's FileLink and DisclosureBody).
const (
	open10Exported    = 8
	open10ToSheet     = 1
	open10ToFolder    = 2
	open10ExportsWarn = "Exported files are no longer protected by URnetwork."
)

// The platform's share sheet and folder picker, as the app hands ur's editor one. What the person picks
// in it is set beforehand.
type open10Picker struct {
	stateLock sync.Mutex
	// where the person sends the file, nil while she closes the sheet instead, which the apps' hosts answer with nothing
	picked *sidecar.FileDestination
	// the folder a copy is saved to, "" for a target that is another app
	folder string
	// what the sheet was handed, and by which of the editor's two rows
	files   []*sidecar.FileExportData
	actions []string
}

// Opens the share sheet on the file.
func (self *open10Picker) Share(fileJson string) (string, error) { return self.open("share", fileJson) }

// Opens the save panel on the file.
func (self *open10Picker) Export(fileJson string) (string, error) {
	return self.open("export", fileJson)
}

// Takes the file the app exports, and does with it what the person picked.
func (self *open10Picker) open(action, fileJson string) (string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	file := &sidecar.FileExportData{}
	if err := json.Unmarshal([]byte(fileJson), file); err != nil {
		return "", err
	}
	self.files, self.actions = append(self.files, file), append(self.actions, action)
	if self.picked == nil {
		return "", nil
	}
	if self.folder != "" {
		if err := os.WriteFile(filepath.Join(self.folder, file.Name), file.Content, 0o600); err != nil {
			return "", err
		}
	}
	data, err := json.Marshal(self.picked)
	return string(data), err
}

// Sets what the person picks from now on.
func (self *open10Picker) pick(kind, target, folder string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.picked, self.folder = &sidecar.FileDestination{Kind: kind, Target: target}, folder
}

// Fails unless the picker opened once for each action, on the file with text and with the line under it.
func (self *open10Picker) check(t testing.TB, name, text string, actions ...string) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !slices.Equal(self.actions, actions) {
		t.Errorf("the picker opened for %q, want %q", self.actions, actions)
	}
	for _, file := range self.files {
		if file.Name != name || string(file.Content) != text || file.Warning != open10ExportsWarn || file.Ticket != "" {
			t.Errorf("the picker was handed %s with %d bytes under %q", file.Name, len(file.Content), file.Warning)
		}
	}
	self.files, self.actions = nil, nil
}

// Shares or exports the open file, by the row the person taps in the editor's menu.
func (self *open6Files) export(t testing.TB, sessionId, action string) *sidecar.FileDestination {
	t.Helper()
	raw, err := self.app.Files().Export(sessionId, action)
	if err != nil {
		t.Fatalf("%s on the %s: %v", action, self.device, err)
	}
	return open6Decode[sidecar.FileDestination](t, "the "+action+" on the "+self.device, raw)
}

// One file that left sidecar's protection, as the person's vault has to tell of it.
type open10Copy struct {
	// the session it was opened from, nil for none
	run         *sidecar.Id
	destination uint32
	target      string
	path        string
	version     uint64
	text        string
}

// A version of a file and where a copy of it went.
type open10Place struct {
	path    string
	version uint64
	target  string
}

// Follows the disclosures in Dana's vault.
type open10Record struct {
	stack *userParStack
	notes *open6Notes
	seen  map[sidecar.Id]bool
	// how many copies the steps took of each
	copies map[open10Place]int
}

// Has Dana's phone read the vault with what both her devices filed, and answers its entries.
func (self *open10Record) entries(ctx context.Context) ([]*sidecar.RecordReadEntry, error) {
	stack := self.stack
	if err := errors.Join(flushCaseRecord(ctx, stack.writer), flushCaseRecord(ctx, stack.phoneRecord)); err != nil {
		return nil, err
	}
	reader := stack.phoneRecord.Reader()
	if err := reader.Sync(ctx, stack.vaultId); err != nil {
		return nil, err
	}
	return reader.Entries(stack.vaultId), nil
}

// Waits for the one disclosure the vault did not hold before, and fails unless it tells of want.
func (self *open10Record) next(ctx context.Context, t testing.TB, what string, want *open10Copy) {
	t.Helper()
	self.copies[open10Place{path: want.path, version: want.version, target: want.target}] += 1
	var fresh []*sidecar.RecordReadEntry
	awaitPassiveVaultT3(t, ctx, "the record of "+what, func(ctx context.Context) (bool, error) {
		entries, err := self.entries(ctx)
		if err != nil {
			return false, err
		}
		fresh = slices.DeleteFunc(entries, func(entry *sidecar.RecordReadEntry) bool {
			return entry.Header == nil || entry.Kind() != sidecar.RecordKindDisclosure || self.seen[entry.EntryId]
		})
		return len(fresh) != 0, nil
	})
	if len(fresh) != 1 {
		t.Errorf("%s left %d disclosures, want one", what, len(fresh))
	}
	for _, entry := range fresh {
		self.seen[entry.EntryId] = true
	}
	entry := fresh[len(fresh)-1]
	header, body := entry.Header.Header, &protocol.DisclosureBody{}
	if err := proto.Unmarshal(entry.Body, body); err != nil {
		t.Fatal(err)
	}
	var run []byte
	if want.run != nil {
		run = want.run.Bytes()
	}
	if sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceApprover || !bytes.Equal(header.GetRunId(), run) {
		t.Errorf("%s is filed as %+v, want Dana's own act under the run %x", what, header, run)
	}
	if body.GetAct() != sidecar.RecordDisclosureActFile || body.GetDestination() != want.destination || body.GetTarget() != want.target {
		t.Errorf("%s is recorded as act %d to %d, %q, want the file to %d, %q", what, body.GetAct(), body.GetDestination(), body.GetTarget(), want.destination, want.target)
	}
	sum, link := sha256.Sum256([]byte(want.text)), body.GetFile()
	if link.GetKind() != open10Exported || link.GetWho() != 1 || len(link.GetAgentId()) != 0 || !bytes.Equal(link.GetRepoId(), self.notes.repo.RepoId().Bytes()) ||
		link.GetPath() != want.path || link.GetVersion() != want.version || !bytes.Equal(link.GetSha256(), sum[:]) {
		t.Errorf("%s links %+v, want %s at version %d", what, link, want.path, want.version)
	}
}

// The copies Dana took out of sidecar, as the close counts them.
const open10CopyEffect = "a copy Dana took out of sidecar"

// One copy among those of the same version of a file to the same place, counted from 0.
func open10CopyKey(path string, version uint64, target string, index int) string {
	return fmt.Sprintf("%s at version %d to %s, copy %d", path, version, target, index+1)
}

// Fails where the vault holds a disclosure no step above made, or an entry of any kind with one of texts in it. The
// close of place counts each copy once more.
func (self *open10Record) end(ctx context.Context, t testing.TB, place *open6Case, texts ...string) {
	t.Helper()
	for copied, count := range self.copies {
		for index := range count {
			place.Effects().Did(open10CopyEffect, open10CopyKey(copied.path, copied.version, copied.target, index))
		}
	}
	place.Effects().Read(open10CopyEffect, func(ctx context.Context) ([]string, error) {
		entries, err := self.entries(ctx)
		keys, counts := []string{}, map[open10Place]int{}
		for _, entry := range entries {
			if entry.Header == nil || entry.Kind() != sidecar.RecordKindDisclosure {
				continue
			}
			body := &protocol.DisclosureBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				return nil, err
			}
			copied := open10Place{path: body.GetFile().GetPath(), version: body.GetFile().GetVersion(), target: body.GetTarget()}
			keys = append(keys, open10CopyKey(copied.path, copied.version, copied.target, counts[copied]))
			counts[copied] += 1
		}
		return keys, err
	})
	entries, err := self.entries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	disclosed := 0
	for _, entry := range entries {
		if entry.Header != nil && entry.Kind() == sidecar.RecordKindDisclosure {
			disclosed++
		}
		for _, text := range texts {
			if bytes.Contains(entry.Body, []byte(text)) {
				t.Errorf("an entry of the kind %v holds %q", entry.Kind(), text)
			}
		}
	}
	if disclosed != len(self.seen) || disclosed == 0 {
		t.Errorf("the vault holds %d disclosures, want the %d Dana made", disclosed, len(self.seen))
	}
}

// Fails unless the file at path is the copy that was exported.
func open10Want(t testing.TB, when, path, text string) {
	t.Helper()
	if data, err := os.ReadFile(path); err != nil || string(data) != text {
		t.Errorf("%s, %s holds %d bytes that are not the exported file's %d: %v", when, filepath.Base(path), len(data), len(text), err)
	}
}

// Shares and exports the file at path as the laptop's app shows it, by its card's or its editor's own button, and with
// inShell from her shell too, which shows no such file. The file goes whole, the app stays where it is, and the vault holds
// each copy she took and none for the sheet she closed.
func (self *userParDesk) handOver(ctx context.Context, t testing.TB, screen *userOpenScreen, repoId sidecar.Id, path, content string, press func(share bool), inShell bool) {
	t.Helper()
	const phoneApp, folderName = "Mail", "Studio"
	name, sheet := filepath.Base(path), &open10Picker{}
	screen.picker.sheet = sheet
	defer func() { screen.picker.sheet = nil }()
	before := screen.pressed(ctx, t, "look at "+name, func() {})
	take := func(what string, share bool) {
		t.Helper()
		shown := screen.pressed(ctx, t, what, func() { press(share) })
		if shown.Dirty || shown.Text != before.Text || (shown.Revision == nil) != (before.Revision == nil) || (shown.Cards == nil) != (before.Cards == nil) {
			t.Errorf("%s left %s for %s", what, before, shown)
		}
	}
	take("a Share whose sheet she closed", true)
	sheet.pick("share", phoneApp, "")
	take("Share", true)
	studio, shell := filepath.Join(t.TempDir(), folderName), filepath.Join(t.TempDir(), "shell")
	if err := errors.Join(os.Mkdir(studio, 0o700), os.Mkdir(shell, 0o700)); err != nil {
		t.Fatal(err)
	}
	sheet.pick("folder", folderName, studio)
	take("Export", false)
	sheet.check(t, name, content, "share", "share", "export")
	open10Want(t, "after Export", filepath.Join(studio, name), content)
	want := []string{fmt.Sprintf("%d %s", open10ToSheet, phoneApp), fmt.Sprintf("%d %s", open10ToFolder, folderName)}

	if inShell {
		command := self.laptop.cli.command(ctx, self.laptop.cli.executable, "open", userOpenAddress(t, self.laptop.core, repoId, path))
		command.Dir = shell
		window := startUserPar12Console(t, command, "Dana's shell")
		window.awaitText(ctx, t, "where the copy goes", name+"  "+userOpenNotHere, open10ExportsWarn, "Export to [")
		window.press(t, userPar12Enter)
		window.ended(ctx, t)
		if painted := window.painted(); !strings.Contains(painted, "Exported to ") {
			t.Errorf("ur open ended with %q", painted)
		}
		open10Want(t, "after ur open", filepath.Join(shell, name), content)
		want = append(want, fmt.Sprintf("%d shell", open10ToFolder))
	}

	userBot4Flush(ctx, t, self.laptop.writer)
	reader, targets, sum := self.reader.Reader(), []string{}, sha256.Sum256([]byte(content))
	if err := reader.Sync(ctx, self.vaultId); err != nil {
		t.Fatalf("read the vault on the other computer: %v", err)
	}
	entries, _ := reader.EntriesOfKinds(self.vaultId, 0, sidecar.RecordKindDisclosure)
	for _, entry := range entries {
		body := &protocol.DisclosureBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatal(err)
		}
		link := body.GetFile()
		if link.GetPath() != path {
			continue
		}
		if body.GetAct() != sidecar.RecordDisclosureActFile || link.GetKind() != open10Exported || link.GetWho() != 1 || len(link.GetAgentId()) != 0 ||
			!bytes.Equal(link.GetRepoId(), repoId.Bytes()) || !bytes.Equal(link.GetSha256(), sum[:]) || bytes.Contains(entry.Body, []byte(content)) {
			t.Errorf("a copy of %s is recorded as %v", path, body)
		}
		targets = append(targets, fmt.Sprintf("%d %s", body.GetDestination(), body.GetTarget()))
	}
	slices.Sort(targets)
	if !slices.Equal(targets, want) {
		t.Errorf("the vault holds the copies of %s to %q, want %q", path, targets, want)
	}
}

// The file cards a Harness's sessions showed.
type open10Lines struct {
	stateLock sync.Mutex
	lines     map[string][]string
}

// Takes a Harness's events.
func (self *open10Lines) take(event *sidecar.HarnessEvent) {
	if file := event.File(); file != nil {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.lines[event.Agent] = append(self.lines[event.Agent], file.Line())
	}
}

// Waits until the agent's session shows line as its last file card.
func (self *open10Lines) await(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent, line string) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, line+" in the session of "+agent.Name(), func(context.Context) (bool, error) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return strings.Join(self.lines[agent.Id().String()][max(0, len(self.lines[agent.Id().String()])-1):], "") == line, nil
	})
}
