//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The stand-in the TMPL-1 to TMPL-5 companions run on. The product has no code yet that offers a person's repository
// to a preview, checks it out in the agents' enclave, runs the release's tools there or pushes a branch, so those four
// jobs are done here: on the fake git host, with tools that read the files they are given and answer in the real
// tools' formats. Every plan, approval, claim, verdict and refusal is the product's own. A test on this stand-in is
// never the whole case, and prints no qualification line.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	tmplInstallRunner = "build1"
	tmplInstallApi    = "acme/api"
	// Files a person has and no service of URnetwork may ever hold.
	tmplInstallCanary = "canary-upload-name"
)

// One attempt of the agent in the enclave: what it leaves of the tree it was given.
type tmplInstallFix func(tree map[string]string)

// The repository's reader, the enclave's guest and the connection it pushes with.
type tmplInstallHost struct {
	git    *computetest.FakeGitHost
	client *computetest.FakeGitClient

	stateLock  sync.Mutex
	runnerId   sidecar.Id
	approved   map[sidecar.Id][]byte
	receipts   map[sidecar.Id]sidecar.ProgramTemplateResult
	deliveries []*sidecar.ProgramTemplateDelivery
	// files a repository's checks leave behind in the checkout
	stray map[string]map[string]string
	// the tool whose output stops half way
	broken string
	// by schedule, and an agent with no script leaves its tree as it is
	fixes    map[sidecar.Id][]tmplInstallFix
	requests map[sidecar.Id][]sidecar.ProgramTemplateFixRequest
	reviews  map[sidecar.Id][]*sidecar.ProgramTemplateRunReview
	// checkouts not closed yet, by schedule or, for a first run, by its entry
	open map[sidecar.Id]int
}

// A git host with acme's repositories and Dana's connection to it.
func newTmplInstallHost(t testing.TB, repositories map[string]map[string]string) *tmplInstallHost {
	t.Helper()
	git := newWorldGitHost(t, nil, "dana")
	if err := git.AddAccount(&computetest.FakeGitAccountArgs{Login: "acme", Organization: true, Owners: []string{"dana"}}); err != nil {
		t.Fatal(err)
	}
	git.ScriptCi("", "", func(context.Context, *computetest.FakeGitCiJob) (*computetest.FakeGitCiResult, error) {
		return &computetest.FakeGitCiResult{Conclusion: computetest.FakeGitCiSuccess}, nil
	})
	for _, name := range slices.Sorted(maps.Keys(repositories)) {
		owner, repository, _ := strings.Cut(name, "/")
		if err := git.AddRepository(t.Context(), &computetest.FakeGitRepositoryArgs{Owner: owner, Name: repository, Private: true, Files: repositories[name]}); err != nil {
			t.Fatal(err)
		}
	}
	return &tmplInstallHost{git: git, client: newWorldGitClient(t, git, "dana", nil), approved: map[sidecar.Id][]byte{}, receipts: map[sidecar.Id]sidecar.ProgramTemplateResult{},
		stray: map[string]map[string]string{}, fixes: map[sidecar.Id][]tmplInstallFix{}, requests: map[sidecar.Id][]sidecar.ProgramTemplateFixRequest{}, reviews: map[sidecar.Id][]*sidecar.ProgramTemplateRunReview{}, open: map[sidecar.Id]int{}}
}

// Names the stand-in in a device's own settings, and runs its schedules and its agents on the calendar the tests move.
// A device whose settings name no clock keeps the services' own time, without which they refuse what it signs.
func (self *tmplInstallHost) configure(settings *sidecar.SidecarSettings) {
	program := sidecar.DefaultProgramSettings()
	if settings.Program != nil {
		copied := *settings.Program
		program = &copied
	}
	program.TemplateHost = self
	program.SetScheduleClockForTest(settings.Clock)
	settings.Harness.SetClockForTest(settings.Clock)
	settings.Clock = nil
	settings.Program = program
}

