//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// WEB-4 (INTEGRATION.md section 7) between Dana's own devices, on hosted and on her NAS: apps listen through the sdk,
// stock `ur` devices through `ur socket listen`, and an agent on her laptop asks through `ur mcp`.
// user_web_workers_test.go keeps the same queue between in-process devices, with the approval vault read back.

package sidecare2e

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// the workers, and the desktops of the two people, as the front's log and the screens know them
	userWeb4Heavy    = "heavy"
	userWeb4Light    = "light"
	userWeb4Drained  = "drained"
	userWeb4Killed   = "killed"
	userWeb4Stranger = "stranger"
)

// How many jobs the case gives out and what its workers weigh, and how long each step may take.
type userWeb4DevicesSettings struct {
	JobCount int
	// How many of the jobs are given out before a worker drains, which the workers' weights are read from.
	WeighedJobCount int
	HeavyWeight     int32
	LightWeight     int32
	// How long one dial may take to reach a worker: three Finds of two tickets, each waiting 5 s for its listener.
	DialTimeout time.Duration
	// How long a listener may take to show or go at the service: a heartbeat is 15 s, a lease 45 s.
	LeaseTimeout time.Duration
	// How long the agent's grant lasts from when it asks, long enough for the phone's yes and one visit.
	GrantLife time.Duration
	// How long the agent's request may take to show on the phone. It leaves the laptop at once.
	RequestTimeout time.Duration
	// How long the services' Redis answers nothing before it is back empty.
	RedisPause time.Duration
	// How long connect may take to know every connected device again after Redis lost it: a process has all its residents
	// look for their records soon after the first sign of it, or each looks at its own refresh, every 75 s, and the
	// device of one whose record is gone then connects again.
	ResidentTimeout time.Duration
	// How long the network's own store may stay out of the phone's reach then: a session the store's holder began before
	// the phone's key was listed again ends after a minute, and connect begins the next one or two minutes later.
	StoreTimeout time.Duration
}

// Long enough for a loaded machine.
func defaultUserWeb4DevicesSettings() *userWeb4DevicesSettings {
	return &userWeb4DevicesSettings{
		JobCount:        100,
		WeighedJobCount: 60,
		HeavyWeight:     300,
		LightWeight:     100,
		DialTimeout:     40 * time.Second,
		LeaseTimeout:    75 * time.Second,
		GrantLife:       75 * time.Second,
		RequestTimeout:  30 * time.Second,
		RedisPause:      3 * time.Second,
		ResidentTimeout: 100 * time.Second,
		StoreTimeout:    4 * time.Minute,
	}
}

// WEB-4 on hosted through the devices store runs.
func TestE2eUserWeb4Devices(t *testing.T) {
	runUserWeb4Native(t, newUserVariantRun(t, "WEB-4", userVariantHosted))
}

