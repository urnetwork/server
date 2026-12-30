//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// WASM-14: an agent's Go app. Dana's agent on her laptop writes a small Go program into a repo of hers, builds it and runs
// it in the desktops' engine. The program has its agent's rights and no more (DESIGN-COMPUTE §58.6).
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/goappengine"
)

const (
	wasm14Folder = "apps/lanterns"
	wasm14Orders = "Forty paper lanterns for the courtyard.\nTen lanterns for the harbor.\n"
	// what one run adds to the count
	wasm14Count = "2 lanterns\n"
	// what the program and the changed one say at their end
	wasm14Said  = "The orders are counted."
	wasm14Again = "The orders are counted anew."
)

// Counts the orders beside it, and tries the internet and the computer's own files. SAID is filled in.
const wasm14Program = `package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/urnetwork/sidecar/ur"
)

//go:wasmexport ur_start
func urStart() { ur.StandinStart(count) }

func main() {}

func came(err error) string {
	switch {
	case err == nil:
		return "yes"
	case errors.Is(err, ur.ErrRefused):
		return "refused"
	}
	return "no"
}

func count() {
	orders, _, err := ur.ReadFile("orders.txt")
	if err != nil {
		fmt.Println("no orders:", err)
		return
	}
	counts, version, err := ur.ReadFile("count.txt")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Println("no counts:", err)
		return
	}
	counts = fmt.Appendf(counts, "%d lanterns\n", strings.Count(string(orders), "lanterns"))
	_, err = ur.WriteFile("count.txt", counts, version)
	fmt.Println("kept:", came(err))
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, err = ur.DialContext(ctx, "tcp", "203.0.113.72:80")
	fmt.Println("dialled:", came(err))
	_, err = os.ReadFile("/etc/passwd")
	fmt.Println("read the computer:", came(err))
	fmt.Println("SAID")
}
`

var wasm14Built = regexp.MustCompile(`sha256: ([0-9a-f]{64})`)

// The program that says said at its end.
func wasm14Source(said string) string {
	return strings.Replace(wasm14Program, "SAID", said, 1)
}

// Compiles the main.go of the folder it is given with the installed Go, in the place of the apps' own compiler. Safe for
// concurrent use.
type wasm14Builder struct {
	// Sidecar's own module, which has the ur that the program imports
	root       string
	buildCount atomic.Int64
}

// A builder whose first build is behind it: that one compiles Go's library, for longer than an agent's turn.
func newWasm14Builder(t *testing.T) *wasm14Builder {
	t.Helper()
	locate := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "github.com/urnetwork/sidecar")
	locate.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	root, err := locate.Output()
	if err != nil {
		t.Fatalf("locate Sidecar's source: %v", err)
	}
	// the go command knows a folder by its real path, and passes over an overlay that names another
	resolved, err := filepath.EvalSymlinks(strings.TrimSpace(string(root)))
	if err != nil {
		t.Fatal(err)
	}
	self := &wasm14Builder{root: resolved}
	if _, err := self.compile(t.Context(), []byte(wasm14Source("The first build."))); err != nil {
		t.Fatal(err)
	}
	return self
}

func (self *wasm14Builder) compile(ctx context.Context, source []byte) ([]byte, error) {
	directory, err := os.MkdirTemp("", "ur-wasm14-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(directory)
	program, overlayPath, built := filepath.Join(directory, "main.go"), filepath.Join(directory, "overlay.json"), filepath.Join(directory, "app.wasm")
	// the program stands in Sidecar's module for the compiler alone
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {filepath.Join(self.root, "goapptestprogram", "main.go"): program}})
	if err := errors.Join(err, os.WriteFile(program, source, 0o600), os.WriteFile(overlayPath, overlay, 0o600)); err != nil {
		return nil, err
	}
	command := exec.CommandContext(ctx, "go", "build", "-overlay", overlayPath, "-tags", "ur_standin", "-buildmode", "c-shared", "-ldflags", "-s -w", "-o", built, "./goapptestprogram")
	command.Dir, command.Env = self.root, append(os.Environ(), "GOPROXY=off", "GOSUMDB=off", "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0")
	if output, err := command.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("compile the Go app: %w\n%s", err, output)
	}
	return os.ReadFile(built)
}

