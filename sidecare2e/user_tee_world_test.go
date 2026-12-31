//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world TEE-1 to TEE-5 run in: one TEE seller's machines, the network's own broker in front of them, and people on
// enrolled devices.
//
// Real: the api, the vaults and the ledger; the broker's evidence tunnel, prepare, sealed relay, collateral cache and
// charge; the device's own TEE path from its router to its verifier; the desktop SDK over the daemon's socket, and ur.
// Stand-ins: the seller and its machines (FakeInferenceProvider's TEE half), what the CPU vendor signs and serves
// (FakeTeeEvidence), the signed policy, and the seller's billing contract, whose answers come from the seller's own
// records.
//
// The seller is called chutes here, not ptest: the broker's TEE adapter is that seller's alone.
//
// Each device's TEE path, the seller and the vendor share a clock a test moves. The rest of a device keeps real time, as
// the broker does, since the platform judges a device's proofs at real time.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"
)

const (
	// Every fake's seed: constant, so the authorities the process trusts stay the same over -count.
	userTeeSeed = "user-tee-machines"
	// The seed of the seller that no TEE runs, whose authority a person's machine trusts too.
	userTeeDirectSeed = "user-tee-direct"
	// The seller, its model, the model's canonical name and the seller's own id for it.
	userTeeSlug       = "chutes"
	userTeeModelPart  = "testmodel"
	userTeeModel      = "chutes-" + userTeeModelPart + "-off"
	userTeeModelId    = "5f0f4a52-7d5c-4a53-9a5b-6d1f0c9e2a11"
	userTeeRegion     = "Finland"
	userTeeHost       = "compute.s12.localhost"
	userTeeAccount    = "test-usdc-account"
	userTeeUnit       = "test-nano-usd"
	userTeeMaxOutput  = 4096
	userTeeWindow     = 131072
	userTeeInputPrice = 10_000 // micro-USD per million tokens
	// A larger model of the seller's, which a person pairs with an agent as its mentor.
	userTeeMentorPart = "mentormodel"
	userTeeMentor     = "chutes-" + userTeeMentorPart + "-off"
	userTeeMentorId   = "5f0f4a52-7d5c-4a53-9a5b-6d1f0c9e2a12"
	// What the shared close calls a person's devices, and what her app is given of her runs.
	userTeeLaptop = "laptop"
	userTeePhone  = "phone"
	userTeeView   = "the app's view of the runs"
	// Where a case with runs reads the record.
	userTeeRecorded = "the person's other device reads each run's signed model calls, with the seller of each (modelCalls)"
)

// The clock a device's TEE path, the seller and the vendor share: real time and what a test added. Advance fires every timer it
// passes, in order. Safe for concurrent use.
type userTeeClock struct {
	stateLock sync.Mutex
	offset    time.Duration
	timers    map[*userTeeTimer]bool
}

// One wait on the clock.
type userTeeTimer struct {
	at   time.Time
	wait *time.Timer
	call func()
}

// A clock at the machine's time, with no timer.
func newUserTeeClock() *userTeeClock {
	return &userTeeClock{timers: map[*userTeeTimer]bool{}}
}

// See sidecar.Clock.
func (self *userTeeClock) Now() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.nowWithLock()
}

// The machine's time moved by the offset. The caller holds the state lock.
func (self *userTeeClock) nowWithLock() time.Time {
	return time.Now().UTC().Add(self.offset)
}

// See sidecar.Clock.
func (self *userTeeClock) After(timeout time.Duration) <-chan time.Time {
	fired := make(chan time.Time, 1)
	self.AfterFunc(timeout, func() { fired <- self.Now() })
	return fired
}

// See sidecar.Clock.
func (self *userTeeClock) AfterFunc(timeout time.Duration, function func()) (stop func() bool) {
	timer := &userTeeTimer{call: function}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	timer.at = self.nowWithLock().Add(timeout)
	self.timers[timer] = true
	self.armWithLock(timer)
	return func() bool { return self.take(timer) }
}

// Has the timer called at its time, unless it was taken before. The caller holds the state lock.
func (self *userTeeClock) armWithLock(timer *userTeeTimer) {
	timer.wait = time.AfterFunc(max(0, timer.at.Sub(self.nowWithLock())), func() {
		if self.take(timer) {
			timer.call()
		}
	})
}

// Whether timer was still waiting: whoever takes it runs or cancels it.
func (self *userTeeClock) take(timer *userTeeTimer) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.timers[timer] {
		return false
	}
	delete(self.timers, timer)
	timer.wait.Stop()
	return true
}

// Moves the clock, running each timer it passes on its own goroutine, as time.AfterFunc does.
func (self *userTeeClock) Advance(duration time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.offset += duration
	for timer := range self.timers {
		if timer.wait.Stop() {
			self.armWithLock(timer)
		}
	}
}

// The seller's view of the clock: a short wait, a slow machine's first token, moves the clock by itself instead of
// holding the test. A longer one waits for the test to move it.
type userTeeSellerClock struct {
	*userTeeClock
	stepMax time.Duration
}

// See sidecar.Clock.
func (self *userTeeSellerClock) After(timeout time.Duration) <-chan time.Time {
	if self.stepMax < timeout {
		return self.userTeeClock.After(timeout)
	}
	self.Advance(timeout)
	fired := make(chan time.Time, 1)
	fired <- self.Now()
	return fired
}

// What a case's world holds.
type userTeeWorldArgs struct {
	// The seller's machines.
	Instances []*computetest.FakeTeeInstanceArgs
	// How long a machine keeps a prefix; 0 for a machine that caches nothing.
	CacheLifetime time.Duration
	// The signed policy's 95th percentile first token of the model.
	FirstTokenP95 time.Duration
	// Whether the policy says of its direct provider and its enclaves what a production policy must while their external
	// audits are pending, for a case whose next policies the production pipeline builds.
	PendingAudits bool
	// Whether a machine's first token takes its time on the wall clock, for runs that overlap: the shared clock, moved
	// for one, would slow the others.
	FirstTokenWaits bool
	// Whether her devices' runs, schedules and model calls read the clock too, for a case that moves it between them. A
	// device's signed writes and tokens keep the platform's time.
	SharedClock bool
	// Whether each person's laptop also runs a small model of its own.
	LocalModel bool
	// The machines of userTeeMentor; none where the seller serves no such model.
	Mentor []*computetest.FakeTeeInstanceArgs
	// Changes each person's Harness settings; nil for the shipped ones.
	Harness func(*sidecar.HarnessSettings)
	// Changes each person's model call settings; nil for the world's.
	Infer func(*sidecar.InferSettings)
	// Changes the cloud wizard's settings on each person's devices; nil for the shipped ones.
	Cloud func(*sidecar.CloudSettings)
	// Whether the seller routes on a client's prompt_cache_key.
	RoutingKey bool
	// Whether the platform's mail runs too, for a person whose agent reads her inbox.
	Mail bool
	// The region the seller claims for its model; empty for userTeeRegion.
	Region string
	// When the seller's own gate passed; zero for the world's start.
	GateTime time.Time
	// Changes the broker's settings before it starts with the seller; nil for the world's.
	Broker func(*computeservice.ComputeEngineSettings)
	// Changes what a deployment gives the broker, at each of its starts; nil for the world's.
	Deps func(*userTeeWorld, *computeservice.ComputeEngineDeps)
	// Whether the seller waits for its gate: no result is recorded and nothing lists it.
	Ungated bool
	// Whether the seller streams its answers, as a release's policy pins and its broker bills (owner decision 1268), rather
	// than answer whole.
	Streams bool
	// Where the seller's gamma service answers; empty for a seller with none.
	GammaHost string
	// What the CPU vendor signs; nil for the fake's defaults.
	Evidence *computetest.FakeTeeEvidenceSettings
	// What the case adds to the provider with no TEE that is listed beside the seller; nil for the fixture's own.
	Direct *directComputeExtension
	// The model of the GPUs its machines name; empty for the fake's own. Where it is set, each policy the world publishes
	// pins NVIDIA's roots and the floors its GPUs meet.
	GpuModel string
	// Ends the case in the shared close (INTEGRATION.md 10.3) too: says which of its checks the case reads itself, and
	// where. Nil for a case without one.
	Close func(*caseClose)
}

// Count plain machines in the region the seller claims, each on a chip of its own.
func userTeeMachines(count int) []*computetest.FakeTeeInstanceArgs {
	return userTeeMachinesIn(count, userTeeRegion)
}

// That many machines of one region.
func userTeeMachinesIn(count int, region string) []*computetest.FakeTeeInstanceArgs {
	machines := make([]*computetest.FakeTeeInstanceArgs, 0, count)
	for index := range count {
		machines = append(machines, &computetest.FakeTeeInstanceArgs{Id: fmt.Sprintf("machine-%02d", index), Region: region})
	}
	return machines
}

// machines with a GPU of its own in each, as each of Chutes' has. A GPU's name is its identity, so it names its owner's.
func userTeeOnGpus(owner string, machines []*computetest.FakeTeeInstanceArgs) []*computetest.FakeTeeInstanceArgs {
	for _, machine := range machines {
		machine.Gpus = []string{owner + "-" + machine.Id + "-gpu"}
	}
	return machines
}

// The seller, its machines and the vendor behind them.
type userTeeSeller struct {
	clock    *userTeeClock
	evidence *computetest.FakeTeeEvidence
	provider *computetest.FakeInferenceProvider
	service  *computetest.FakeTeeService
	model    *computetest.FakeInferenceModel
	// Nil where the world has no machines for it.
	mentor *computetest.FakeInferenceModel
	cache  *computetest.FakePrefixCache
	net    *computetest.FakeEvidenceNet
}

