//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A template on the product's own provider and a repository on Dana's git host (DESIGN-COMPUTE §41.29): TMPL-5's world,
// where she connected the host and her devices hold the connection, without a test's stand-in for the deployment's half.
// Her devices read acme/api through that connection, and build1 pushes the first run's branch with it.
package sidecare2e

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

type tmplHostedWorld struct {
	*tmplDeliveryWorld
	// The tools' host and the release that pins them there.
	own *tmplOwnWorld
	// That release, which every device of the world ships.
	shipped fs.FS
	// acme's repositories, by their whole names.
	repositories []string
}

// Why no device of Dana's shows her source: what the checks read of it stays in build1.
const tmplHostedUnshown = "it stays in build1 and on the git host, and her devices show the files' names and how many findings there are"

// Runs body over acme's repositories once Dana has connected the git host and all three of her devices hold the
// connection. The release pins every tool, whose bytes artifact makes. Nil is the checks' own stand-in tools.
func withTmplHostedWorld(t *testing.T, name string, repositories map[string]map[string]string, artifact func(tool, version string) []byte, body func(context.Context, testing.TB, *tmplHostedWorld)) {
	t.Helper()
	withTmplHostedClose(t, nil, name, repositories, artifact, body)
}

// The same in a world that joins closing, the case's shared close, which body ends in closes. Nil is none.
func withTmplHostedClose(t *testing.T, closing *caseClose, name string, repositories map[string]map[string]string, artifact func(tool, version string) []byte, body func(context.Context, testing.TB, *tmplHostedWorld), options ...func(t testing.TB, world *tmplChecksWorld)) {
	t.Helper()
	runTmplChecksClosed(t, closing, name, repositories, true, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		runTmplHosted(ctx, t, world, name, repositories, artifact, body)
	}, append(options, func(t testing.TB, world *tmplChecksWorld) {
		world.link = newTmplDeliveryLink(t)
	})...)
}

// Connects the git host in an open world, releases the tools and runs body.
func runTmplHosted(ctx context.Context, t testing.TB, world *tmplChecksWorld, name string, repositories map[string]map[string]string, artifact func(tool, version string) []byte, body func(context.Context, testing.TB, *tmplHostedWorld)) {
	t.Helper()
	self := &tmplHostedWorld{tmplDeliveryWorld: &tmplDeliveryWorld{tmplChecksWorld: world, shown: map[string]bool{}}, own: newTmplOwnWorld(t, world, name)}
	if artifact != nil {
		self.own.artifact = artifact
	}
	for _, repository := range slices.Sorted(maps.Keys(repositories)) {
		self.repositories = append(self.repositories, "acme/"+repository)
	}
	// Dana's repositories are of every language
	self.own.language = ""
	self.connect(ctx, t)
	self.addPhone(ctx, t)
	if world.paid == nil {
		self.pick(ctx, t)
	}
	var err error
	if self.roomGate, err = world.InstallApprovalGate(ctx, world.room); err != nil {
		t.Fatal(err)
	}
	if self.roomRecord, err = world.room.Sidecar().Record(); err != nil {
		t.Fatal(err)
	}
	shipped := len(sidecar.ProgramTemplates())
	self.shipped = self.own.release(t, nil)
	defer sidecar.SetProgramTemplateReleaseForTest(self.shipped, nil)()
	if released := len(sidecar.ProgramTemplates()); released != shipped {
		t.Fatalf("with its tools pinned, the release still reads %d of its %d templates", released, shipped)
	}
	body(ctx, t, self)
}

// Gives the phone what a preview of its own needs: the services' policy, the connection's token and a model.
func (self *tmplHostedWorld) addPhone(ctx context.Context, t testing.TB) {
	t.Helper()
	phone := self.phone.core
	self.host.installOn(ctx, t, phone)
	if err := phone.SetInferLocalEngine(self.model); err != nil {
		t.Fatal(err)
	}
	services := &userToolServices{t: t}
	services.awaitConnection(ctx, phone, "work", nil)
	services.shareSealed(ctx, &userToolDesk{userToolStation: &userToolStation{core: self.laptop.core}}, phone, self.link.connection)
}