// Four of Dana's machines take jobs under one name, two of them apps of different weights. Her laptop gives out a
// hundred: each reaches one worker that is there and that her policy lets listen, the heavier one more often, while one
// drains, one is killed, her laptop's own listen is refused by her policy and a stranger's worker listens on the same
// name in a network of its own. The services' Redis goes away and comes back empty, no open job drops, and the workers
// register again. A device her policy lets dial no payroll is told the same whether one listens there or not. Her agent
// lists the names, asks for a listener she approves on her phone, and loses it when the grant ends. With chaos Redis
// goes away once more, before the agent asks.
func runUserWeb4Native(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "WEB-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentSockets}
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		journey := &userWeb4Journey{
			world: world, run: run, closing: closing, privacy: privacy, settings: defaultUserWeb4DevicesSettings(),
			jobs:    "jobs/" + privacy.Canary("queue's name"),
			payroll: "payroll/" + privacy.Canary("payroll's name"),
			retired: "retired/" + privacy.Capture.CanaryText("retired payroll's name"),
			reports: "reports/" + privacy.Canary("agent's name"),
			workers: map[string]int{}, received: map[string][]string{},
		}
		defer journey.close()
		// Dana's app makes her vault, for the requests it decides, before the workers are let in
		awaitWorldMemberVault(ctx, t, world.Phone.app.Core().ConfigFollower(), world.Network.MemberId())
		heavy, light := world.AddPhone(ctx, t), world.AddPhone(ctx, t)
		drained, killed := world.AddNative(ctx, t, userWeb4Drained), world.AddNative(ctx, t, userWeb4Killed)
		strangerWorld, stranger := openUserVariantStranger(ctx, t, world, userWeb4Stranger)
		journey.stranger, journey.strangerId = strangerWorld, stranger.Binding.SidecarId
		journey.savePolicy(ctx, t, []*userSdkPhone{world.Phone, heavy, light}, []*userVariantNative{world.Laptop, drained, killed})

		journey.listenApp(ctx, t, userWeb4Heavy, heavy, journey.jobs, journey.settings.HeavyWeight)
		journey.listenApp(ctx, t, userWeb4Light, light, journey.jobs, journey.settings.LightWeight)
		journey.listenApp(ctx, t, userWeb4Heavy, heavy, journey.payroll, 0)
		journey.listenNative(ctx, t, drained, journey.jobs)
		journey.listenNative(ctx, t, killed, journey.jobs)
		journey.listenNative(ctx, t, stranger, journey.jobs)
		journey.refusesLaptop(ctx, t)
		journey.awaitListeners(ctx, t, heavy.app.GetSidecarId().String(), light.app.GetSidecarId().String(),
			drained.Binding.SidecarId.String(), killed.Binding.SidecarId.String())
		journey.openForward(ctx, t)

		// by weight, over workers that are all there. The first job of the worker that drains next stays open: which
		// worker a later job reaches is by weight, so none can be waited for (§9.7)
		var held *userWeb4Job
		for range journey.settings.WeighedJobCount {
			job := journey.dial(ctx, t)
			if held == nil && job.worker == userWeb4Drained {
				held = job
				continue
			}
			job.finish(t)
		}
		journey.requireWeighed(t)
		if held == nil {
			t.Fatalf("no job reached the %s worker", userWeb4Drained)
		}

		// one drains: the job it has ends on it, and no other comes to it
		if output, err := drained.run(ctx, "socket", "drain", journey.jobs); err != nil || !strings.Contains(output, "draining 1") {
			t.Fatalf("ur socket drain: %v\n%s", err, output)
		}
		journey.awaitListeners(ctx, t, heavy.app.GetSidecarId().String(), light.app.GetSidecarId().String(), killed.Binding.SidecarId.String())
		before := journey.count(userWeb4Drained)
		// one is killed: its lease still stands, and no job is lost to it
		if err := killed.process.Signal(syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		<-killed.done
		for journey.jobCount+2 < journey.settings.JobCount {
			journey.dial(ctx, t).finish(t)
		}
		if after := journey.count(userWeb4Drained); after != before {
			t.Errorf("a draining worker got %d more jobs", after-before)
		}
		held.ping(t)
		held.finish(t)
		journey.agentListens(ctx, t)

		// the services lose Redis with two jobs open
		first, second := journey.dial(ctx, t), journey.dial(ctx, t)
		journey.loseRedis(ctx, t)
		first.ping(t)
		second.ping(t)
		journey.awaitListeners(ctx, t, heavy.app.GetSidecarId().String(), light.app.GetSidecarId().String())
		first.ping(t)
		second.ping(t)
		if run.Chaos {
			journey.loseRedis(ctx, t)
			run.AddFaults(1)
			journey.awaitListeners(ctx, t, heavy.app.GetSidecarId().String(), light.app.GetSidecarId().String())
		}
		// each device's resident is made again too, under the open jobs, and its key listed again, and then a device
		// that never spoke to a worker reaches one
		journey.awaitDevicesKnown(ctx, t, world.Laptop.Binding.ClientId, world.Phone.app.Core().Identity().ClientId,
			heavy.app.Core().Identity().ClientId, light.app.Core().Identity().ClientId)
		first.ping(t)
		second.ping(t)
		journey.awaitStore(ctx, t, world.Laptop.Binding.ClientId, world.Phone.app.Core().Identity().ClientId, heavy.app.Core().Identity().ClientId,
			light.app.Core().Identity().ClientId, drained.Binding.ClientId, killed.Binding.ClientId)
		journey.dialsBySdk(ctx, t)
		first.finish(t)
		second.finish(t)

		journey.deniesAlike(ctx, t)
		journey.requireOneEach(t)

		privacy.Check(ctx, t)
		journey.checkAgentReads(t)
		journey.arrangeClose(t)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// One run of the case: the queue's workers, the laptop that gives the jobs out, the agent on it, and who took what.
type userWeb4Journey struct {
	world    *userVariantWorld
	run      *userVariantRun
	closing  *caseClose
	privacy  *userVariantPrivacy
	settings *userWeb4DevicesSettings
	// another person's network, with a worker on the queue's name
	stranger   *userVariantWorld
	strangerId sidecar.Id
	// the names, each with a word of Dana's no server may read
	jobs    string
	payroll string
	retired string
	reports string
	// where the laptop's forward to the queue listens
	forward string
	// the agent's session with the laptop's `ur mcp`, once it made its first call
	agent *mcpclient.ClientSession
	// every result it was given
	agentReads []*sidecartest.PrivacyItem

	// how many jobs the laptop has given out
	jobCount int
	closes   []func()
	serving  sync.WaitGroup

	stateLock sync.Mutex
	// the jobs each worker took, and which workers took each job
	workers  map[string]int
	received map[string][]string
	errs     []error
}

// Ends every listener and waits for what serves.
func (self *userWeb4Journey) close() {
	for _, end := range slices.Backward(self.closes) {
		end()
	}
	self.serving.Wait()
}

// The workers may listen on the queue and the heavy one on payroll, every device of Dana's may dial the queue and what
// the agent asks for, and payroll and a payroll nobody serves only the heavy worker.
func (self *userWeb4Journey) savePolicy(ctx context.Context, t testing.TB, apps []*userSdkPhone, natives []*userVariantNative) {
	t.Helper()
	phone, heavy, light := apps[0].app.GetSidecarId(), apps[1].app.GetSidecarId(), apps[2].app.GetSidecarId()
	laptop, drained, killed := natives[0].Binding.SidecarId, natives[1].Binding.SidecarId, natives[2].Binding.SidecarId
	policy := fmt.Sprintf(`{
		"grants":[
			{"src":["sidecar:%s","sidecar:%s","sidecar:%s","sidecar:%s"],"dst":["sock:%s"],"allow":["listen"]},
			{"src":["sidecar:%s"],"dst":["sock:%s","sock:%s"],"allow":["listen","dial"]},
			{"src":["autogroup:member"],"dst":["sock:%s","sock:%s"],"allow":["dial"]}
		],
		"requests":[{"src":["sidecar:%s"],"dst":["sock:%s"],"allow":["listen"],"maxExpiry":"1h","approver":["autogroup:self"],"evidence":["device"]}]
	}`, heavy, light, drained, killed, self.jobs, heavy, self.payroll, self.retired, self.jobs, self.reports, laptop, self.reports)
	version := self.world.savePolicy(ctx, t, []byte(policy))
	for _, native := range natives {
		native.AwaitConfig(ctx, t, version)
	}
	for _, each := range apps {
		follower := each.app.Core().ConfigFollower()
		userRecoveryWait(ctx, t, "Dana's policy on her apps", func() (bool, error) {
			engine, _ := follower.StandingPolicy()
			return engine != nil && version <= engine.Pin().GetVersion(), nil
		})
	}
	t.Logf("the policy of phone %s, laptop %s and four workers is in force from %d", phone, laptop, version)
}

// Counts a job for worker, then answers its lines until the dialer ends it.
func (self *userWeb4Journey) serve(worker string, stream io.ReadWriteCloser) {
	defer stream.Close()
	reader := bufio.NewReader(stream)
	job, err := reader.ReadString('\n')
	if err != nil {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.errs = append(self.errs, fmt.Errorf("%s read no job: %w", worker, err))
		return
	}
	job = strings.TrimSpace(job)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.workers[worker] += 1
		self.received[job] = append(self.received[job], worker)
	}()
	for answer := worker + "\n"; ; answer = "pong\n" {
		if _, err := io.WriteString(stream, answer); err != nil {
			return
		}
		if _, err := reader.ReadString('\n'); err != nil {
			return
		}
	}
}

// How many jobs a worker took so far.
func (self *userWeb4Journey) count(worker string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.workers[worker]
}

// An sdk socket as a stream of bytes.
type userWeb4AppStream struct {
	socket *sdk.Socket
}

// See io.Reader. A message that is empty and the last ends the stream.
func (self *userWeb4AppStream) Read(data []byte) (int, error) {
	read, err := self.socket.Read(min(len(data), 32*1024))
	if err != nil {
		return 0, err
	}
	if len(read.Data) == 0 && read.Eof {
		return 0, io.EOF
	}
	return copy(data, read.Data), nil
}

// See io.Writer.
func (self *userWeb4AppStream) Write(data []byte) (int, error) { return self.socket.Write(data) }

// See io.Closer.
func (self *userWeb4AppStream) Close() error { return self.socket.Close() }

// An app listens on name through the sdk, 0 taking the default weight, and serves each stream as worker.
func (self *userWeb4Journey) listenApp(ctx context.Context, t testing.TB, worker string, phone *userSdkPhone, name string, weight int32) {
	t.Helper()
	sockets := phone.app.GetSockets()
	if _, err := sockets.ListenExpires(name, weight, time.Minute.Milliseconds()); err == nil {
		t.Fatalf("%s's listen that asks no grant took an end for one", worker)
	}
	listener, err := sockets.Listen(name, weight)
	if err != nil {
		t.Fatalf("%s's app listens on its name: %v", worker, err)
	}
	self.closes = append(self.closes, func() { listener.Close() })
	self.serving.Go(func() {
		for {
			socket, err := listener.Accept(0)
			if err != nil {
				return
			}
			self.serving.Go(func() { self.serve(worker, &userWeb4AppStream{socket: socket}) })
		}
	})
}

// A server on this computer for worker, as the program a person points `ur socket listen` at.
func (self *userWeb4Journey) openProgram(t testing.TB, worker string) string {
	t.Helper()
	program, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	self.closes = append(self.closes, func() { program.Close() })
	self.serving.Go(func() {
		for {
			conn, err := program.Accept()
			if err != nil {
				return
			}
			// `ur socket listen` looks whether its target answers with a connection that says nothing
			self.serving.Go(func() {
				reader := bufio.NewReader(conn)
				if _, err := reader.Peek(1); err != nil {
					conn.Close()
					return
				}
				self.serve(worker, &userWeb4ProgramStream{Conn: conn, reader: reader})
			})
		}
	})
	return program.Addr().String()
}

// A program's connection whose first bytes its reader already holds.
type userWeb4ProgramStream struct {
	net.Conn
	reader *bufio.Reader
}

// See io.Reader.
func (self *userWeb4ProgramStream) Read(data []byte) (int, error) { return self.reader.Read(data) }

// Has a stock device listen on a name for a program beside it, which works as the device's worker.
func (self *userWeb4Journey) listenNative(ctx context.Context, t testing.TB, native *userVariantNative, name string) {
	t.Helper()
	target := self.openProgram(t, native.Name)
	output, err := native.run(ctx, "socket", "listen", name, target)
	if err != nil || !strings.Contains(output, "listen  "+name+" to "+target+" (serving)") {
		t.Fatalf("ur socket listen on the %s: %v\n%s\n%s", native.Name, err, output, native.recentLogs())
	}
}

// Dana's policy names the laptop as no worker, and its `ur socket listen` says so.
func (self *userWeb4Journey) refusesLaptop(ctx context.Context, t testing.TB) {
	t.Helper()
	laptop := self.world.Laptop
	output, err := laptop.run(ctx, "socket", "listen", self.jobs, self.openProgram(t, laptop.Name))
	var exit *exec.ExitError
	if !errors.As(err, &exit) || !strings.Contains(output, "denied") {
		t.Fatalf("a listen Dana's policy does not allow ended with %v\n%s", err, output)
	}
	self.closing.Screens().Showed(laptop.Name, "refused listen", output)
	self.closing.Screens().Says(laptop.Name, "refused listen", "denied")
}

// Waits until exactly sidecarIds listen on the queue and serve, as `ur socket listeners` on the laptop says. One that
// was killed stays listed until its lease ends, so it is left out of what is asked.
func (self *userWeb4Journey) awaitListeners(ctx context.Context, t testing.TB, sidecarIds ...string) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, self.settings.LeaseTimeout)
	defer cancel()
	if err := s5Wait(waitCtx, func() error {
		output, err := self.world.Laptop.run(waitCtx, "socket", "listeners", self.jobs)
		if err != nil {
			return err
		}
		if strings.Contains(output, self.strangerId.String()) {
			return fmt.Errorf("it lists another network's: %q", output)
		}
		for _, sidecarId := range sidecarIds {
			if !regexp.MustCompile(`(?m)^sidecar ` + sidecarId + ` .* v[0-9]+\r?$`).MatchString(output) {
				return fmt.Errorf("%s is not among %q", sidecarId, output)
			}
		}
		if serving := len(regexp.MustCompile(`(?m)^sidecar .* v[0-9]+\r?$`).FindAllString(output, -1)); serving != len(sidecarIds) {
			return fmt.Errorf("%d listeners serve, not %d: %q", serving, len(sidecarIds), output)
		}
		return nil
	}); err != nil {
		t.Fatalf("the queue's listeners: %v\n%s", err, self.world.Laptop.recentLog())
	}
}

