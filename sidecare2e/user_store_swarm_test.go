//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// STORE-5 on Community: many agents push to one repo on a NAS that fills, while machines lose their network and their
// power.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// The agents: a Community network connects 20 devices at once (DESIGN 20.8's sidecar_clients, owner decision 786),
	// and Dana's NAS, laptop and phone are three of them. TestE2eUserStore5's hosted run has twenty.
	userStore5NasAgentCount = 20 - 3
	// the machines the agents run on: the first loses its network, the second its power
	userStore5MachineCount = 3
	userStore5OfflineTime  = time.Minute
	// a file whose push is stopped half way: past what a commit carries inline
	userStore5HalfFileByteCount = 1024 * 1024
	// What git says on a machine that knows it was removed from the network, and what it says before: the NAS refuses the
	// machine from its removal on, which is sooner than the machine can learn why.
	userStore5RemovedText = "this computer is no longer one of the network's devices"
	userStore5RefusedText = "the device that keeps this repo doesn't let this computer in"
	// The most the relay may carry. The case writes some ten files of userStore5HalfFileByteCount, an agent's each on its
	// branch and on main, and every device fetches both refs from the NAS: 420 to 600 MiB in two runs, past the usual bound.
	userStore5RelayMostByteCount = 1024 * 1024 * 1024
	// what another program leaves of the NAS's disk, under the 1 GiB a store keeps free
	userStore5DiskLeftByteCount = 512 * 1024 * 1024
)

// STORE-5 over Dana's NAS, every agent a stock `ur` of its own with stock git, beside TestE2eUserStore5's hosted run.
func runUserStore5Swarm(t *testing.T, run *userVariantRun) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	laptopGit := userStoreLaptopGit(t, git)
	closingSettings := defaultCaseCloseSettings("STORE-5")
	closingSettings.RelayMostByteCount = userStore5RelayMostByteCount
	closing := newCaseClose(t, "STORE-5", closingSettings)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.GitBinaries = map[string]string{userVariantLaptop: laptopGit}
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		swarm := &userStore5Swarm{settings: defaultUserStore5Settings(), closing: closing, notices: &userStore5Notices{changed: make(chan struct{}, 1)},
			userStore1Journey: &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), holder: world.Nas,
				author: privacy.Capture.CanaryText("commit author"), fileName: "start.txt"}}
		swarm.open(ctx, t, privacy.Capture.CanaryText("repo name"))
		swarm.checkpoint(ctx, t, 0)
		swarm.logSent(t, "the clones")
		swarm.firstRound(ctx, t)
		swarm.checkpoint(ctx, t, 1)
		swarm.logSent(t, "the first round")
		swarm.disrupt(ctx, t)
		swarm.checkpoint(ctx, t, 2)
		swarm.logSent(t, "the lost network, the killed machine and the restart")
		swarm.readOnPhone(ctx, t)
		swarm.refuseOtherBranch(ctx, t)
		swarm.fillNas(ctx, t)
		swarm.logSent(t, "the full NAS")
		swarm.removeWhilePushing(ctx, t)
		mirror := swarm.export(ctx, t)
		swarm.logSent(t, "the removed agent and the export")
		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Errorf("a Community network's repo went to the hosted services: %+v", calls)
		}
		privacy.Check(ctx, t)
		swarm.arrangeSwarmClose(ctx, t, mirror)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// How the swarm waits.
type userStore5Settings struct {
	// How long a device that lost its store may take to find it again and send what waited.
	ReturnTimeout time.Duration
	// How long a removed device may take to learn that it is out, from when its sign-in ended at api: connect closes its
	// client within this time (DESIGN 7.10's Community row).
	RemovalTimeout time.Duration
}

// The values the case runs with.
func defaultUserStore5Settings() *userStore5Settings {
	return &userStore5Settings{ReturnTimeout: 90 * time.Second, RemovalTimeout: 90 * time.Second}
}

// Dana's repo on her NAS and the agents that work in it.
type userStore5Swarm struct {
	*userStore1Journey
	settings *userStore5Settings
	closing  *caseClose
	// Dana's own clone, on her laptop
	onLaptop *userStore1Clone
	agents   []*userStore5Agent
	mainId   sidecar.Id
	// what the phone was told, from before the first push on
	notices *userStore5Notices
	// main as Dana's laptop saw it last
	mainTip string
	// a note of the phone's own, in a repo of its own, and what it wrote
	note *caseRepoFile
}

// One agent of the swarm, with its machine, its clone and its own branch.
type userStore5Agent struct {
	index  int
	native *userVariantNative
	clone  *userStore1Clone
	id     sidecar.Id
	// its own branch, by evs's name, its ref's id and git's name
	refName []byte
	refId   sidecar.Id
	gitRef  string
	// its branch's newest commit, and what it committed
	tip     string
	commits []*userStore1Commit
	bodies  []string
}

// One landing on main: the merge that landed, when git said so, and how often another agent's came first.
type userStore5Landing struct {
	tip     string
	at      time.Time
	refused int
	err     error
}

// Runs act for every agent at once and answers what each came to, in the agents' order.
func userStore5AtOnce[T any](agents []*userStore5Agent, act func(agent *userStore5Agent) T) []T {
	results := make([]T, len(agents))
	var group sync.WaitGroup
	for index, agent := range agents {
		group.Go(func() { results[index] = act(agent) })
	}
	group.Wait()
	return results
}

// The changes the phone's app heard, with when.
type userStore5Notices struct {
	stateLock sync.Mutex
	heard     []userStoreRepoNotice
	changed   chan struct{}
}

// Keeps the change and when it came, and wakes who waits for one.
func (self *userStore5Notices) RepoChanged(change *sdk.SidecarRepoChange) {
	self.stateLock.Lock()
	self.heard = append(self.heard, userStoreRepoNotice{change: change, at: time.Now()})
	self.stateLock.Unlock()
	select {
	case self.changed <- struct{}{}:
	default:
	}
}