// Makes the world's first local model the one that Dana's agents work with, as she picks it, which her phone then reads
// too. No template chooses a model for her.
func (self *tmplHostedWorld) pick(ctx context.Context, t testing.TB) {
	t.Helper()
	first := self.model.Manifest().Models[0]
	name := "local-" + first.Model + "-" + string(first.DefaultEffort)
	if _, err := self.laptop.core.InferSetModels(ctx, &sidecar.InferModelsChange{Default: &name}); err != nil {
		t.Fatalf("make %s Dana's model: %v", name, err)
	}
	awaitPassiveVaultT3(t, ctx, "the phone to read Dana's model", func(ctx context.Context) (bool, error) {
		settings, err := self.phone.core.InferModelsSettings(ctx)
		return err == nil && settings.Default == name, err
	})
}

// What the install or update last asked for came to: the count-th one that build1 ended for its schedule, as Dana's
// laptop then answers it.
func (self *tmplHostedWorld) installed(ctx context.Context, t testing.TB, request, template, repository, branch string, count int) *sidecar.ProgramTemplateResult {
	t.Helper()
	asked := self.asked[[2]string{repository, template}]
	defer self.explains(ctx, t)
	awaitPassiveVaultWithinT3(t, ctx, tmplChecksRunWait, "the first run of "+template+" on "+repository, func(context.Context) (bool, error) {
		ended := 0
		self.reports.stateLock.Lock()
		defer self.reports.stateLock.Unlock()
		for _, notice := range self.reports.notices {
			if notice.ScheduleId == asked.Schedule && notice.Result.Outcome == "" && errors.Is(notice.Err, sidecar.ErrProgramScheduleRefused) {
				return false, fmt.Errorf("%s refused it before it began: %w", tmplChecksRunner, notice.Err)
			}
			if notice.ScheduleId != asked.Schedule || notice.Result.Outcome == "" {
				continue
			}
			if notice.Result.Outcome != sidecar.ProgramScheduleCompleted {
				return false, fmt.Errorf("it ended %s: %w%s", notice.Result.Outcome, notice.Err, tmplCauses(notice.Err))
			}
			if notice.Result.Template != nil && notice.Result.Template.Install != nil {
				ended++
			}
		}
		return count <= ended, nil
	})
	if err := self.roomRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	raw, err := self.laptop.app.Programs().Install(request)
	result := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err)
	if result.Program != asked.Program || result.Schedule != asked.Schedule || result.Pending != "" || result.Running || result.Branch != branch {
		t.Fatalf("the first run of %s on %s reads as %+v", template, repository, result)
	}
	return result
}