var userWeb4Forward = regexp.MustCompile(`(?m)^dial    \S+ from (127\.0\.0\.1:[0-9]+) \(loopback only\)`)

// `ur socket dial --listen` on the laptop: the queue as a local port of the orchestrator's.
func (self *userWeb4Journey) openForward(ctx context.Context, t testing.TB) {
	t.Helper()
	output, err := self.world.Laptop.run(ctx, "socket", "dial", self.jobs, "--listen=127.0.0.1:0")
	forward := userWeb4Forward.FindStringSubmatch(output)
	if err != nil || forward == nil {
		t.Fatalf("ur socket dial --listen: %v\n%s", err, output)
	}
	self.forward = forward[1]
}

// One job on an open connection.
type userWeb4Job struct {
	name   string
	worker string
	conn   io.ReadWriteCloser
	reader *bufio.Reader
	// what the laptop's daemon, which carries the stream, said last
	laptopLog func() string
}

// Gives the next job out through the laptop's forward, and answers with the worker that took it.
func (self *userWeb4Journey) dial(ctx context.Context, t testing.TB) *userWeb4Job {
	t.Helper()
	conn, err := net.DialTimeout("tcp", self.forward, self.settings.DialTimeout)
	if err != nil {
		t.Fatal(err)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if err := conn.SetDeadline(time.Now().Add(self.settings.DialTimeout)); err != nil {
		t.Fatal(err)
	}
	job := self.give(t, conn)
	if err := conn.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	return job
}

// Gives out the next job on conn, and waits for the worker that takes it.
func (self *userWeb4Journey) give(t testing.TB, conn io.ReadWriteCloser) *userWeb4Job {
	t.Helper()
	job := &userWeb4Job{
		name: fmt.Sprintf("job %d", self.jobCount), conn: conn, reader: bufio.NewReader(conn), laptopLog: self.world.Laptop.recentLog,
	}
	self.jobCount += 1
	// a test that failed with the job open ends it here, or close would wait for the worker that serves it
	self.closes = append(self.closes, func() { conn.Close() })
	self.closing.Effects().Did("job taken", job.name)
	if _, err := io.WriteString(conn, job.name+"\n"); err != nil {
		t.Fatalf("give out %s: %v", job.name, err)
	}
	worker, err := job.reader.ReadString('\n')
	if err != nil {
		t.Fatalf("no worker took %s: %v\n%s", job.name, err, self.world.Laptop.recentLog())
	}
	job.worker = strings.TrimSpace(worker)
	return job
}

// The job's worker still answers on the stream it took the job on.
func (self *userWeb4Job) ping(t testing.TB) {
	t.Helper()
	if _, err := io.WriteString(self.conn, "ping\n"); err != nil {
		t.Fatalf("%s's open stream to %s dropped: %v\n%s", self.name, self.worker, err, self.laptopLog())
	}
	if answer, err := self.reader.ReadString('\n'); err != nil || answer != "pong\n" {
		t.Fatalf("%s's open stream to %s answered %q: %v\n%s", self.name, self.worker, answer, err, self.laptopLog())
	}
}

// Ends the job by closing its stream.
func (self *userWeb4Job) finish(t testing.TB) {
	t.Helper()
	if err := self.conn.Close(); err != nil {
		t.Fatal(err)
	}
}

// The heavier worker took more jobs than any other, by no less than half of what its weight says, and each of the
// lighter ones took some.
func (self *userWeb4Journey) requireWeighed(t testing.TB) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	names := []string{userWeb4Heavy, userWeb4Light, userWeb4Drained, userWeb4Killed}
	total := 0
	for _, name := range names {
		total += self.workers[name]
	}
	if len(self.workers) != len(names) || total != self.jobCount {
		t.Fatalf("%d jobs went to %v", self.jobCount, self.workers)
	}
	// `ur socket listen` takes the default weight, the light app's own
	share := float64(self.settings.HeavyWeight) / float64(self.settings.HeavyWeight+3*self.settings.LightWeight)
	if float64(self.workers[userWeb4Heavy]) < share*float64(total)/2 {
		t.Errorf("a worker of %.0f%% of the weight took too few of %d jobs: %v", 100*share, total, self.workers)
	}
	for _, name := range names[1:] {
		if self.workers[name] == 0 || self.workers[userWeb4Heavy] <= self.workers[name] {
			t.Errorf("the %s worker took %d of %d jobs: %v", name, self.workers[name], total, self.workers)
		}
	}
	t.Logf("the workers took %v", self.workers)
}