// See sidecar.GoAppBuilder.
func (self *wasm14Builder) BuildGoApp(ctx context.Context, run *sidecar.GoAppBuildRun) (*sidecar.GoAppBuilt, error) {
	self.buildCount.Add(1)
	source, err := fs.ReadFile(run.Source, "main.go")
	if err != nil {
		return nil, err
	}
	file, err := self.compile(ctx, source)
	if err != nil {
		return nil, err
	}
	return &sidecar.GoAppBuilt{File: file, GoVersion: runtime.Version(), Modules: []string{"ur.device", "ur.evs"}}, nil
}

// See sidecar.GoAppBuilder: nothing is downloaded before a build.
func (self *wasm14Builder) GoAppToolchain() (string, int64) { return runtime.Version(), 0 }

// The Go app's folder in Dana's repo, and the count that its runs keep there.
type wasm14World struct {
	*hstr17World
	// what the file with the count holds by now, and its version, which is the repo's newest until the first run writes it
	count   string
	version uint64
}

// The turn in which a strong agent files what it understood of prompt. Every prompt that writes, builds or runs anything
// needs one of its own (DESIGN-COMPUTE §35.6, QD-2024).
func wasm14Plan(t testing.TB, prompt string) *hstr16Turn {
	t.Helper()
	plan, args := userParPlan(t, "", prompt), map[string]any{}
	if err := json.Unmarshal([]byte(plan.Arguments), &args); err != nil {
		t.Fatal(err)
	}
	return &hstr16Turn{calls: []*hstr16Call{hstr16Tool(plan.Name, args)}}
}

// One go_run of file by agent, in a turn that starts no program and asks Dana nothing.
func (self *wasm14World) runsApp(ctx context.Context, t testing.TB, agent *hstr16Agent, prompt string, call *hstr16Call, before ...*hstr16Turn) *userToolCall {
	t.Helper()
	quiet := holdUserBot1NoProcess(t)
	turn := agent.runs(ctx, prompt, append(before, &hstr16Turn{calls: []*hstr16Call{call}}, &hstr16Turn{text: "It ran."})...)
	if !quiet.release(t) {
		t.Error("a run of the Go app started a program on the laptop")
	}
	if len(turn.parked) != 0 {
		t.Errorf("the Go app's run asked Dana %d questions", len(turn.parked))
	}
	return turn.call(t, call.id)
}

// Holds the count that Dana's phone reads to one more run's line, written by agent's own run, tainted as that run is.
func (self *wasm14World) counted(ctx context.Context, t testing.TB, agent *hstr16Agent) {
	t.Helper()
	self.count += wasm14Count
	path := wasm14Folder + "/count.txt"
	if file := userStoreAwaitPathVersion(ctx, t, self.phone.app.GetEvs(), self.repo, path, int64(self.version)+1); string(file.Data) != self.count {
		t.Fatalf("Dana's phone reads the count %q, want %q", file.Data, self.count)
	}
	info := self.readCount(ctx, t)
	provenance := info.Provenance
	if provenance == nil || provenance.State != sidecar.EvsProvenanceVerified || provenance.AgentId == nil || *provenance.AgentId != agent.Id() ||
		provenance.Tainted != agent.Run().Tainted() || info.SignerSidecarId != self.desk.core.Identity().SidecarId {
		t.Errorf("the count is signed as %+v, want %s's own in a run that is tainted: %t", provenance, agent.Name(), agent.Run().Tainted())
	}
	self.version = info.Version
}

