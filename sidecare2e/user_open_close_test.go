//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How the cases from OPEN-6 on that run on the PAR stack end with the shared close (INTEGRATION.md 10.3,
// case_close_test.go): each version of Dana's files and whose device wrote it, each save as hers in her record, the
// statements of her network's log, what her devices showed, and the texts no service of URnetwork's may hold.
package sidecare2e

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

// Dana's devices, and what each shows, as the close names them.
const (
	open6Laptop = "laptop"
	open6Phone  = "phone"
	open6Tablet = "tablet"

	open6CardShown     = "file card"
	open6EditorShown   = "file editor"
	open6WorkShown     = "open work"
	open6TerminalShown = "terminal"
)

// A save of Dana's as her record holds it, by its file and its place among her saves of that file.
const open6SaveEffect = "a save of Dana's in her record"

// One of the cases with its qualification and its close.
type open6Case struct {
	*caseClose
	qualification *userParQualification
	stack         *userParStack
	deviceNames   map[sidecar.Id]string
	files         []*caseRepoFile
	// how often she saved each file, wherever it is
	saves map[string]int
	// what the case's steps signed after the stack's own setup, in order
	statements []string
}

// Opens a case's close, which is the first thing of its test.
func openOpen6Case(t *testing.T, caseId string, checkpoints ...string) *open6Case {
	t.Helper()
	qualification := userParQualificationFor(t, caseId, []string{"default"}, checkpoints...)
	t.Cleanup(func() { qualification.report(t) })
	return &open6Case{caseClose: newCaseClose(t, caseId, nil), qualification: qualification, deviceNames: map[sidecar.Id]string{}, saves: map[string]int{}}
}

// Runs the case on the PAR stack and closes it. adjust changes the world's settings, nil for nothing.
func (self *open6Case) run(t *testing.T, name string, models []*sidecar.InferManifestModel, adjust func(*WorldSettings),
	run func(testing.TB, context.Context, *userParStack)) {
	t.Helper()
	withUserParStackWorld(t, name, models, func(world *WorldSettings) {
		self.join(world)
		if adjust != nil {
			adjust(world)
		}
	}, func(t testing.TB, ctx context.Context, stack *userParStack) {
		self.stack = stack
		self.deviceNames[stack.core.Identity().SidecarId] = open6Laptop
		self.deviceNames[stack.phone.app.Core().Identity().SidecarId] = open6Phone
		run(t, ctx, stack)
		self.end(ctx, t)
	})
}

// The next statements the case's steps signed, each "<type> by <device>".
func (self *open6Case) signed(statements ...string) {
	self.statements = append(self.statements, statements...)
}

// An agent of Dana's is open on device, which makes its own repo.
func (self *open6Case) started(device string) { self.signed("repo_create(agent) by " + device) }

// One more device of Dana's, which her laptop admitted.
func (self *open6Case) admitted(core *sidecar.Sidecar, device string) {
	self.deviceNames[core.Identity().SidecarId] = device
	self.signed("sidecar_admit by " + open6Laptop)
}

// One more version of a file in a repo of hers, written on device.
func (self *open6Case) wrote(repo *sidecar.EvsRepo, path, device, text string) {
	index := slices.IndexFunc(self.files, func(file *caseRepoFile) bool { return file.repo.RepoId() == repo.RepoId() && file.path == path })
	if index < 0 {
		index = len(self.files)
		self.files = append(self.files, &caseRepoFile{repo: repo, path: path})
	}
	self.files[index].versions = append(self.files[index].versions, &caseFileWrite{device, len(text)})
}

// Dana saved a file: it is one change of hers in her record.
func (self *open6Case) saved(path string) { self.saves[path]++ }

// Dana saved a file of a repo on device: one version, and one change of hers in her record.
func (self *open6Case) savedTo(repo *sidecar.EvsRepo, path, device, text string) {
	self.wrote(repo, path, device, text)
	self.saved(path)
}

// Holds every service to have none of texts, each of which one of her devices showed.
func (self *open6Case) private(t testing.TB, texts ...string) {
	t.Helper()
	checkUserParPrivacy(t, self.stack.privacy, texts)
	for _, text := range texts {
		self.Plant(self.currentCapture(), open6PrivateKind(text), text)
	}
}

// The same for a text none of her devices showed, for reason.
func (self *open6Case) privateUnshown(t testing.TB, text, reason string) {
	t.Helper()
	self.private(t, text)
	self.settings.Privacy.UnshownKindReasons[open6PrivateKind(text)] = reason
}

// The name a text of Dana's goes by in the check of what stays private.
func open6PrivateKind(text string) string { return fmt.Sprintf("Dana's %.40q", text) }

// The key a file's save is counted under.
func open6SaveKey(path string, index int) string { return fmt.Sprintf("%s, save %d", path, index+1) }

// The case's last step.
func (self *open6Case) end(ctx context.Context, t testing.TB) {
	t.Helper()
	stack := self.stack
	for _, path := range slices.Sorted(maps.Keys(self.saves)) {
		stack.personChanges(ctx, t, path, self.saves[path])
		for index := range self.saves[path] {
			self.Effects().Did(open6SaveEffect, open6SaveKey(path, index))
		}
	}
	if len(self.saves) == 0 {
		if changes, err := stack.everyPersonChange(ctx, t); err != nil || len(changes) != 0 {
			t.Errorf("a case that saves nothing left %d of Dana's saves in her record: %v", len(changes), err)
		}
	} else {
		self.Effects().Read(open6SaveEffect, func(ctx context.Context) ([]string, error) {
			changes, err := stack.everyPersonChange(ctx, t)
			keys, pathCounts := []string{}, map[string]int{}
			for _, change := range changes {
				path := change.path.GetPath()
				keys = append(keys, open6SaveKey(path, pathCounts[path]))
				pathCounts[path] += 1
			}
			return keys, err
		})
	}
	self.expect(&caseNetwork{
		network: stack.team.T3Network, client: stack.laptop.Follower().Client(), deviceNames: self.deviceNames, files: self.files,
		// her record is written on every case, whatever files it has in a repo
		draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
		statements: append([]string{
			"repo_create(directory) by laptop", "repo_create(vault) by laptop", "sidecar_admit by laptop", "repo_create(agents) by laptop",
			"repo_create(agent) by laptop", "repo_create by laptop", "repo_grant by laptop",
		}, self.statements...),
	})
	self.finish(ctx, t)
}

// Keeps what a device showed for the close of the case that is running. A case that has none keeps nothing.
func open6Showed(device, what string, lines ...string) {
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Screens().Showed(device, what, strings.Join(lines, "\n"))
	}
}

// Keeps what a device's file editor showed: the file, the line about it and its text.
func open6ShowedEditor(device string, revision *sidecar.FileEditorResult, text string) {
	if revision == nil {
		open6Showed(device, open6EditorShown, text)
		return
	}
	open6Showed(device, open6EditorShown, revision.Path, revision.File().Line(), revision.ReadOnly, text)
}
