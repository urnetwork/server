//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// One import's room, as the enclave provider would run it for IMP-6 to IMP-10: what it does with the approved pack
// during setup, and what it answers of the import while it runs. No deployment supplies this provider yet, so the
// product's side of it is the seam of sidecar/program_import_rooms_testhooks.go and nothing here is evidence of one.
//
// A room here runs the local model of its own host, which its sponsor's settings name for each tier, unless its case
// asks for the approved model itself (user_import_room_remote_test.go). The owner still demands the approved model's
// name in what it observes, so over a local model that one field says what was approved and not what ran.
package sidecare2e

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// One enclave of an import with the real room's daemon in it, as this test's host serves it.
type userImportRoom struct {
	world  *userImportRoomWorld
	room   *enclaveRoom
	root   string
	env    []string
	system *userImportRoomSystem
	// The room of the product's that this one hosts, nil where it is this world's own.
	product *userImportProductRoom
	// Set before served closes.
	container *sidecar.EnclaveContainer
	binding   *sidecar.EnclaveSshBinding
	served    chan struct{}
	model     *userImportRoomModel
	// The room's own way to the approved model, nil where it runs its host's local one. Set with model.
	remote *sidecar.EnrolledDirectInferTest

	stateLock sync.Mutex
	claim     sidecar.ProgramImportClaimForTest
	target    sidecar.EnclaveLifecycleTarget
	install   *sidecar.ProgramImportInstall
	trust     map[string]string
	pack      *sidecar.ProgramImportSetup
	archive   []byte
	snapshot  sidecar.ProgramSha256
	seal      sidecar.ProgramSha256
	runtime   *sidecar.ProgramSettings
	payments  *sidecar.ProgramImportPaymentsForTest
	session   *userImportRoomSession
	agentId   sidecar.Id
	runId     sidecar.Id
	// Changes with the session and with each turn's start and end.
	revision sidecar.Id
	turns    int
	// The enclave's client, noted while it runs: a stopped one's guest has none left.
	clientId sidecar.Id
}

// Edits the room's Sidecar before it starts: an import's dedicated guest, with nothing bound to it yet, unless the
// person launches an agents' enclave of their own.
func (self *userImportRoom) configure(settings *sidecar.SidecarSettings) error {
	settings.Attest.FetchBaseUrls = nil
	if err := settings.Harness.ReserveEnclaveProfile(); err != nil {
		return err
	}
	if self.world.settings.Product {
		return self.reserveProduct(settings)
	}
	if self.world.ownRooms() {
		return nil
	}
	sidecar.SetProgramImportGuestForTest(self.world.t, settings, func() *sidecar.ProgramSettings {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.runtime
	})
	return nil
}

// The session the harness runs in now.
func (self *userImportRoom) current() *userImportRoomSession {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.session
}