// The count as Dana's phone reads it now, which must be the last one.
func (self *wasm14World) readCount(ctx context.Context, t testing.TB) *sidecar.EvsFileInfo {
	t.Helper()
	var body bytes.Buffer
	info, err := self.phone.app.Core().EvsClient().Repo(self.repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: wasm14Folder + "/count.txt", Fresh: true, Provenance: true}, &body)
	if err != nil || info == nil || body.String() != self.count {
		t.Fatalf("the phone reads the count %q, want %q: %v", body.String(), self.count, err)
	}
	return info
}

// Holds what a run printed: whether it kept its count, no way out, none of the laptop's files, and its last words.
func requireWasm14Said(t testing.TB, result *userToolCall, kept string, said string) {
	t.Helper()
	for _, want := range []string{"It ended well.", "kept: " + kept, "dialled: refused", "read the computer: no", said} {
		if result.failed || !strings.Contains(result.text, want) {
			t.Fatalf("the Go app's run answers %q, want %q in it", result.text, want)
		}
	}
}

// WASM-14. Dana's agent builds and runs a Go app. Its file is refused once its source is another, a run of an agent that
// may not write keeps nothing, and one of an agent that read her letter leaves its taint on what it writes.
func TestE2eUserWasm14(t *testing.T) {
	builder := newWasm14Builder(t)
	settings := hstr17Settings("dana-go-app")
	settings.Case, settings.Close = "WASM-14", "WASM-14"
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		world.closing.staysHome = true
		self := &wasm14World{hstr17World: openHstr17(ctx, t, world, map[string]string{wasm14Folder + "/go.mod": "module lanterns\n\ngo 1.27\n", wasm14Folder + "/orders.txt": wasm14Orders})}
		self.version = self.versions[wasm14Folder+"/orders.txt"]
		core := world.desk.core
		apps, err := core.GoApps()
		if err != nil {
			t.Fatal(err)
		}
		apps.SetHost(&sidecar.GoAppsHost{Builder: builder,
			Engine: goappengine.NewDesktopEngine(apps.Context(), &goappengine.DesktopArgs{NetworkId: core.NetworkId, StateDirectory: t.TempDir()})})

		folder := map[string]any{"repo": self.values["repo"], "path": wasm14Folder}
		run := func(sha256 string) *hstr16Call {
			return hstr16Tool(sidecar.HarnessToolGoRun, map[string]any{"repo": self.values["repo"], "path": wasm14Folder, "sha256": sha256})
		}
		write := func(source string, version uint64) *hstr16Call {
			return hstr16Tool(sidecar.HarnessToolEvsWrite, map[string]any{"repo": self.values["repo"], "path": wasm14Folder + "/main.go", "content": source, "base_version": version})
		}
		agent := self.room.start(ctx, hstr16Strong)
		builds := func(prompt string, before ...*hstr16Turn) (*userToolTurn, string) {
			t.Helper()
			build := hstr16Tool(sidecar.HarnessToolGoBuild, folder)
			turns := append([]*hstr16Turn{wasm14Plan(t, prompt)}, before...)
			turn := agent.runs(ctx, prompt, append(turns, &hstr16Turn{calls: []*hstr16Call{build}}, &hstr16Turn{text: "It is built."})...)
			result := turn.call(t, build.id)
			found := wasm14Built.FindStringSubmatch(result.text)
			if result.failed || found == nil || len(turn.parked) != 0 {
				t.Fatalf("go_build answers %q and asked Dana %d questions", result.text, len(turn.parked))
			}
			return turn, found[1]
		}
		refused := func(prompt string, sha256 string, want string) {
			t.Helper()
			if result := self.runsApp(ctx, t, agent, prompt, run(sha256), wasm14Plan(t, prompt)); !result.failed || !strings.Contains(result.text, want) {
				t.Errorf("a run of a file that isn't the source's answers %q, want %q", result.text, want)
			}
		}

		// 1. The agent writes the program, builds it and runs that file, as itself and with no taint
		made := write(wasm14Source(wasm14Said), 0)
		turn, first := builds("Count the lantern orders.", &hstr16Turn{calls: []*hstr16Call{made}})
		var written struct {
			Version uint64 `json:"version"`
		}
		// a new file takes the repo's next version (§11.7)
		if result := turn.call(t, made.id); result.failed || json.Unmarshal(result.details, &written) != nil || written.Version != self.version+1 {
			t.Fatalf("writing the program answers %q with %s, want version %d", result.text, result.details, self.version+1)
		}
		// and so does the file that go_build keeps beside the source, which the count's first version comes after
		self.version = written.Version + 1
		requireWasm14Said(t, self.runsApp(ctx, t, agent, "Run it.", run(first), wasm14Plan(t, "Run it.")), "yes", wasm14Said)
		if agent.Run().Tainted() {
			t.Error("a Go app that read Dana's own files tainted its agent")
		}
		self.counted(ctx, t, agent)

		// 2. With its source changed the old file is refused, before the next build and after it
		changed := write(wasm14Source(wasm14Again), written.Version)
		if turn := agent.runs(ctx, "Say that it is new.", wasm14Plan(t, "Say that it is new."), &hstr16Turn{calls: []*hstr16Call{changed}}, &hstr16Turn{text: "I changed it."}); turn.call(t, changed.id).failed {
			t.Fatalf("changing the program answers %q", turn.call(t, changed.id).text)
		}
		refused("Run the old one.", first, "the source changed since this file was built")
		_, second := builds("Build the new one.")
		if second == first {
			t.Fatal("two programs were built into one file")
		}
		refused("Run the first file.", first, "is another one")
		self.readCount(ctx, t)
		requireWasm14Said(t, self.runsApp(ctx, t, agent, "Run the new file.", run(second), wasm14Plan(t, "Run the new file.")), "yes", wasm14Again)
		self.counted(ctx, t, agent)

		// 3. An agent that may only read runs the same file, which then can't write either
		reader := self.room.start(ctx, hstr16Strong, sidecar.AgentToolWorkPlan, sidecar.HarnessToolEvsList, sidecar.HarnessToolEvsRead, sidecar.HarnessToolGoRun)
		requireWasm14Said(t, self.runsApp(ctx, t, reader, "Count without keeping it.", run(second), wasm14Plan(t, "Count without keeping it.")), "refused", wasm14Again)
		if info := self.readCount(ctx, t); info.Version != self.version {
			t.Errorf("an agent without a right to write left version %d of the count", info.Version)
		}

		// 4. An agent that read Dana's letter runs it by ur: the words are marked, and what the Go app writes is tainted
		weak := self.room.start(ctx, hstr16Weak)
		letter, tainted := hstr16Ur("ur mail read "+self.values["mail"]), hstr16Ur("ur go run "+self.values["url"]+"/"+wasm14Folder+" --sha256 "+second)
		requireWasm14Said(t, self.runsApp(ctx, t, weak, "Read the letter and count again.", tainted, &hstr16Turn{calls: []*hstr16Call{letter}}), "yes", wasm14Again)
		if !weak.Run().Tainted() || !strings.Contains(weak.toolText(tainted.id), sidecar.HarnessUntrustedBegin) {
			t.Errorf("after the letter the run is tainted: %t, and its model read the Go app's words as %q", weak.Run().Tainted(), weak.toolText(tainted.id))
		}
		self.counted(ctx, t, weak)
		if count := builder.buildCount.Load(); count != 2 {
			t.Errorf("the laptop built %d times, want once for each go_build", count)
		}

		private := map[string]string{"a letter's text": hstr17Letter, "a Go app's words": wasm14Again}
		world.closing.plant(private)
		private["the orders"] = strings.TrimSpace(wasm14Orders)
		world.requirePrivate(t, private)
		world.closing.costsNothing(0, "the agent's own model")
		world.closing.asksThePerson(t)
	})
}