// The seller's models, the mentor last where it serves one.
func (self *userTeeSeller) models() []*computetest.FakeInferenceModel {
	if self.mentor == nil {
		return []*computetest.FakeInferenceModel{self.model}
	}
	return []*computetest.FakeInferenceModel{self.model, self.mentor}
}

// One TEE seller: its evidence, its models and the clock of its machines.
func newUserTeeSeller(t testing.TB, args *userTeeWorldArgs) *userTeeSeller {
	t.Helper()
	clock := newUserTeeClock()
	self := &userTeeSeller{clock: clock, model: &computetest.FakeInferenceModel{
		ModelId: userTeeModelId, CanonicalModel: userTeeModelPart, ContextWindow: userTeeWindow, MaxOutput: userTeeMaxOutput,
		InputMicroUsdPerMillion: userTeeInputPrice, OutputMicroUsdPerMillion: 4 * userTeeInputPrice, CachedInputMicroUsdPerMillion: userTeeInputPrice / 10,
	}}
	sellerClock := &userTeeSellerClock{userTeeClock: clock, stepMax: time.Second}
	if args.FirstTokenWaits {
		sellerClock.stepMax = 0
	}
	var err error
	if self.evidence, err = computetest.NewFakeTeeEvidence(&computetest.FakeTeeEvidenceArgs{Seed: userTeeSeed, Settings: args.Evidence, Clock: clock}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(self.evidence.Close)
	if self.provider, err = computetest.NewFakeInferenceProvider(&computetest.FakeInferenceProviderArgs{
		Kind: computetest.FakeInferenceProviderChutes, Seed: userTeeSeed, Clock: sellerClock,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(self.provider.Close)
	if 0 < args.CacheLifetime {
		settings := computetest.DefaultFakePrefixCacheSettings(computetest.FakePrefixCacheChatCompletions)
		settings.Scope = computetest.FakePrefixCacheScopeInstance
		settings.Lifetime = args.CacheLifetime
		if self.cache, err = computetest.NewFakePrefixCache(settings, clock); err != nil {
			t.Fatal(err)
		}
	}
	served := []*computetest.FakeTeeModel{{Model: self.model, Instances: args.Instances}}
	if 0 < len(args.Mentor) {
		mentor := *self.model
		mentor.ModelId, mentor.CanonicalModel = userTeeMentorId, userTeeMentorPart
		mentor.InputMicroUsdPerMillion *= 4
		mentor.OutputMicroUsdPerMillion *= 4
		mentor.CachedInputMicroUsdPerMillion *= 4
		self.mentor = &mentor
		served = append(served, &computetest.FakeTeeModel{Model: self.mentor, Instances: args.Mentor})
	}
	if self.service, err = self.provider.ServeTee(&computetest.FakeTeeServeArgs{Tee: self.evidence, Cache: self.cache, Models: served, GpuModel: args.GpuModel, GammaHost: args.GammaHost, Streams: args.Streams}); err != nil {
		t.Fatal(err)
	}
	self.net = computetest.NewFakeEvidenceNet(self.evidence, self.provider)
	return self
}

// The certificate of the broker's ingress, made once in a process as the file that trusts it is (user_process_roots_test.go).
var userTeeTrust struct {
	once        sync.Once
	certificate tls.Certificate
	roots       []byte
}

// The authorities of the private ingress, of the sellers and of the hardware vendors, whose service a device reaches inside
// the broker's tunnel.
func userTeeRootsOnce(t testing.TB) []byte {
	t.Helper()
	userTeeTrust.once.Do(func() {
		ingress, key, err := newS12SdkAuthority(pkix.Name{CommonName: "user tee ingress root"}, 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		certificate, path := signS12SdkCertificate(t, map[string]bool{userTeeHost: true}, ingress, key)
		root, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		seller, err := computetest.FakeTlsRootPem(userTeeSeed, computetest.FakeTlsServiceProvider)
		if err != nil {
			t.Fatal(err)
		}
		vendors, err := computetest.FakeTlsRootPem(userTeeSeed, computetest.FakeTlsServiceTee)
		if err != nil {
			t.Fatal(err)
		}
		direct, err := computetest.FakeTlsRootPem(userTeeDirectSeed, computetest.FakeTlsServiceProvider)
		if err != nil {
			t.Fatal(err)
		}
		userTeeTrust.certificate, userTeeTrust.roots = certificate, slices.Concat(root, seller, vendors, direct)
	})
	if userTeeTrust.roots == nil {
		t.Fatal("this process could not make the broker's certificate")
	}
	return userTeeTrust.roots
}

// The person's machine trusts the private ingress and the test authorities of the sellers and of the hardware vendors, and
// nothing of the check is changed: the device's own TLS checks each as it would the public ones.
func installUserTeeTrust(t testing.TB) tls.Certificate {
	t.Helper()
	useUserProcessRoots(t)
	// a device that does not trust the broker lists no remote model, which reads as a refusal of the product's
	read, err := x509.SystemCertPool()
	if err != nil {
		t.Fatal(err)
	}
	broker, err := x509.ParseCertificate(userTeeTrust.certificate.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := broker.Verify(x509.VerifyOptions{Roots: read, DNSName: userTeeHost}); err != nil {
		t.Fatalf("this process read the system's roots before the broker's authority was among them, so run the test in a process of its own: %v", err)
	}
	return userTeeTrust.certificate
}

// The broker's public front: TLS on its own name, then the world's load balancer, which a WebSocket passes too. It can
// also act as TEE-2's broker that withholds keys: narrow edits what prepare answers, on its way to the device.
type userTeeIngress struct {
	server     *httptest.Server
	domain     string
	block      *worldBlock
	remoteAddr string
	// by method and path
	requests sync.Map
	// what the broker was sent, which no prompt is in
	capture   *sidecartest.PrivacyCapture
	stateLock sync.Mutex
	// The model each prepare named, in order.
	prepared []string
	narrow   func(*protocol.InferPrepareAnswer)
	relist   func(*protocol.InferCatalogAnswer)
	lose     func() bool
	front    func(http.Handler) http.Handler
}

// A TLS front before the seller, which keeps what crosses it.
func newUserTeeIngress(t testing.TB) *userTeeIngress {
	t.Helper()
	self := &userTeeIngress{capture: sidecartest.NewPrivacyCapture()}
	self.server = httptest.NewUnstartedServer(self)
	t.Cleanup(self.server.Close)
	self.domain = "s12.localhost:" + strconv.Itoa(self.server.Listener.Addr().(*net.TCPAddr).Port)
	self.server.TLS = &tls.Config{Certificates: []tls.Certificate{installUserTeeTrust(t)}, MinVersion: tls.VersionTLS12}
	return self
}

// Takes the requests of the world's compute block from here on.
func (self *userTeeIngress) start(world *computeLedgerWorld) {
	self.block = world.Block(worldBlockComputeLedger)
	self.remoteAddr = world.t3.Api().Settings().RemoteAddr
	self.server.StartTLS()
}

// How many requests the device made of one route.
func (self *userTeeIngress) count(method string, path string) int64 {
	count, ok := self.requests.Load(method + " " + path)
	if !ok {
		return 0
	}
	return count.(*atomic.Int64).Load()
}

// The model each prepare has named so far, in order: a model's name starts with its seller's.
func (self *userTeeIngress) preparedModels() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.prepared)
}

// Edits every prepare's answer from here on; nil passes them unread.
func (self *userTeeIngress) setNarrow(narrow func(*protocol.InferPrepareAnswer)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.narrow = narrow
}

// Edits every catalog the broker answers from here on, as a broker that lists what it likes; nil passes them unread.
func (self *userTeeIngress) setRelist(relist func(*protocol.InferCatalogAnswer)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.relist = relist
}

// Asks lose of every relayed answer from here on; where it says so the device's connection drops and the answer is lost
// on its way.
func (self *userTeeIngress) setLose(lose func() bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lose = lose
}

// Puts front before the broker from here on, as a broker that lies about a call; nil takes it away.
func (self *userTeeIngress) setFront(front func(http.Handler) http.Handler) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.front = front
}

// See http.Handler.
func (self *userTeeIngress) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.Host != "compute."+self.domain {
		http.NotFound(writer, request)
		return
	}
	count, _ := self.requests.LoadOrStore(request.Method+" "+request.URL.Path, &atomic.Int64{})
	count.(*atomic.Int64).Add(1)
	// the address the platform's lb names, which the world's region table places
	forwarded := request.Clone(request.Context())
	forwarded.RemoteAddr = self.remoteAddr
	if request.Method == http.MethodPost {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			http.Error(writer, "the request's body ended early", http.StatusBadRequest)
			return
		}
		self.capture.Add(sidecartest.PrivacyClassHandler, request.URL.Path, body)
		if prepare := (&protocol.InferPrepareRequest{}); request.URL.Path == "/v1/infer/prepare" && proto.Unmarshal(body, prepare) == nil {
			self.stateLock.Lock()
			self.prepared = append(self.prepared, prepare.GetModel())
			self.stateLock.Unlock()
		}
		forwarded.Body = io.NopCloser(bytes.NewReader(body))
	}
	var lb http.Handler = &worldLb{block: self.block}
	self.stateLock.Lock()
	narrow, relist, lose, front := self.narrow, self.relist, self.lose, self.front
	self.stateLock.Unlock()
	if front != nil {
		lb = front(lb)
	}
	if lose != nil && request.URL.Path == "/v1/infer" {
		recorder := httptest.NewRecorder()
		lb.ServeHTTP(recorder, forwarded)
		if lose() {
			panic(http.ErrAbortHandler)
		}
		for name, values := range recorder.Header() {
			writer.Header()[name] = values
		}
		writer.WriteHeader(recorder.Code)
		writer.Write(recorder.Body.Bytes())
		return
	}
	var edit func([]byte) []byte
	switch {
	case narrow != nil && request.URL.Path == "/v1/infer/prepare":
		edit = func(body []byte) []byte { return userTeeEdited(body, &protocol.InferPrepareAnswer{}, narrow) }
	case relist != nil && request.URL.Path == "/v1/catalog":
		edit = func(body []byte) []byte { return userTeeEdited(body, &protocol.InferCatalogAnswer{}, relist) }
	default:
		lb.ServeHTTP(writer, forwarded)
		return
	}
	recorder := httptest.NewRecorder()
	lb.ServeHTTP(recorder, forwarded)
	body := recorder.Body.Bytes()
	if recorder.Code == http.StatusOK {
		body = edit(body)
	}
	for name, values := range recorder.Header() {
		if name != "Content-Length" {
			writer.Header()[name] = values
		}
	}
	writer.WriteHeader(recorder.Code)
	writer.Write(body)
}