// Waits until the room's agents' role serves, or its guest ended.
func (self *userImportRoom) await(ctx context.Context) error {
	select {
	case <-self.served:
		return nil
	case <-self.room.done:
		return fmt.Errorf("the room's guest ended: %w", self.room.bootErr)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// The room's side of the import during setup (sidecar.ProgramImportEnclave).
type userImportRoomGuest struct {
	*sidecar.ProgramImportPublicForTest
	room *userImportRoom
}

var _ sidecar.ProgramImportEnclave = (*userImportRoomGuest)(nil)

// The import as seen from inside the room, once the room is up.
func (self *userImportRoom) guest(ctx context.Context) (sidecar.ProgramImportEnclave, error) {
	if err := self.await(ctx); err != nil {
		return nil, err
	}
	public, err := sidecar.NewProgramImportPublicForTest(ctx, self.room.guest.Sidecar())
	if err != nil {
		return nil, fmt.Errorf("the room's exits: %w", err)
	}
	return &userImportRoomGuest{ProgramImportPublicForTest: public, room: self}, nil
}

// Writes the approved pack and runs its script in the container, whose one way out is the approved network's proxy.
func (self *userImportRoomGuest) Setup(ctx context.Context, request *sidecar.ProgramImportSetup) error {
	self.room.keepPack(request)
	for name, data := range request.Pack {
		if !filepath.IsLocal(name) {
			return fmt.Errorf("the pack names %q", name)
		}
		mode := fs.FileMode(0o600)
		if slices.Contains(request.Executable, name) {
			mode = 0o700
		}
		if err := writeUserImportRoomFile(self.room.path("work/pack/"+name), data, mode); err != nil {
			return err
		}
	}
	if request.Script == "" {
		return ctx.Err()
	}
	environment, stop, err := self.openProxy(ctx, request.Network)
	if err != nil {
		return err
	}
	defer stop()
	maps.Copy(environment, request.Environment)
	_, err = self.room.exec(ctx, environment, "/bin/sh", "-c", "cd pack && exec "+request.Script)
	return err
}

// Places the approved items and the trust, then runs the image's own `ur install <harness> --gateway`.
func (self *userImportRoomGuest) Install(ctx context.Context, request *sidecar.ProgramImportInstall) error {
	for name, text := range request.Trust {
		target := self.room.path("home/" + name)
		if name == "managed-settings.json" {
			target = self.room.path("etc/claude-code/" + name)
		}
		if err := writeUserImportRoomFile(target, []byte(text), 0o600); err != nil {
			return err
		}
		// the installer merges its own entries into the harness's files, so the seal reads the trust from a copy
		if err := writeUserImportRoomFile(self.room.path("trust/"+name), []byte(text), 0o600); err != nil {
			return err
		}
	}
	for _, item := range request.Items {
		if err := self.room.place(item, request.Items, request.Command[2]); err != nil {
			return err
		}
	}
	if _, err := self.room.exec(ctx, request.Environment, request.Command...); err != nil {
		return err
	}
	// the product's own placing, as its rooms do it once `ur install` has run
	target := func(name string) string {
		if name == "managed-settings.json" {
			return self.room.path("etc/claude-code/" + name)
		}
		return self.room.path("home/" + name)
	}
	hooks := &sidecar.ProgramImportHookPlacing{Harness: request.Command[2], Home: "/home/agent", Workspace: request.Workspace, Items: request.Items,
		Pack: func(name string) ([]byte, error) { return os.ReadFile(self.room.path("work/pack/" + name)) },
		Read: func(name string) ([]byte, error) {
			data, err := os.ReadFile(target(name))
			if errors.Is(err, fs.ErrNotExist) {
				return nil, nil
			}
			return data, err
		},
		Write: func(name string, data []byte) error { return writeUserImportRoomFile(target(name), data, 0o600) },
	}
	if err := hooks.Place(); err != nil {
		return err
	}
	self.room.stateLock.Lock()
	defer self.room.stateLock.Unlock()
	self.room.install, self.room.trust = request, maps.Clone(request.Trust)
	return ctx.Err()
}

// The slash commands the import's harness has, each with the one line its file gives.
func (self *userImportRoom) commands() (map[string]string, error) {
	commands := map[string]string{}
	installed, err := filepath.Glob(self.path("home/.claude/plugins/*/commands/*.md"))
	if err != nil {
		return nil, err
	}
	own, err := filepath.Glob(self.path("home/.claude/commands/*.md"))
	if err != nil {
		return nil, err
	}
	for _, name := range append(installed, own...) {
		data, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		_, head, _ := strings.Cut(string(data), "description: ")
		line, _, _ := strings.Cut(head, "\n")
		commands["/"+strings.TrimSuffix(filepath.Base(name), ".md")] = line
	}
	return commands, nil
}

// Puts one enabled item of items where its harness finds it.
func (self *userImportRoom) place(item sidecar.ProgramImportItem, items []sidecar.ProgramImportItem, harness string) error {
	const claude = "home/.claude/"
	switch item.Kind {
	case "skill":
		// one copy, which Codex reads where it is and Claude Code through a link
		skill := self.path("home/.agents/skills/" + item.Name)
		if err := os.CopyFS(skill, os.DirFS(self.path("work/pack/"+path.Dir(item.Path)))); err != nil || harness != "claude" {
			return err
		}
		if err := os.MkdirAll(self.path(claude+"skills"), 0o700); err != nil {
			return err
		}
		return os.Symlink(skill, self.path(claude+"skills/"+item.Name))
	case "plugin":
		// a marketplace's plugin is in a folder of its name, and a pack that is one plugin is its own folder
		name, _, _ := strings.Cut(item.Name, "@")
		source := self.path("work/pack/plugins/" + name)
		if _, err := os.Stat(source); errors.Is(err, fs.ErrNotExist) {
			source = self.path("work/pack")
		}
		return os.CopyFS(self.path(claude+"plugins/"+name), os.DirFS(source))
	case "hooks":
		// placed beside sidecar's own once `ur install` has run
		return nil
	case "server":
		return self.placeServer(item)
	case "bin":
		// a pack's scripts run from its own folder, which holds them; a plugin's came with it
		return nil
	}
	// a plugin that is on brings the rest of what it holds with it
	if slices.ContainsFunc(items, func(other sidecar.ProgramImportItem) bool {
		return other.Kind == "plugin" && other.Folder == item.Folder
	}) {
		return nil
	}
	if item.Kind == "commands" && harness == "claude" {
		// a plugin that is off leaves its commands to be placed one by one, as the person's own
		data, err := os.ReadFile(self.path("work/pack/" + item.Path))
		if err != nil {
			return err
		}
		return writeUserImportRoomFile(self.path(claude+"commands/"+item.Name), data, 0o600)
	}
	return fmt.Errorf("the room places no %s of %s", item.Kind, item.Path)
}

// Adds a server that is on to Claude Code's own list, started from the pack in the container.
func (self *userImportRoom) placeServer(item sidecar.ProgramImportItem) error {
	data, err := os.ReadFile(self.path("work/pack/" + strings.TrimSuffix(item.Path, ":"+item.Name)))
	if err != nil {
		return err
	}
	var pack struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &pack); err != nil {
		return err
	}
	definition, ok := pack.Servers[item.Name]
	if !ok {
		return fmt.Errorf("the pack has no server %s", item.Path)
	}
	name := self.path("home/.claude.json")
	if data, err = os.ReadFile(name); err != nil {
		return err
	}
	settings, servers := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &settings); err != nil {
		return err
	}
	if listed := settings["mcpServers"]; listed != nil {
		if err := json.Unmarshal(listed, &servers); err != nil {
			return err
		}
	}
	servers[item.Name] = bytes.ReplaceAll(definition, []byte("${CLAUDE_PLUGIN_ROOT}"), []byte(self.path("work/pack/"+item.Folder)))
	if settings["mcpServers"], err = json.Marshal(servers); err != nil {
		return err
	}
	if data, err = json.Marshal(settings); err != nil {
		return err
	}
	return writeUserImportRoomFile(name, data, 0o600)
}

