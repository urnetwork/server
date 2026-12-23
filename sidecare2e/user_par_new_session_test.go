//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-12's sessions beside a busy one: the recorded Claude Code opens the
// session it is asked for and says so, and the case plays what happens in it.
// No harness process and no provider is reached.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
)

const (
	// what a run's card says of the session it started, and why
	userPar12OnlyReads = "started in a new session: it only reads"
	userPar12Apart     = "started in a new session: it works in another folder"
	userPar12Picked    = "started in a new session: the sender chose a new session"

	// and of the busy session it waits for
	userPar12Continues = "queued: it continues the current work"
	userPar12SameWrite = "queued: it would write in the same folder"
	userPar12TwoExtra  = "queued: 2 extra sessions already running"
)

// userPar12Starter is the recorded harness's documented way to start another
// session. It answers each opening as asked, never wider.
type userPar12Starter struct {
	stateLock sync.Mutex
	opened    []*userPar12OwnSession
}

// See sidecar.AttachedSessionStarter.
func (self *userPar12Starter) Ability(context.Context) sidecar.AttachedSessionAbility {
	return sidecar.AttachedSessionAbility{Start: true, Prompt: true, ReadOnly: true}
}

// See sidecar.AttachedSessionStarter.
func (self *userPar12Starter) Open(_ context.Context, opening sidecar.AttachedSessionOpening) (sidecar.AttachedNewSession, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	session := &userPar12OwnSession{opening: opening, name: "own-" + sidecar.NewId().String()}
	self.opened = append(self.opened, session)
	return session, nil
}

// Every session opened so far, in order.
func (self *userPar12Starter) all() []*userPar12OwnSession {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.opened)
}

// The session opened for run, once the harness has the run's text.
func (self *userPar12Starter) await(ctx context.Context, t testing.TB, run string) *userPar12OwnSession {
	t.Helper()
	var found *userPar12OwnSession
	awaitPassiveVaultT3(t, ctx, "the run's own session", func(context.Context) (bool, error) {
		for _, session := range self.all() {
			if runs, texts, _, _ := session.seen(); slices.Contains(runs, run) && len(texts) != 0 {
				found = session
				return true, nil
			}
		}
		return false, nil
	})
	return found
}

// userPar12OwnSession is one such session. What happens in it is what the case says.
type userPar12OwnSession struct {
	opening sidecar.AttachedSessionOpening
	name    string

	stateLock sync.Mutex
	runs      []string
	texts     []string
	answers   []string
	events    []*sidecar.AttachedNewSessionEvent
	stops     int
	closed    bool
}

// See sidecar.AttachedNewSession.
func (self *userPar12OwnSession) Facts() sidecar.AttachedNewSessionFacts {
	return sidecar.AttachedNewSessionFacts{Session: self.name, Directory: self.opening.Directory, Permission: self.opening.Permission,
		ReadOnly: self.opening.ReadOnly}
}

// See sidecar.AttachedNewSession. The run is named before any text of it comes.
func (self *userPar12OwnSession) RecordStart(_ context.Context, origin sidecar.AttachedTaskOrigin) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.texts) != 0 {
		return errors.New("the run's text came before its record")
	}
	self.runs = append(self.runs, origin.ThreadId.String())
	return nil
}

// See sidecar.AttachedNewSession.
func (self *userPar12OwnSession) Submit(_ context.Context, text string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.texts = append(self.texts, text)
	return nil
}

// See sidecar.AttachedNewSession. The recording takes no text mid-turn.
func (self *userPar12OwnSession) Steer(context.Context, string) (bool, error) { return false, nil }

// See sidecar.AttachedNewSession. The harness ends the turn it is told to stop.
func (self *userPar12OwnSession) Stop(context.Context) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.stops++
	self.events = append(self.events, &sidecar.AttachedNewSessionEvent{Kind: "done"})
	return nil
}

// See sidecar.AttachedNewSession.
func (self *userPar12OwnSession) Answer(_ context.Context, prompt string, decision string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.answers = append(self.answers, prompt+" "+decision)
	return nil
}

// See sidecar.AttachedNewSession.
func (self *userPar12OwnSession) Poll(context.Context) (*sidecar.AttachedNewSessionEvent, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.events) == 0 {
		return nil, nil
	}
	event := self.events[0]
	self.events = self.events[1:]
	return event, nil
}

// See sidecar.AttachedNewSession.
func (self *userPar12OwnSession) Close() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.closed = true
}

// The next thing that happens in the session.
func (self *userPar12OwnSession) happens(event *sidecar.AttachedNewSessionEvent) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.events = append(self.events, event)
}