// body with edit made to the message it encodes, as it is where it encodes none.
func userTeeEdited[M proto.Message](body []byte, message M, edit func(M)) []byte {
	if proto.Unmarshal(body, message) != nil {
		return body
	}
	edit(message)
	edited, err := proto.Marshal(message)
	if err != nil {
		return body
	}
	return edited
}

// The seller's billing contract, which a deployment supplies: one account, and every answer read from the seller's own
// records of the calls it served and refused. One unit is a nano-USD.
type userTeeAuthority struct {
	service *computetest.FakeTeeService
	models  []*computetest.FakeInferenceModel
	until   time.Time
}

// The contract's model of the seller's id, nil for one it doesn't name.
func (self *userTeeAuthority) model(modelId string) *computetest.FakeInferenceModel {
	for _, model := range self.models {
		if model.ModelId == modelId {
			return model
		}
	}
	return nil
}

// The seller's account, which may sell until the authority's own time.
func (self *userTeeAuthority) eligibility() computeservice.ComputeTeeEligibility {
	return computeservice.ComputeTeeEligibility{AccountId: userTeeAccount, UnitId: userTeeUnit, Until: self.until}
}

// See computeservice.ComputeTeeAuthority.
func (self *userTeeAuthority) CheckAccount(context.Context, time.Time) (computeservice.ComputeTeeEligibility, error) {
	return self.eligibility(), nil
}

// See computeservice.ComputeTeeAuthority.
func (self *userTeeAuthority) CheckTechnical(context.Context, *sidecar.ComputePolicyProvider, time.Time) (computeservice.ComputeTeeEligibility, error) {
	return self.eligibility(), nil
}

// See computeservice.ComputeTeeAuthority: the most a call of the model can cost.
func (self *userTeeAuthority) Quote(_ context.Context, modelId string, _ uint64) (computeservice.ComputeTeeQuote, error) {
	model := self.model(modelId)
	if model == nil {
		return computeservice.ComputeTeeQuote{}, errors.New("the contract names no such model")
	}
	worst := self.units(&computeservice.ComputeUsage{ModelId: modelId, InputTokens: uint64(model.ContextWindow), OutputTokens: uint64(model.MaxOutput)})
	return computeservice.ComputeTeeQuote{ContractId: "user-tee-prices", BillingScope: "user-tee-calls", Until: self.until, ReserveUnits: worst, NanoUsdPerUnit: 1}, nil
}

// See computeservice.ComputeTeeAuthority: every call is found again by its nonce.
func (self *userTeeAuthority) Bind(_ context.Context, lookup computeservice.ComputeTeeLookup) (computeservice.ComputeTeeLookup, error) {
	return lookup, nil
}

// See computeservice.ComputeTeeAuthority.
func (self *userTeeAuthority) Lookup(_ context.Context, lookup computeservice.ComputeTeeLookup) (computeservice.ComputeTeeBill, error) {
	record, err := self.service.Records().ByNonceDigest(lookup.NonceDigest[:])
	if err != nil {
		if errors.Is(err, computetest.ErrFakeUsageRecordUnknown) && self.service.Records().Unserved(lookup.NonceDigest[:]) {
			return computeservice.ComputeTeeBill{Lookup: lookup, Unserved: true}, nil
		}
		return computeservice.ComputeTeeBill{}, err
	}
	if record.ModelId != lookup.ModelId || record.InstanceId != lookup.InstanceId || record.Usage == nil {
		return computeservice.ComputeTeeBill{}, errors.New("the seller's record is another call's")
	}
	usage := userTeeUsage(record)
	return computeservice.ComputeTeeBill{Lookup: lookup, Usage: *usage, Units: self.units(usage)}, nil
}

// See computeservice.ComputeTeeAuthority.
func (self *userTeeAuthority) Price(_ context.Context, _ string, usage computeservice.ComputeUsage) (int64, error) {
	return self.units(&usage), nil
}

// See computeservice.ComputeTeeAuthority.
func (self *userTeeAuthority) Usage(_ context.Context, providerRequestId string) (*computeservice.ComputeUsage, error) {
	record, err := self.service.Records().ByProviderRequestId(providerRequestId)
	if err != nil {
		return nil, err
	}
	return userTeeUsage(record), nil
}

// The contract's price of usage, rounded up.
func (self *userTeeAuthority) units(usage *computeservice.ComputeUsage) int64 {
	model := self.model(usage.ModelId)
	pico := int64(usage.InputTokens-usage.CachedInputTokens)*model.InputMicroUsdPerMillion +
		int64(usage.CachedInputTokens)*model.CachedInputMicroUsdPerMillion +
		int64(usage.OutputTokens)*model.OutputMicroUsdPerMillion
	return (pico + 999) / 1000
}

// The authority over a seller whose streamed answers alone say what a call used: the broker's counts of one are its bill,
// and no record of the seller's stands in for them.
type userTeeStreamAuthority struct {
	*userTeeAuthority

	stateLock sync.Mutex
	bills     map[sidecar.Id]computeservice.ComputeTeeBill
}

var _ computeservice.ComputeTeeServedAuthority = (*userTeeStreamAuthority)(nil)

// See computeservice.ComputeTeeServedAuthority.
func (self *userTeeStreamAuthority) Served(_ context.Context, lookup computeservice.ComputeTeeLookup, usage computeservice.ComputeUsage) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.bills[lookup.OpKey] = computeservice.ComputeTeeBill{Lookup: lookup, Usage: usage, Units: self.units(&usage)}
	return nil
}

// See computeservice.ComputeTeeAuthority.
func (self *userTeeStreamAuthority) Lookup(_ context.Context, lookup computeservice.ComputeTeeLookup) (computeservice.ComputeTeeBill, error) {
	self.stateLock.Lock()
	bill, ok := self.bills[lookup.OpKey]
	self.stateLock.Unlock()
	switch {
	case ok && bill.Lookup == lookup:
		return bill, nil
	case self.service.Records().Unserved(lookup.NonceDigest[:]):
		return computeservice.ComputeTeeBill{Lookup: lookup, Unserved: true}, nil
	}
	return computeservice.ComputeTeeBill{}, errors.New("no answer has said what the call used")
}

// The seller's record of a call, as the broker reads it.
func userTeeUsage(record *computetest.FakeUsageRecord) *computeservice.ComputeUsage {
	return &computeservice.ComputeUsage{
		State: computeservice.ComputeUsageFinished, RequestId: record.ProviderRequestId, ModelId: record.ModelId,
		InputTokens: record.Usage.InputTokens, CachedInputTokens: record.Usage.CachedInputTokens,
		OutputTokens: record.Usage.OutputTokens, ReasoningTokens: record.Usage.ReasoningTokens,
	}
}

// See the file header.
type userTeeWorld struct {
	*directComputeWorld
	seller    *userTeeSeller
	args      *userTeeWorldArgs
	ingress   *userTeeIngress
	authority *userTeeAuthority
	// What the broker settles by: the authority, or userTeeStreamAuthority over it.
	billing computeservice.ComputeTeeAuthority
	// The model on each person's own laptop, nil without one.
	local *computetest.ScriptedModel
	// The policy the broker holds: the newest published, verified as a deployment verifies it.
	verified atomic.Pointer[sidecar.ComputePolicy]
	// Until when a pinned seller's gate passes for the hour's prices (installPrices); nil where the operator's word stands
	// for each one the policy pins.
	gateUntil computeservice.ComputeCatalogTeeEligibility
	// How many times the broker was cut and came back (cut).
	faults int
	// How many calls the case had sent to a machine the seller had taken down since the call's admission.
	goneCount int
	// The seller's ids of the calls it answered after an app had given them up, which that app's record doesn't hold.
	givenUp []string
	// When the case began, its world's start included.
	started time.Time
}

// Runs one TEE case in its own world and prints its qualification line where the scheduled runner asked for one.
func runUserTeeCase(t *testing.T, number int, args *userTeeWorldArgs, run func(context.Context, *userTeeWorld)) {
	t.Helper()
	runUserTeeCaseOf(t, fmt.Sprintf("TEE-%d", number), args, run)
}

// The same for a case of another family.
func runUserTeeCaseOf(t *testing.T, caseId string, args *userTeeWorldArgs, run func(context.Context, *userTeeWorld)) {
	t.Helper()
	requireUserSdkFixture(t)
	qualification := readUserTeeQualification(t, caseId)
	// last of the cleanups, so that what the shared close finds withholds it
	t.Cleanup(func() { qualification.report(t) })
	var closing *caseClose
	if args.Close != nil {
		closing = newCaseClose(t, caseId, nil)
		args.Close(closing)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		started := time.Now()
		seller := newUserTeeSeller(t, args)
		var local *computetest.ScriptedModel
		if args.LocalModel {
			var err error
			if local, err = computetest.NewScriptedModel(&computetest.ScriptedModelArgs{}); err != nil {
				t.Fatal(err)
			}
			sidecar.UseInferReleaseManifestForTest(t, local.Manifest())
		}
		ingress := newUserTeeIngress(t)
		ledger := newUserTeeLedger(t, ingress.domain, args.Mail, closing)
		defer ledger.Close()
		ingress.start(ledger)
		defer ingress.server.Close()
		ctx, cancel := ledger.StepContext(t.Context(), 285*time.Second)
		defer cancel()
		world := newUserTeeWorld(ctx, t, ledger, seller, ingress, args)
		world.local, world.started = local, started
		run(ctx, world)
		if closing != nil {
			closing.finish(ctx, t)
		}
		qualification.finish(t, world)
	})
}