// Every settings and trust file as it stands, but the harness's own transcripts.
func (self *userImportRoomGuest) Configuration(ctx context.Context) (map[string][]byte, error) {
	files := map[string][]byte{}
	for folder, prefix := range map[string]string{"trust": "", "home": "home/", "etc": "etc/"} {
		root := self.room.path(folder)
		if err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(root, name)
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if folder == "home" && (relative == ".claude/projects" || relative == ".codex/sessions") {
					return fs.SkipDir
				}
				return nil
			}
			if !entry.Type().IsRegular() {
				return nil
			}
			data, err := os.ReadFile(name)
			files[prefix+filepath.ToSlash(relative)] = data
			return err
		}); err != nil {
			return nil, err
		}
	}
	return files, ctx.Err()
}

// Keeps the installed files, then starts the import's harness, whose run is what the owner observes from here on.
func (self *userImportRoomGuest) Snapshot(ctx context.Context, name string, seal sidecar.ProgramSha256) (sidecar.ProgramSha256, error) {
	files, err := self.Configuration(ctx)
	if err != nil {
		return sidecar.ProgramSha256{}, err
	}
	archive := &bytes.Buffer{}
	writer := tar.NewWriter(archive)
	for _, file := range slices.Sorted(maps.Keys(files)) {
		if err := writer.WriteHeader(&tar.Header{Name: file, Mode: 0o600, Size: int64(len(files[file])), Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			return sidecar.ProgramSha256{}, err
		}
		if _, err := writer.Write(files[file]); err != nil {
			return sidecar.ProgramSha256{}, err
		}
	}
	if err := writer.Close(); err != nil {
		return sidecar.ProgramSha256{}, err
	}
	snapshot := sidecar.ProgramSha256(sha256.Sum256(archive.Bytes()))
	func() {
		self.room.stateLock.Lock()
		defer self.room.stateLock.Unlock()
		self.room.archive, self.room.snapshot, self.room.seal = archive.Bytes(), snapshot, seal
	}()
	return snapshot, self.room.start(ctx)
}

// Starts the import's harness in the container and waits for the run its first hook opened.
func (self *userImportRoom) start(ctx context.Context) error {
	self.stateLock.Lock()
	harness := self.install.Command[2]
	self.stateLock.Unlock()
	session, err := self.openSession(ctx, harness)
	if err != nil {
		return err
	}
	self.stateLock.Lock()
	self.session = session
	self.stateLock.Unlock()
	core := self.room.guest.Sidecar()
	runs, err := core.Runs()
	if err != nil {
		return err
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		listed, err := runs.List(ctx)
		if err != nil {
			return err
		}
		for _, run := range listed {
			if !slices.Contains(run.SessionIds, session.id) {
				continue
			}
			agentId, err := core.ResolveAgentId(harness)
			if err != nil {
				return err
			}
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.runId, self.agentId, self.revision = run.RunId, agentId, sidecar.NewId()
			return nil
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return fmt.Errorf("the import's %s opened no run: %w", harness, ctx.Err())
		}
	}
}

// Has the import's harness take one call, as its own turn: the provider asks for the payment check first, and the
// import shows as working until the call has its answer. A subagent's call holds it at work after the harness goes on.
func (self *userImportRoom) turn(ctx context.Context, call *userFlHarnessCall) (*userFlHarnessReply, error) {
	session := self.current()
	var check func(context.Context) error
	self.stateLock.Lock()
	if self.payments != nil {
		check = self.payments.Check
	}
	self.stateLock.Unlock()
	if self.product != nil {
		check = self.productCheck()
	}
	if session == nil || check == nil {
		return nil, errors.New("the import does not run")
	}
	if err := check(ctx); err != nil {
		return nil, fmt.Errorf("the turn's payment: %w", err)
	}
	self.work(1)
	defer self.work(-1)
	reply, err := session.call(call)
	if err == nil {
		switch call.Op {
		case "aside":
			self.work(1)
		case "answer":
			self.work(-1)
		}
	}
	return reply, err
}

// Counts what the import works on. Its revision is new where it starts or stops working, not at each turn between.
func (self *userImportRoom) work(change int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	before := 0 < self.turns
	self.turns += change
	if before != (0 < self.turns) {
		self.revision = sidecar.NewId()
	}
}

// What the room's provider observes of it.
func (self *userImportRoom) observe(target sidecar.EnclaveLifecycleTarget, period string) (*sidecar.ProgramImportObservationForTest, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.target != target || self.install == nil {
		return nil, errors.New("the room holds no such import")
	}
	if self.room.state() == "deleted" {
		return self.stoppedWithLock(period), nil
	}
	if self.runId == (sidecar.Id{}) {
		return nil, errors.New("the room runs no such import")
	}
	run, err := self.room.guest.Sidecar().Runs()
	if errors.Is(err, sidecar.ErrSidecarStoreLocked) {
		// a stopping guest has signed itself out, and its machine still ends; the owner takes this for no running import
		return self.stoppedWithLock(period), nil
	}
	if err != nil {
		return nil, err
	}
	commands, err := self.commands()
	if err != nil {
		return nil, err
	}
	status := sidecar.AgentStateIdle
	if 0 < self.turns {
		status = sidecar.AgentStateWorking
	}
	return &sidecar.ProgramImportObservationForTest{
		Target: target, MemberId: self.claim.MemberId, BillingAgentId: self.claim.AgentId, Snapshot: self.snapshot, Seal: self.seal,
		Revision: self.revision, Period: period, HoldNanoUsds: map[sidecar.Id]uint64{}, Restored: true, Commands: commands,
		Tainted: run.Tainted(self.runId), GatewayOnly: true,
		// the approved model's name (this file's header)
		Agent: sidecar.HarnessManageAgent{Name: self.world.importName(self.claim.EnclaveId), Id: self.agentId, Model: self.install.Model, Run: self.runId, Status: status},
	}, nil
}

// Writes a file of the room's disk, with its folders.
func writeUserImportRoomFile(name string, data []byte, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		return err
	}
	return os.WriteFile(name, data, mode)
}

// The room host's local model: it answers each question with one line and keeps what it was asked. The scripted model
// it embeds tells the device it runs on, as the desk's does.
type userImportRoomModel struct {
	*computetest.ScriptedModel

	stateLock sync.Mutex
	calls     []*sidecar.InferCall
	// What it answers, "Read." where empty.
	text string
}

// A model that answers whatever it is asked with one text.
func newUserImportRoomModel() (*userImportRoomModel, error) {
	device, err := computetest.NewScriptedModel(nil)
	if err != nil {
		return nil, err
	}
	return &userImportRoomModel{ScriptedModel: device}, nil
}

// See sidecar.InferLocalEngine.
func (self *userImportRoomModel) Generate(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.calls = append(self.calls, call)
	}()
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventStart})
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventText, Text: self.answer()})
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventUsage, Usage: &sidecar.InferUsage{InputTokens: 10, OutputTokens: 2}})
	return ctx.Err()
}

// Has the model answer text from the next call on.
func (self *userImportRoomModel) says(text string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.text = text
}

// The text it answers with, a plain one unless the case names another.
func (self *userImportRoomModel) answer() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return cmp.Or(self.text, "Read.")
}

// How many calls the room's model answered.
func (self *userImportRoomModel) count() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.calls)
}