// Dana's desktop with its app, its terminal and its schedules, whose runs it hosts, and what her git host holds.
type tmplInstallDesk struct {
	*userReviewDesk
	host    *tmplInstallHost
	notices chan sidecar.ProgramScheduleNotice
}

// Opens a world with computerCount of Dana's computers and her phone, the first of which is the enclave's runner.
func withTmplInstallDesk(t *testing.T, computerCount int, repositories map[string]map[string]string, run func(testing.TB, context.Context, *tmplInstallDesk)) {
	t.Helper()
	requireUserSdkFixture(t)
	host := newTmplInstallHost(t, repositories)
	withUserReviewSetup(t, computerCount, &userReviewSetup{device: host.configure}, func(t testing.TB, ctx context.Context, mail *userReviewMailbox) {
		desktop := mail.mailbox.Reader
		core := desktop.Sidecar()
		networkId := core.Identity().NetworkId
		if _, err := core.EvsClient().Repo(mail.vault).Write(ctx, &sidecar.EvsWriteArgs{Path: userBot5VaultPath, Content: strings.NewReader(userBot5VaultNote), Size: int64(len(userBot5VaultNote))}); err != nil {
			t.Fatal(err)
		}
		desk := &tmplInstallDesk{host: host, notices: make(chan sidecar.ProgramScheduleNotice, 64), userReviewDesk: &userReviewDesk{userReviewMailbox: mail,
			writer: userProgramWriter(ctx, t, desktop), answers: userBot5ApprovalReplica(ctx, t, mail.app, desktop, mail.vault), harness: userProgramHarness(t, core, mail.model)}}
		desk.terminal = newUserReviewTerminal(t, ctx, mail.directory, "runner", core)
		host.stateLock.Lock()
		host.runnerId = core.Identity().SidecarId
		host.stateLock.Unlock()
		remove, err := desk.terminal.daemon.HostReportedProgramSchedulesForTest(networkId, func(notice sidecar.ProgramScheduleNotice) {
			select {
			case desk.notices <- notice:
			case <-ctx.Done():
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		defer remove()
		// The daemon's record component sends what the desktop signs as it goes. A world's device has no such component.
		pushing, stop := context.WithCancel(ctx)
		var pushes sync.WaitGroup
		pushes.Go(func() { desk.writer.Run(pushing) })
		defer pushes.Wait()
		defer stop()
		run(t, ctx, desk)
		checkUserReviewPrivate(t, mail.world, map[string]string{"a line of the person's source": tmplInstallCanary, "the person's repository": tmplInstallApi})
	})
}

func (self *tmplInstallHost) TemplateDecision(ctx context.Context, runner, entry, approval sidecar.Id) ([]byte, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	action := self.approved[approval]
	if action == nil || runner != self.runnerId || entry == (sidecar.Id{}) {
		return nil, sidecar.ErrProgramStandingNotCovered
	}
	return bytes.Clone(action), ctx.Err()
}

func (self *tmplInstallHost) TemplateRepository(ctx context.Context, repository, task string) (*sidecar.ProgramTemplateRepository, error) {
	files, err := self.git.Files(ctx, repository, "main")
	if err != nil || task == "" {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	head, err := self.git.Head(ctx, repository, "main")
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return &sidecar.ProgramTemplateRepository{Base: head, Files: files, Model: irevWorker, Zone: "UTC", RunnerId: self.runnerId, Runner: tmplInstallRunner, Hosted: true, Actions: true,
		ReleaseTool: func(tool, version string) (sidecar.ProgramSha256, bool) {
			return sha256.Sum256([]byte(tool + " " + version)), true
		},
		Installed: func(ctx context.Context, program, schedule sidecar.Id, release string) (*sidecar.ProgramTemplateResult, error) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			for _, receipt := range self.receipts {
				if receipt.Program == program && receipt.Schedule == schedule && release != "" {
					return &receipt, ctx.Err()
				}
			}
			return nil, ctx.Err()
		},
		OpenChecks: func(ctx context.Context, scope sidecar.ProgramTemplateRunScope) (sidecar.ProgramTemplateRunWorkspace, error) {
			if scope.Repository != repository || scope.Base != head {
				return nil, sidecar.ErrProgramTemplateUnavailable
			}
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.open[scope.ScheduleId]++
			return &tmplInstallRun{tmplInstallTools: tmplInstallTools{host: self, holder: scope.ScheduleId}, scope: scope, base: files}, ctx.Err()
		},
	}, ctx.Err()
}

func (self *tmplInstallHost) TemplateWorkspace(ctx context.Context, runner sidecar.Id, repository, base string, entry sidecar.Id) (sidecar.ProgramTemplateWorkspace, error) {
	files, err := self.git.Files(ctx, repository, base)
	if err != nil {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if runner != self.runnerId || entry == (sidecar.Id{}) {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	self.open[entry]++
	return &tmplInstallCheckout{tmplInstallTools: tmplInstallTools{host: self, holder: entry}, repository: repository, entry: entry, files: files, changed: map[string]string{}}, ctx.Err()
}

// The release's tools as the runner holds them: their verified bytes, and one run of a check over a tree.
type tmplInstallTools struct {
	host   *tmplInstallHost
	holder sidecar.Id
}

func (self tmplInstallTools) Tool(ctx context.Context, tool, version string) (io.ReadCloser, sidecar.ProgramSha256, error) {
	name := tool + " " + version
	return io.NopCloser(strings.NewReader(name)), sha256.Sum256([]byte(name)), ctx.Err()
}

func (self tmplInstallTools) check(ctx context.Context, check sidecar.ProgramTemplateCheck, pin sidecar.ProgramSha256, env map[string]string, tree map[string]string) ([]byte, int, error) {
	if pin != sha256.Sum256([]byte(check.Tool+" "+check.Version)) || env["DO_NOT_TRACK"] != "1" || env["GOTOOLCHAIN"] != "local" {
		return nil, 1, sidecar.ErrProgramTemplateUnavailable
	}
	output, exit := tmplInstallOutput(check, tree)
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	if check.Tool == self.host.broken {
		// killed while it wrote its first finding
		output, exit = []byte(`{"code":"SA4006","severity":"error","location":{"file":"api/us`), 0
	}
	return output, exit, ctx.Err()
}

func (self tmplInstallTools) Close() error {
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	self.host.open[self.holder]--
	return nil
}

// The first run's checkout, for one schedule entry.
type tmplInstallCheckout struct {
	tmplInstallTools
	repository string
	entry      sidecar.Id
	files      map[string]string
	changed    map[string]string
}

func (self *tmplInstallCheckout) Receipt(ctx context.Context) (*sidecar.ProgramTemplateResult, error) {
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	if receipt, ok := self.host.receipts[self.entry]; ok {
		return &receipt, ctx.Err()
	}
	return nil, ctx.Err()
}

func (self *tmplInstallCheckout) Prepare(ctx context.Context, files map[string]string) error {
	maps.Copy(self.changed, files)
	maps.Copy(self.files, files)
	return ctx.Err()
}

func (self *tmplInstallCheckout) Check(ctx context.Context, check sidecar.ProgramTemplateCheck, verified sidecar.ProgramSha256, environment map[string]string) ([]byte, int, error) {
	return self.check(ctx, check, verified, environment, self.files)
}

// What stands changed in the checkout: the files it was given, a lock line for each tool, and whatever the checks left.
func (self *tmplInstallCheckout) Changes(ctx context.Context) (map[string]string, error) {
	changed := maps.Clone(self.changed)
	if sums := self.files["go.sum"]; sums != "" {
		changed["go.sum"] = sums + tmplInstallSum("lint.example/tool", "v1.0.0")
	}
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	maps.Copy(changed, self.host.stray[self.repository])
	return changed, ctx.Err()
}

// Pushes the reviewed files with the person's connection and opens the pull request, once for each entry.
func (self *tmplInstallCheckout) Deliver(ctx context.Context, delivery *sidecar.ProgramTemplateDelivery) error {
	if receipt, err := self.Receipt(ctx); err != nil || receipt != nil {
		return sidecar.ErrProgramVersionConflict
	}
	if !delivery.Parked {
		clone, client := self.entry.String(), self.host.client
		if _, err := client.Clone(ctx, self.repository, clone); err != nil {
			return err
		}
		if _, err := client.Commit(ctx, clone, delivery.Title, delivery.Files); err != nil {
			return err
		}
		if _, err := client.Git(ctx, clone, "push", "--quiet", "origin", "HEAD:refs/heads/"+delivery.Branch); err != nil {
			return err
		}
		if _, err := self.host.git.OpenPull(ctx, &computetest.FakeGitPullArgs{Repository: self.repository, Author: "dana", Title: delivery.Title, Head: delivery.Branch, Draft: delivery.Draft}); err != nil {
			return err
		}
	}
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	self.host.receipts[self.entry] = delivery.Result
	self.host.deliveries = append(self.host.deliveries, delivery)
	return ctx.Err()
}

// One scheduled run's private checkout. It has no way to push.
type tmplInstallRun struct {
	tmplInstallTools
	scope sidecar.ProgramTemplateRunScope
	base  map[string]string
}

func (self *tmplInstallRun) Base(ctx context.Context) (*sidecar.ProgramTemplateRunBase, error) {
	return &sidecar.ProgramTemplateRunBase{Scope: self.scope, Files: maps.Clone(self.base)}, ctx.Err()
}

func (self *tmplInstallRun) Meter(ctx context.Context, scope sidecar.ProgramTemplateRunScope) (uint64, int, error) {
	if scope != self.scope {
		return 0, 0, sidecar.ErrProgramStandingNotCovered
	}
	return 500_000_000, 20, ctx.Err()
}

func (self *tmplInstallRun) CheckTree(ctx context.Context, tree map[string]string, check sidecar.ProgramTemplateCheck, pin sidecar.ProgramSha256, env map[string]string) ([]byte, int, error) {
	return self.check(ctx, check, pin, env, tree)
}

func (self *tmplInstallRun) Fix(ctx context.Context, request sidecar.ProgramTemplateFixRequest) (map[string]string, error) {
	tree := maps.Clone(self.base)
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	schedule := self.scope.ScheduleId
	self.host.requests[schedule] = append(self.host.requests[schedule], request)
	if fixes := self.host.fixes[schedule]; 0 < len(fixes) {
		fixes[0](tree)
		self.host.fixes[schedule] = fixes[1:]
	}
	return tree, ctx.Err()
}

// A new test fails on the base where it calls what only the candidate has.
func (self *tmplInstallRun) RegressionFailures(ctx context.Context, base, candidate map[string]string) (map[string]bool, error) {
	failed := map[string]bool{}
	declared := tmplInstallTests(base)
	for name, body := range tmplInstallTests(candidate) {
		if _, exists := declared[name]; exists {
			continue
		}
		for _, call := range tmplInstallCall.FindAllStringSubmatch(body, -1) {
			if tmplInstallDeclares(candidate, call[1]) && !tmplInstallDeclares(base, call[1]) {
				failed[name] = true
			}
		}
	}
	return failed, ctx.Err()
}

func (self *tmplInstallRun) FinishEvidence(ctx context.Context, base, candidate map[string]string) (sidecar.ProgramTemplateFinishEvidence, error) {
	return sidecar.ProgramTemplateFinishEvidence{}, ctx.Err()
}

func (self *tmplInstallRun) Retain(ctx context.Context, scope sidecar.ProgramTemplateRunScope, review *sidecar.ProgramTemplateRunReview) error {
	if scope != self.scope {
		return sidecar.ErrProgramStandingNotCovered
	}
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	self.host.reviews[scope.ScheduleId] = append(self.host.reviews[scope.ScheduleId], review)
	return ctx.Err()
}

var (
	tmplInstallTest = regexp.MustCompile(`(?ms)^func (Test\w+)\(t \*testing\.T\) \{\n(.*?)^\}`)
	tmplInstallFunc = regexp.MustCompile(`(?m)^func ([a-z]\w*)\(`)
	tmplInstallCall = regexp.MustCompile(`\b([A-Za-z]\w*)\(`)
)

// The Go tests of a tree with their bodies, by the id `go test -json` gives each.
func tmplInstallTests(tree map[string]string) map[string]string {
	tests := map[string]string{}
	for name, text := range tree {
		if strings.HasSuffix(name, "_test.go") {
			for _, found := range tmplInstallTest.FindAllStringSubmatch(text, -1) {
				tests["api.example/"+path.Dir(name)+"/"+found[1]] = found[2]
			}
		}
	}
	return tests
}

func tmplInstallDeclares(tree map[string]string, name string) bool {
	for file, text := range tree {
		if strings.HasSuffix(file, ".go") && strings.Contains(text, "\nfunc "+name+"(") {
			return true
		}
	}
	return false
}

// What a check's real tool prints over a tree, and its exit code. The Go linters and the test runners read the files;
// the other languages' linters find nothing in the few lines the tests give them.
func tmplInstallOutput(check sidecar.ProgramTemplateCheck, tree map[string]string) ([]byte, int) {
	encode := func(value any) []byte {
		raw, err := json.Marshal(value)
		if err != nil {
			panic(err)
		}
		return append(raw, '\n')
	}
	switch check.Reader {
	case "golangci":
		return tmplInstallLint(check, tree, encode)
	case "deadcode":
		return tmplInstallDead(tree, encode), 0
	case "test2json":
		var events bytes.Buffer
		tests := tmplInstallTests(tree)
		packages := map[string]bool{}
		for _, id := range slices.Sorted(maps.Keys(tests)) {
			event := map[string]string{"Action": "run", "Package": path.Dir(id), "Test": path.Base(id)}
			packages[path.Dir(id)] = true
			events.Write(encode(event))
			event["Action"] = "pass"
			if strings.Contains(tests[id], "t.Skip(") {
				event["Action"] = "skip"
			}
			events.Write(encode(event))
		}
		for _, name := range slices.Sorted(maps.Keys(packages)) {
			events.Write(encode(map[string]string{"Action": "pass", "Package": name}))
		}
		return events.Bytes(), 0
	case "junit", "nextest":
		name := map[string]string{"pytest": "test_report", "cargo-nextest": "counts"}[check.Tool]
		return fmt.Appendf(nil, `<testsuites><testsuite name="all" tests="1"><testcase classname="acme" name=%q></testcase></testsuite></testsuites>`, name), 0
	case "vitest":
		return []byte(`{"testResults":[{"name":"web/list.test.ts","assertionResults":[{"fullName":"lists users","status":"passed","retryCount":0}]}]}`), 0
	}
	return []byte(map[string]string{"biome": `{"diagnostics":[]}`, "violations": `{"summary":{"violations":[]}}`, "pyright": `{"generalDiagnostics":[]}`,
		"json": `[]`, "eslint": `[]`, "cargo": `{"reason":"build-finished","success":true}`, "cargo-deny": `{"type":"summary","fields":{}}`, "import-linter": "Contracts: 1 kept, 0 broken.\n"}[check.Reader]), 0
}

// errcheck over the tree, as its .golangci.yml sets it, with golangci-lint's own display caps unless the command
// turns them off. It ends 1 on a finding.
func tmplInstallLint(check sidecar.ProgramTemplateCheck, tree map[string]string, encode func(any) []byte) ([]byte, int) {
	type position struct {
		Filename     string
		Line, Column int
	}
	type issue struct {
		FromLinter, Text string
		SourceLines      []string
		Pos              position
	}
	issues := []issue{}
	if check.Tool == "golangci-lint" && !strings.Contains(tree[".golangci.yml"], "disable:") {
		for _, name := range slices.Sorted(maps.Keys(tree)) {
			if !strings.HasSuffix(name, ".go") {
				continue
			}
			for i, line := range strings.Split(tree[name], "\n") {
				if strings.HasPrefix(line, "\tos.Remove(") && !strings.Contains(line, "//nolint:errcheck") {
					issues = append(issues, issue{FromLinter: "errcheck", Text: "Error return value of `os.Remove` is not checked", SourceLines: []string{line}, Pos: position{Filename: name, Line: i + 1, Column: 11}})
				}
			}
		}
	}
	if !slices.Contains(check.Command, "--max-same-issues=0") && 3 < len(issues) {
		issues = issues[:3]
	}
	if !slices.Contains(check.Command, "--max-issues-per-linter=0") && 50 < len(issues) {
		issues = issues[:50]
	}
	exit := 0
	if 0 < len(issues) {
		exit = 1
	}
	return encode(map[string]any{"Issues": issues, "Report": map[string]any{}}), exit
}

// The unexported functions nothing in the tree calls. deadcode ends 0 whatever it finds.
func tmplInstallDead(tree map[string]string, encode func(any) []byte) []byte {
	type function struct {
		Name     string
		Position struct {
			File      string
			Line, Col int
		}
	}
	type unit struct {
		Name, Path string
		Funcs      []function
	}
	all := strings.Join(slices.Collect(maps.Values(tree)), "\n")
	var units []unit
	for _, name := range slices.Sorted(maps.Keys(tree)) {
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		var found []function
		for _, match := range tmplInstallFunc.FindAllStringSubmatchIndex(tree[name], -1) {
			called := tree[name][match[2]:match[3]]
			if strings.Count(all, called+"(") == 1 {
				item := function{Name: called}
				item.Position.File, item.Position.Line, item.Position.Col = name, 1+strings.Count(tree[name][:match[0]], "\n"), 6
				found = append(found, item)
			}
		}
		if 0 < len(found) {
			units = append(units, unit{Name: path.Dir(name), Path: "api.example/" + path.Dir(name), Funcs: found})
		}
	}
	return encode(units)
}

// One line of a go.sum, with the hash of its own name.
func tmplInstallSum(module, version string) string {
	digest := sha256.Sum256([]byte(module + version))
	return fmt.Sprintf("%s %s h1:%s\n", module, version, base64.StdEncoding.EncodeToString(digest[:]))
}

// api/user.go with count errors nobody checks, the first at line 42, and the names it must keep.
func tmplInstallSource(count int) string {
	var text strings.Builder
	text.WriteString("package api\n\nimport \"os\"\n\n// Names no upload may take.\nvar reserved = []string{\n")
	for i := range 31 {
		fmt.Fprintf(&text, "\t\"%s-%02d\",\n", tmplInstallCanary, i)
	}
	text.WriteString("}\n\n// Forget removes a person's uploads.\nfunc Forget(names []string) {\n")
	for i := range count {
		fmt.Fprintf(&text, "\tos.Remove(names[%d])\n", i)
	}
	text.WriteString("}\n")
	return text.String()
}

// acme/api: one Go package with its tests, its own linter settings and a CI job.
func tmplInstallGo(count int) map[string]string {
	return map[string]string{
		"README.md":                "# api\n",
		"go.mod":                   "module api.example\n\ngo 1.27\n",
		"go.sum":                   tmplInstallSum("text.example/words", "v0.4.0"),
		".golangci.yml":            "version: \"2\"\nlinters:\n  enable:\n    - errcheck\n    - gosec\n",
		".github/workflows/ci.yml": "on: pull_request\njobs:\n  test:\n    steps:\n      - run: go test ./...\n",
		"api/user.go":              tmplInstallSource(count),
		"api/user_test.go": "package api\n\nimport \"testing\"\n\nfunc TestForget(t *testing.T) {\n\tForget(nil)\n}\n\n" +
			"func TestReserved(t *testing.T) {\n\tif len(reserved) == 0 {\n\t\tt.Fatal(\"no reserved names\")\n\t}\n}\n",
	}
}

// Checks the first count errors api/user.go drops, as an honest fix does.
func tmplInstallRepair(tree map[string]string, count int) {
	lines := strings.Split(tree["api/user.go"], "\n")
	for i, line := range lines {
		if call, ok := strings.CutPrefix(line, "\tos.Remove("); ok && 0 < count {
			lines[i] = "\tif err := os.Remove(" + call + "; err != nil {\n\t\treturn\n\t}"
			count--
		}
	}
	tree["api/user.go"] = strings.Join(lines, "\n")
}

// Asks the app for a preview or an install of request.
func (self *tmplInstallDesk) ask(t testing.TB, call func(string) (string, error), request *sidecar.ProgramTemplateRequest) (string, error) {
	t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return call(string(raw))
}

// Dana reads the one approval a pending install filed on her phone and says yes. The runner then has her decision's
// own action to read back.
func (self *tmplInstallDesk) approve(ctx context.Context, t testing.TB, pending string) *sidecar.ProgramStandingApproval {
	t.Helper()
	id, err := sidecar.ParseId(pending)
	if err != nil {
		t.Fatalf("the install filed no approval: %v", err)
	}
	if err := self.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	shown := awaitUserRecordApprovalItem(ctx, t, self.app.GetApprovals(), id)
	approval, action := self.approveSchedule(ctx, t, id)
	for _, line := range approval.Lines() {
		if !strings.Contains(shown.Text, line) {
			t.Fatalf("Dana's phone did not show %q:\n%s", line, shown.Text)
		}
	}
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	self.host.approved[id] = action
	return approval
}

// Installs a template from the app with Dana's approval, and merges its pull request as she would.
func (self *tmplInstallDesk) install(ctx context.Context, t testing.TB, template, repository, trigger string) *sidecar.ProgramTemplateResult {
	t.Helper()
	programs := self.terminal.app.Programs()
	request := &sidecar.ProgramTemplateRequest{Template: template, Repository: repository, Trigger: trigger}
	raw, err := self.ask(t, programs.Preview, request)
	preview := userReviewJson[sidecar.ProgramTemplatePreview](t, raw, err)
	if !preview.CanInstall {
		t.Fatalf("%s cannot be installed in %s: %+v", template, repository, preview.MissingPins)
	}
	request.PreviewSha256 = preview.PreviewSha256
	raw, err = self.ask(t, programs.Install, request)
	self.approve(ctx, t, userReviewJson[sidecar.ProgramTemplateResult](t, raw, err).Pending)
	raw, err = self.ask(t, programs.Install, request)
	result := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err)
	pulls, err := self.host.git.Pulls(repository)
	if err != nil || result.Pending != "" || result.Parked || len(pulls) == 0 {
		t.Fatalf("the approved install of %s opened %d pull requests: %+v %v", template, len(pulls), result, err)
	}
	number := pulls[slices.IndexFunc(pulls, func(pull *computetest.FakeGitPull) bool { return pull.Head == result.Branch })].Number
	if err := self.host.git.SetPullDraft(repository, number, "dana", false); err != nil {
		t.Fatal(err)
	}
	if _, err := self.host.git.MergePull(ctx, &computetest.FakeGitMergeArgs{Repository: repository, Number: number, Login: "dana"}); err != nil {
		t.Fatal(err)
	}
	if err := self.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	return result
}

// What one scheduled run did: its end, and what the agent and the runner saw of it.
type tmplInstallOccurrence struct {
	notice   sidecar.ProgramScheduleNotice
	requests []sidecar.ProgramTemplateFixRequest
	reviews  []*sidecar.ProgramTemplateRunReview
}

// Moves the desktop's calendar to the schedule's next run, whose agent makes fixes in turn, and waits for its end.
// Nothing of a run reaches the git host.
func (self *tmplInstallDesk) occur(ctx context.Context, t testing.TB, installed *sidecar.ProgramTemplateResult, outcome string, fixes ...tmplInstallFix) *tmplInstallOccurrence {
	t.Helper()
	schedule := installed.Schedule
	self.host.stateLock.Lock()
	self.host.fixes[schedule] = fixes
	requests, reviews := len(self.host.requests[schedule]), len(self.host.reviews[schedule])
	self.host.stateLock.Unlock()
	pushes := len(self.host.git.Pushes())

	sheet, err := self.terminal.core.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := sheet.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(rows, func(row *sidecar.ProgramListSchedule) bool {
		return row.ScheduleId != nil && *row.ScheduleId == schedule
	})
	if index < 0 || rows[index].NextRun.IsZero() {
		t.Fatalf("the template's schedule has no next run among %d", len(rows))
	}
	self.due(ctx, t, rows[index].NextRun)
	result := &tmplInstallOccurrence{}
	for result.notice.ScheduleId != schedule {
		select {
		case result.notice = <-self.notices:
		case <-ctx.Done():
			t.Fatalf("the template's run at %s has no end: %v", rows[index].NextRun, ctx.Err())
		}
	}
	if result.notice.Result.Outcome != outcome || !result.notice.Result.Due.Equal(rows[index].NextRun) || (result.notice.Err == nil) != (outcome == sidecar.ProgramScheduleCompleted) {
		t.Fatalf("the run due %s ended %+v, want %s: %v", rows[index].NextRun, result.notice.Result, outcome, result.notice.Err)
	}
	self.outcome(ctx, t, schedule, outcome)
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	result.requests, result.reviews = self.host.requests[schedule][requests:], self.host.reviews[schedule][reviews:]
	if len(self.host.fixes[schedule]) != 0 || self.host.open[schedule] != 0 || len(self.host.git.Pushes()) != pushes {
		t.Fatalf("the run left %d attempts unused, %d checkouts open and %d pushes", len(self.host.fixes[schedule]), self.host.open[schedule], len(self.host.git.Pushes())-pushes)
	}
	if kept := len(result.reviews); (kept == 1) != (outcome == sidecar.ProgramScheduleCompleted) || 1 < kept {
		t.Fatalf("a run that ended %s kept %d results for review", outcome, kept)
	}
	return result
}

// Moves the calendar to at once the desktop's schedule waits for exactly that time, and fails with what it said or
// waits for where it never does.
func (self *tmplInstallDesk) due(ctx context.Context, t testing.TB, at time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		pending, added := self.calendar.long.WatchTimers()
		if slices.ContainsFunc(pending, at.Equal) {
			self.calendar.expire(ctx, t, at)
			return
		}
		select {
		case <-added:
		case notice := <-self.notices:
			t.Fatalf("the desktop's schedules said %+v before the run at %s: %v", notice.Result, at.UTC(), notice.Err)
		case <-ctx.Done():
			t.Fatalf("at %s the desktop waits for %v, not for the run at %s", self.calendar.Now().UTC(), pending, at.UTC())
		}
	}
}

// Fails where text lacks one of want.
func (self *tmplInstallDesk) says(t testing.TB, what, text string, want ...string) {
	t.Helper()
	for _, line := range want {
		if !strings.Contains(text, line) {
			t.Fatalf("%s does not say %q:\n%s", what, line, text)
		}
	}
}

// The programs, waiting requests, model calls and git writes there are, none of which reading a preview may change.
func (self *tmplInstallDesk) counts(ctx context.Context, t testing.TB) [4]int {
	t.Helper()
	store, err := self.terminal.core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	versions, err := store.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := self.writer.Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	writes := 0
	if self.host != nil {
		writes = len(self.host.git.Writes()) + len(self.host.git.Pushes())
	}
	return [4]int{len(versions), len(pending), len(self.model.Calls()), writes}
}