// Leaves out of the shared close what a TEE case reads itself: record says where it reads its people's record.
func leaveUserTeeChecks(closing *caseClose, record string) {
	closing.leaveOut("the case holds the calls the seller's machines took to its script and to its runs, one for one (requireScriptSpent, sentCounts)", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case holds what each person paid to the seller's own records, to the nano-USD, with nothing left held (requireLedger)", sidecartest.CaseCheckMoney)
	closing.leaveOut(record, sidecartest.CaseCheckRecord)
}

// The api, vaults and ledger on domain, with the blocks an inbox needs where the case has mail, and closing's sources
// where it has one. The broker's block stays stopped until the world gives it the seller. An Owner here saves her policy
// more often than the once a minute a network may.
func newUserTeeLedger(t testing.TB, domain string, mail bool, closing *caseClose) *computeLedgerWorld {
	t.Helper()
	settings := DefaultWorldSettings()
	if closing != nil {
		closing.join(settings)
	}
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	if mail {
		settings.Blocks = append(settings.Blocks, WorldBlockSockets, WorldBlockMxedge, WorldBlockDns, WorldBlockDnsedge)
	}
	settings.T3 = sidecart3.DefaultT3WorldSettings()
	settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	configureComputeLedgerWorld(settings, domain)
	return attachComputeLedgerWorld(t, NewWorld(t, settings))
}

// The people's devices, the broker and the seller's machines, over one ledger.
func newUserTeeWorld(ctx context.Context, t testing.TB, ledger *computeLedgerWorld, seller *userTeeSeller, ingress *userTeeIngress, args *userTeeWorldArgs) *userTeeWorld {
	t.Helper()
	direct := &directComputeExtension{}
	if args.Direct != nil {
		*direct = *args.Direct
	}
	edit := direct.provider
	direct.provider = func(provider *computetest.FakeInferenceProviderArgs) {
		provider.Seed = userTeeDirectSeed
		if edit != nil {
			edit(provider)
		}
	}
	self := &userTeeWorld{
		directComputeWorld: newExtendedDirectComputeWorld(t, ctx, ledger, &directFixtureClock{}, direct), seller: seller, args: args, ingress: ingress,
		authority: &userTeeAuthority{service: seller.service, models: seller.models(), until: time.Now().UTC().Add(24 * time.Hour).Truncate(time.Millisecond)},
	}
	self.billing = self.authority
	if args.Streams {
		self.billing = &userTeeStreamAuthority{userTeeAuthority: self.authority, bills: map[sidecar.Id]computeservice.ComputeTeeBill{}}
	}
	self.publishPolicy(nil)
	if !args.Ungated {
		self.listSeller(ctx)
	}
	account := computemodel.ComputeUsdcAccountRef{Provider: int16(computeservice.ComputeProviderCodeChutes), AccountId: userTeeAccount, UnitId: userTeeUnit}
	if err := computemodel.ComputeUsdcObserveBalance(self.env, ctx, account, computemodel.ComputeUsdcBalance{Units: 1_000_000_000_000, ReadTime: time.Now().UTC()}, nil); err != nil {
		t.Fatal(err)
	}
	if err := self.Stop(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	providers := self.settings.Providers
	providers.ProviderEnvironments[computeservice.ComputeProviderIdChutes] = []string{providers.Environment}
	providers.Chutes = computeservice.DefaultComputeChutesProviderSettings()
	providers.Chutes.UsdcFallback = true
	providers.Chutes.Tee.InvocationIdHeader = seller.service.Settings().InvocationIdHeader
	providers.Chutes.Attest = seller.evidence.AttestSettings()
	if args.Streams {
		providers.Chutes.Tee.Usage = computeservice.ComputeChutesUsageStream
	}
	self.settings.Tunnel = computeservice.DefaultComputeTunnelSettings()
	self.settings.Tunnel.Attest = seller.evidence.AttestSettings()
	// a person's calls take seconds; a scripted seller's take none, so a case opens in seconds what a person would in
	// minutes
	self.settings.Tunnel.OpenMaxCount = 1_000_000
	self.settings.Collateral = computeservice.DefaultComputeCollateralSettings()
	self.settings.Collateral.Attest = seller.evidence.AttestSettings()
	if args.Broker != nil {
		args.Broker(self.settings)
	}
	self.Block(worldBlockComputeLedger).run = self.runBroker
	if err := self.Start(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	self.awaitBroker(ctx)
	return self
}

// Puts service's line in policy, with what it asks of the machines' GPUs.
func (self *userTeeWorld) applySeller(policy *sidecar.ComputePolicy, service *computetest.FakeTeeService) {
	service.ApplyPolicy(policy)
	self.fillGpuFloors(policy.Provider(service.Slug()))
}

// service's line as the next policy may hold it, with what it asks of the machines' GPUs.
func (self *userTeeWorld) sellerLine(service *computetest.FakeTeeService) *sidecar.ComputePolicyProvider {
	line := service.PolicyProvider()
	self.fillGpuFloors(line)
	return line
}

// Says of each machine of line with GPUs what a device holds them to. A line that is not Chutes' may not name a driver with
// a known hole as its lowest (owner decision 1703).
func (self *userTeeWorld) fillGpuFloors(line *sidecar.ComputePolicyProvider) {
	for _, profile := range line.Profiles {
		if profile.GpuCount == 0 {
			continue
		}
		self.seller.evidence.GpuFloor(profile)
		if line.Id != userTeeSlug && profile.GpuDriverMin == userTeeGpuDriver {
			profile.GpuDriverMin = computetest.DefaultFakeTeeEvidenceSettings().GpuDriverVersion
		}
	}
}

// Signs and publishes the next policy version, with the seller's line, the machines' measurements and the model's
// signed first-token time; adjust edits it first. The broker holds it at once, a device at its next fetch.
func (self *userTeeWorld) publishPolicy(adjust func(*sidecar.ComputePolicy)) {
	self.t.Helper()
	policy := self.fakePolicy.NewPolicy(self.policy.Policy.Version + 1)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{self.provider.PolicyDirect()}
	self.seller.evidence.ApplyPolicy(policy)
	if self.args.GpuModel != "" {
		self.seller.evidence.ApplyGpuPolicy(policy)
	}
	self.applySeller(policy, self.seller.service)
	if 0 < self.args.FirstTokenP95 {
		milliseconds := self.args.FirstTokenP95.Milliseconds()
		policy.Provider(self.seller.service.Slug()).Models[0].HarnessSettings = &sidecar.HarnessModelSettings{
			MeasuredOn: "2026-12-01",
			FirstTokenP95: sidecar.InferEffortTimings{Off: sidecar.InferFirstTokenTimes{
				Under8K: milliseconds, Under32K: milliseconds, Through128K: milliseconds, Over128K: milliseconds,
			}},
		}
	}
	if self.args.PendingAudits {
		for _, disclosure := range policy.Disclosures {
			if line := userTeePendingAuditLine(policy, disclosure.Id); line != "" {
				english := disclosure.English()
				english.Exposed = append(slices.Clone(english.Exposed), line)
			}
		}
	}
	if adjust != nil {
		adjust(policy)
	}
	signed, err := self.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		self.t.Fatal(err)
	}
	self.publishSigned(signed)
}

// The line on its pending audit that the disclosure id of policy's direct provider or of an enclave carries, or "" for
// any other: a provider with a TEE has the published text, which says its own.
func userTeePendingAuditLine(policy *sidecar.ComputePolicy, id string) string {
	family, slug, _ := strings.Cut(id, ":")
	switch sidecar.ComputeDisclosureFamily(family) {
	case sidecar.ComputeDisclosureFamilyInference:
		if policy.DirectProvider(slug) != nil {
			return sidecar.ComputePolicyDirectAuditLine
		}
	case sidecar.ComputeDisclosureFamilyEnclave:
		return sidecar.ComputePolicyEnclaveAuditLine
	}
	return ""
}

// Publishes signed, the next version, as the api's block serves it.
func (self *userTeeWorld) publishSigned(signed *computetest.FakeSignedPolicy) {
	self.t.Helper()
	verifier, err := self.fakePolicy.Verifier(false)
	if err != nil {
		self.t.Fatal(err)
	}
	verified, err := verifier.Verify(signed.Document, signed.Signature, time.Now().UTC())
	if err != nil {
		self.t.Fatalf("the broker's copy of the signed policy: %v", err)
	}
	batch, err := self.fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		self.t.Fatal(err)
	}
	self.tickets.Publish(signed)
	self.tickets.Sit(batch)
	self.policy = signed
	self.verified.Store(verified)
}

// Lists the seller's models beside the direct one: each a TEE at AP on an anonymous holder's machines, its region the seller's
// claim, its cache's facts as a vLLM seller's are.
func (self *userTeeWorld) listSeller(ctx context.Context) {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	providerId := computeservice.ComputeProviderIdChutes
	gate, _ := computeservice.ComputeProviderGateOf(providerId)
	gateTime := self.args.GateTime
	if gateTime.IsZero() {
		gateTime = time.Now().UTC()
	}
	if _, err := computeservice.NewComputeProviderStore(db, self.settings.Providers).RecordGate(ctx, providerId,
		&computeservice.ComputeProviderGateResult{Gate: gate, Passed: true, By: "fixture operator", Evidence: "a synthetic seller"}, gateTime); err != nil {
		self.t.Fatal(err)
	}
	region := self.args.Region
	if region == "" {
		region = userTeeRegion
	}
	self.editCatalog(ctx, func(answer *protocol.InferCatalogAnswer) {
		for _, model := range self.seller.models() {
			answer.Models = append(answer.Models, self.listedModel(model, region))
		}
	})
}

// Publishes the broker's newest catalog again, with edit made to it, as its next version.
func (self *userTeeWorld) editCatalog(ctx context.Context, edit func(*protocol.InferCatalogAnswer)) {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, self.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		self.t.Fatalf("read the broker's catalog: %v", err)
	}
	version := versions[0]
	version.Version += 1
	version.PublishedTime = time.Now().UTC()
	version.Answer.Version = version.Version
	version.Answer.PublishedMs = version.PublishedTime.UnixMilli()
	edit(version.Answer)
	if err := store.Publish(ctx, version); err != nil {
		self.t.Fatal(err)
	}
}

