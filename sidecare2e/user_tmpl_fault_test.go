//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The one fault a chaos run adds to a template case. Few of a template's steps ask evs for anything, so it falls where each
// next step turns: on the entry that a device of Dana's or build1 writes in her vault, on what build1 asks of her git host
// and of the tools' host, or on an answer of the model. Each counts only once it was seen to act.
package sidecare2e

import (
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/sidecart3"
)

// Build1 asks a host or a store that gave it no answer again after this, not after the product's minute.
const tmplFaultAgain = 5 * time.Second

// How often evs refuses a write in a row, well under the tries a push has (EvsSettings.PushRetryCount).
const tmplFaultRefusals = 3

// Loses evs's answer to the next entries that core writes in Dana's vault. Evs has them, so core has to ask again and they
// must stand there once.
func (self *tmplChecksWorld) lostWrite(core *sidecar.Sidecar) sidecart3.T3ApiFault {
	fault := userLostPush(1, self.vault)
	writes, asks := fault.Match, userAskedBy(core.Identity().ClientId)
	fault.Match = func(request *http.Request) bool { return writes(request) && asks(request) }
	return fault
}

// Has evs refuse the next entries that core writes in Dana's vault, as while it starts again. Core asks again a second apart
// and they must stand there once. Only those: core's own reads would use the refusals up before its write.
func (self *tmplChecksWorld) refusedWrite(core *sidecar.Sidecar) sidecart3.T3ApiFault {
	fault := self.lostWrite(core)
	fault.Status, fault.Count = http.StatusServiceUnavailable, tmplFaultRefusals
	return fault
}

// The next point of the journey, as disturb, where the run's fault meets what the product asks of the git host.
func (self *userReviewQualification) disturbGit(t testing.TB, git *computetest.FakeGitHost, fault *computetest.FakeGitFault) (over func()) {
	t.Helper()
	if !self.falls() {
		return func() {}
	}
	return self.putGit(t, git, fault)
}

// Puts the run's one fault on what the git host is asked from now on.
func (self *userReviewQualification) putGit(t testing.TB, git *computetest.FakeGitHost, fault *computetest.FakeGitFault) (over func()) {
	t.Helper()
	run, err := git.AddFault(fault)
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		run.Remove()
		self.met(t, run.ActedCount(), "the git host's "+string(fault.Kind)+" of "+fault.Operation)
	}
}

// Counts the run's fault, which count requests met.
func (self *userReviewQualification) met(t testing.TB, count int, what string) {
	t.Helper()
	if count == 0 {
		t.Fatalf("%s seed %s: nothing met %s", self.name, self.seed, what)
	}
	self.faults++
	t.Logf("%s seed %s: %d requests met %s", self.name, self.seed, count, what)
}

// The git host makes what it is asked for, a draft or a push, and its answer is lost.
func tmplLostGit(operation, repository string) *computetest.FakeGitFault {
	return &computetest.FakeGitFault{Kind: computetest.FakeGitFaultDropAfter, Operation: operation, Repository: repository}
}

// The git host doesn't say how a commit's CI stands, twice.
func tmplUnreadCi(repository string) *computetest.FakeGitFault {
	return &computetest.FakeGitFault{Kind: computetest.FakeGitFaultRefuse, Status: http.StatusServiceUnavailable, Operation: "commits.read", PathContains: "/check-runs", Repository: repository, Count: 2}
}

// The git host doesn't hand out the repository's files, once.
func tmplUnreadFiles(repository string) *computetest.FakeGitFault {
	return &computetest.FakeGitFault{Kind: computetest.FakeGitFaultRefuse, Status: http.StatusServiceUnavailable, Operation: "git.fetch", Repository: repository}
}

// The next point of the journey, where the model breaks off once its answer turns[index] is out, a command to run
// included. The Harness must act on none of it and ask again. The script is turns with that one twice, and more is how
// many calls it takes beyond turns.
func (self *userReviewQualification) disturbModel(t testing.TB, model *computetest.ScriptedModel, turns []*computetest.ScriptedTurn, index int) (script []*computetest.ScriptedTurn, more int, over func()) {
	t.Helper()
	if !self.falls() {
		return turns, 0, func() {}
	}
	broken := *turns[index]
	broken.Fail = &sidecar.InferError{Code: sidecar.InferErrorEngineFailed, Message: "the engine stopped"}
	return slices.Insert(slices.Clone(turns), index, &broken), 1, func() {
		t.Helper()
		met := 0
		if model.Took(&broken) != nil {
			met++
		}
		self.met(t, met, "the model's break")
	}
}

// The calls the model answered whole.
func tmplWholeCalls(calls []*computetest.ScriptedCall) []*computetest.ScriptedCall {
	return slices.DeleteFunc(slices.Clone(calls), func(call *computetest.ScriptedCall) bool { return call.Err != nil })
}

// The next point of the journey, where the tools' host breaks its first answer with body off halfway. The page is body's
// otherwise.
func (self *userReviewQualification) disturbTool(t testing.TB, body []byte) (page *computetest.FakeWebPage, over func()) {
	t.Helper()
	page = &computetest.FakeWebPage{ContentType: "application/octet-stream", Body: body}
	if !self.falls() {
		return page, func() {}
	}
	asked := &atomic.Int64{}
	page.Write = func(writer io.Writer) error {
		if 1 < asked.Add(1) {
			_, err := writer.Write(body)
			return err
		}
		writer.Write(body[:len(body)/2])
		panic(http.ErrAbortHandler)
	}
	return page, func() {
		t.Helper()
		self.met(t, int(min(asked.Load(), 1)), "the tools' host's break")
	}
}
