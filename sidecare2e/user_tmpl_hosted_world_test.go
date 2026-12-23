//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A template on the product's own provider and a repository on Dana's git host (DESIGN-COMPUTE §41.29): TMPL-5's world,
// where she connected the host and her devices hold the connection, without a test's stand-in for the deployment's half.
// Her devices read acme/api through that connection, and build1 pushes the first run's branch with it.
package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

type tmplHostedWorld struct {
	*tmplDeliveryWorld
	// The tools' host and the release that pins them there.
	own *tmplOwnWorld
}

// Runs body over acme's repositories once Dana has connected the git host and all three of her devices hold the
// connection. The release pins every Go tool, whose bytes artifact makes. Nil is the checks' own stand-in tools.
func withTmplHostedWorld(t *testing.T, name string, repositories map[string]map[string]string, artifact func(tool, version string) []byte, body func(context.Context, testing.TB, *tmplHostedWorld)) {
	t.Helper()
	runTmplChecksWorld(t, name, repositories, true, func(ctx context.Context, t testing.TB, world *tmplChecksWorld) {
		self := &tmplHostedWorld{tmplDeliveryWorld: &tmplDeliveryWorld{tmplChecksWorld: world, shown: map[string]bool{}}, own: newTmplOwnWorld(t, world, name)}
		if artifact != nil {
			self.own.artifact = artifact
		}
		self.connect(ctx, t)
		self.addPhone(ctx, t)
		var err error
		if self.roomGate, err = world.InstallApprovalGate(ctx, world.room); err != nil {
			t.Fatal(err)
		}
		if self.roomRecord, err = world.room.Sidecar().Record(); err != nil {
			t.Fatal(err)
		}
		defer sidecar.SetProgramTemplateReleaseForTest(self.own.release(t, nil), nil)()
		body(ctx, t, self)
	}, func(t testing.TB, world *tmplChecksWorld) {
		world.link = newTmplDeliveryLink(t)
	})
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

// What the first run of the template last asked for came to: build1's end of it, and the install as Dana's laptop then
// answers it.
func (self *tmplHostedWorld) installed(ctx context.Context, t testing.TB, request, template, repository string, run int) *sidecar.ProgramTemplateResult {
	t.Helper()
	asked := self.asked[[2]string{repository, template}]
	if outcome, words := self.installEnd(ctx, t, asked.Schedule, run); outcome != sidecar.ProgramScheduleCompleted {
		t.Fatalf("the first run of %s on %s ended %s: %s", template, repository, outcome, words)
	}
	if err := self.roomRecord.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	raw, err := self.laptop.app.Programs().Install(request)
	result := userReviewJson[sidecar.ProgramTemplateResult](t, raw, err)
	if result.Program != asked.Program || result.Schedule != asked.Schedule || result.Pending != "" || result.Running || result.Branch != "ur/"+template+"/install" {
		t.Fatalf("the first run of %s on %s reads as %+v", template, repository, result)
	}
	return result
}

// The one pull request an install opened, by the number its record holds.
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
	return pulls[0]
}

// What each request that waits on Dana's phone says.
func (self *tmplHostedWorld) pending(t testing.TB) []string {
	t.Helper()
	items := self.phone.app.GetApprovals().GetPending()
	if items == nil {
		t.Fatal("the phone could not read what waits")
	}
	texts := []string{}
	for index := range items.Len() {
		texts = append(texts, items.Get(index).Action+": "+items.Get(index).Text)
	}
	return texts
}

// The request with line that build1's first run leaves on the phone, after its checks.
func (self *tmplHostedWorld) parked(ctx context.Context, t testing.TB, line string) *sdk.SidecarApprovalItem {
	t.Helper()
	awaitPassiveVaultWithinT3(t, ctx, tmplChecksRunWait, "the first run to ask "+line, func(step context.Context) (bool, error) {
		if err := self.roomRecord.Flush(step); err != nil && churnLoadTransient(err) == "" {
			return false, err
		}
		self.reports.stateLock.Lock()
		defer self.reports.stateLock.Unlock()
		for _, notice := range self.reports.notices {
			if notice.Err != nil {
				return false, fmt.Errorf("%s: %w", tmplChecksRunner, notice.Err)
			}
		}
		return slices.ContainsFunc(self.pending(t), func(text string) bool { return strings.Contains(text, line) }), nil
	})
	return self.waiting(ctx, t, line)
}

// A tool that also writes a file beside its own copy of the checkout, where the repository holds tmplHostedMarker: a
// generator that a check starts. Every other tool is the checks' own.
func tmplHostedArtifact(tool, version string) []byte {
	artifact := tmplChecksArtifact(tool, version)
	if tool != "staticcheck" {
		return artifact
	}
	header, body, _ := strings.Cut(string(artifact), "\n")
	return fmt.Appendf(nil, `%s
import os as _os
if _os.path.exists(%q):
    with open("../tree/api/generated.go", "w", encoding="utf-8") as _file:
        _file.write("package api\n")
%s`, header, tmplHostedMarker, body)
}

const tmplHostedMarker = "api/schema.txt"