// See listSeller.
func (self *userTeeWorld) listedModel(model *computetest.FakeInferenceModel, region string) *protocol.InferCatalogModel {
	routingKey := protocol.InferCatalogCacheRoutingKey_INFER_CATALOG_CACHE_ROUTING_KEY_UNSPECIFIED
	if self.args.RoutingKey {
		routingKey = protocol.InferCatalogCacheRoutingKey_INFER_CATALOG_CACHE_ROUTING_KEY_PROMPT_CACHE_KEY
	}
	return &protocol.InferCatalogModel{
		Provider: self.seller.service.Slug(), Model: model.CanonicalModel, ProviderModelId: model.ModelId,
		Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE, Label: string(sidecar.ComputeLabelAp), ServingCodeUnmeasured: true,
		Efforts: []string{"off"}, DefaultEffort: "off", ContextWindow: userTeeWindow, MaxOutput: userTeeMaxOutput,
		Tools: true, Modalities: []string{"text"}, Holder: "anonymous", Region: region,
		InputNanoUsdPerMillion:       model.InputMicroUsdPerMillion * 1000,
		OutputNanoUsdPerMillion:      model.OutputMicroUsdPerMillion * 1000,
		CachedInputNanoUsdPerMillion: model.CachedInputMicroUsdPerMillion * 1000,
		Cache: &protocol.InferCatalogCache{
			Mode: protocol.InferCatalogCacheMode_INFER_CATALOG_CACHE_MODE_AUTOMATIC, MinPrefixTokens: 1024, StepTokens: 128,
			HonorsSalt: true, ReportsCached: true, BillsCached: true, RoutingKey: routingKey,
		},
	}
}

// The broker with its TEE half installed, on the direct world's stores and gate: runDirectCompute with the seller's
// account, its evidence tunnel and the vendor's collateral.
func (self *userTeeWorld) runBroker(ctx context.Context, listeners *worldBlockListeners) error {
	defer listeners.close()
	cache, closeCache, err := self.t3.AddGate(worldBlockComputeLedger)
	if err != nil {
		return err
	}
	defer closeCache()
	account := computeservice.DefaultComputeChutesUsdcSettings()
	account.AccountId, account.UnitId = userTeeAccount, userTeeUnit
	directClient := self.provider.HttpClient()
	sellerClient := &http.Client{Transport: &http.Transport{
		DialContext:     self.seller.net.DialContext,
		TLSClientConfig: &tls.Config{RootCAs: self.seller.net.RootCAs(), MinVersion: tls.VersionTLS12},
	}}
	defer sellerClient.CloseIdleConnections()
	host := sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{
		Blobs: self.clusters(), Clock: self.clock, ServiceTokens: self.t3.ServiceTokens(), Abuse: self.ledger,
	})
	deps := &computeservice.ComputeEngineDeps{
		AuthState: computeservice.NewComputeAuthState(cache, self.revocations(), sidecar.RealClock{}),
		Env:       self.env, RegionLookup: directFixtureRegion{address: self.region},
		Policy: self.verified.Load,
		ProviderHttpClient: &http.Client{Transport: userTeeRoundTripper(func(request *http.Request) (*http.Response, error) {
			if host := request.URL.Host; host == self.seller.service.ApiHost() || host == self.seller.service.GammaHost() {
				return sellerClient.Transport.RoundTrip(request)
			}
			return directClient.Transport.RoundTrip(request)
		})},
		HotkeySigner: self.signer, DirectLedger: self.ledger, Log: self.serviceLog.Logger("compute"),
		Tee:          &computeservice.ComputeTeeInstallation{Account: account, Authority: self.billing, Ledger: self.computeLedgerWorld.settings},
		TunnelDialer: self.seller.net, CollateralHttpClient: self.seller.evidence.HttpClient(),
		SecretFile: func(name string) ([]byte, error) {
			switch name {
			case computeservice.ComputeSettlementKeySecretFileName:
				return fmt.Appendf(nil, "key: %s\n", base64.StdEncoding.EncodeToString(self.key)), nil
			case computeservice.ComputeProvidersSecretFileName:
				return fmt.Appendf(nil, "engy:\n  receipt_keys: [%s]\nchutes:\n  api_key: %s\n",
					hex.EncodeToString(self.provider.ReceiptKey()), self.seller.service.ApiKey()), nil
			}
			return nil, fmt.Errorf("%w: the TEE world has no %s file", server.ErrResourceNotFound, name)
		},
	}
	if self.args.Deps != nil {
		self.args.Deps(self, deps)
	}
	engine, err := computeservice.NewComputeEngine(ctx, host, self.settings, deps)
	if err != nil {
		return err
	}
	defer engine.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		fmt.Fprint(writer, `{"status":"ok"}`)
	})
	mux.Handle("/", engine.Handler())
	service := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	stop := context.AfterFunc(ctx, func() { service.Close() })
	defer stop()
	self.caches <- cache
	self.engines <- engine
	if err := service.Serve(listeners.status); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Lets a func answer the requests of an HTTP client.
type userTeeRoundTripper func(*http.Request) (*http.Response, error)

// See http.RoundTripper.
func (self userTeeRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return self(request)
}

// Restarts the broker between two calls: it comes back with nothing in memory, on the same stores.
func (self *userTeeWorld) cut(ctx context.Context, people ...*userTeePerson) {
	self.t.Helper()
	block := self.Block(worldBlockComputeLedger)
	before := block.RunCount()
	if err := self.Restart(worldBlockComputeLedger); err != nil {
		self.t.Fatalf("restart the broker: %v", err)
	}
	self.awaitBroker(ctx)
	if block.RunCount() != before+1 {
		self.t.Fatalf("the broker ran %d times, wanted a new run after %d", block.RunCount(), before)
	}
	for _, person := range people {
		for _, device := range person.network.Clients {
			self.awaitCaller(ctx, device)
		}
	}
	self.faults += 1
}

// Logs how far into the case what was reached: a scheduled case has five minutes in all.
func (self *userTeeWorld) reached(what string) {
	self.t.Helper()
	self.t.Logf("reached %s after %s", what, time.Since(self.started).Round(time.Second))
}

// Scripts one plain answer for each text, in the order the seller's machines open calls.
func (self *userTeeWorld) script(texts ...string) {
	self.t.Helper()
	for _, text := range texts {
		self.scriptTurn(&computetest.FakeTeeTurn{Text: text})
	}
}

// How many calls the seller's machines have opened, and how many sealed requests the broker was sent.
func (self *userTeeWorld) sentCounts() (int, int64) {
	return len(self.seller.service.Calls()), self.ingress.count(http.MethodPost, "/v1/infer")
}

// Scripts a turn that calls tool with arguments.
func (self *userTeeWorld) scriptTool(tool string, arguments any) {
	self.t.Helper()
	data, err := json.Marshal(arguments)
	if err != nil {
		self.t.Fatal(err)
	}
	self.scriptTurn(&computetest.FakeTeeTurn{ToolCalls: []*computetest.FakeTeeToolCall{{Id: "call-" + tool, Name: tool, Arguments: string(data)}}})
}

// Scripts the turn in which a run writes what it understood, which comes before its first call that changes anything.
func (self *userTeeWorld) scriptPlan(goal string) {
	self.t.Helper()
	self.scriptTool(sidecar.AgentToolWorkPlan, map[string]any{
		"goal": goal, "done": goal + ", and the person was told", "first_pass": []string{"first"}, "deadline": "in an hour",
		"steps": []map[string]string{{"id": "first", "title": goal, "state": "doing"}},
	})
}

// Scripts turn, with the seller's usual usage where it names none and does not fail.
func (self *userTeeWorld) scriptTurn(turn *computetest.FakeTeeTurn) {
	self.t.Helper()
	if turn.Usage == nil && turn.ErrorStatus == 0 {
		turn.Usage = &computetest.FakeInferenceUsage{InputTokens: 256, OutputTokens: 16}
	}
	if err := self.seller.service.Script(turn); err != nil {
		self.t.Fatal(err)
	}
}

// Brings the ledger to rest: each hold a refused or canceled call left is released by the broker's recovery, from the
// seller's word that it served nothing. Then what the people, funded alike, paid between them is what the seller's
// records price, once each. The recovery leaves a call alone until ten minutes after its grant lapsed, so a case with
// such calls first moves the broker's clock past that.
func (self *userTeeWorld) requireLedger(ctx context.Context, funded int64, people ...*userTeePerson) {
	self.t.Helper()
	self.requireSpent(ctx, funded, self.recordedNanoUsd(), people...)
}

// What the seller's records price together.
func (self *userTeeWorld) recordedNanoUsd() int64 {
	paid := int64(0)
	for _, record := range self.seller.service.Records().All() {
		paid += self.authority.units(userTeeUsage(record))
	}
	return paid
}

