//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The stock schedule, the laptop's clock and the phone's view of the laptop that PAR-6 to PAR-10 share.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// One scheduled run of a PAR case, which reports its qualification once the case and its fixture have ended.
type parStockRun struct {
	caseName string
	seed     uint64
	chaos    bool
	// the case's checkpoints, one of which chaos cuts EVS at
	checkpoints int
	reached     int
	cuts        int
	completed   bool
}

// The schedule the runner asked for, nil where the case runs alone.
func parStockRunFor(t *testing.T, caseName string, checkpoints int) *parStockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || os.Getenv("SIDECAR_E2E_VARIANT") != "default" ||
		(chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("the %s schedule requires the default stack variant, a canonical decimal seed and an explicit chaos mode", caseName)
	}
	run := &parStockRun{caseName: caseName, seed: seed, chaos: chaos == "1", checkpoints: checkpoints}
	t.Cleanup(func() { run.report(t) })
	return run
}

// Prints the case's qualification, once, for a case that finished with the cuts its schedule asked for.
func (self *parStockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantCuts := 0
	if self.chaos {
		wantCuts = 1
	}
	if !self.completed || self.reached != self.checkpoints || self.cuts != wantCuts {
		t.Fatalf("%s completed=%t, reached %d checkpoints and met %d faults, want %d and %d",
			self.caseName, self.completed, self.reached, self.cuts, self.checkpoints, wantCuts)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		self.caseName, strconv.FormatUint(self.seed, 10), self.chaos, self.cuts)
}

// Passes one checkpoint of the case. On the checkpoint the seed picks under chaos, EVS stops, a device of hers sees
// its retryable refusal, during runs, and EVS starts again before the case goes on. An agent's opening and a child's
// launch first claim the session in the store, so during holds what an open run does by itself: its model calls, its
// tools and its end. Answers whether EVS was stopped.
func (self *parStockRun) checkpoint(ctx context.Context, t testing.TB, stack *parStack, during func()) bool {
	t.Helper()
	index := 0
	if self != nil {
		index = self.reached
		self.reached++
	}
	if self == nil || !self.chaos || self.seed%uint64(self.checkpoints) != uint64(index) {
		during()
		return false
	}
	block := stack.world.Block(WorldBlockEvs)
	runs := block.RunCount()
	if err := stack.world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop %s's EVS block: %v", self.caseName, err)
	}
	window, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var body bytes.Buffer
	device := stack.laptop.Sidecar()
	if stack.phone != nil {
		device = stack.phone.app.Core()
	}
	_, err := device.EvsClient().Repo(stack.vaultId).ReadHead(window, &sidecar.EvsReadArgs{Path: "absent", Fresh: true}, &body)
	refusal, ok := sidecar.EvsErrorOf(err)
	if !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() || body.Len() != 0 {
		t.Fatalf("Dana's device did not see EVS's retryable refusal at checkpoint %d: %v", index, err)
	}
	began := time.Now()
	defer func() {
		// before the case's own cleanup releases what its agents wait for
		if t.Failed() {
			t.Logf("with EVS stopped %s after the stretch began, the device waited in:\n%s", time.Since(began).Round(time.Millisecond), parHarnessStacks())
		}
	}()
	during()
	if _, available := block.Status(); available || block.RunCount() != runs {
		t.Fatal("the EVS block did not stay stopped through the checkpoint")
	}
	if err := stack.world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart %s's EVS block: %v", self.caseName, err)
	}
	if block.RunCount() != runs+1 {
		t.Fatal("the EVS block did not start exactly once")
	}
	self.cuts++
	return true
}

// Where the Harness's goroutines wait, equal stacks counted once, for a failed case's log.
func parHarnessStacks() string {
	var profile bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&profile, 1); err != nil {
		return err.Error()
	}
	stacks := []string{}
	for _, stack := range strings.Split(profile.String(), "\n\n") {
		if strings.Contains(stack, "sidecar.(*harness") || strings.Contains(stack, "sidecar.(*Harness") {
			stacks = append(stacks, stack)
		}
	}
	return strings.Join(stacks, "\n\n")
}

// The laptop's clock: real time, plus what the case has advanced it by, so ten minutes of waiting pass in a step
// while signed requests stay close to the services' time until then.
type parClock struct {
	stateLock sync.Mutex
	offset    time.Duration
	timers    map[*parClockTimer]bool
}

// One call set on the clock.
type parClockTimer struct {
	due  time.Time
	call func()
	stop func() bool
}