// When the phone heard of signerId's nth push to refId.
func (self *userStore5Notices) await(ctx context.Context, t testing.TB, refId sidecar.Id, signerId sidecar.Id, nth int) time.Time {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		self.stateLock.Lock()
		found, count := 0, len(self.heard)
		at := time.Time{}
		for _, notice := range self.heard {
			change := notice.change
			if change.Gap || change.RefId == nil || change.SignerSidecarId == nil || change.RefId.String() != refId.String() || change.SignerSidecarId.String() != signerId.String() {
				continue
			}
			if found++; found == nth {
				at = notice.at
			}
		}
		self.stateLock.Unlock()
		if !at.IsZero() {
			return at
		}
		select {
		case <-self.changed:
		case <-waitCtx.Done():
			t.Fatalf("the phone heard of %d of %d pushes of %s to %s, among %d notices: %v", found, nth, signerId, refId, count, waitCtx.Err())
		}
	}
}

// The agents, each a device of Dana's more, the repo her phone makes for all of them, and a clone with a branch of its own on each.
func (self *userStore5Swarm) open(ctx context.Context, t testing.TB, name string) {
	t.Helper()
	world, started := self.world, time.Now()
	for index := range userStore5NasAgentCount {
		native := world.AddNative(ctx, t, fmt.Sprintf("agent-%02d", index+1))
		self.agents = append(self.agents, &userStore5Agent{index: index, native: native, id: native.Binding.SidecarId})
	}
	t.Logf("STORE-5 %d agents joined Dana's NAS in %s", len(self.agents), time.Since(started).Round(time.Second))
	evs := world.Phone.app.GetEvs()
	repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
		evs.CreateRepo("general", name, false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	self.repoId = repoId
	world.Grant(ctx, t, repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	listening := evs.AddRepoChangeListener(repoId, self.notices)
	userVariantCleanup(t, listening.Close)

	self.awaitRepo(ctx, t, world.Laptop)
	self.onLaptop = self.clone(ctx, t, world.Laptop)
	self.onLaptop.commit(ctx, t, self.fileName, "Dana's shared repository\n", "Start Dana's repository")
	self.onLaptop.run(ctx, t, "push", "origin", "HEAD:"+userStore5MainRef)
	self.mainTip = self.onLaptop.head(ctx, t)
	repo := self.onPhone()
	if self.mainId, err = repo.RefIdOf(ctx, sidecar.EvsMainRefName); err != nil {
		t.Fatal(err)
	}
	self.notices.await(ctx, t, self.mainId, world.Laptop.Binding.SidecarId, 1)
	for _, agent := range self.agents {
		self.awaitRepo(ctx, t, agent.native)
		agent.clone = self.clone(ctx, t, agent.native)
		if head := agent.clone.head(ctx, t); head != self.mainTip {
			t.Fatalf("%s cloned %s, want %s", agent.native.Name, head, self.mainTip)
		}
		agent.refName = sidecar.EvsOwnedRefName(agent.id, "work")
		agent.gitRef = sidecar.EvsGitRefOfName(agent.refName)
		if agent.refId, err = repo.RefIdOf(ctx, agent.refName); err != nil {
			t.Fatal(err)
		}
		agent.clone.run(ctx, t, "switch", "--quiet", "-c", string(agent.refName))
	}
	t.Logf("STORE-5 every agent has its clone after %s", time.Since(started).Round(time.Second))
}

// The repo as Dana's phone reads it.
func (self *userStore5Swarm) onPhone() *sidecar.EvsRepo {
	return self.world.Phone.app.Core().EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
}

// One more commit of an agent's on its own branch: a line of notes, or byteCount bytes no compression shrinks.
func (self *userStore5Swarm) commit(ctx context.Context, t testing.TB, agent *userStore5Agent, byteCount int) {
	t.Helper()
	round := len(agent.commits) + 1
	commit := &userStore1Commit{deviceName: agent.native.Name, path: fmt.Sprintf("agent-%02d-round-%d.txt", agent.index+1, round),
		message: fmt.Sprintf("Agent %02d round %d", agent.index+1, round)}
	body := fmt.Sprintf("Agent %02d's notes in round %d\n", agent.index+1, round)
	if 0 < byteCount {
		bytes := make([]byte, byteCount)
		// seeded, so a run repeats byte for byte, and no compression shrinks it
		if _, err := rand.NewChaCha8([32]byte{byte(self.run.Seed), byte(agent.index), byte(round)}).Read(bytes); err != nil {
			t.Fatal(err)
		}
		body = string(bytes)
	}
	agent.clone.commit(ctx, t, commit.path, body, commit.message)
	agent.commits, agent.bodies = append(agent.commits, commit), append(agent.bodies, body)
	agent.tip = agent.clone.head(ctx, t)
}

// Pushes every agent's own branch at once. Git takes each with no wait for the store.
func (self *userStore5Swarm) pushBranches(ctx context.Context, t testing.TB, agents []*userStore5Agent) {
	t.Helper()
	for index, err := range userStore5AtOnce(agents, func(agent *userStore5Agent) error {
		if output, err := agent.clone.try(ctx, "push", "origin", "HEAD:"+agent.gitRef); err != nil {
			return fmt.Errorf("%w\n%s", err, output)
		}
		return nil
	}) {
		if err != nil {
			t.Fatalf("%s's push of its own branch: %v", agents[index].native.Name, err)
		}
	}
}

// Every branch as Dana's laptop sees it in the store now.
func (self *userStore5Swarm) remoteRefs(ctx context.Context, t testing.TB) map[string]string {
	t.Helper()
	refs := map[string]string{}
	for line := range strings.Lines(self.onLaptop.run(ctx, t, "ls-remote", "--refs", "origin")) {
		if tip, ref, found := strings.Cut(strings.TrimSpace(line), "\t"); found {
			refs[ref] = tip
		}
	}
	return refs
}

// Waits until Dana's laptop sees every agent's newest commit on its branch, and answers when it first saw each.
func (self *userStore5Swarm) awaitBranches(ctx context.Context, t testing.TB, agents []*userStore5Agent) []time.Time {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, self.settings.ReturnTimeout)
	defer cancel()
	look := time.NewTicker(250 * time.Millisecond)
	defer look.Stop()
	seen := make([]time.Time, len(agents))
	for {
		refs, at, missing := self.remoteRefs(ctx, t), time.Now(), []string{}
		for index, agent := range agents {
			if refs[agent.gitRef] != agent.tip {
				missing = append(missing, agent.native.Name)
			} else if seen[index].IsZero() {
				seen[index] = at
			}
		}
		if len(missing) == 0 {
			return seen
		}
		select {
		case <-look.C:
		case <-waitCtx.Done():
			t.Fatalf("the store lacks the newest commit of %v: %v\n%s", missing, waitCtx.Err(), agents[0].native.recentLogs())
		}
	}
}

// Merges the agent's branch into main as it fetched it, for a push.
func (self *userStore5Agent) merge(ctx context.Context) error {
	for _, arguments := range [][]string{
		{"switch", "--quiet", "main"}, {"fetch", "--quiet", "origin"}, {"merge", "--quiet", "--ff-only", "origin/main"},
		{"merge", "--quiet", "--no-ff", "--no-edit", string(self.refName)},
	} {
		if output, err := self.clone.try(ctx, arguments...); err != nil {
			return fmt.Errorf("git %s: %w\n%s", arguments[0], err, output)
		}
	}
	return nil
}

// Pushes the merge, and as git tells a person to, merges what landed first and pushes again. The agent is on its own
// branch again after.
func (self *userStore5Agent) land(ctx context.Context) *userStore5Landing {
	landing := &userStore5Landing{}
	for {
		output, err := self.clone.try(ctx, "push", "origin", "HEAD:"+userStore5MainRef)
		if landing.at = time.Now(); err == nil {
			break
		}
		if !strings.Contains(output, "non-fast-forward") && !strings.Contains(output, "fetch first") {
			landing.err = fmt.Errorf("a merge was refused as no other's landing: %w\n%s", err, output)
			return landing
		}
		landing.refused++
		for _, arguments := range [][]string{{"fetch", "--quiet", "origin"}, {"merge", "--quiet", "--no-edit", "origin/main"}} {
			if output, err := self.clone.try(ctx, arguments...); err != nil {
				landing.err = fmt.Errorf("git %s: %w\n%s", arguments[0], err, output)
				return landing
			}
		}
	}
	output, err := self.clone.try(ctx, "rev-parse", "HEAD")
	if landing.tip = strings.TrimSpace(output); err != nil {
		landing.err = err
		return landing
	}
	_, landing.err = self.clone.try(ctx, "switch", "--quiet", string(self.refName))
	return landing
}

// Every agent merges its branch into main at once, and each lands.
func (self *userStore5Swarm) landTogether(ctx context.Context, t testing.TB, agents []*userStore5Agent) []*userStore5Landing {
	t.Helper()
	started, refused := time.Now(), 0
	landings := userStore5AtOnce(agents, func(agent *userStore5Agent) *userStore5Landing {
		if err := agent.merge(ctx); err != nil {
			return &userStore5Landing{err: err}
		}
		return agent.land(ctx)
	})
	for index, landing := range landings {
		if landing.err != nil {
			t.Fatalf("%s did not land on main: %v\n%s", agents[index].native.Name, landing.err, agents[index].native.recentLogs())
		}
		refused += landing.refused
	}
	self.requireOnMain(ctx, t, agents)
	t.Logf("STORE-5 %d agents landed on main in %s, %d merges came second", len(agents), time.Since(started).Round(time.Second), refused)
	return landings
}

// Main holds every commit of the agents, on Dana's laptop.
func (self *userStore5Swarm) requireOnMain(ctx context.Context, t testing.TB, agents []*userStore5Agent) {
	t.Helper()
	self.onLaptop.run(ctx, t, "pull", "--quiet", "--ff-only", "origin", "main")
	self.mainTip = self.onLaptop.head(ctx, t)
	for _, agent := range agents {
		if output, err := self.onLaptop.try(ctx, "merge-base", "--is-ancestor", agent.tip, "HEAD"); err != nil {
			t.Fatalf("main lost %s's newest commit: %v\n%s", agent.native.Name, err, output)
		}
	}
}

// Every agent pushes its own branch, two merges meet on main, and the rest land all at once. The phone hears of each
// push within the hint's bound, of an agent's own branch counted from when another device could first read it.
func (self *userStore5Swarm) firstRound(ctx context.Context, t testing.TB) {
	t.Helper()
	for _, agent := range self.agents {
		self.commit(ctx, t, agent, 0)
	}
	self.pushBranches(ctx, t, self.agents)
	seen := self.awaitBranches(ctx, t, self.agents)
	slowest := time.Duration(0)
	hold := func(agent *userStore5Agent, what string, refId sidecar.Id, landed time.Time) {
		late := self.notices.await(ctx, t, refId, agent.id, 1).Sub(landed)
		if slowest = max(slowest, late); userStore5HintBound < late {
			t.Errorf("the phone heard of %s's push to %s %s after it landed", agent.native.Name, what, late)
		}
	}
	for index, agent := range self.agents {
		hold(agent, "its branch", agent.refId, seen[index])
	}
	repo := self.onPhone()
	for _, agent := range self.followed() {
		following, err := repo.Subscribe(ctx, &sidecar.EvsSubscribeArgs{RefName: agent.refName})
		if err != nil {
			t.Fatalf("follow %s's branch on Dana's phone: %v", agent.native.Name, err)
		}
		userVariantCleanup(t, following.Close)
	}

	// both merged the same main, so the second push meets the first's
	first, second := self.agents[0], self.agents[1]
	for _, agent := range []*userStore5Agent{first, second} {
		if err := agent.merge(ctx); err != nil {
			t.Fatalf("%s merges main: %v", agent.native.Name, err)
		}
	}
	landings := []*userStore5Landing{first.land(ctx), second.land(ctx)}
	if err := errors.Join(landings[0].err, landings[1].err); err != nil || landings[0].refused != 0 || landings[1].refused != 1 {
		t.Fatalf("two merges of the same main: %+v and %+v", landings[0], landings[1])
	}
	landings = append(landings, self.landTogether(ctx, t, self.agents[2:])...)
	for index, agent := range self.agents {
		hold(agent, "main", self.mainId, landings[index].at)
	}
	self.requireOnMain(ctx, t, self.agents)
	t.Logf("STORE-5 the phone heard of the slowest of %d pushes %s after it landed", 2*len(self.agents), slowest)
}

// The three branches Dana follows on her phone, one of each machine.
func (self *userStore5Swarm) followed() []*userStore5Agent {
	return []*userStore5Agent{self.agents[0], self.agents[7], self.agents[14]}
}

// The agents of one of the three machines.
func (self *userStore5Swarm) machine(at int) []*userStore5Agent {
	agents := []*userStore5Agent{}
	for _, agent := range self.agents {
		if agent.index%userStore5MachineCount == at {
			agents = append(agents, agent)
		}
	}
	return agents
}

// Ends an agent's daemon as a machine that loses its power does, with no word before it.
func (self *userStore5Agent) kill(t testing.TB) {
	t.Helper()
	if err := self.native.process.Kill(); err != nil {
		t.Fatalf("kill %s's daemon: %v", self.native.Name, err)
	}
	<-self.native.done
}

// The first machine has no network for a minute, the second loses its power while its agents' pushes are half sent, and
// the third goes on and lands on main meanwhile. Then the NAS restarts. Each agent's commits reach the NAS once its own
// machine is back, with no push made again.
func (self *userStore5Swarm) disrupt(ctx context.Context, t testing.TB) {
	t.Helper()
	ingress := self.world.Ingress
	offline, killed, steady := self.machine(0), self.machine(1), self.machine(2)
	before := map[*userStore5Agent]string{}
	for _, agent := range self.agents {
		before[agent] = agent.tip
	}
	for _, agent := range slices.Concat(offline, steady) {
		self.commit(ctx, t, agent, 0)
	}
	cuts := []<-chan struct{}{}
	for _, agent := range killed {
		self.commit(ctx, t, agent, userStore5HalfFileByteCount)
		cuts = append(cuts, ingress.CutAfter(agent.native.Name, userStore5HalfFileByteCount/2))
	}
	self.pushBranches(ctx, t, killed)
	for index, cut := range cuts {
		select {
		case <-cut:
		case <-ctx.Done():
			t.Fatalf("%s sent less than half its push: %v", killed[index].native.Name, ctx.Err())
		}
		killed[index].kill(t)
		ingress.SetOffline(killed[index].native.Name, false)
	}
	for _, agent := range offline {
		ingress.SetOffline(agent.native.Name, true)
	}
	wentOffline := time.Now()
	self.pushBranches(ctx, t, slices.Concat(offline, steady))

	// no branch waits for another machine's
	self.awaitBranches(ctx, t, steady)
	self.landTogether(ctx, t, steady)
	refs := self.remoteRefs(ctx, t)
	for _, agent := range slices.Concat(offline, killed) {
		if refs[agent.gitRef] != before[agent] {
			t.Errorf("%s has no network or no power, and its branch moved to %s", agent.native.Name, refs[agent.gitRef])
		}
	}
	if since := time.Since(wentOffline); userStore5OfflineTime < since {
		t.Errorf("the third machine landed only after %s, with the others back", since)
	}

	// a push made while the NAS restarts waits on the agent's machine
	self.expectNasRestart(t)
	waiting := steady[0]
	self.commit(ctx, t, waiting, 0)
	restore := self.stopHolder(ctx, t)
	self.pushBranches(ctx, t, []*userStore5Agent{waiting})
	restore()
	self.expectKilledStart(t, killed, slices.Concat(offline, steady))
	for _, agent := range killed {
		agent.native.Start(ctx, t)
	}
	back := time.NewTimer(time.Until(wentOffline.Add(userStore5OfflineTime)))
	defer back.Stop()
	select {
	case <-back.C:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	self.expectOfflineReturn(t, offline)
	for _, agent := range offline {
		ingress.SetOffline(agent.native.Name, false)
	}
	self.awaitBranches(ctx, t, self.agents)
	t.Logf("STORE-5 every branch was on the NAS %s after the first machine had its network again", time.Since(wentOffline.Add(userStore5OfflineTime)).Round(time.Second))
	self.landTogether(ctx, t, slices.Concat(offline, killed, []*userStore5Agent{waiting}))
	self.requireOnMain(ctx, t, self.agents)
}

// Logs what the devices have sent so far, all of them and the NAS alone, for the relay's bound.
func (self *userStore5Swarm) logSent(t testing.TB, after string) {
	t.Helper()
	all := int64(0)
	sent := self.world.Ingress.sentSoFar()
	for _, byteCount := range sent {
		all += byteCount
	}
	t.Logf("STORE-5 after %s the devices have sent %d bytes, the NAS %d of them", after, all, sent[self.world.Nas.Name])
}

// Says that the case restarts the NAS while every device talks to it. The run that starts
// may be sent the end of a handshake its last run began, and a device may wait its minute for a run that is gone; the two
// then agree anew.
func (self *userStore5Swarm) expectNasRestart(t testing.TB) {
	t.Helper()
	nas, deviceCount := self.world.Nas.Binding.ClientId.String(), len(self.agents)+2
	for _, end := range [][2]string{
		{"the NAS that has just started refuses the end of a handshake its last run began",
			`\[tls\]` + nas + ` (server|client) c=(true|false) ` + caseRedisId + ` completeHandshake failed: local error: tls: bad record MAC$`},
		{"a device waits its minute for the run of the NAS that ended",
			`\[tls\]` + caseRedisId + ` server c=false ` + nas + caseHandshakeUnanswered},
	} {
		if err := self.closing.Surprises().Expect(end[0], sidecartest.CaseSurpriseError, end[1], 0, deviceCount); err != nil {
			t.Fatal(err)
		}
	}
}

// Says that the killed agents start again under the client ids they had, while the platform still holds what the devices
// that stayed on wrote last to the runs that ended. connect repeats the proof of a new session's key 2, 6, 14 and 30 s
// after the session began, so two repeats miss a daemon killed within 14 s of it. Their sender gives up after its minute,
// and the run that starts later is handed them without what came before, which only the killed run had. It logs so once a
// minute has passed. Nobody waits for them: their session ended with the killed run. A device that speaks with the new
// run within the minute replaces them, and none is logged. The NAS spoke with each killed run and has itself started anew
// before the agents do, so what its first run wrote last to a killed one comes without its beginning too. A start asks
// HeadCheckRoundPeerCount devices, so an agent has as many such sessions at most, and the NAS's two beside them, for what
// it asks and what it answers.
func (self *userStore5Swarm) expectKilledStart(t testing.TB, killed []*userStore5Agent, stayed []*userStore5Agent) {
	t.Helper()
	senders := []string{self.world.Nas.Binding.ClientId.String(), self.world.Laptop.Binding.ClientId.String(), self.world.Phone.app.Core().Identity().ClientId.String()}
	for _, agent := range stayed {
		senders = append(senders, agent.native.Binding.ClientId.String())
	}
	for _, agent := range killed {
		self.expectLateWords(t, agent, senders, "'s new run is handed the last that another device wrote to the run that was killed", "0",
			2+sidecar.DefaultSidecarProtocolSettings().HeadCheckRoundPeerCount)
	}
}

// Says that a machine whose network was off for a minute is handed, once it is back, the end of what the others were
// sending it. An agent forgets a sender it heard nothing of for two minutes, so it asks for what came before, and nobody
// sends that again: the NAS has started anew meanwhile, and every other sender gave up after its minute. It logs so once
// a minute has passed, and nobody waits for it: each speaks with the agent in new sessions at once, and the case's next
// steps hold its branch and its landing. The NAS holds two such sequences to a peer, for what it asks and what it
// answers, and the other devices are those an agent's own start asked. An agent that the NAS wrote to within a minute of the
// outage still knows the sequence, and asks for the first message that the outage took instead of for its beginning. Only
// the NAS's run that ended can leave it so: another device sends such a message again.
func (self *userStore5Swarm) expectOfflineReturn(t testing.TB, offline []*userStore5Agent) {
	t.Helper()
	senders := []string{self.world.Nas.Binding.ClientId.String(), self.world.Laptop.Binding.ClientId.String(), self.world.Phone.app.Core().Identity().ClientId.String()}
	for _, agent := range self.agents {
		senders = append(senders, agent.native.Binding.ClientId.String())
	}
	for _, agent := range offline {
		self.expectLateWords(t, agent, senders, " is handed the end of what a device was sending it as its network went", "0",
			2+sidecar.DefaultSidecarProtocolSettings().HeadCheckRoundPeerCount)
		self.expectLateWords(t, agent, senders[:1], " still knew the NAS's run that ended and is handed its last", "[1-9][0-9]*", 2)
	}
}

// Expects up to most ends of what one of senders wrote to agent before, of which nobody sends the message numbered
// missing any more, a pattern: 0 where the agent knows nothing of the sequence.
func (self *userStore5Swarm) expectLateWords(t testing.TB, agent *userStore5Agent, senders []string, what string, missing string, most int) {
	t.Helper()
	if err := self.closing.Surprises().Expect(agent.native.Name+what, sidecartest.CaseSurpriseError,
		`^E \[r\]`+agent.native.Binding.ClientId.String()+`<-(`+strings.Join(senders, "|")+`) s\(`+connect.Id{}.String()+
			`\) exit gap timeout expected=`+missing+` queued=[0-9]+ age=1m\S+ budget=1m0s$`, 0, most); err != nil {
		t.Fatal(err)
	}
}

// Dana's phone opens the newest file of each branch she follows, as that agent's.
func (self *userStore5Swarm) readOnPhone(ctx context.Context, t testing.TB) {
	t.Helper()
	repo := self.onPhone()
	for _, agent := range self.followed() {
		newest := len(agent.commits) - 1
		userRecoveryWait(ctx, t, agent.native.Name+"'s newest file on the phone", func() (bool, error) {
			var content strings.Builder
			info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{RefName: agent.refName, Path: agent.commits[newest].path, Fresh: true}, &content)
			if err != nil {
				return false, err
			}
			if info.SignerSidecarId != agent.id || content.String() != agent.bodies[newest] {
				t.Fatalf("the phone opens %d bytes by %s", content.Len(), info.SignerSidecarId)
			}
			return true, nil
		})
	}
}

// An agent's own branch is its own: another's push to it is refused, whatever it holds.
func (self *userStore5Swarm) refuseOtherBranch(ctx context.Context, t testing.TB) {
	t.Helper()
	writer, other := self.agents[0], self.agents[1]
	const message = "Write to another agent's branch"
	writer.clone.run(ctx, t, "fetch", "--quiet", "origin", other.gitRef)
	writer.clone.run(ctx, t, "switch", "--quiet", "--detach", "FETCH_HEAD")
	if head := writer.clone.head(ctx, t); head != other.tip {
		t.Fatalf("%s fetched %s of %s's branch, want %s", writer.native.Name, head, other.native.Name, other.tip)
	}
	writer.clone.commit(ctx, t, "wrong-branch.txt", "This file belongs in the writer's own branch\n", message)
	output, err := writer.clone.try(ctx, "push", "origin", "HEAD:"+other.gitRef)
	if err == nil || !strings.Contains(output, "another sidecar's ref") {
		t.Errorf("a push to another agent's branch: %v\n%s", err, output)
	}
	self.closing.Screens().Showed(writer.native.Name, "another's branch", output)
	self.closing.Screens().Says(writer.native.Name, "another's branch", "rejected", "another sidecar's ref")
	self.closing.Effects().Refused("commit", message)
	if tip := self.remoteRefs(ctx, t)[other.gitRef]; tip != other.tip {
		t.Errorf("%s's branch moved to %s", other.native.Name, tip)
	}
	writer.clone.run(ctx, t, "switch", "--quiet", string(writer.refName))
}

// Another program takes the room on the disk that holds directory, the container's own, down to left bytes, until free.
func fillUserStoreDisk(t testing.TB, directory string, left int64) (free func()) {
	t.Helper()
	const tmpfsMagic = 0x01021994
	var stat syscall.Statfs_t
	if err := syscall.Statfs(directory, &stat); err != nil || int64(stat.Type) != tmpfsMagic || 16*1024*1024*1024 < int64(stat.Blocks)*stat.Bsize {
		t.Fatalf("the case fills only a container's own small disk, and %s is on %+v: %v", directory, stat, err)
	}
	file, err := os.CreateTemp(directory, "another-program-")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	taken := int64(stat.Bavail)*stat.Bsize - left
	if taken <= 0 {
		t.Fatalf("the disk has %d bytes left before it is filled", int64(stat.Bavail)*stat.Bsize)
	}
	for {
		if err = syscall.Fallocate(int(file.Fd()), 0, 0, taken); !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		os.Remove(file.Name())
		t.Fatalf("take %d bytes of the disk: %v", taken, err)
	}
	remove := sync.OnceFunc(func() { os.Remove(file.Name()) })
	userVariantCleanup(t, remove)
	return remove
}

// One more version of the phone's note, and how the app says it went.
func (self *userStore5Swarm) writeNote(ctx context.Context, t testing.TB, body []byte) *sdk.SidecarResult {
	t.Helper()
	repoId, err := sdk.ParseId(self.note.repo.RepoId().String())
	if err != nil {
		t.Fatal(err)
	}
	callback, result := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	self.world.Phone.app.GetEvs().Write(repoId, self.note.path, body, "", callback)
	written := userStoreAwait(ctx, t, "write the phone's note", result)
	if written.Ok {
		self.note.versions = append(self.note.versions, &caseFileWrite{deviceName: userVariantPhone, byteCount: len(body)})
	}
	return written
}

// The NAS's disk fills: a push to main says so and does not land, an agent's own branch waits, a write on the phone is
// refused, from which its app shows the full NAS, and everything still reads. With room again all three land, the branch
// by itself.
func (self *userStore5Swarm) fillNas(ctx context.Context, t testing.TB) {
	t.Helper()
	nas, screens := self.world.Nas, self.closing.Screens()
	agent := self.agents[userStore5DiskWorkerIndex]
	before := self.mainTip
	noteRepoId, err := sidecar.ParseId(userVariantResult(ctx, t, "create the repo of the phone's note", func(callback sdk.SidecarResultCallback) {
		self.world.Phone.app.GetEvs().CreateRepo("general", "notes", false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	self.note = &caseRepoFile{repo: self.world.Phone.app.Core().EvsClient().Repo(noteRepoId), path: "today.txt"}
	if written := self.writeNote(ctx, t, []byte("Look at the agents' branches\n")); !written.Ok {
		t.Fatalf("the phone's note on the NAS: %+v", written)
	}
	free := fillUserStoreDisk(t, filepath.Dir(nas.dir), userStore5DiskLeftByteCount)
	status := ""
	userRecoveryWait(ctx, t, "the full disk on the NAS", func() (bool, error) {
		output, err := nas.run(ctx, "storage", "status")
		status = output
		return err == nil && strings.Contains(output, "Storage full on "), fmt.Errorf("%w: %s", err, output)
	})
	screens.Showed(nas.Name, "storage status", status)
	screens.Says(nas.Name, "storage status", "Storage full on ", "refused until space is freed")
	storage := self.world.Phone.app.Storage()
	// the app asks a NAS it took for full again a minute later
	awaitFull := func(want bool) {
		t.Helper()
		waitCtx, cancel := context.WithTimeout(ctx, self.settings.ReturnTimeout)
		defer cancel()
		if err := s5Wait(waitCtx, func() error {
			callback, result := connect.NewBlockingApiCallback[*sdk.SidecarStorageStatus](ctx)
			storage.Status(callback)
			if state := userStoreAwait(ctx, t, "read the storage's state", result); state == nil || state.Full != want {
				return fmt.Errorf("the phone shows %+v", state)
			}
			return nil
		}); err != nil {
			t.Fatalf("a NAS that is full (%t) on the phone: %v", want, err)
		}
	}
	longNote := bytes.Repeat([]byte("What the agents did today\n"), userStore5HalfFileByteCount/26)
	if refused := self.writeNote(ctx, t, longNote); refused.Ok || refused.Code == "" {
		t.Errorf("a full NAS took the phone's note: %+v", refused)
	} else {
		t.Logf("STORE-5 the phone says of a write to a full NAS: %s %s", refused.Code, refused.Message)
	}
	awaitFull(true)

	self.commit(ctx, t, agent, userStore5HalfFileByteCount)
	if err := agent.merge(ctx); err != nil {
		t.Fatalf("a full store does not read: %v", err)
	}
	// main goes first: behind a branch that waits, a device's later push waits too, in the order made (DESIGN 11.11)
	asked := time.Now()
	output, err := agent.clone.try(ctx, "push", "origin", "HEAD:"+userStore5MainRef)
	if err == nil || !strings.Contains(output, "storage full") {
		t.Errorf("a push to a full NAS: %v\n%s", err, output)
	}
	t.Logf("STORE-5 git heard of the full NAS after %s", time.Since(asked).Round(time.Millisecond))
	screens.Showed(agent.native.Name, "push to a full NAS", output)
	screens.SaysError(agent.native.Name, "push to a full NAS", "storage full", "ur storage status")
	agent.clone.run(ctx, t, "push", "origin", agent.tip+":"+agent.gitRef)
	refs := self.remoteRefs(ctx, t)
	if refs[userStore5MainRef] != before || refs[agent.gitRef] == agent.tip {
		t.Errorf("a full NAS took a push: main is at %s and the agent's branch at %s", refs[userStore5MainRef], refs[agent.gitRef])
	}
	reading := self.clone(ctx, t, self.world.Laptop)
	if head := reading.head(ctx, t); head != before {
		t.Errorf("a clone of a full store stands at %s, want %s", head, before)
	}

	free()
	userRecoveryWait(ctx, t, "room on the NAS", func() (bool, error) {
		output, err := nas.run(ctx, "storage", "status")
		return err == nil && !strings.Contains(output, "Storage full on "), fmt.Errorf("%w: %s", err, output)
	})
	if written := self.writeNote(ctx, t, longNote); !written.Ok {
		t.Errorf("the phone's note once the NAS has room: %+v", written)
	}
	awaitFull(false)
	self.awaitBranches(ctx, t, []*userStore5Agent{agent})
	if landing := agent.land(ctx); landing.err != nil {
		t.Fatalf("the same push once the NAS has room: %v", landing.err)
	}
	self.requireOnMain(ctx, t, self.agents)
}

// Dana removes an agent whose merge is half sent. It never lands, git says so on the agent's machine, and what the agent
// landed before stays.
func (self *userStore5Swarm) removeWhilePushing(ctx context.Context, t testing.TB) {
	t.Helper()
	agent := self.agents[len(self.agents)-1]
	main, tip, kept := self.mainTip, agent.tip, len(agent.commits)
	self.commit(ctx, t, agent, userStore5HalfFileByteCount)
	if err := agent.merge(ctx); err != nil {
		t.Fatal(err)
	}
	cut := self.world.Ingress.CutAfter(agent.native.Name, userStore5HalfFileByteCount/2)
	type answer struct {
		output string
		err    error
	}
	pushed := make(chan answer, 1)
	go func() {
		output, err := agent.clone.try(ctx, "push", "origin", "HEAD:"+userStore5MainRef)
		pushed <- answer{output: output, err: err}
	}()
	select {
	case <-cut:
	case early := <-pushed:
		t.Fatalf("the push ended before half of it was sent: %v\n%s", early.err, early.output)
	case <-ctx.Done():
		t.Fatalf("the push sent less than half its file: %v", ctx.Err())
	}
	// the NAS still answers what it was sent, and finds no contract once the agent is out
	expectUserStartGone(t, self.closing, "the removed agent", agent.native.Binding.ClientId.String())
	revoking := self.world.Laptop.Terminal(ctx, t, "devices", "revoke", agent.id.String())
	revoking.AnswerOrdinaryRemoval()
	if screen := revoking.Await("Revoke it? [y/N] "); !strings.Contains(screen, agent.id.String()) {
		t.Fatalf("the laptop asks about another device: %q", screen)
	}
	revoking.Answer("yes")
	// the laptop came by an auth key, so api takes no removal of another device from it (DESIGN 7.10's Community row)
	if words := revoking.Finish(); !strings.Contains(words, userRevokedStaysSignedIn) {
		t.Errorf("the laptop says of the removed agent's sign-in: %q", words)
	}
	select {
	case early := <-pushed:
		t.Fatalf("git answered before the removed machine had its network back: %v\n%s", early.err, early.output)
	default:
	}
	self.world.Ingress.SetOffline(agent.native.Name, false)
	last := <-pushed
	t.Logf("STORE-5 git's answer to the removed agent's push: %v\n%s", last.err, last.output)
	again, err := agent.clone.try(ctx, "push", "origin", "HEAD:"+userStore5MainRef)
	t.Logf("STORE-5 git's answer to the removed agent's next push: %v\n%s", err, again)
	// no store took either and none ever will, so git calls neither done and says why (DESIGN 11.11's queue and fresh rows)
	for name, push := range map[string]answer{"push under way": last, "next push": {output: again, err: err}} {
		if push.err == nil || !strings.Contains(push.output, userStore5RemovedText) && !strings.Contains(push.output, userStore5RefusedText) {
			t.Errorf("git's answer to the removed agent's %s: %v\n%s", name, push.err, push.output)
		}
	}
	// Dana ends the agent's sign-in with her own, as the laptop said, and once the machine has learned that it is out, git
	// says so there
	removeUserSignIn(ctx, t, self.world, server.Id(agent.native.Binding.ClientId))
	learned, stop := context.WithTimeout(ctx, self.settings.RemovalTimeout)
	defer stop()
	removed := time.Now()
	if err := s5WaitEvery(learned, 5*time.Second, func() error {
		output, err := agent.clone.try(ctx, "push", "origin", "HEAD:"+userStore5MainRef)
		if err == nil || !strings.Contains(output, userStore5RemovedText) {
			return fmt.Errorf("git answers %v\n%s", err, output)
		}
		return nil
	}); err != nil {
		t.Errorf("the removed agent's git doesn't say that the machine is out: %v", err)
	}
	t.Logf("STORE-5 the removed agent's git says that the machine is out %s after its sign-in ended", time.Since(removed).Round(time.Second))
	self.closing.Effects().Refused("commit", agent.commits[kept].message)
	agent.commits, agent.bodies, agent.tip = agent.commits[:kept], agent.bodies[:kept], tip

	refs := self.remoteRefs(ctx, t)
	if refs[userStore5MainRef] != main || refs[agent.gitRef] != tip {
		t.Errorf("a removed agent moved main to %s or its branch to %s", refs[userStore5MainRef], refs[agent.gitRef])
	}
	// the others go on
	other := self.agents[3]
	self.commit(ctx, t, other, 0)
	self.pushBranches(ctx, t, []*userStore5Agent{other})
	self.awaitBranches(ctx, t, []*userStore5Agent{other})
	self.landTogether(ctx, t, []*userStore5Agent{other})
}

// `ur evs export` on Dana's laptop and on her NAS gives the same plain repository, which holds every branch and every
// commit an agent landed, and whose branches are object for object those of a live clone.
func (self *userStore5Swarm) export(ctx context.Context, t testing.TB) *userStartReturnGit {
	t.Helper()
	want := map[string]string{userStore5MainRef: self.mainTip}
	names := []string{"--ref=" + string(sidecar.EvsMainRefName)}
	for _, agent := range self.agents {
		want[agent.gitRef] = agent.tip
		names = append(names, "--ref="+string(agent.refName))
	}
	branchRefs := []string{}
	for ref := range want {
		branchRefs = append(branchRefs, ref)
	}
	slices.Sort(branchRefs)
	objects := func(git *userStartReturnGit, arguments ...string) []string {
		listed := strings.Fields(git.run(ctx, t, append([]string{"rev-list", "--objects", "--no-object-names"}, arguments...)...))
		slices.Sort(listed)
		return listed
	}
	refsOf := func(git *userStartReturnGit) string {
		return git.run(ctx, t, "for-each-ref", "--sort=refname", "--format=%(objectname) %(refname)")
	}
	exports := []*userStartReturnGit{}
	for _, native := range []*userVariantNative{self.world.Laptop, self.world.Nas} {
		directory := filepath.Join(t.TempDir(), "dana.git")
		output, err := native.run(ctx, append([]string{"evs", "export", self.repoId.String(), directory}, names...)...)
		if err != nil || strings.Contains(output, " refused:") {
			t.Fatalf("ur evs export on the %s: %v\n%s", native.Name, err, output)
		}
		export := self.gitIn(native, directory)
		export.run(ctx, t, "fsck", "--strict")
		for _, ref := range branchRefs {
			if tip := export.run(ctx, t, "rev-parse", ref); tip != want[ref] {
				t.Errorf("the %s exports %s at %s, want %s", native.Name, ref, tip, want[ref])
			}
		}
		for _, agent := range self.agents {
			for _, commit := range agent.commits {
				found := export.run(ctx, t, "log", "--format=%an %s", "--fixed-strings", "--grep="+commit.message, userStore5MainRef)
				if found != self.author+" "+commit.message {
					t.Errorf("the %s's export of main has %q of %q", native.Name, found, commit.message)
				}
			}
		}
		exports = append(exports, export)
	}
	if first, second := refsOf(exports[0]), refsOf(exports[1]); first != second {
		t.Errorf("the two exports have other refs:\n%s\nand:\n%s", first, second)
	}
	if first, second := objects(exports[0], "--all"), objects(exports[1], "--all"); !slices.Equal(first, second) {
		t.Errorf("the two exports hold %d and %d objects, not the same ones", len(first), len(second))
	}
	parent := t.TempDir()
	self.gitIn(self.world.Laptop, parent).run(ctx, t, "clone", "--quiet", "--mirror", "ur://"+self.world.NetworkId().String()+"/id:"+self.repoId.String(), "mirror.git")
	mirror := self.gitIn(self.world.Laptop, filepath.Join(parent, "mirror.git"))
	mirror.run(ctx, t, "fsck", "--strict")
	if live, exported := objects(mirror, branchRefs...), objects(exports[0], branchRefs...); !slices.Equal(live, exported) {
		t.Errorf("a live clone holds %d objects of the branches and the export %d, not the same ones", len(live), len(exported))
	}
	return mirror
}

// Hands the close every file and commit of the swarm, and what each device showed of them.
func (self *userStore5Swarm) arrangeSwarmClose(ctx context.Context, t testing.TB, mirror *userStartReturnGit) {
	t.Helper()
	closing, world := self.closing, self.world
	capture, effects, screens := world.World.T3().Net().Capture(), closing.Effects(), closing.Screens()
	repo, core := self.onPhone(), world.Phone.app.Core()
	laptop, nas := world.Laptop, world.Nas
	files := []*caseRepoFile{{repo: repo, path: self.fileName, versions: []*caseFileWrite{{deviceName: laptop.Name}}}}
	deviceNames := map[sidecar.Id]string{laptop.Binding.SidecarId: laptop.Name, nas.Binding.SidecarId: nas.Name, core.Identity().SidecarId: "phone"}
	effects.Did("commit", "Start Dana's repository")
	effects.Did("ref", userStore5MainRef+" at "+self.mainTip)
	for _, agent := range self.agents {
		deviceNames[agent.id] = agent.native.Name
		effects.Did("ref", agent.gitRef+" at "+agent.tip)
		for _, commit := range agent.commits {
			effects.Did("commit", commit.message)
			files = append(files, &caseRepoFile{repo: repo, path: commit.path, versions: []*caseFileWrite{{deviceName: commit.deviceName}}})
		}
	}
	effects.Read("commit", func(ctx context.Context) ([]string, error) {
		command := exec.CommandContext(ctx, mirror.binary, "log", "--branches", "--no-merges", "--format=%s")
		command.Dir, command.Env = mirror.dir, mirror.env
		output, err := command.Output()
		return strings.Split(strings.TrimSpace(string(output)), "\n"), err
	})
	effects.Read("ref", func(ctx context.Context) ([]string, error) {
		output, err := self.onLaptop.try(ctx, "ls-remote", "--refs", "origin")
		refs := []string{}
		for line := range strings.Lines(output) {
			if tip, ref, found := strings.Cut(strings.TrimSpace(line), "\t"); found {
				refs = append(refs, ref+" at "+tip)
			}
		}
		return refs, err
	})
	closing.Plant(capture, "agent's notes", strings.TrimSpace(self.agents[0].bodies[0]))
	closing.Plant(capture, "commit author", self.author)
	screens.Showed(laptop.Name, "main", self.onLaptop.run(ctx, t, "log", "--no-merges", "--format=%an%n%s", "HEAD"))
	screens.Says(laptop.Name, "main", self.author, self.agents[0].commits[0].message)
	screens.Reads("phone", "notes", func(ctx context.Context) (string, error) {
		var content strings.Builder
		_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: self.agents[0].commits[0].path, Fresh: true}, &content)
		return content.String(), err
	})
	screens.Says("phone", "notes", self.agents[0].bodies[0])
	statements := append([]string{"indexer_set by " + nas.Name}, slices.Repeat([]string{"sidecar_admit by " + nas.Name}, 2+len(self.agents))...)
	closing.expect(&caseNetwork{
		network: world.Network, client: core.ConfigFollower().Client(), community: true, deviceNames: deviceNames, files: append(files, self.note),
		statements: append(statements, "repo_create by phone", "repo_grant by phone", "repo_create by phone", "sidecar_revoke by "+laptop.Name),
	})
}