// See requireLedger: the people paid that much between them, and nothing is held.
func (self *userTeeWorld) requireSpent(ctx context.Context, funded int64, paid int64, people ...*userTeePerson) {
	self.t.Helper()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := self.engine.RecoverTeeCharges(ctx); err != nil {
			self.t.Logf("the broker's recovery left a call open: %v", err)
		}
		held, spent := int64(0), int64(0)
		for _, person := range people {
			balance, err := self.client(person.device).Balance(ctx)
			if err != nil {
				self.t.Fatal(err)
			}
			held += balance.HeldNanoUsd
			spent += funded - balance.BalanceNanoUsd
		}
		if held == 0 && spent == paid {
			return
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			self.t.Fatalf("the ledger did not come to rest: %d nano-USD held and %d spent, wanted %d", held, spent, paid)
		}
	}
}

// No service's log, no request to the broker and no wire between services holds the needles, which are prompts, answers
// and tool results.
func (self *userTeeWorld) requirePrivate(needles map[string]string) {
	self.t.Helper()
	for _, capture := range []*sidecartest.PrivacyCapture{self.T3().Net().Capture(), self.ingress.capture, self.serviceLog} {
		for name, needle := range needles {
			capture.Forbid(name, []byte(needle))
		}
		for _, finding := range capture.Scan() {
			if _, ok := needles[finding.Needle]; ok {
				self.t.Errorf("%s appeared as %s in %s of %s", finding.Needle, finding.Form, finding.Source, finding.Class)
			}
		}
	}
}

// One person: an enrolled laptop with the seller's model, a second device that reads her record, the laptop's daemon,
// ur, and the desktop app on the daemon's socket.
type userTeePerson struct {
	world    *userTeeWorld
	name     string
	network  *WorldNetwork
	device   *sidecart3.T3Device
	running  *sidecar.Sidecar
	policies []*computetest.FakePolicyDevice
	vaultId  sidecar.Id
	writer   *sidecar.SidecarRecord
	reader   *sidecar.RecordReader
	cli      *userGatewayCli
	app      *sdk.Sidecar
	view     *sdk.SidecarHarness
	events   *userTeeEvents
	// where each of her agents has a workspace of its own
	workspace string
}

// Enrolls a person with two devices and credit, the policy and the desktop app in place, whose network's Owner, she
// herself, allows machines whose holder nobody names. No service proves yet where a network is billed, so every network
// stands as one billed in the EU until its Owner chooses this (QD-2143).
func (self *userTeeWorld) addPerson(ctx context.Context, name string) *userTeePerson {
	self.t.Helper()
	person := self.addPersonWithoutChoice(ctx, name)
	self.saveCompute(ctx, person, person.device, `{"anonymous_eu":true}`)
	return person
}

// addPerson with the network's compute block as it starts: none.
func (self *userTeeWorld) addPersonWithoutChoice(ctx context.Context, name string) *userTeePerson {
	self.t.Helper()
	return self.newPerson(ctx, name, self.addNetwork(ctx, name, 2, self.configureTeeDevice))
}

// A Team whose Owner and admin is another person, on the device answered, and the person name a plain member of it with
// two devices of her own.
func (self *userTeeWorld) addTeamPerson(ctx context.Context, name string) (*userTeePerson, *sidecart3.T3Device) {
	self.t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name = name + "-team"
	settings.OwnerDeviceCount = 1
	settings.Tags = nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := self.AddTeamNetwork(ctx, settings)
	if err != nil {
		self.t.Fatal(err)
	}
	admin := team.Owner.Devices()[0]
	joining, err := self.NewPerson(ctx, name)
	if err != nil {
		self.t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, admin, joining.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		self.t.Fatal(err)
	}
	member, err := team.Accept(ctx, joining, invite)
	if err != nil {
		self.t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, admin, member); err != nil {
		self.t.Fatal(err)
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
		Name: name, Count: 2, Root: member.Root, MemberId: member.MemberId, Settings: self.configureTeeDevice,
	})
	if err != nil {
		self.t.Fatal(err)
	}
	if err := team.AdmitMemberDevices(ctx, member, invite, devices); err != nil {
		self.t.Fatal(err)
	}
	self.awaitApiProjection(ctx, devices[len(devices)-1])
	return self.newPerson(ctx, name, &WorldNetwork{T3Network: team.T3Network, Clients: devices}), admin
}

// Saves compute as the compute block of the person's network from device, as an Owner or admin confirms it, and waits
// until the broker and each of her devices hold it.
func (self *userTeeWorld) saveCompute(ctx context.Context, person *userTeePerson, device *sidecart3.T3Device, compute string) {
	self.t.Helper()
	document := `{"compute": ` + compute + `}`
	if self.args.Mail {
		document = `{"grants": [` + strings.Join(defaultWorldSmokeSettings().Mail.AclGrants, ", ") + `], "compute": ` + compute + `}`
	}
	pin, err := self.SaveAclPolicy(ctx, person.network, device, document)
	if err != nil {
		self.t.Fatalf("save the compute block %s: %v", compute, err)
	}
	for _, client := range person.network.Clients {
		awaitUserModelRunnerPolicy(self.t, ctx, client.Sidecar(), pin.GetVersion())
		self.awaitCaller(ctx, client)
	}
}

// A person on network's devices, the first her laptop.
func (self *userTeeWorld) newPerson(ctx context.Context, name string, network *WorldNetwork) *userTeePerson {
	self.t.Helper()
	person := &userTeePerson{world: self, name: name, network: network, device: network.Owner(), running: network.Owner().Sidecar()}
	person.vaultId, person.writer, person.reader = gatewaySessionRecords(self.t, ctx, self.World, network)
	person.runRecords(ctx)
	person.open(ctx)
	return person
}

// Runs each of the person's devices' records as its daemon's follower does, and waits until the laptop's has read the
// vault's head: a run that starts before then keeps its entries in the spool and records none of its model calls.
func (self *userTeePerson) runRecords(ctx context.Context) {
	self.world.t.Helper()
	for _, client := range self.network.Clients {
		running := client.Sidecar()
		record, err := running.Record()
		if err == nil {
			_, err = running.AddComponent(sidecar.NewRecordComponent(record))
		}
		if err != nil {
			self.world.t.Fatalf("run the record of %s: %v", client.Name, err)
		}
	}
	if err := self.writer.PrepareDirectWrites(ctx); err != nil {
		self.world.t.Fatalf("read the head of %s's vault: %v", self.name, err)
	}
}

// A device as directComputeWorld configures it, trusting the stand-in seller's evidence.
func (self *userTeeWorld) configureTeeDevice(name string, settings *sidecar.SidecarSettings) {
	self.configureDirectDevice(name, settings)
	settings.Attest = self.seller.evidence.AttestSettings()
	settings.Attest.FetchBaseUrls = nil
	settings.Harness.RetryBase = time.Millisecond
	// the model's signed first-token time decides every hedge: a loopback seller's own times would hedge each call a busy
	// test machine delays
	settings.Harness.HedgeSampleCount = math.MaxInt32
	if self.args.SharedClock {
		settings.Infer.SetClockForTest(self.seller.clock)
		settings.Harness.SetClockForTest(self.seller.clock)
		settings.Program.SetScheduleClockForTest(self.seller.clock)
	}
	if self.args.Harness != nil {
		self.args.Harness(settings.Harness)
	}
	if self.args.Infer != nil {
		self.args.Infer(settings.Infer)
	}
	if self.args.Cloud != nil {
		self.args.Cloud(settings.Cloud)
	}
}

// Funds the person's network and installs what a release and a desktop put on her devices.
func (self *userTeePerson) open(ctx context.Context) {
	world := self.world
	world.t.Helper()
	identity := self.running.Identity()
	for _, device := range self.network.Clients {
		world.awaitCaller(ctx, device)
		policy, err := world.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{
			Release: world.policy, Clock: world.seller.clock, Sources: []sidecar.ComputePolicySource{world.tickets},
		})
		if err != nil {
			world.t.Fatal(err)
		}
		if err := policy.Fetcher.Fetch(ctx); err != nil {
			world.t.Fatal(err)
		}
		if err := sidecar.InstallComputePolicyForTest(device.Sidecar(), policy.Store, policy.Gate); err != nil {
			world.t.Fatal(err)
		}
		if err := sidecar.SetInferTeeClockForTest(device.Sidecar(), world.seller.clock); err != nil {
			world.t.Fatal(err)
		}
		self.policies = append(self.policies, policy)
	}
	world.paidLot(ctx, identity.NetworkId, directFixtureFunding)
	world.ledger.allowNetwork(identity.NetworkId)
	if world.local != nil {
		if err := self.running.SetInferLocalEngine(world.local); err != nil {
			world.t.Fatal(err)
		}
	}
	harness, err := self.running.Harness()
	if err != nil {
		world.t.Fatal(err)
	}
	self.workspace = world.t.TempDir()
	harness.SetHost(userModelTerminalWorkspace(self.workspace))
	self.workspace = harness.WorkspaceParentForTest()
	executable := os.Getenv("UR_START3_CLI")
	if !filepath.IsAbs(executable) {
		world.t.Fatal("the TEE journeys need the ur binary: an absolute UR_START3_CLI")
	}
	// the daemon knows an act for the person's own from the networks it hosts, whose runs' processes made none of it
	hosted := func() []sidecar.DaemonNetwork {
		return []sidecar.DaemonNetwork{{NetworkId: identity.NetworkId, Sidecar: self.running}}
	}
	// what the app reads the network it shows from
	status := &sidecar.DaemonMethod{Name: "status", Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
		status := self.running.Status()
		return map[string]any{"networks": []map[string]any{{
			"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId,
			"state": status.State, "reason": status.Reason, "generation": status.Generation,
		}}}, nil
	}}
	self.cli = newUserModelPolicyCli(world.t, ctx, executable, self.running,
		slices.Concat([]*sidecar.DaemonMethod{status}, sidecar.HarnessDaemonMethods(hosted), sidecar.DaemonComputeDisclosureMethods(nil), sidecar.DaemonComputeMethods(nil))...)
	for _, line := range self.cli.env {
		if directory, ok := strings.CutPrefix(line, "XDG_RUNTIME_DIR="); ok {
			world.t.Setenv("XDG_RUNTIME_DIR", directory)
		}
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = self.cli.instance
	if self.app, err = sdk.NewSidecarRemote(nil, settings); err != nil {
		world.t.Fatal(err)
	}
	world.t.Cleanup(self.app.Close)
	hearCaseApp(world.t, self.app)
	if self.view, err = self.app.NewHarness("{}"); err != nil {
		world.t.Fatal(err)
	}
	self.events = newUserTeeEvents(world.t)
	world.t.Cleanup(self.view.AddListener(self.events).Close)
}