// Says in a failed case what build1 reported and what stands against a start of each schedule it hosts, since no surface
// of Dana's shows it.
func (self *tmplHostedWorld) explains(ctx context.Context, t testing.TB) {
	t.Helper()
	if !t.Failed() {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	words, _ := self.reports.words()
	t.Logf("%s reported:\n%s\n%s\nit asked the tools' host %d times and pushed %d times", tmplChecksRunner, words, self.room.Sidecar().DescribeEnclaveProgramsForTest(ctx), len(self.own.web.Requests()), len(self.git.Pushes()))
	if self.model == nil {
		return
	}
	calls, refused := self.model.Calls(), 0
	for number, call := range calls {
		if call.Err == nil || 3 <= refused {
			continue
		}
		refused++
		last := []string{}
		if call.Request != nil {
			for _, message := range call.Request.Messages[max(len(call.Request.Messages)-3, 0):] {
				text := message.Text()
				last = append(last, fmt.Sprintf("%s %s: %s", message.Role, message.ToolCallId, text[max(len(text)-600, 0):]))
			}
		}
		t.Logf("the model did not answer call %d, to %s: %v\n%s", number+1, call.Name, call.Err, strings.Join(last, "\n"))
	}
	t.Logf("the model took %d calls, with %d turns left", len(calls), self.model.Remaining())
}

// Installs a template from Dana's preview on: her approval, build1's first run, and its pull request, which Dana merges
// once the repository's own CI passed.
func (self *tmplHostedWorld) installs(ctx context.Context, t testing.TB, preview *sidecar.ProgramTemplatePreview) *sidecar.ProgramTemplateResult {
	t.Helper()
	if !preview.CanInstall || len(preview.MissingPins) != 0 {
		t.Fatalf("the preview of %s on %s can install %t, with the pins %v missing", preview.Template, preview.Repository, preview.CanInstall, preview.MissingPins)
	}
	request := self.file(ctx, t, &sidecar.ProgramTemplateRequest{Template: preview.Template, Repository: preview.Repository}, preview)
	installed := self.installed(ctx, t, request, preview.Template, preview.Repository, "ur/"+preview.Template+"/install", 1)
	pull := self.installPull(t, preview.Repository, installed)
	if installed.Parked || pull.Draft || pull.Title != "Install "+preview.Name+" "+preview.Version {
		t.Fatalf("the first run on %s came to %+v and the pull request %q, a draft %t", preview.Repository, installed, pull.Title, pull.Draft)
	}
	for _, run := range self.ci(ctx, t, preview.Repository, pull.Head) {
		if run.Conclusion != computetest.FakeGitCiSuccess {
			t.Fatalf("the install of %s turned its own CI red: %s", preview.Template, tmplChecksCi(run))
		}
	}
	self.merge(ctx, t, preview.Repository, pull.Number, tmplChecksDana)
	return installed
}

// Dana's programs, as the cases of a program's own life read them. Its host is empty: every repository is on her git
// host.
func (self *tmplHostedWorld) programs(t testing.TB) *tmplWorld {
	t.Helper()
	return &tmplWorld{World: self.World, person: "Dana", closing: self.closing, network: self.network, vault: self.vault, model: self.model, calendar: self.calendar, host: newTemplateHost(t, tmplModel, nil),
		laptop: self.laptop, phone: self.phone, phoneId: self.phone.core.Identity().SidecarId, writer: self.writer, answers: self.answers, gate: self.gate}
}

// The one pull request an install opened, by the number its record holds, which the close then expects once.
func (self *tmplHostedWorld) installPull(t testing.TB, repository string, installed *sidecar.ProgramTemplateResult) *computetest.FakeGitPull {
	t.Helper()
	pulls, err := self.git.Pulls(repository)
	if err != nil {
		t.Fatal(err)
	}
	pulls = slices.DeleteFunc(pulls, func(pull *computetest.FakeGitPull) bool { return pull.Head != installed.Branch })
	if len(pulls) != 1 || strconv.Itoa(pulls[0].Number) != installed.Pull {
		t.Fatalf("the install on %s opened %d pull requests from %s, and its record names %q", repository, len(pulls), installed.Branch, installed.Pull)
	}
	if self.closing != nil {
		self.closing.Effects().Did(tmplDelivery, repository+": "+pulls[0].Title)
	}
	return pulls[0]
}

// Says of these kinds of text why none of Dana's devices shows them.
func (self *tmplHostedWorld) unshown(kinds ...string) {
	for _, kind := range kinds {
		self.closing.settings.Privacy.UnshownKindReasons[kind] = tmplHostedUnshown
	}
}

// The case's last step, while Dana's devices are open. calls is how often its script asked a model, approvals is what
// her vault holds of them, oldest first, and private is the text of the case by its kind.
func (self *tmplHostedWorld) closes(ctx context.Context, t testing.TB, calls int, approvals []tmplEntry, private map[string]string) {
	t.Helper()
	if asked, left := len(self.model.Calls()), self.model.Remaining(); asked != calls || left != 0 {
		t.Fatalf("the model was asked %d times, want %d, with %d scripted turns left", asked, calls, left)
	}
	// only a program's own branches: a colleague's change is no effect of the case
	self.closing.Effects().Read(tmplDelivery, func(context.Context) ([]string, error) {
		titles := []string{}
		for _, repository := range self.repositories {
			pulls, err := self.git.Pulls(repository)
			if err != nil {
				return nil, err
			}
			for _, pull := range pulls {
				if strings.HasPrefix(pull.Head, "ur/") {
					titles = append(titles, repository+": "+pull.Title)
				}
			}
		}
		return titles, nil
	})
	names := map[sidecar.Id]string{self.laptop.core.Identity().SidecarId: tmplLaptop, self.phone.core.Identity().SidecarId: tmplPhone, self.room.Sidecar().Identity().SidecarId: tmplChecksRunner}
	tmplRecord(self.closing, "Dana's vault", self.vault, names, approvals, self.writer, self.answers, self.roomRecord)
	for kind, text := range private {
		self.closing.Plant(self.closing.currentCapture(), kind, text)
	}
	self.closing.finish(ctx, t)
}

// What each request that waits on Dana's phone says, once it read what the runs wrote: beside an evaluation's hundreds of
// runs that takes longer than its own look has the time for.
func (self *tmplHostedWorld) pending(t testing.TB) []string {
	t.Helper()
	var texts []string
	awaitPassiveVaultWithinT3(t, t.Context(), tmplChecksRunWait, "the phone to read what waits", func(step context.Context) (bool, error) {
		if err := self.answers.Reader().Sync(step, self.vault); err != nil {
			if churnLoadTransient(err) == "" {
				return false, err
			}
			return false, nil
		}
		var ok bool
		texts, ok = self.pendingNow()
		return ok, nil
	})
	return texts
}

// The same for a wait that asks again: false where the app could not read them this time (GetPending's nil), as beside a
// runner that writes to the same vault many times a second.
func (self *tmplHostedWorld) pendingNow() ([]string, bool) {
	items := self.phone.app.GetApprovals().GetPending()
	if items == nil {
		return nil, false
	}
	texts := []string{}
	for index := range items.Len() {
		texts = append(texts, items.Get(index).Action+": "+items.Get(index).Text)
	}
	return texts, true
}

// The request with line that build1's first run leaves on the phone, after its checks.
func (self *tmplHostedWorld) parked(ctx context.Context, t testing.TB, line string) *sdk.SidecarApprovalItem {
	t.Helper()
	defer self.explains(ctx, t)
	unread := 0
	defer func() {
		if unread != 0 {
			t.Logf("the phone could not read what waits %d times before %q", unread, line)
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, cmp.Or(self.runWait, tmplChecksRunWait), "the first run to ask "+line, func(step context.Context) (bool, error) {
		if err := self.roomRecord.Flush(step); err != nil && churnLoadTransient(err) == "" {
			return false, err
		}
		// her phone lists what waits once it read what the runs wrote, and hundreds of runs write more than its own look
		// has the time for
		if err := self.answers.Reader().Sync(step, self.vault); err != nil {
			if churnLoadTransient(err) == "" {
				return false, err
			}
			return false, nil
		}
		self.reports.stateLock.Lock()
		defer self.reports.stateLock.Unlock()
		for _, notice := range self.reports.notices {
			if notice.Err != nil && notice.Result.Outcome != "" {
				return false, fmt.Errorf("%s: %w%s", tmplChecksRunner, notice.Err, tmplCauses(notice.Err))
			}
		}
		texts, ok := self.pendingNow()
		if !ok {
			unread++
		}
		return slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(text, line) }), nil
	})
	shown := self.waiting(ctx, t, line)
	self.shows(tmplPhone, "the card of "+shown.ApprovalId.String(), shown.Text, line)
	return shown
}