var _ sidecar.Clock = (*parClock)(nil)

// A clock at the machine's time, with no timer.
func newParClock() *parClock {
	return &parClock{timers: map[*parClockTimer]bool{}}
}

// See sidecar.Clock.
func (self *parClock) Now() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.nowWithLock()
}

// The machine's time moved by the offset. The caller holds the state lock.
func (self *parClock) nowWithLock() time.Time {
	return sidecar.RealClock{}.Now().Add(self.offset)
}

// See sidecar.Clock.
func (self *parClock) After(timeout time.Duration) <-chan time.Time {
	fired := make(chan time.Time, 1)
	self.AfterFunc(timeout, func() { fired <- self.Now() })
	return fired
}

// Calls call after timeout on this clock, unless stop comes first.
func (self *parClock) AfterFunc(timeout time.Duration, call func()) (stop func() bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	timer := &parClockTimer{due: self.nowWithLock().Add(timeout), call: call}
	self.timers[timer] = true
	self.armWithLock(timer)
	return func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		pending := self.timers[timer]
		delete(self.timers, timer)
		timer.stop()
		return pending
	}
}

// Sets the real timer that brings a call due at the clock's present offset.
func (self *parClock) armWithLock(timer *parClockTimer) {
	timer.stop = sidecar.RealClock{}.AfterFunc(max(0, timer.due.Sub(self.nowWithLock())), func() {
		self.stateLock.Lock()
		pending := self.timers[timer]
		if pending && self.nowWithLock().Before(timer.due) {
			// an older arming of a timer the clock has since moved
			self.stateLock.Unlock()
			return
		}
		delete(self.timers, timer)
		self.stateLock.Unlock()
		if pending {
			timer.call()
		}
	})
}

// Moves the clock on by step, and with it every call set on it.
func (self *parClock) advance(step time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.offset += step
	for timer := range self.timers {
		timer.stop()
		self.armWithLock(timer)
	}
}

// Gives the laptop's Harness a clock of its own, since the services refuse the proofs of a device whose clock runs ahead.
// The case moves it in one step, as no real clock moves, and each run's claim outlasts the step (parHoldRuns).
func parHarnessClock(clock *parClock) func(core *sidecar.SidecarSettings) {
	return func(core *sidecar.SidecarSettings) {
		core.Harness.SetClockForTest(clock)
	}
}

// How long Dana's devices hold a run they have claimed: past any case, its outage and any step of its clock.
const parRunClaim = time.Hour

// Has a device hold its runs through the case. By QD-2094 a run whose claim is not renewed ends at once, and at the
// release's 30 s between renewals one falls within an outage by chance, which would end the run the case follows.
func parHoldRuns(core *sidecar.SidecarSettings) {
	if core.Harness == nil {
		core.Harness = sidecar.DefaultHarnessSettings()
	}
	core.Harness.SessionClaimDuration, core.Harness.SessionClaimMaxDuration = parRunClaim, parRunClaim
	core.Harness.SessionClaimRenewAfter = parRunClaim / 2
}

// Dana's phone app, which holds its runs as her laptop does.
func openParPhoneApp(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
	t.Helper()
	app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, parHoldRuns)
	if err != nil {
		t.Fatalf("open the SDK app: %v", err)
	}
	hearCaseApp(t, app)
	return app
}

// The phone's view of the laptop's Harness: the app in process, over device SSH to the laptop's own endpoint, as PAR-2's
// phone has it (userParPhone).
type parPhoneView struct {
	view   *sdk.SidecarHarness
	laptop string
}