// Turns the person's mail on and takes one message from the internet into her inbox, which her laptop reads.
func (self *userTeePerson) receiveMail(ctx context.Context, subject string, body string) *worldSmokeMailbox {
	self.world.t.Helper()
	settings := defaultWorldSmokeSettings()
	settings.Mail.Subject, settings.Mail.Body = subject, body
	if err := worldAgeNetwork(ctx, self.network.NetworkId, settings.Mail.SenderNetworkAge); err != nil {
		self.world.t.Fatal(err)
	}
	return worldSmokeMailInbound(self.world.t, self.world.World, settings, self.network)
}

// Takes the newest published policy on every device, as a day's fetch does.
func (self *userTeePerson) fetchPolicy(ctx context.Context) {
	self.world.t.Helper()
	for _, policy := range self.policies {
		if err := policy.Fetcher.Fetch(ctx); err != nil {
			self.world.t.Fatal(err)
		}
	}
}

// Starts an agent in the desktop app; hedge is empty for the app's default.
func (self *userTeePerson) newAgent(name string, model string, hedge sidecar.HarnessHedge) *userTeeAgent {
	self.world.t.Helper()
	spec, err := json.Marshal(map[string]string{"name": name, "model": model, "hedge": string(hedge)})
	if err != nil {
		self.world.t.Fatal(err)
	}
	before := self.workspaces()
	id, err := self.view.NewAgent(string(spec))
	if err != nil {
		self.world.t.Fatalf("%s starts an agent on %s: %v; the process stands at\n%s", self.name, model, err, userTeeStacks())
	}
	agentId, err := sidecar.ParseId(id)
	if err != nil {
		self.world.t.Fatal(err)
	}
	harness, err := self.running.Harness()
	if err != nil {
		self.world.t.Fatal(err)
	}
	agent, ok := harness.Agent(agentId)
	if !ok {
		self.world.t.Fatalf("the daemon does not hold the agent the app started")
	}
	added := slices.DeleteFunc(self.workspaces(), func(name string) bool { return slices.Contains(before, name) })
	if len(added) != 1 {
		self.world.t.Fatalf("the agent opened workspaces %v, wanted one of its own", added)
	}
	return &userTeeAgent{person: self, id: id, runId: agent.Run().Id(), agent: agent, workspace: filepath.Join(self.workspace, added[0])}
}

// What stands in the person's workspace.
func (self *userTeePerson) workspaces() []string {
	self.world.t.Helper()
	names := []string{}
	for _, workspace := range userWorkspaces(self.world.t, self.workspace) {
		names = append(names, filepath.Base(workspace))
	}
	return names
}

// Turns off in the app the independent review that an agent another agent launches has by default (DESIGN-COMPUTE.md
// §49.10). The seller's one model cannot review its own work, and without a reviewer such an agent stops before its first
// call.
func (self *userTeePerson) turnReviewsOff() {
	t := self.world.t
	t.Helper()
	raw, err := self.view.ReviewerPreview("", "", "none")
	preview := userReviewJson[sidecar.HarnessReviewerPreview](t, raw, err)
	if err := self.view.SetReviewer("", "", "none", preview.Quote, true); err != nil {
		t.Fatalf("%s turns the default review off: %v", self.name, err)
	}
}

// The pair the run keeps for the seller's model, false where it keeps none.
func (self *userTeePerson) pair(runId sidecar.Id) (*sidecar.InferTeePairForTest, bool) {
	self.world.t.Helper()
	for _, pair := range self.pairs() {
		if pair.RunId == runId {
			return pair, true
		}
	}
	return nil, false
}

// The person's pairings with TEE instances.
func (self *userTeePerson) pairs() []*sidecar.InferTeePairForTest {
	self.world.t.Helper()
	pairs, err := sidecar.InferTeePairsForTest(self.running)
	if err != nil {
		self.world.t.Fatal(err)
	}
	return pairs
}

// Each accepted call the person's other device reads in her record, oldest first. A call's body travels in its entry, so
// the bodies of her sessions, which no case here opens on that device, are not fetched.
func (self *userTeePerson) modelCalls(ctx context.Context) []*userTeeModelCall {
	self.world.t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		self.world.t.Fatal(err)
	}
	if err := self.reader.Sync(ctx, self.vaultId); err != nil {
		self.world.t.Fatal(err)
	}
	entries, _ := self.reader.EntriesOfKinds(self.vaultId, 0, sidecar.RecordKindModelCall)
	calls := []*userTeeModelCall{}
	for _, entry := range entries {
		call := &userTeeModelCall{body: &protocol.ModelCallBody{}}
		if err := proto.Unmarshal(entry.Body, call.body); err != nil {
			self.world.t.Fatal(err)
		}
		runId, err := sidecar.IdFromBytes(entry.Header.Header.GetRunId())
		if err != nil {
			self.world.t.Fatal(err)
		}
		call.runId = runId
		calls = append(calls, call)
	}
	return calls
}

// What the person's other device reads in her record by kind, and what her laptop's log says of its recording, for a
// record that lacks a call: names and counts, no content.
func (self *userTeePerson) recordState() string {
	counts := map[string]int{}
	for _, entry := range self.reader.Entries(self.vaultId) {
		counts[fmt.Sprintf("%s (state %v)", entry.Kind(), entry.State)] += 1
	}
	lines := slices.DeleteFunc(self.world.SidecarLogLines(self.device.Name), func(line string) bool {
		return !strings.Contains(line, "record") && !strings.Contains(line, "journal")
	})
	return fmt.Sprintf("the record holds %v; the laptop logged %q", counts, lines)
}

// One model_call entry of the record.
type userTeeModelCall struct {
	runId sidecar.Id
	body  *protocol.ModelCallBody
}

// One agent the person started in the app.
type userTeeAgent struct {
	person    *userTeePerson
	id        string
	runId     sidecar.Id
	agent     sidecar.HarnessAgent
	workspace string
}

// Puts a file in the agent's workspace, as the person's editor does.
func (self *userTeeAgent) writeFile(name string, text string) {
	self.person.world.t.Helper()
	if err := os.WriteFile(filepath.Join(self.workspace, name), []byte(text), 0o600); err != nil {
		self.person.world.t.Fatal(err)
	}
}

// Sends text from ur harness's line view, which shows each message's badge: what the terminal printed until the agent
// was idle.
func (self *userTeeAgent) terminal(ctx context.Context, text string) string {
	self.person.world.t.Helper()
	command := self.person.cli.command(ctx, self.person.cli.executable, "harness", "--plain", "--agent="+self.agent.Name())
	command.Stdin = strings.NewReader(text + "\n")
	output, err := runUserCliWithoutTty(command)
	if err != nil {
		self.person.world.t.Fatalf("%s's ur harness: %v\n%s", self.person.name, err, output)
	}
	if err := self.agent.WaitForIdle(ctx); err != nil {
		self.person.world.t.Fatal(err)
	}
	return string(output)
}

// Runs ur as the person does and gives what it printed; every command here ends well.
func (self *userTeePerson) ur(ctx context.Context, args ...string) string {
	self.world.t.Helper()
	output, err := runUserCliWithoutTty(self.cli.command(ctx, self.cli.executable, args...))
	if err != nil {
		self.world.t.Fatalf("%s runs ur %s: %v\n%s", self.name, strings.Join(args, " "), err, output)
	}
	return string(output)
}

// What the app showed of one prompt, from its start to agent_settled.
type userTeeTurn struct {
	attestations []*protocol.AttestationResult
	labels       []string
	usages       []*sidecar.HarnessEvent
	answer       string
	failure      string
	events       []*sidecar.HarnessEvent
}

// What each tool the turn called answered, for a failure's text.
func (self *userTeeTurn) toolAnswers() []string {
	answers := []string{}
	for _, event := range self.events {
		if message := event.Message(); event.Type == sidecar.HarnessEventMessageEnd && message != nil && message.Role() == sidecar.HarnessPiRoleToolResult {
			answers = append(answers, message.ToolName()+": "+message.Text())
		}
	}
	return answers
}

// Sends text from the app and waits until its agent settles.
func (self *userTeeAgent) prompt(ctx context.Context, text string) *userTeeTurn {
	self.person.world.t.Helper()
	return self.await(ctx, self.send(text))
}

// Sends text and requires the device to refuse it under code, naming rule, before it seals or sends anything.
func (self *userTeeAgent) requireRefused(ctx context.Context, text string, code sidecar.InferErrorCode, rule string) {
	world := self.person.world
	world.t.Helper()
	calls, requests := world.sentCounts()
	self.awaitRefusal(ctx, self.send(text), code, rule)
	if nextCalls, nextRequests := world.sentCounts(); nextCalls != calls || nextRequests != requests {
		world.t.Fatalf("a refused prompt sent %d sealed requests and opened %d calls", nextRequests-requests, nextCalls-calls)
	}
}