// Every job was taken once, by a worker of Dana's that her policy lets listen.
func (self *userWeb4Journey) requireOneEach(t testing.TB) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, err := range self.errs {
		t.Errorf("a worker's stream: %v", err)
	}
	if len(self.received) != self.jobCount {
		t.Errorf("the workers took %d of %d jobs", len(self.received), self.jobCount)
	}
	for job, workers := range self.received {
		if len(workers) != 1 {
			t.Errorf("%s was taken by %v", job, workers)
		}
	}
	for _, name := range []string{userWeb4Stranger, self.world.Laptop.Name} {
		if count := self.workers[name]; count != 0 {
			t.Errorf("the %s took %d jobs", name, count)
		}
	}
}

// The services' Redis answers nothing for a while and comes back with nothing it held. Their database alone is emptied:
// the lease the test holds it by is in another.
func (self *userWeb4Journey) loseRedis(ctx context.Context, t testing.TB) {
	t.Helper()
	server.Redis(ctx, func(client server.RedisClient) {
		lose := func(ctx context.Context, node redis.Cmdable) error {
			if err := node.FlushDB(ctx).Err(); err != nil {
				return err
			}
			return node.ClientPause(ctx, self.settings.RedisPause).Err()
		}
		if cluster, ok := client.(*redis.ClusterClient); ok {
			server.Raise(cluster.ForEachMaster(ctx, func(ctx context.Context, node *redis.Client) error { return lose(ctx, node) }))
			return
		}
		server.Raise(lose(ctx, client))
	})
}