// Opens the laptop's Harness on the phone over the network's own SSH, and watches it.
func openParPhoneView(ctx context.Context, t testing.TB, stack *parStack) *parPhoneView {
	t.Helper()
	desk, phone := stack.laptop.Sidecar(), stack.phone.app.Core()
	view, err := stack.phone.app.NewHarness(`{}`)
	if err != nil {
		t.Fatalf("open the Harness on the phone: %v", err)
	}
	result := &parPhoneView{view: view, laptop: "device:" + desk.Identity().SidecarId.String()}
	cores := []*sidecar.Sidecar{desk, phone}
	// a device that has heard of a newer config than it has verified reviews no key
	syncUserBot5(ctx, t, cores...)
	registerUserParKey(ctx, t, stack.view, desk, cores)
	registerUserParKey(ctx, t, view, phone, cores)
	phoneId, networkId := phone.Identity().SidecarId, desk.Identity().NetworkId
	endpoint, err := desk.NewSshDeviceEndpoint(func(ctx context.Context, _ net.Conn) (sidecar.Id, sidecar.AclSubject, error) {
		return networkId, sidecar.AclSidecarSubject(phoneId), ctx.Err()
	})
	if err != nil {
		t.Fatalf("serve the laptop's Harness to the phone: %v", err)
	}
	phone.UseDeviceSshDialForTest(t, func(dialCtx context.Context, _, deviceId sidecar.Id) (net.Conn, error) {
		if "device:"+deviceId.String() != result.laptop {
			return nil, sidecar.ErrRemoteHarnessUnavailable
		}
		// both ends of an SSH handshake write first, which a net.Pipe never finishes
		caller, host, err := userBot5Stream(dialCtx)
		if err != nil {
			return nil, err
		}
		go endpoint.Serve(ctx, host)
		return caller, nil
	})
	// the phone opens nothing on a configuration that moves meanwhile, so it first reads the one the laptop stands at
	if _, err := phone.ConfigFollower().Client().WaitFor(ctx, desk.ConfigFollower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("read the network's configuration on the phone: %v", err)
	}
	if err := view.Manage(result.laptop); err != nil {
		t.Fatalf("open the laptop's Harness from the phone: %v", err)
	}
	if err := view.Watch(result.laptop, `{"level":"all"}`); err != nil {
		t.Fatalf("watch the laptop from the phone: %v", err)
	}
	return result
}

// Leaves the laptop's Harness, so Dana no longer attends its runs from the phone.
func (self *parPhoneView) leave() {
	self.view.Unmanage(self.laptop)
}

// The questions that wait on an agent's run, as the phone's card shows them.
func (self *parPhoneView) questions(t testing.TB, agent sidecar.HarnessAgent) []*sidecar.HarnessQuestionRequest {
	t.Helper()
	encoded, err := self.view.PendingQuestions(agent.Id().String(), agent.Run().Id().String())
	if err != nil {
		t.Fatalf("read the questions on the phone: %v", err)
	}
	questions := []*sidecar.HarnessQuestionRequest{}
	if err := json.Unmarshal([]byte(encoded), &questions); err != nil {
		t.Fatal(err)
	}
	return questions
}

// Waits for the one question of an agent's run to show on the phone.
func (self *parPhoneView) asked(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) *sidecar.HarnessQuestionRequest {
	t.Helper()
	var questions []*sidecar.HarnessQuestionRequest
	awaitPassiveVaultT3(t, ctx, agent.Name()+"'s question on the phone", func(context.Context) (bool, error) {
		questions = self.questions(t, agent)
		return len(questions) != 0, nil
	})
	if len(questions) != 1 {
		t.Fatalf("Dana's phone shows %d questions from %s", len(questions), agent.Name())
	}
	return questions[0]
}

// Dana's choice on her phone.
func (self *parPhoneView) answer(t testing.TB, question *sidecar.HarnessQuestionRequest, choice int) {
	t.Helper()
	encoded, err := json.Marshal(&sidecar.HarnessQuestionResponse{Id: question.Id, Answers: []sidecar.HarnessQuestionAnswer{{Question: 0, Choices: []int{choice}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := self.view.RespondQuestion(question.AgentId.String(), question.RunId.String(), string(encoded)); err != nil {
		t.Fatalf("answer the child's question on the phone: %v", err)
	}
}

// Every private text of the case stayed out of what the services stored, carried and logged.
func (self *parStack) checkPrivacy(t testing.TB) {
	t.Helper()
	stores, err := sidecart3.CaptureStores(self.world.T3().Net(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, capture := range []*sidecartest.PrivacyCapture{self.privacy, self.authorization} {
		for _, finding := range capture.Scan() {
			t.Errorf("private text %s appeared in %s as %s", finding.Needle, finding.Class, finding.Form)
		}
	}
	objects, keys, rows := stores.Counts()
	if objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 ||
		self.authorization.ItemCount(sidecartest.PrivacyClassHandler) == 0 {
		t.Fatalf("check the captured stores: %d objects, %d Redis keys, %d PostgreSQL rows, errors %v", objects, keys, rows, stores.Errors())
	}
}

// A private text of the case, which only Dana's devices may hold in the clear.
func (self *parStack) canary(label string) string {
	text := self.privacy.CanaryText(label)
	self.authorization.Forbid(label, []byte(text))
	self.planted = append(self.planted, &parPlanted{label: label, text: text})
	return text
}