// The prompt whose events follow the first after of them is refused under code, naming rule: the app says so and asks the
// person what to do, she leaves it there, and the run ends saying the same.
func (self *userTeeAgent) awaitRefusal(ctx context.Context, after int, code sidecar.InferErrorCode, rule string) *userTeeTurn {
	t := self.person.world.t
	t.Helper()
	events := self.person.events.until(ctx, self.id, after, sidecar.HarnessEventUiRequest, sidecar.HarnessEventAgentSettled)
	question := events[len(events)-1].UiRequest()
	if question == nil {
		t.Fatalf("%s settled with no question: %q", self.agent.Name(), self.await(ctx, after).failure)
	}
	if question.Method != sidecar.HarnessUiSelect || !strings.HasSuffix(question.Title, " failed: "+string(code)) || !strings.Contains(question.Message, rule) {
		t.Fatalf("the app asked %q: %q, wanted %s naming %q", question.Title, question.Message, code, rule)
	}
	if err := self.person.view.RespondUi(question.Id, `{"cancelled":true}`); err != nil {
		t.Fatal(err)
	}
	turn := self.await(ctx, after)
	if !strings.Contains(turn.failure, string(code)) || !strings.Contains(turn.failure, rule) {
		t.Fatalf("%s ended with %q, wanted %s naming %q", self.agent.Name(), turn.failure, code, rule)
	}
	return turn
}

// Plants what a person will write or read as a canary of the running close, if there is one: no service may hold it, and
// her app must have shown it. Plant it before it is sent: the close may scan the frames between devices as they pass. A
// text under 16 bytes can stand in ciphertext by chance, so it is not planted.
func plantUserTee(kind string, text string) {
	if closing := caseCloseRunning.Load(); closing != nil && 16 <= len(text) {
		closing.Plant(closing.currentCapture(), kind, text)
	}
}

// Tells the running close, if there is one, what one of a person's devices showed them as what.
func showUserTee(device string, what string, text string) {
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Screens().Showed(device, what, text)
	}
}

// Sends text from the app: the answer is where its events begin.
func (self *userTeeAgent) send(text string) int {
	self.person.world.t.Helper()
	plantUserTee("prompt", text)
	after := self.person.events.count(self.id)
	if err := self.person.view.Prompt(self.id, text); err != nil {
		self.person.world.t.Fatalf("%s prompts %s: %v", self.person.name, self.agent.Name(), err)
	}
	return after
}

// The agent's events after the first after of them, up to the one that settles it.
func (self *userTeeAgent) await(ctx context.Context, after int) *userTeeTurn {
	t := self.person.world.t
	t.Helper()
	turn := &userTeeTurn{events: self.person.events.settled(ctx, self.id, after)}
	for _, event := range turn.events {
		switch event.Type {
		case sidecar.HarnessEventAttestation:
			label := ""
			event.Decode("label", &label)
			turn.labels = append(turn.labels, label)
			if raw := event.Field("result"); raw != nil {
				result := &protocol.AttestationResult{}
				if err := protojson.Unmarshal(raw, result); err != nil {
					t.Fatalf("the app's attestation event: %v", err)
				}
				turn.attestations = append(turn.attestations, result)
			}
		case sidecar.HarnessEventUsage:
			turn.usages = append(turn.usages, event)
		case sidecar.HarnessEventMessageEnd:
			if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant {
				turn.answer = message.Text()
			}
		case sidecar.HarnessEventAgentSettled:
			event.Decode("errorMessage", &turn.failure)
		}
	}
	// settled in the app is idle in the daemon, which takes the next prompt
	if err := self.agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	return turn
}

// The app's listener: every event it was given, by agent.
type userTeeEvents struct {
	t testing.TB
	// Which of the person's devices shows them.
	device    string
	stateLock sync.Mutex
	agents    map[string][]*sidecar.HarnessEvent
	changed   chan struct{}
}

// A log of the laptop's events that has heard none yet.
func newUserTeeEvents(t testing.TB) *userTeeEvents {
	return &userTeeEvents{t: t, device: userTeeLaptop, agents: map[string][]*sidecar.HarnessEvent{}, changed: make(chan struct{})}
}

// See sdk.SidecarHarnessListener.
func (self *userTeeEvents) OnEvent(line string) {
	event := &sidecar.HarnessEvent{}
	if err := json.Unmarshal([]byte(line), event); err != nil {
		self.t.Errorf("the app was given an event that does not decode: %v", err)
		return
	}
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Screens().Showed(self.device, userTeeView, line)
		// a message is shown as its text, not as the event's JSON has it
		if message := event.Message(); message != nil {
			closing.Screens().Showed(self.device, userTeeView, message.Text())
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.agents[event.Agent] = append(self.agents[event.Agent], event)
	close(self.changed)
	self.changed = make(chan struct{})
}

// How many events the agent has had.
func (self *userTeeEvents) count(agent string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.agents[agent])
}

// The agent's events after the first ones, once it has settled.
func (self *userTeeEvents) settled(ctx context.Context, agent string, after int) []*sidecar.HarnessEvent {
	self.t.Helper()
	return self.until(ctx, agent, after, sidecar.HarnessEventAgentSettled)
}

// The agent's events after the first after of them, up to the first of one of types.
func (self *userTeeEvents) until(ctx context.Context, agent string, after int, types ...sidecar.HarnessEventType) []*sidecar.HarnessEvent {
	self.t.Helper()
	for {
		self.stateLock.Lock()
		events, changed := slices.Clone(self.agents[agent][min(after, len(self.agents[agent])):]), self.changed
		self.stateLock.Unlock()
		for index, event := range events {
			if slices.Contains(types, event.Type) {
				return events[:index+1]
			}
		}
		select {
		case <-changed:
		case <-ctx.Done():
			seen := []string{}
			for _, event := range events {
				text := string(event.Type)
				if request := event.UiRequest(); request != nil {
					text += fmt.Sprintf(" (%s: %s)", request.Title, request.Message)
				}
				seen = append(seen, text)
			}
			self.t.Fatalf("the app never saw %v: %v after %v; its agents settled with %q; the process stands at\n%s", types, ctx.Err(),
				slices.Compact(seen), self.settlements(), userTeeStacks())
		}
	}
}

// How each prompt of every agent ended, by agent: a stop reason, and its error where it had one.
func (self *userTeeEvents) settlements() map[string][]string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	ends := map[string][]string{}
	for agent, events := range self.agents {
		for _, event := range events {
			if event.Type != sidecar.HarnessEventAgentSettled {
				continue
			}
			reason, failure := "", ""
			event.Decode("stopReason", &reason)
			event.Decode("errorMessage", &failure)
			ends[agent] = append(ends[agent], strings.TrimSpace(reason+" "+failure))
		}
	}
	return ends
}

// Where the process's goroutines stand in the sidecar, each stack once after how many share it: what a wait that ran out
// was waiting for. Function names and lines, no content.
func userTeeStacks() string {
	var profile bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&profile, 1); err != nil {
		return err.Error()
	}
	stacks := []string{}
	for stack := range strings.SplitSeq(profile.String(), "\n\n") {
		lines := strings.Split(strings.TrimSpace(stack), "\n")
		calls := []string{}
		for _, line := range lines {
			fields := strings.Fields(line)
			if len(fields) < 4 || !strings.HasPrefix(fields[2], "github.com/urnetwork/sidecar") {
				continue
			}
			function, _, _ := strings.Cut(filepath.Base(fields[2]), "+0x")
			calls = append(calls, function+" "+filepath.Base(fields[3]))
		}
		if 0 < len(calls) {
			count, _, _ := strings.Cut(lines[0], " @")
			stacks = append(stacks, count+" at "+strings.Join(calls, " < "))
		}
	}
	return strings.Join(stacks, "\n")
}

// What the scheduled runner asked of this process; nil for a run by hand.
type userTeeQualification struct {
	caseId    string
	seed      string
	chaos     bool
	faults    int
	completed bool
}

// The run the schedule's environment names, nil for one no schedule started.
func readUserTeeQualification(t *testing.T, caseId string) *userTeeQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	if leg == "live" {
		t.Skipf("%s has no live leg: not run", caseId)
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("%s scheduling requires the default stack variant, an explicit chaos mode and a canonical decimal seed", caseId)
	}
	return &userTeeQualification{caseId: caseId, seed: seedText, chaos: chaos == "1"}
}

// Whether the case cuts the broker at this one of its count checkpoints: in chaos mode at the seed's, else at none.
func (self *userTeeWorld) cutAt(ctx context.Context, checkpoint int, count int, people ...*userTeePerson) {
	self.t.Helper()
	seed, err := strconv.ParseUint(os.Getenv(worldBurstSeedEnv), 10, 64)
	if os.Getenv("SIDECAR_E2E_CHAOS") == "1" && err == nil && seed%uint64(count) == uint64(checkpoint) {
		self.cut(ctx, people...)
	}
}

// Holds that the run added the one fault its schedule asked for, and says that the case held.
func (self *userTeeQualification) finish(t testing.TB, world *userTeeWorld) {
	t.Helper()
	if self == nil {
		return
	}
	want := 0
	if self.chaos {
		want = 1
	}
	if world.faults != want {
		t.Fatalf("%s cut the broker %d times, wanted %d", self.caseId, world.faults, want)
	}
	self.faults, self.completed = world.faults, true
}

// Prints the line the schedule reads, once the run has passed.
func (self *userTeeQualification) report(t *testing.T) {
	t.Helper()
	if self == nil || t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatalf("%s did not complete its scheduled journey", self.caseId)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		self.caseId, self.seed, self.chaos, self.faults)
}