// The runs its record names, the texts it was handed, the prompts answered and
// whether it is over.
func (self *userPar12OwnSession) seen() (runs, texts, answers []string, closed bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.runs), slices.Clone(self.texts), slices.Clone(self.answers), self.closed
}

// The session is one run's alone, beside the busy one: that run's text once, in
// this folder, in the busy session's permission mode or the harness's read-only
// one.
func (self *userPar12OwnSession) requireOwn(t testing.TB, busy *userPar12Session, run, task, folder string, readOnly bool) {
	t.Helper()
	runs, texts, _, _ := self.seen()
	if !slices.Equal(runs, []string{run}) || !slices.Equal(texts, []string{task}) {
		t.Fatalf("the new session has the runs %v and the texts %q, want %s %q", runs, texts, run, task)
	}
	if self.opening.Beside != busy.name || self.opening.Process != busy.hook.Process || self.opening.Directory != folder ||
		self.opening.Permission != busy.hook.Permission || self.opening.ReadOnly != readOnly || self.opening.Model != busy.hook.Model {
		t.Fatalf("the harness opened %+v, want one beside %+v in %s, read only %t", self.opening, busy.hook, folder, readOnly)
	}
}

// The run's turn ends in its own session with this answer.
func (self *userPar12OwnSession) finish(answer string) {
	self.happens(&sidecar.AttachedNewSessionEvent{Kind: "done", Text: answer})
}

// The card of a run that started in a session of its own, with why. Only the device that sent a run stops it, so own says
// whether this phone did.
func (self *userPar12Runs) awaitNew(ctx context.Context, t testing.TB, session *userPar12Session, run, reason string, own bool) *sidecar.DaemonRunCard {
	t.Helper()
	card := self.await(ctx, t, session, run, "the run's new session", func(card *sidecar.DaemonRunCard) bool { return card.State != "sent" && card.State != "queued" })
	if card.State != "started" || !card.NewSession || card.Reason != reason || card.Stoppable != own || card.SwitchTo != "" {
		t.Fatalf("the run's card reads %+v, want one started with %q, this phone's own: %t", card, reason, own)
	}
	return card
}

// The run finished with this answer.
func (self *userPar12Runs) awaitAnswer(ctx context.Context, t testing.TB, session *userPar12Session, run, answer string) {
	t.Helper()
	if card := self.await(ctx, t, session, run, "the run's answer", userPar12Over); card.State != "finished" || card.Result != answer {
		t.Fatalf("the finished run's card reads %+v, want %q", card, answer)
	}
}

// Every run Sam's phone lists.
func (self *userPar12Runs) ids(t testing.TB) []string {
	t.Helper()
	raw, err := self.runs.List()
	if err != nil {
		t.Fatal(err)
	}
	cards := []*sidecar.DaemonRunCard{}
	if err := json.Unmarshal([]byte(raw), &cards); err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, card := range cards {
		ids = append(ids, card.Id)
	}
	return ids
}

// The one tap on a waiting run's card: it is taken back unstarted, and the same
// task is sent again with the other choice. Answers the new run.
func (self *userPar12Runs) tap(ctx context.Context, t testing.TB, session *userPar12Session, card *sidecar.DaemonRunCard) string {
	t.Helper()
	before := self.ids(t)
	if err := self.runs.Steer(string(userProgramJson(t, map[string]any{"run": card.Id, "when_busy": card.SwitchTo}))); err != nil {
		t.Fatalf("tap the waiting run's card: %v", err)
	}
	if old := self.await(ctx, t, session, card.Id, "the run taken back", userPar12Over); old.Stopped != "withdrawn" || old.Result != "" {
		t.Fatalf("the card Sam tapped reads %+v", old)
	}
	added := slices.DeleteFunc(self.ids(t), func(id string) bool { return slices.Contains(before, id) })
	if len(added) != 1 {
		t.Fatalf("the tap sent the runs %v, want one", added)
	}
	return added[0]
}

// The desk for the recorded Claude Code whose release also passed for further
// sessions.
func withUserPar12Beside(t *testing.T, name string, run func(context.Context, testing.TB, *userPar12Desk)) {
	t.Helper()
	sidecar.OpenAttachedReleaseForTest(t, userPar12Commit, sidecar.AttachedReleasePathForTest{
		Binary: userPar12Claude.binary, Version: userPar12Claude.version, Path: sidecar.AttachedNewSessionPath})
	withUserPar12Desk(t, name, run)
}