// Waits until connect knows again where each of clientIds is and lists its key, both halves. Until then only a peer with
// a path open to a device reaches it: any other cannot check the device's proof, and its dial finds no listener.
func (self *userWeb4Journey) awaitDevicesKnown(ctx context.Context, t testing.TB, clientIds ...sidecar.Id) {
	t.Helper()
	started := time.Now()
	waitCtx, cancel := context.WithTimeout(ctx, self.settings.ResidentTimeout)
	defer cancel()
	if err := s5Wait(waitCtx, func() error {
		for _, clientId := range clientIds {
			if model.GetResidentForClient(waitCtx, server.Id(clientId), 0) == nil {
				return fmt.Errorf("client %s has no resident", clientId)
			}
			key, err := model.GetClientPublicKey(waitCtx, server.Id(clientId))
			if err != nil || len(key) == 0 {
				return fmt.Errorf("client %s has no listed key: %v", clientId, err)
			}
			if _, listed, err := model.GetClientPostQuantumKey(waitCtx, server.Id(clientId)); err != nil || !listed {
				return fmt.Errorf("client %s has no listed post-quantum key: %v", clientId, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("connect after Redis was lost: %v", err)
	}
	t.Logf("connect knows every device again %v after the listeners were back", time.Since(started).Round(time.Second))
}

// Where the network keeps its own store, waits until Dana's phone reads the network's log from it again, as it does
// beside every act of hers, and accounts for the sessions of clientIds and of the store that had to be begun twice.
func (self *userWeb4Journey) awaitStore(ctx context.Context, t testing.TB, clientIds ...sidecar.Id) {
	t.Helper()
	if self.world.Nas != nil {
		clientIds = append(clientIds, self.world.Nas.Binding.ClientId)
	}
	ids := []string{}
	for _, clientId := range clientIds {
		ids = append(ids, clientId.String())
	}
	device := "(" + strings.Join(ids, "|") + ")"
	lossCount := 1
	if self.run.Chaos {
		lossCount += 1
	}
	// only a session begun in the seconds between: one of each device at each loss, whose two ends each say so, by the
	// phase it had come to: the handshake, or the proof of who the other is
	if err := self.closing.Surprises().Expect(
		"a session one of Dana's devices began after Redis was lost and before the other's key was listed again ends unproved after a minute",
		sidecartest.CaseSurpriseError, `^E([0-9]{4} \S+ +[0-9]+ transfer_encrypt\.go:[0-9]+\])? ?\[tls\]`+device+` (client|server) c=false `+device+` `+
			`(completeHandshake failed: tls handshake timeout after 1m0s|identity proof timeout after 1m0s; epoch left unauthenticated)$`,
		0, 2*len(clientIds)*lossCount); err != nil {
		t.Fatal(err)
	}
	if self.world.Nas == nil {
		return
	}
	started := time.Now()
	waitCtx, cancel := context.WithTimeout(ctx, self.settings.StoreTimeout)
	defer cancel()
	if err := s5Wait(waitCtx, func() error {
		readCtx, cancel := context.WithTimeout(waitCtx, self.settings.RequestTimeout)
		defer cancel()
		return self.world.Phone.app.Core().ConfigFollower().Client().CatchUp(readCtx)
	}); err != nil {
		t.Fatalf("the phone reads nothing from the network's store after Redis was lost: %v\n%s", err, self.world.Nas.recentLog())
	}
	t.Logf("the phone reads the network's store again %v after connect knew every device", time.Since(started).Round(time.Second))
}

// Dana's phone gives two jobs out through the sdk.
func (self *userWeb4Journey) dialsBySdk(ctx context.Context, t testing.TB) {
	t.Helper()
	for range 2 {
		socket, err := self.world.Phone.app.GetSockets().Dial(self.jobs, self.settings.DialTimeout.Milliseconds())
		if err != nil {
			t.Fatalf("the phone dials the queue: %v", err)
		}
		if err := socket.SetDeadlineMillis(time.Now().Add(self.settings.DialTimeout).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		job := self.give(t, &userWeb4AppStream{socket: socket})
		if job.worker != userWeb4Heavy && job.worker != userWeb4Light {
			t.Errorf("the phone's job reached %s", job.worker)
		}
		job.finish(t)
	}
}

// Payroll has a listener and the retired one none, and a device that may dial neither is told one thing of both, by the
// command and by the sdk. Nothing reaches the listener.
func (self *userWeb4Journey) deniesAlike(ctx context.Context, t testing.TB) {
	t.Helper()
	before := self.count(userWeb4Heavy)
	laptop, words := self.world.Laptop, []string{}
	for _, name := range []string{self.payroll, self.retired} {
		dialCtx, cancel := context.WithTimeout(ctx, self.settings.DialTimeout)
		output, err := laptop.run(dialCtx, "socket", "dial", name)
		cancel()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || !strings.Contains(output, "denied") {
			t.Errorf("the laptop's dial of a name it may not dial ended with %v\n%s", err, output)
		}
		words = append(words, output)
		socket, err := self.world.Phone.app.GetSockets().Dial(name, self.settings.DialTimeout.Milliseconds())
		if err == nil {
			socket.Close()
			t.Error("the phone reached a name it may not dial")
		} else {
			words = append(words, err.Error())
		}
	}
	if len(words) != 4 || words[0] != words[2] || words[1] != words[3] {
		t.Errorf("a denied device can tell whether a name has a listener: %q", words)
	}
	if after := self.count(userWeb4Heavy); after != before {
		t.Error("a denied dial reached its listener")
	}
	self.closing.Screens().Showed(laptop.Name, "denied dial", words[0])
	self.closing.Screens().Says(laptop.Name, "denied dial", "denied")
}

// What socket_listen and socket_status answer.
type userWeb4AgentSocket struct {
	Status     string `json:"status"`
	ApprovalId string `json:"approval_id"`
	GrantId    string `json:"grant_id"`
	Expires    string `json:"expires"`
	Serving    bool   `json:"serving"`
	Listening  bool   `json:"listening"`
	LocalPort  int    `json:"local_port"`
}

// Dana's agent on her own laptop reads the names her devices listen on and the one it asked for, which no server may, so
// what it read is no part of the capture of the servers. It is searched for the same values: it read each of the three
// names, and neither the payroll nobody serves, nor a key or token, nor any other value nobody may see.
func (self *userWeb4Journey) checkAgentReads(t testing.TB) {
	t.Helper()
	mayRead := map[string]bool{"queue's name": false, "payroll's name": false, "agent's name": false}
	for _, finding := range self.world.World.T3().Net().Capture().FindIn(self.agentReads) {
		if _, may := mayRead[finding.Needle]; !may {
			t.Errorf("the agent on Dana's laptop was given %s in %s at %d as %s", finding.Needle, finding.Source, finding.Offset, finding.Form)
			continue
		}
		mayRead[finding.Needle] = true
	}
	for kind, read := range mayRead {
		if !read {
			t.Errorf("none of the agent's %d results holds the %s", len(self.agentReads), kind)
		}
	}
}

// One call of Dana's agent on the laptop, its result kept for checkAgentReads. The agent keeps one
// session with the laptop's `ur mcp`, as an agent does: a request belongs to the session that filed it, and the same call
// in another files its own.
func (self *userWeb4Journey) callAgent(ctx context.Context, t testing.TB, tool string, arguments map[string]any, output any) {
	t.Helper()
	if self.agent == nil {
		session, closeSession := openUserBot3LaptopMcp(ctx, t, self.world.Laptop.s5NativeUr)
		self.agent = session
		self.closes = append(self.closes, closeSession)
	}
	callCtx, cancel := context.WithTimeout(ctx, self.settings.RequestTimeout)
	defer cancel()
	result, err := self.agent.CallTool(callCtx, &mcpclient.CallToolParams{Name: tool, Arguments: arguments})
	if err != nil || result.IsError {
		t.Fatalf("the agent's %s: %v %+v\n%s", tool, err, result, self.world.Laptop.recentLog())
	}
	content, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	self.agentReads = append(self.agentReads,
		&sidecartest.PrivacyItem{Class: sidecartest.PrivacyClassMcp, Name: "MCP result of " + tool, Body: content})
	var envelope struct {
		Truncated bool            `json:"truncated"`
		Data      json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(content, &envelope); err != nil || envelope.Truncated || len(envelope.Data) == 0 {
		t.Fatalf("the agent's %s gave no whole result: %v %s", tool, err, content)
	}
	if err := json.Unmarshal(envelope.Data, output); err != nil {
		t.Fatalf("the agent's %s: %v %s", tool, err, envelope.Data)
	}
}

// The agent on the laptop sees the names, asks to listen on one more, and does once Dana said yes on her phone. The
// phone visits it, and when the grant ends the listener is gone.
func (self *userWeb4Journey) agentListens(ctx context.Context, t testing.TB) {
	t.Helper()
	laptop, phone := self.world.Laptop, self.world.Phone
	var listed struct {
		Names []struct {
			Name      string `json:"name"`
			Listening bool   `json:"listening"`
		} `json:"names"`
		Complete     bool `json:"complete"`
		DroppedCount int  `json:"dropped_count"`
	}
	self.callAgent(ctx, t, "socket_list", map[string]any{}, &listed)
	names := []string{}
	for _, each := range listed.Names {
		names = append(names, each.Name)
		if each.Listening {
			t.Errorf("the agent sees the laptop listen on %s", each.Name)
		}
	}
	slices.Sort(names)
	want := []string{self.jobs, self.payroll}
	if self.run.Variant == userVariantStore {
		// where the NAS serves the network's store
		want = slices.Insert(want, 0, sidecar.SocketStoreName)
	}
	if !listed.Complete || listed.DroppedCount != 0 || !slices.Equal(names, want) {
		t.Errorf("the agent sees %+v, not %v", listed, want)
	}
	output, err := laptop.run(ctx, "socket", "ls")
	if err != nil {
		t.Fatal(err)
	}
	self.closing.Screens().Showed(laptop.Name, "ur socket ls", output)
	self.closing.Screens().Says(laptop.Name, "ur socket ls", self.jobs, self.payroll)

	const body = "the report is ready"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
	defer origin.Close()
	expires := time.Now().Add(self.settings.GrantLife).Truncate(time.Second).UTC()
	arguments := map[string]any{"name": self.reports, "local_port": origin.Listener.Addr().(*net.TCPAddr).Port, "expires": expires.Format(time.RFC3339)}
	pending := &userWeb4AgentSocket{}
	self.callAgent(ctx, t, "socket_listen", arguments, pending)
	approvalId, err := sidecar.ParseId(pending.ApprovalId)
	if err != nil || pending.Status != "approval_pending" || pending.Serving {
		t.Fatalf("the agent's listen did not wait for Dana: %+v", pending)
	}
	item := self.awaitRequest(ctx, t, approvalId)
	self.closing.Screens().Showed("phone", "request", item.Text)
	self.closing.Screens().Says("phone", "request", self.reports)
	userVariantResult(ctx, t, "approve the agent's listen", func(callback sdk.SidecarResultCallback) {
		decideShownApproval(phone.app.GetApprovals(), item, sdk.SidecarDecisionApprove, callback)
	})
	listening := &userWeb4AgentSocket{}
	if err := s5Wait(ctx, func() error {
		*listening = userWeb4AgentSocket{}
		self.callAgent(ctx, t, "socket_listen", arguments, listening)
		if listening.ApprovalId != "" && listening.ApprovalId != pending.ApprovalId {
			t.Fatalf("the agent's same listen asked Dana again: %+v after %+v", listening, pending)
		}
		if listening.Status != "listening" || !listening.Serving {
			return fmt.Errorf("it answers %+v", listening)
		}
		return nil
	}); err != nil {
		t.Fatalf("the approved listen: %v", err)
	}
	if listening.GrantId == "" || listening.Expires != expires.Format(time.RFC3339) {
		t.Errorf("the agent's listen names another grant than Dana gave: %+v", listening)
	}

	visit := func() (string, error) {
		socket, err := phone.app.GetSockets().Dial(self.reports, self.settings.DialTimeout.Milliseconds())
		if err != nil {
			return "", err
		}
		stream := &userWeb4AppStream{socket: socket}
		defer stream.Close()
		if err := socket.SetDeadlineMillis(time.Now().Add(self.settings.DialTimeout).UnixMilli()); err != nil {
			return "", err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://reports.example/", nil)
		if err != nil {
			return "", err
		}
		request.Close = true
		if err := request.Write(stream); err != nil {
			return "", err
		}
		response, err := http.ReadResponse(bufio.NewReader(stream), request)
		if err != nil {
			return "", err
		}
		defer response.Body.Close()
		content, err := io.ReadAll(response.Body)
		return string(content), err
	}
	userRecoveryWait(ctx, t, "the phone's visit to the agent's listener", func() (bool, error) {
		content, err := visit()
		return content == body, err
	})
	if remaining := time.Until(expires); remaining <= 0 {
		t.Fatalf("the grant ended %v before the phone's visit did", -remaining)
	}
	endCtx, cancel := context.WithDeadline(ctx, expires.Add(self.settings.LeaseTimeout))
	defer cancel()
	if err := s5Wait(endCtx, func() error {
		status := &userWeb4AgentSocket{}
		self.callAgent(ctx, t, "socket_status", map[string]any{"name": self.reports}, status)
		if status.Listening {
			return fmt.Errorf("the agent still listens %v after the grant's end", time.Since(expires))
		}
		if time.Now().Before(expires) {
			t.Fatalf("the agent's listener ended %v before its grant", time.Until(expires))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if content, err := visit(); err == nil {
		t.Errorf("the phone still reaches the ended listener: %q", content)
	}
}

// The agent's request as Dana's phone lists it.
func (self *userWeb4Journey) awaitRequest(ctx context.Context, t testing.TB, approvalId sidecar.Id) *sdk.SidecarApprovalItem {
	t.Helper()
	asked := time.Now()
	waitCtx, cancel := context.WithTimeout(ctx, self.settings.RequestTimeout)
	defer cancel()
	var item *sdk.SidecarApprovalItem
	if err := s5Wait(waitCtx, func() error {
		pending := self.world.Phone.app.GetApprovals().GetPending()
		if pending == nil {
			return errors.New("the phone shows no list")
		}
		for i := range pending.Len() {
			if each := pending.Get(i); each.ApprovalId != nil && each.ApprovalId.String() == approvalId.String() {
				item = each
				return nil
			}
		}
		return fmt.Errorf("the phone lists %d others", pending.Len())
	}); err != nil {
		t.Fatalf("the agent's request did not reach Dana's phone: %v\n%s", err, self.world.Laptop.recentLogs())
	}
	t.Logf("the agent's request is on Dana's phone after %v", time.Since(asked).Round(100*time.Millisecond))
	return item
}

// What the shared close reads: each job once, the bytes on Dana's balance, and her words on her devices alone.
func (self *userWeb4Journey) arrangeClose(t testing.TB) {
	t.Helper()
	world, closing := self.world, self.closing
	closing.Effects().Read("job taken", func(ctx context.Context) ([]string, error) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		taken := []string{}
		for job, workers := range self.received {
			for range workers {
				taken = append(taken, job)
			}
		}
		return taken, nil
	})
	network, stranger := world.Network, self.stranger.Network
	ledger := closing.transferLedger(network, stranger)
	ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+network.Name, network.Name, closing.settings.RelayMostByteCount)
	// the stranger's relay carries what her own devices compare on hosted, which the close bounds, and nothing on island
	for _, each := range []string{network.Name, stranger.Name} {
		if self.run.Variant == userVariantHosted {
			ledger.DrawsAtMost(sidecar.QuotaMeterEvs+" "+each, each, closing.settings.RelayMostByteCount)
		} else {
			ledger.MovesNothing(sidecar.QuotaMeterEvs+" "+each, each)
		}
	}
	core := world.Phone.app.Core()
	client := core.ConfigFollower().Client()
	names := map[sidecar.Id]string{core.Identity().SidecarId: "phone", world.Laptop.Binding.SidecarId: world.Laptop.Name}
	if world.Owner != nil {
		names[world.Owner.Sidecar().Identity().SidecarId] = "owner"
	} else {
		names[world.Nas.Binding.SidecarId] = "nas"
		closing.keepsItsOwnStore(network, client.State().SidecarIds())
		closing.keepsItsOwnStore(stranger, []sidecar.Id{self.strangerId})
	}
	record := closing.authorityRecord(network.Name, client, names)
	signer := "nas"
	if world.Owner != nil {
		signer = "owner"
	} else {
		record.Holds("indexer_set", "by nas")
	}
	// the laptop and the phone, the vault the agent's request goes to, which the app that decides it makes, the four
	// workers, and the listen Dana allowed
	for range 2 {
		record.Holds("sidecar_admit", "by "+signer)
	}
	record.Holds("repo_create(vault)", "by phone")
	for range 4 {
		record.Holds("sidecar_admit", "by "+signer)
	}
	record.Holds("grant_activate", "by laptop")
}