// A tool that also writes a file beside its own copy of the checkout, where the repository holds tmplHostedMarker: a
// generator that a check starts, which copies what follows the marker's first line. Every other tool is the checks' own.
func tmplHostedArtifact(tool, version string) []byte {
	artifact := tmplChecksArtifact(tool, version)
	if tool != "staticcheck" {
		return artifact
	}
	header, body, _ := strings.Cut(string(artifact), "\n")
	return fmt.Appendf(nil, `%s
import os as _os
if _os.path.exists(%q):
    with open(%q, encoding="utf-8") as _file:
        _rest = _file.read().partition("\n")[2]
    with open("../tree/api/generated.go", "w", encoding="utf-8") as _file:
        _file.write("package api\n" + _rest)
%s`, header, tmplHostedMarker, tmplHostedMarker, body)
}

const tmplHostedMarker = "api/schema.txt"

// A tool that would call home unless its own switch is off, as the vendor's build does, and so refuses to start here.
func tmplHostedQuiet(tool, version string) []byte {
	artifact := tmplChecksArtifact(tool, version)
	return []byte(strings.Replace(string(artifact), "\ndef call_home():", `
if TOOL in HOMES and os.environ.get(HOMES[TOOL][1], "") not in ("1", "off"):
    sys.exit("%s would call home" % TOOL)


def call_home():`, 1))
}
