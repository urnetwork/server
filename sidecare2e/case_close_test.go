//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The shared close of a user case on a World (INTEGRATION.md 10.3 and 10.8 item 4; README.md, "The shared close"):
// sidecartest's CaseClose with the world's stores, traffic, logs, events and metrics as its sources. A case makes it
// first, hands it to its world in WorldSettings.CaseClose, turns on or leaves out each of the ten checks, and calls
// CheckWorld after its last step.

package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect"
	connectprotocol "github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar/protocol/bridge"
)

// What a case's close takes for granted, and what it holds.
type caseCloseSettings struct {
	Close   *sidecartest.CaseCloseSettings
	Privacy *sidecartest.CasePrivacySettings
	// The events a device raises when something is wrong, beside every kind that ends in alarm.
	AlarmEventKinds []sidecar.SidecarEventKind
	// The Redis families outside metadata_list.yml's keys, each with what stands for its row.
	RedisFamilies []*sidecartest.CaseRedisFamily
	// What a device or a block holds in Redis for as long as it lives and gives back as it stops.
	Leases []*caseLease
	// The most a relay may count between the devices of one Community network in a case: they reach the network's store
	// through it wherever no direct path stands, and relayed bytes of one network draw on its balance (owner decision
	// 10). A bound on a loop that sends for ever, far above what a case's files come to.
	RelayMostByteCount int64
	// What one start of one of two devices sends between them, both ways, its sessions, Hello, head check and tries at a
	// direct path, and the most any two of a hosted network may draw so in a case that says nothing of its own of the
	// relay (case_close_witness_test.go).
	WitnessExchangeByteCount int64
	WitnessMostByteCount     int64
	// the most one network's contracts with volunteers' exits may draw
	CarriedMostByteCount int64
	// Keeps no request or answer of api and the blocks, for a case whose traffic is more than its container's memory
	// holds. Such a case leaves its privacy check out. false.
	DropTraffic bool
	// The most lines of one native daemon that a failed case says of two devices of which one waited in vain for a message
	// of the other (tellGaps). 40.
	GapLineCount int
}

// A lease family whose key is a sorted set of holders, each scored by its lease's end in ms.
type caseLease struct {
	What string
	// The whole of a key.
	Pattern *regexp.Regexp
	// The longest a lease runs past its holder's last beat (§9.5). A device that stops says nothing: its lease lapses, so
	// one that ends later than this once every device and block has closed is held by nobody and is left.
	Lifetime time.Duration
}

// A socket listener renews its lease while it lives, and it lapses 45 s after its device stops (§9.5's Lease). An evs
// subscription is not here: it stands for seven days, so that a sleeping device is hinted.
func defaultCaseLeases() []*caseLease {
	return []*caseLease{{What: "a socket listener's lease", Pattern: regexp.MustCompile(`^\{sg_[^}]+\}ix$`), Lifetime: 45 * time.Second}}
}

// Every planned user case, with its priority.
//
//go:embed user-tests.tsv
var caseInventory string

// 10.3's check 9: a P0 case ends within five minutes on the stack, as a proof of the harness does, and any other
// planned case within ten.
func caseBound(caseId string) time.Duration {
	for line := range strings.Lines(caseInventory) {
		if fields := strings.Split(line, "\t"); fields[0] == caseId && 2 < len(fields) && fields[2] != "P0" {
			return 10 * time.Minute
		}
	}
	return 5 * time.Minute
}

// The close of a case with nothing left out, at the bounds INTEGRATION.md gives the case.
func defaultCaseCloseSettings(caseId string) *caseCloseSettings {
	closeSettings := sidecartest.DefaultCaseCloseSettings()
	closeSettings.Bound = caseBound(caseId)
	closeSettings.Leftovers.RootDirectories = []string{os.TempDir()}
	// a test container runs nothing else as this user, and a device test's daemon may have left its parent
	closeSettings.Leftovers.CountOrphans = os.Getenv("UR_S12_PUBLIC_SDK") == "1"
	// Each is started once a process, by whichever case needs it first, and never ends.
	closeSettings.Leftovers.SharedGoroutines = append(closeSettings.Leftovers.SharedGoroutines,
		&sidecartest.CaseSharedGoroutine{
			Frame: "server/model/client_close_model.go", Rest: "chan receive",
			Reason: "the workers a process starts at its first client removal, which wait for the next",
		},
		&sidecartest.CaseSharedGoroutine{
			Frame: "server/model.startConnectDayWriteWorkers", Rest: "chan receive",
			Reason: "the workers a process starts at its first connection, which write each network's day",
		},
		&sidecartest.CaseSharedGoroutine{
			Frame: "server/model.enqueueFindProviders2Sample", Rest: "chan receive",
			Reason: "the worker a process starts at its first provider search, which writes the samples",
		},
		&sidecartest.CaseSharedGoroutine{
			Frame: "server/connect.(*providerLivenessLeaseWriter).run", Rest: "select",
			Reason: "the writer a process starts at its first provider, on a context of its own",
		},
		&sidecartest.CaseSharedGoroutine{
			Frame: "server/model.(*salesPaymentNoticeQueue).run", Rest: "chan receive",
			Reason: "the worker a process starts at its first payment, which posts the sales notices",
		},
		&sidecartest.CaseSharedGoroutine{
			Frame: "connect.poolStats", Rest: "chan receive",
			Reason: "the loop the message pools start when a process first uses them",
		},
		&sidecartest.CaseSharedGoroutine{
			Frame: "connect.(*AddrGenerator).run", Rest: "select",
			Reason: "the two pools of local addresses a process opens at its first tunnel, one a family, which every later one draws from",
		},
		&sidecartest.CaseSharedGoroutine{
			Frame: "connect.(*p2pStreamProbeObserverDispatcher).start", Rest: "chan receive",
			Reason: "the workers a process starts at its first probe of a direct stream, which hand each event to whoever watches",
		},
	)
	privacy := sidecartest.DefaultCasePrivacySettings()
	// every world installs the hook, and its services alone make keys
	privacy.KeysHooked = true
	return &caseCloseSettings{
		Close:   closeSettings,
		Privacy: privacy,
		AlarmEventKinds: []sidecar.SidecarEventKind{
			sidecar.SidecarEventRefused, sidecar.SidecarEventIndexMismatch, sidecar.SidecarEventIndexMalformed,
			sidecar.SidecarEventCredentialStore, sidecar.SidecarEventRecoveryUnseen, sidecar.SidecarEventChargeMismatch,
		},
		RedisFamilies:      defaultCaseRedisFamilies(),
		Leases:             defaultCaseLeases(),
		RelayMostByteCount: 256 * 1024 * 1024,
		// About 65 KB by the design for one start of one of the two, of what no companion contract carries: 23 KB of
		// identity proofs, three of 7.5 KB, each sent once (connect's EncryptionSettings.IdentityProofResendInterval);
		// 18 KB of a Hello and its answer, 9.1 KB each (DESIGN 6.5); 5 KB of the head check, in two envelopes; 3 KB of
		// the TLS handshakes and receipts; and 16 KB of direct setups, eight of 2 KB, which is what connect begins in
		// the first twelve minutes where the two have no direct path (P2pTransportSettings.ReconnectMaxTimeout).
		// The logs of 28 December agree: a pair that started once each came to 98 KB before the first repeated proof,
		// and grew by 16 KB a minute at a setup every 15 s of each side, which is where the 2 KB are from.
		WitnessExchangeByteCount: 64 * 1024,
		WitnessMostByteCount:     4 * 1024 * 1024,
		// every page and search answer of a case together is far below it
		CarriedMostByteCount: 256 * 1024 * 1024,
		GapLineCount:         40,
	}
}

// The settings of a case whose certificates come from the local ACME server.
func defaultPebbleCaseCloseSettings(caseId string) *caseCloseSettings {
	settings := defaultCaseCloseSettings(caseId)
	settings.Close.Leftovers.SharedGoroutines = append(settings.Close.Leftovers.SharedGoroutines, &sidecartest.CaseSharedGoroutine{
		Frame: "pebble/v2/va.VAImpl.processTasks", Rest: "chan receive",
		Reason: "the validation loop of the local ACME server, which its library gives no way to end",
	})
	return settings
}

// One case's close, its world and what it hears of it.
type caseClose struct {
	*sidecartest.CaseClose
	settings *caseCloseSettings
	// the world's capture once there is one, the case's canaries and every key the test hook saw in it
	capture *sidecartest.PrivacyCapture
	logDir  string
	// the sdk apps the case has opened, for their names in the close
	appCount atomic.Int64
	// the sdk apps it hears, by *sdk.Sidecar, each once
	heardApps sync.Map

	stateLock sync.Mutex
	// what the case's servers and stores run on, and the world on it; nil world for a case on a Net alone (watchNet)
	net   *sidecartest.Net
	world *World
	// what every service wrote, from its files, once read
	serviceLog []byte
	// the leases that ran on once every device and block had closed
	leases    []string
	leasesErr error
	// every compute account, read with them
	computeAccounts    map[server.Id]*caseComputeAccount
	computeAccountsErr error
	// read from the stores once every device and block has closed
	closedReads []func(ctx context.Context)
	// the networks that keep their store on a device of their own
	communities []*sidecartest.SchemaGuardCommunityNetwork
	// a network left the hosted store for one of its devices' own
	storeCameHome bool
	// whose network's log our servers no longer hold, once logLeaves has read it to its end
	logsLeft map[weak.Pointer[sidecar.ConfigClient]]bool
	// takes each device's own store once the device has stopped
	heldStores *sidecartest.CaseHeldStores
	// what the stores' last scan read and could not
	storesReport *sidecart3.CaptureStoresReport
	// the push services the case's devices are woken through
	wakeVendors []*sidecartest.FakeWakeVendor
	// what each native daemon logged, once it has ended, and how many were started
	daemonLogs []*sidecartest.PrivacyItem
	// the handshakes that a device of this process says failed
	handshakeErrors []string
	// what the clients the case hears held of their logs, each entry by the chain through it, which no other log has
	// (keepLog)
	heardLogs map[string]*caseHeardEntry
	// how far each client that the case hears was read; a device that starts again leaves its old one to go
	heardClients map[weak.Pointer[sidecar.ConfigClient]]uint64
	daemonCount  int
	// whether a device has reached the exchange, whose frames the scan must then hold
	exchangeReached bool
	// the networks whose exits' contracts the transfer ledger lists
	carriedNetworks []*sidecart3.T3Network
	// those whose evs is a process of its own, which counts nothing in this one
	uncountedNetworks []*sidecart3.T3Network
	// the networks a transfer ledger lists, for the hosted ones of which a relay may have carried what their devices
	// compare (case_close_witness_test.go)
	witnessed []*caseWitnessed
	// how often each client connected to the exchange, by its network: the first connection of a start, and each one made
	// again for one that was lost. server keeps no row of a connection that closed
	networkIdClientIdConnectionCounts map[server.Id]map[server.Id]int
	// when each client was there, by its connections to the exchange and its requests (case_close_gone_test.go)
	presence casePresence
	// the commands the person typed, for the case's example (case_example_test.go)
	typedCommands map[*exec.Cmd]*caseTypedCommand
	// the auth keys that may still admit a device at the case's end, by reason
	unspentAuthKeys []*caseUnspentAuthKeys
}

// The close of the case that is running, nil where it makes none. A process runs one case at a time: its log and its
// metrics are one too.
var caseCloseRunning atomic.Pointer[caseClose]

// What a suite makes for itself is off the clock of the case that needs it first, and that case's receipt says how long it
// took: the migrations of the template that a whole process's databases are copies of, which is one a case where each runs
// in a process of its own, and the release of ur that stands for what the release's own machine makes.
func init() {
	aroundTemplateMigrations = func(migrate func()) { caseUntimed("the migrations of the process's database template", migrate) }
	releaseKitMake = func(work func()) { caseUntimed("a release of ur in every package", work) }
}

// Runs work off the clock of the case that is running, where one is (sidecartest's CaseClose.Untimed): what the suite makes
// for itself, and nothing that the product does.
func caseUntimed(what string, work func()) {
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Untimed(what, work)
		return
	}
	work()
}

// The metrics whose name says alarm, by name and labels, with their values.
func caseAlarmMetrics() (map[string]float64, int, error) {
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		return nil, 0, err
	}
	nameValues := map[string]float64{}
	for _, family := range families {
		if !strings.Contains(family.GetName(), "alarm") {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := []string{}
			for _, label := range metric.GetLabel() {
				labels = append(labels, label.GetName()+"="+label.GetValue())
			}
			slices.Sort(labels)
			nameValues[family.GetName()+"{"+strings.Join(labels, ",")+"}"] = metric.GetCounter().GetValue() + metric.GetGauge().GetValue()
		}
	}
	return nameValues, len(families), nil
}

// The SHA-256 of the file at path, "" for one that does not read.
func caseFileSha256(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return ""
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// The test binary's digest, one a process: every fixture of the run is compiled into it.
var caseTestBinarySha256 = sync.OnceValue(func() string {
	path, err := os.Executable()
	if err != nil {
		return ""
	}
	return caseFileSha256(path)
})

// caseId's close, the first thing its test makes, before the environment, the world and every t.TempDir: what is there
// now is not the case's. settings nil takes the defaults of its priority.
func newCaseClose(t *testing.T, caseId string, settings *caseCloseSettings) *caseClose {
	t.Helper()
	return newCaseCloseFor(t, t, caseId, settings)
}

// As newCaseClose, judged by reporter: t for a case, a recorder for the close's own test.
func newCaseCloseFor(t testing.TB, reporter sidecartest.CaseReporter, caseId string, settings *caseCloseSettings) *caseClose {
	t.Helper()
	if settings == nil {
		settings = defaultCaseCloseSettings(caseId)
	}
	self := &caseClose{settings: settings}
	// after the close said what it found, which it does in a cleanup of its own
	t.Cleanup(func() { self.sayHandshakes(t) })
	self.captureServiceLog(t, reporter)
	// made before the close's own, so it runs once the close has said what it found
	reporter.Cleanup(func() { self.tellGaps(reporter) })
	self.sharePath(self.logDir, "the close's own copy of the services' log, which it removes last")
	self.CaseClose = sidecartest.NewCaseClose(reporter, caseId, settings.Close)
	self.listenServices(t)
	// the test binary and ur have 800 MB
	self.Untimed("the digests of the programs it runs", self.recordRun)
	previous := caseCloseRunning.Swap(self)
	reporter.Cleanup(func() { caseCloseRunning.Store(previous) })
	return self
}

// Keeps path out of what the case left behind, for the reason given: something of the process's own, made during the case.
// Call it before the case ends.
func (self *caseClose) sharePath(path string, reason string) {
	leftovers := self.settings.Close.Leftovers
	for _, root := range leftovers.RootDirectories {
		if relative, err := filepath.Rel(root, path); err == nil {
			leftovers.SharedPathReasons[relative] = reason
		}
	}
}

// What connect logs at a device that ends a sequence because an earlier message of it never came: the device, then the one
// that sent it.
var caseGapEnd = regexp.MustCompile(`\[r\]([0-9a-f-]{36})<-([0-9a-f-]{36}) s\([0-9a-f-]+\) exit gap timeout`)

// Says in a failed case's log what the native daemons logged last of two devices of which one waited in vain for a message
// of the other: that end alone does not say what became of the message, and the daemons' files go with the case.
func (self *caseClose) tellGaps(reporter sidecartest.CaseReporter) {
	if !reporter.Failed() {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	pairs := [][2]string{}
	for _, item := range self.daemonLogs {
		for _, match := range caseGapEnd.FindAllStringSubmatch(string(item.Body), -1) {
			if pair := [2]string{match[1], match[2]}; !slices.Contains(pairs, pair) {
				pairs = append(pairs, pair)
			}
		}
	}
	for _, pair := range pairs {
		for _, item := range self.daemonLogs {
			lines := []string{}
			for line := range strings.Lines(string(item.Body)) {
				if strings.Contains(line, pair[0]) && strings.Contains(line, pair[1]) {
					lines = append(lines, strings.TrimSpace(line))
				}
			}
			if 0 < len(lines) {
				lines = lines[max(0, len(lines)-self.settings.GapLineCount):]
				reporter.Logf("%s of %s and %s, whose message it waited for:\n%s", item.Name, pair[0], pair[1], strings.Join(lines, "\n"))
			}
		}
	}
}

// Copies every line the services write to files of the close's own, beside stderr, until the test's last cleanup. The
// services share the process's one log.
func (self *caseClose) captureServiceLog(t testing.TB, reporter sidecartest.CaseReporter) {
	t.Helper()
	logDir, err := os.MkdirTemp("", "case-close-log-")
	if err != nil {
		t.Fatal(err)
	}
	self.logDir = logDir
	flagValues := map[string]string{"logtostderr": "false", "alsologtostderr": "true"}
	// a run that looks into one case may ask for more of some files' lines: SIDECAR_E2E_VMODULE=connect_controller=2
	if vmodule := os.Getenv("SIDECAR_E2E_VMODULE"); vmodule != "" {
		flagValues["vmodule"] = vmodule
	}
	previousValues := map[string]string{}
	for name := range flagValues {
		known := flag.Lookup(name)
		if known == nil {
			t.Fatalf("the services' log has no %s flag", name)
		}
		previousValues[name] = known.Value.String()
	}
	if err := glog.SetLogDir(logDir); err != nil {
		t.Fatal(err)
	}
	for name, value := range flagValues {
		if err := flag.Set(name, value); err != nil {
			t.Fatal(err)
		}
	}
	reporter.Cleanup(func() {
		for name, value := range previousValues {
			if err := flag.Set(name, value); err != nil {
				t.Errorf("put back the log's %s: %v", name, err)
			}
		}
		// closes the files under the directory before it goes
		if err := glog.SetLogDir(os.TempDir()); err != nil {
			t.Errorf("put back the log's directory: %v", err)
		}
		if err := os.RemoveAll(logDir); err != nil {
			t.Errorf("remove the close's log: %v", err)
		}
	})
}

// Every line written since the close was made. INFO's file holds every severity.
func (self *caseClose) readServiceLog() ([]byte, error) {
	glog.Flush()
	paths, err := filepath.Glob(filepath.Join(self.logDir, "*.log.INFO.*"))
	if err != nil {
		return nil, err
	}
	slices.Sort(paths)
	var log bytes.Buffer
	for _, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		log.Write(body)
	}
	return log.Bytes(), nil
}

// The services' log and the process's alarm metrics, read once everything has closed.
func (self *caseClose) listenServices(t testing.TB) {
	t.Helper()
	startValues, _, err := caseAlarmMetrics()
	if err != nil {
		t.Fatalf("read the metrics at the start: %v", err)
	}
	surprises := self.Surprises()
	surprises.Listen("services", false)
	surprises.Listen("metrics", false)
	// said once a process, so by the first case of a run alone
	if err := surprises.Expect("the private environment has no price list, which server logs the first time it looks for one",
		sidecartest.CaseSurpriseError, `pro\.yml (cannot be read|is NOT PRESENT)`, 0, 2); err != nil {
		t.Fatal(err)
	}
	// said once a process too, where the environment's price list is the services' own small one: a world sets the limits of
	// its plans itself
	if err := surprises.Expect("the private environment's price list has no part for the sidecar, which server logs as it first reads one",
		sidecartest.CaseSurpriseError, `\[pro\]pro\.yml (has no [a-z_.]+ block\.|[a-z_.]+ is unusable \(<nil>\)\.)`, 0, 16); err != nil {
		t.Fatal(err)
	}
	// said at each network's grant, so as often as the case signs one up or creates a paid one
	if err := surprises.Expect("the private environment has no pro.yml, so a network's data cycle has no amount to grant",
		sidecartest.CaseSurpriseError, `no (Pro )?data amount configured `, 0, 64); err != nil {
		t.Fatal(err)
	}
	// said as the compute block starts, so as often as the case starts one. A world that sells web searches gives its block
	// the file, whose instance the block's log would name
	if err := surprises.Expect("the case's world sells no web searches, so its compute block has no second Redis to admit them by",
		sidecartest.CaseSurpriseError, `\[compute\]web searches are refused and everything else is served: .*: the vault holds no redis-compute-admissions\.yml$`, 0, 16); err != nil {
		t.Fatal(err)
	}
	// said as a store of config's model files starts, for each file: the api's own once a process, and a case's own
	released, err := sidecar.InferReleasedModelFiles()
	if err != nil {
		t.Fatal(err)
	}
	if err := surprises.Expect("a case's config has its scripted engine's files at most, and the api names each file of a release that it lacks",
		sidecartest.CaseSurpriseError, `\[compute-models\]config does not hold [0-9a-f]{64} \([^)]+\), which a release asks for`, 0, 8*len(released)); err != nil {
		t.Fatal(err)
	}
	surprises.Explain(self.presence.explain)
	surprises.Collect(func(ctx context.Context) error {
		log, err := self.readServiceLog()
		if err != nil {
			return fmt.Errorf("the services' log: %w", err)
		}
		now := time.Now()
		for _, line := range strings.Split(string(log), "\n") {
			if line != "" {
				surprises.LogLine("services", line)
				self.presence.serviceLine(line, sidecartest.CaseLogLineTime(line, now))
			}
		}
		return nil
	})
	surprises.Collect(func(ctx context.Context) error {
		values, familyCount, err := caseAlarmMetrics()
		if err != nil {
			return fmt.Errorf("the metrics: %w", err)
		}
		if 0 < familyCount {
			surprises.Listen("metrics", true)
		}
		for name, value := range values {
			if startValues[name] < value {
				surprises.Alarm("metrics", name, fmt.Sprintf("rose by %v", value-startValues[name]))
			}
		}
		return nil
	})
}

// What a failure replays from (10.3's check 10): the runner's choices, the ur build and this test binary, which holds
// every fixture. A run no runner started has no seed to keep.
func (self *caseClose) recordRun() {
	self.Replay("fixtures (the test binary's SHA-256)", caseTestBinarySha256())
	if urBinary := os.Getenv("UR_S5_NATIVE_BINARY"); urBinary != "" {
		self.Replay("ur (SHA-256)", caseFileSha256(urBinary))
	}
	if _, run := os.LookupEnv("SIDECAR_E2E_LEG"); run {
		for name, env := range map[string]string{
			"leg": "SIDECAR_E2E_LEG", "variant": "SIDECAR_E2E_VARIANT", "chaos": "SIDECAR_E2E_CHAOS", "seed": worldBurstSeedEnv,
		} {
			self.Replay(name, os.Getenv(env))
		}
	}
	if tips, given := os.LookupEnv("SIDECAR_E2E_TIPS"); given {
		self.Replay("tips", tips)
	}
}

// Hands the close to a world as its settings are made: newUserSdkWorld(t, closing.join).
func (self *caseClose) join(settings *WorldSettings) {
	settings.CaseClose = self
}

// Hears every sidecar of the world and api's traffic from the first (NewWorld).
func (self *caseClose) listen(sidecarSettings *sidecart3.T3SidecarSettings) {
	surprises := self.Surprises()
	sidecarSettings.ErrorTee = func(name string, line string) {
		if strings.Contains(line, " completeHandshake failed: ") {
			self.stateLock.Lock()
			self.handshakeErrors = append(self.handshakeErrors, name+": "+line)
			self.stateLock.Unlock()
		}
		surprises.Error(name, line)
	}
	sidecarSettings.ConfigTee = func(_ string, client *sidecar.ConfigClient) { self.followLog(client) }
	// a case may listen to its devices' events too
	heard := sidecarSettings.EventTee
	sidecarSettings.EventTee = func(name string, event sidecar.SidecarEvent) {
		if heard != nil {
			heard(name, event)
		}
		surprises.Listen(name, true)
		if self.alarms(event.Kind) {
			repoId, peerId := "", ""
			if event.RepoId != nil {
				repoId = event.RepoId.String()
			}
			if event.SidecarId != nil {
				peerId = event.SidecarId.String()
			}
			surprises.Alarm(name, string(event.Kind), caseAlarmWords(caseAlarmSaid(string(event.Reason), string(event.HeadAlarm), string(event.RecordAlarm),
				string(event.SearchAlarm), string(event.EvsAlarm), string(event.BridgeAlarm), string(event.DnsAlarm), string(event.CtAlarm), string(event.MailReceiverAlarm)), repoId, peerId, event.Evidence))
		}
	}
	sidecarSettings.ApiTee = func(request *http.Request, body []byte, status int, answer []byte) {
		capture := self.currentCapture()
		if capture == nil || self.settings.DropTraffic {
			return
		}
		head := &bytes.Buffer{}
		fmt.Fprintf(head, "%s %s\n", request.Method, request.URL.RequestURI())
		request.Header.Write(head)
		name := caseServiceOf(sidecarSettings, request)
		capture.Add(sidecartest.PrivacyClassHandler, name+" request head", head.Bytes())
		capture.Add(sidecartest.PrivacyClassHandler, name+" request body", body)
		capture.Add(sidecartest.PrivacyClassHandler, name+" response body", answer)
	}
}

// Whom a request that api answered was sent to. A service the world runs no block of answers as api does
// (T3Api.ServeService), and what a device sends its host is still that service's: its bearer is that service's own.
func caseServiceOf(settings *sidecart3.T3SidecarSettings, request *http.Request) string {
	for _, service := range settings.ServiceNames {
		if strings.EqualFold("https://"+request.URL.Host, fmt.Sprintf(settings.ServiceOriginFormat, service)) {
			return service
		}
	}
	return "api"
}

func (self *caseClose) alarms(kind sidecar.SidecarEventKind) bool {
	return strings.HasSuffix(string(kind), "alarm") || slices.Contains(self.settings.AlarmEventKinds, kind)
}

// The capture of the world that runs now. A case that opens several worlds has one for each.
func (self *caseClose) currentCapture() *sidecartest.PrivacyCapture {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.capture
}

// Keeps what a block's server is asked and answers (CC1), and each message of a connection it upgrades.
func (self *caseClose) wrap(name string, handler http.Handler) http.Handler {
	if self.settings.DropTraffic {
		return handler
	}
	return self.currentCapture().WrapHandler(name, handler)
}

// The exchange's own name in the capture.
const caseExchangeName = "exchange"

// Keeps each frame that server's exchange carries (CC2) and what it is asked (CC1). The exchange stands before the
// world's capture is known, and no device dials it before.
func (self *caseClose) wrapExchange(handler http.Handler) http.Handler {
	if self.settings.DropTraffic {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, end := self.countConnection(r)
			defer end()
			handler.ServeHTTP(w, r)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signedIn, end := self.countConnection(r)
		defer end()
		capture := self.currentCapture()
		if capture == nil {
			http.Error(w, "the case's capture does not stand yet", http.StatusServiceUnavailable)
			return
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.exchangeReached = true
		}()
		capture.WrapExchange(caseExchangeName, handler, signedIn).ServeHTTP(w, r)
	})
}

// Looks through the stores in a device's folder for the case's canaries and keys (CC5): a Community network's device
// holds one itself. Call it once the device has stopped and before the folder goes, however early in the case that is.
func (self *caseClose) readHeldStores(deviceName string, folder string) {
	held := func() *sidecartest.CaseHeldStores {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.heldStores
	}()
	if held != nil {
		held.Read(deviceName, folder)
	}
}

// A push service for the case's devices, whose every submission the close looks through, and holds to a topic class and
// a version (10.3's check 1). A case's wake sender takes no other.
func newCaseWakeVendor(world *World, platform string) *sidecartest.FakeWakeVendor {
	vendor := sidecartest.NewFakeWakeVendor(platform, world.T3().Host().ClockOrReal())
	if closing := world.settings.CaseClose; closing != nil {
		closing.stateLock.Lock()
		defer closing.stateLock.Unlock()
		closing.wakeVendors = append(closing.wakeVendors, vendor)
	}
	return vendor
}

// Keeps what a native `ur` daemon logs to the file at path from here on: read is called once the daemon has ended, and
// before its folder goes. path "" is a daemon whose case keeps no log, and gets a file of the close's own.
func (self *caseClose) hearDaemon(path string) (logPath string, read func(), returnErr error) {
	number := func() int {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.daemonCount += 1
		return self.daemonCount
	}()
	if path == "" {
		path = filepath.Join(self.logDir, fmt.Sprintf("daemon-%d.log", number))
	}
	// one that starts again writes on in the file of the one before it
	start := int64(0)
	if info, err := os.Stat(path); err == nil {
		start = info.Size()
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", nil, err
	}
	return path, func() {
		item := &sidecartest.PrivacyItem{Class: sidecartest.PrivacyClassLog, Name: fmt.Sprintf("native daemon %d", number)}
		body, err := func() ([]byte, error) {
			file, err := os.Open(path)
			if err != nil {
				return nil, err
			}
			defer file.Close()
			if _, err := file.Seek(start, io.SeekStart); err != nil {
				return nil, err
			}
			return io.ReadAll(file)
		}()
		if err != nil {
			item.Open = func() (io.ReadCloser, error) { return nil, err }
		}
		item.Body = body
		for line := range strings.Lines(string(body)) {
			self.Surprises().DaemonLine(item.Name, strings.TrimSpace(line))
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.daemonLogs = append(self.daemonLogs, item)
	}, nil
}

// The routes of api's that a device's order for a certificate carries its service token to.
var caseCertRoutes = regexp.MustCompile(`^(GET|POST) /tls/(certs|cert-order|cert-register|custom-(claim|progress|account|challenge))[/?\n]`)

// The one route whose request carries an invitation's bearer in its head: `ur` accepts with a command, whose body the
// consent page shows (DESIGN 7.5).
var caseInviteAcceptRoute = regexp.MustCompile(`^POST /network/member-invite-accept[?\n]`)

// The routes of the DNS API that a service of the platform carries its class's bearer to (owner decision 417).
var caseDnsInternalRoutes = regexp.MustCompile(`^[A-Z]+ /dns/internal/`)

// Takes the world's capture and stores as the close's sources, before its blocks start (NewWorld).
func (self *caseClose) watch(t testing.TB, world *World) {
	t.Helper()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.world = world
	}()
	self.watchNet(t, world.T3().Net(), world.T3().Api().Settings().SecretAnswerKeys)
	self.OnStall(func() string { return strings.Join(world.progressLines(nil), "\n") })
	// once every device and block has closed, and before the stores go
	world.T3().OnClose(self.readClosed)
}

// As watch, for a case that runs on net with no World: a schedule of sidecartest/fault, or a log at api's own sequencer.
// Such a case calls readClosed itself, once everything of its own has ended and before net closes. secretAnswerKeys name
// the secrets api answers.
func (self *caseClose) watchNet(t testing.TB, net *sidecartest.Net, secretAnswerKeys []string) {
	t.Helper()
	capture := net.Capture()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.net, self.capture, self.heldStores = net, capture, self.HeldStores(capture)
	}()
	// a caller's bearer is in the head of a request to the server that checks it; a secret api mints is in api's own
	// traffic, its answer and then the exchange that spends it, and in no other server's; and a service token is in
	// the answer that mints it and then a bearer. The compute block, which a compute world adds, checks one as the
	// others do. A member invite's bearer is in api's answer that mints it and the body that reads it or joins by it,
	// and in the head of the accept of `ur` alone (below), whose command names its hash alone (§7.5); its join secret,
	// which only the two people hold, is in none and is a kind of its own
	expected := [][2]string{
		{"a bearer sent to ", "api "}, {"service_token", "api response body"},
		{"member_invite", "api response body"}, {"member_invite", "api request body"},
		{"member_invite", "api request head"},
	}
	for _, name := range append(WorldBlockNames(), worldBlockComputeLedger) {
		expected = append(expected, [2]string{"a bearer sent to ", name + " request head"}, [2]string{"service_token", name + " request head"})
	}
	// a client signs in to the exchange with the token api minted for it, in the head or in its first message, which the
	// exchange sends back to say it is in
	for _, source := range []string{" request head", " request message", " response message"} {
		expected = append(expected, [2]string{"a bearer sent to ", caseExchangeName + source}, [2]string{"by_client_jwt", caseExchangeName + source},
			// a client that starts again signs in with the token api renewed for it
			[2]string{"by_jwt from GET /auth/refresh", caseExchangeName + source})
	}
	for _, key := range secretAnswerKeys {
		expected = append(expected, [2]string{key, "api "})
	}
	for _, each := range expected {
		if err := capture.ExpectCredential(each[0], sidecartest.PrivacyClassHandler, each[1]); err != nil {
			t.Fatal(err)
		}
	}
	// api checks a service token on its certificate routes alone (server/api, DESIGN §13.15), and the DNS API the bearer
	// of a service on its internal ones
	if err := errors.Join(
		capture.ExpectCredentialAt("service_token", sidecartest.PrivacyClassHandler, "api request head", caseCertRoutes),
		capture.ExpectCredentialAt("member_invite", sidecartest.PrivacyClassHandler, "api request head", caseInviteAcceptRoute),
		capture.ExpectCredentialAt("dns_internal_credential", sidecartest.PrivacyClassHandler, WorldBlockDns+" request head", caseDnsInternalRoutes),
	); err != nil {
		t.Fatal(err)
	}
	if err := expectCaseServiceKeys(capture); err != nil {
		t.Fatal(err)
	}
	// the key a sign-in used, in the answer api keeps for a retry: readKeptAuthKeys holds it to one that admits nobody
	if err := expectCaseAuthKeys(capture); err != nil {
		t.Fatal(err)
	}
	storesReport, err := sidecart3.CaptureStores(net, nil)
	if err != nil {
		t.Fatalf("the stores' capture: %v", err)
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.storesReport = storesReport
	}()
	capture.AddSource(func() []*sidecartest.PrivacyItem {
		families, err := prometheus.DefaultGatherer.Gather()
		if err != nil {
			return []*sidecartest.PrivacyItem{{Class: sidecartest.PrivacyClassMetric, Name: "metrics", Open: func() (io.ReadCloser, error) { return nil, err }}}
		}
		items := []*sidecartest.PrivacyItem{}
		for _, family := range families {
			items = append(items, &sidecartest.PrivacyItem{Class: sidecartest.PrivacyClassMetric, Name: "metric " + family.GetName(), Body: []byte(family.String())})
		}
		return items
	})
}

// Reads from the stores what only stands there once every device and block has closed.
func (self *caseClose) readClosed() {
	inspect := sidecartest.InspectContext(context.Background())
	leases, err := self.readLeases(inspect)
	computeAccounts, computeAccountsErr := caseComputeAccounts(inspect)
	reads := func() []func(ctx context.Context) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.leases, self.leasesErr = leases, err
		self.computeAccounts, self.computeAccountsErr = computeAccounts, computeAccountsErr
		return self.closedReads
	}()
	for _, read := range reads {
		read(inspect)
	}
}

// Turns on every check the world itself feeds, but those the case has already left out: the privacy scan of its traffic,
// stores, logs and metrics, then of what its services logged as they stopped; the metadata guard over its stores; and
// the surprises, leftovers, bounds and replay of the process. What only the case knows, once, money, record and screen,
// it turns on or leaves out itself.
func (self *caseClose) turnOnWorld(t testing.TB) {
	t.Helper()
	world, net := func() (*World, *sidecartest.Net) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.world, self.net
	}()
	if net == nil {
		t.Fatal("the close has no world: give it to NewWorld in WorldSettings.CaseClose, or a Net to watchNet")
	}
	if !self.LeftOut(sidecartest.CaseCheckPrivacy) {
		if self.settings.DropTraffic {
			t.Fatal("the close kept no traffic to scan: leave the privacy check out, or keep it")
		}
		privacy := *self.settings.Privacy
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			privacy.Classes = slices.Clone(privacy.Classes)
			if self.exchangeReached {
				privacy.Classes = append(privacy.Classes, sidecartest.PrivacyClassFrame)
			}
			// a world whose every device is a native daemon has no device of this process, whose log its capture would hold:
			// what the daemons logged is read once they have ended
			if 0 < self.daemonCount && world != nil && !slices.ContainsFunc(world.T3().Networks(), func(network *sidecart3.T3Network) bool { return 0 < len(network.Devices()) }) {
				privacy.Classes = slices.DeleteFunc(privacy.Classes, func(class sidecartest.PrivacyClass) bool { return class == sidecartest.PrivacyClassLog })
			}
		}()
		self.ScanPrivacy("world", self.currentCapture(), &privacy)
		noneReason := func() string {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if 0 < len(self.communities) || self.storeCameHome {
				return ""
			}
			return "every network of the case keeps the hosted store, which the world's own scan reads"
		}()
		held, storesReport, vendors, daemonCount := func() (*sidecartest.CaseHeldStores, *sidecart3.CaptureStoresReport, []*sidecartest.FakeWakeVendor, int) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.heldStores, self.storesReport, slices.Clone(self.wakeVendors), self.daemonCount
		}()
		self.Probe(sidecartest.CaseCheckPrivacy, "auth keys in kept answers", self.readKeptAuthKeys)
		self.ScanHeldStores("held stores", held, noneReason)
		self.ProbeAfter(sidecartest.CaseCheckPrivacy, "stores", func(ctx context.Context) (*sidecartest.CaseReading, error) {
			reading := sidecartest.NewCaseReading()
			_, redisKeyCount, rowCount := storesReport.Counts()
			reading.Looked("Redis keys", redisKeyCount)
			reading.Looked("table rows", rowCount)
			if tables := storesReport.TablesNotReadNotes(); 0 < len(tables) {
				reading.Findf("the scan found no table for %s", strings.Join(tables, ", "))
			}
			return reading, nil
		})
		if 0 < len(vendors) {
			self.ScanPushes("pushes", self.currentCapture(), vendors)
		}
		if 0 < daemonCount {
			self.ProbeAfter(sidecartest.CaseCheckPrivacy, "native daemons' logs", self.readDaemonLogs)
		}
		self.ScanPrivacyAfter("services' log", self.currentCapture(), func(ctx context.Context) ([]*sidecartest.PrivacyItem, error) {
			log, err := self.readServiceLog()
			if err != nil {
				return nil, err
			}
			return []*sidecartest.PrivacyItem{{Class: sidecartest.PrivacyClassLog, Name: "services", Body: log}}, nil
		})
	}
	if !self.LeftOut(sidecartest.CaseCheckMetadata) {
		self.GuardStores("world", self.settings.RedisFamilies, func(ctx context.Context) (*sidecartest.SchemaGuardStores, []*sidecartest.SchemaGuardCommunityNetwork, error) {
			keys, err := sidecart3.RedisKeyNames(ctx, nil)
			if err != nil {
				return nil, nil, err
			}
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return &sidecartest.SchemaGuardStores{Blobs: net.Host().Blobs, RedisKeys: keys}, self.communities, nil
		})
	}
	self.Leftovers().Gone("lease", self.leasesLeft)
	if !self.LeftOut(sidecartest.CaseCheckSurprises) {
		self.ProbeAfter(sidecartest.CaseCheckSurprises, "books", self.readComputeBooks)
	}
	for _, check := range []sidecartest.CaseCheck{
		sidecartest.CaseCheckSurprises, sidecartest.CaseCheckLeftovers, sidecartest.CaseCheckBounds, sidecartest.CaseCheckReplay,
	} {
		if !self.LeftOut(check) {
			self.TurnOn(check)
		}
	}
}

// How much of each native daemon's log a red case shows for a handshake that failed.
const caseHandshakeLogLineCount = 120

// Shows, in a case that failed and in which a device of this process says that a handshake failed, what each native daemon
// logged: its peer may be one, and why that one gave the handshake up stands in its own log alone.
func (self *caseClose) sayHandshakes(t testing.TB) {
	if !t.Failed() {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.handshakeErrors) == 0 {
		return
	}
	t.Logf("handshakes that failed:\n%s", strings.Join(self.handshakeErrors, "\n"))
	for _, item := range self.daemonLogs {
		lines := strings.Split(strings.TrimSpace(string(item.Body)), "\n")
		t.Logf("the first lines of %d that %s logged:\n%s", len(lines), item.Name, strings.Join(lines[:min(len(lines), caseHandshakeLogLineCount)], "\n"))
	}
}

// What every native daemon of the case logged from its start to its end.
func (self *caseClose) readDaemonLogs(ctx context.Context) (*sidecartest.CaseReading, error) {
	items, daemonCount := func() ([]*sidecartest.PrivacyItem, int) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return slices.Clone(self.daemonLogs), self.daemonCount
	}()
	reading := sidecartest.NewCaseReading()
	reading.Looked("daemons", daemonCount)
	if len(items) < daemonCount {
		reading.Findf("%d native daemons ran, and the logs of %d were read once they had ended", daemonCount, len(items))
	}
	for _, finding := range self.currentCapture().FindIn(items) {
		reading.Findf("%s", finding)
	}
	return reading, nil
}

// Leaves out each of checks for one reason, which names what the case has none of or where it is read instead.
func (self *caseClose) leaveOut(reason string, checks ...sidecartest.CaseCheck) {
	for _, check := range checks {
		self.LeaveOut(check, reason)
	}
}

// From how much memory on the collector runs early while a case closes: under half of a test container's 9 GB, whose
// stores and commands need the rest.
const caseCloseMemoryByteCount = 4 * 1024 * 1024 * 1024

// The case's last step: turns on every check it has not left out, and reads its world. What it said of its effects,
// ledgers, records and screens is what the first four are judged by, and one it said nothing for is a finding.
func (self *caseClose) finish(ctx context.Context, t testing.TB) {
	t.Helper()
	// what a slow case left is read like a quick one's: its own time may have ended by now
	func() {
		witnessCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), self.settings.Close.ProbeTimeout)
		defer cancel()
		self.stateWitnessed(witnessCtx, t)
	}()
	for _, check := range []sidecartest.CaseCheck{
		sidecartest.CaseCheckOnce, sidecartest.CaseCheckMoney, sidecartest.CaseCheckRecord, sidecartest.CaseCheckScreen,
	} {
		if !self.LeftOut(check) {
			self.TurnOn(check)
		}
	}
	self.turnOnWorld(t)
	// The scan tries every encoding at each place one may start, and what a try leaves behind grew to twice the world's
	// own memory before it was collected, past what the test container holds.
	previousLimit := debug.SetMemoryLimit(-1)
	debug.SetMemoryLimit(min(previousLimit, caseCloseMemoryByteCount))
	defer debug.SetMemoryLimit(previousLimit)
	self.CheckWorld(ctx)
}

// Every lease that runs on past its lifetime, by its key and its holder.
func (self *caseClose) readLeases(ctx context.Context) (leases []string, returnErr error) {
	keys, err := sidecart3.RedisKeyNames(ctx, nil)
	if err != nil {
		return nil, err
	}
	server.HandleError(func() {
		server.Redis(ctx, func(client server.RedisClient) {
			for _, lease := range self.settings.Leases {
				for _, key := range keys {
					if !lease.Pattern.MatchString(key) {
						continue
					}
					holders, err := client.ZRangeByScore(ctx, key, &redis.ZRangeBy{
						Min: fmt.Sprintf("(%d", server.NowUtc().Add(lease.Lifetime).UnixMilli()), Max: "+inf",
					}).Result()
					server.Raise(err)
					for _, holder := range holders {
						leases = append(leases, fmt.Sprintf("%s %s of %s", lease.What, key, holder))
					}
				}
			}
		})
	}, func(err error) {
		returnErr = err
	})
	return leases, returnErr
}

// The leases that ran on once every device and block of the world had closed.
func (self *caseClose) leasesLeft(ctx context.Context) ([]string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.leases, self.leasesErr
}

// The transfer ledger of networks as the world left it: each meter's applied usage is a line, by the cause "<meter>
// <network name>", and each network's balances are its account. A block holds what its clients drew on a lease and
// settles it as it stops, so the ledger is read once the blocks have, and before the stores go. The usage and the
// balances are two tables that one flush writes, read in one statement; what is still in the debit journal is in
// neither.
func (self *caseClose) transferLedger(networks ...*sidecart3.T3Network) *sidecartest.CaseLedger {
	var state *sidecartest.CaseLedgerState
	err := errors.New("the world has not closed")
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.closedReads = append(self.closedReads, func(ctx context.Context) {
			carriedNetworks, uncountedNetworks, world := func() ([]*sidecart3.T3Network, []*sidecart3.T3Network, *World) {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				return slices.Clone(self.carriedNetworks), slices.Clone(self.uncountedNetworks), self.world
			}()
			var flushErr error
			if 0 < len(carriedNetworks) {
				// a settled contract's payment reaches the balance through a journal of its own
				flushErr = itBridgeFlushTransferDebits(ctx, caseFlushBalanceCount)
			}
			readState, readErr := caseTransferLedger(ctx, networks)
			readErr = errors.Join(flushErr, readErr)
			// a Net alone runs no evs: what a case on one drew there is in the usage alone
			if readErr == nil && world != nil {
				// evs tells what crossed it for each network as each request ends, beside the batches it bills by
				if readErr = world.evsUsage.Complete(); readErr == nil {
					for _, network := range networks {
						if slices.Contains(uncountedNetworks, network) {
							continue
						}
						readState.CauseDraws[sidecar.QuotaMeterEvs+" "+network.Name] = world.evsUsage.TransferByteCount(connect.Id(network.NetworkId))
					}
				}
			}
			if readErr == nil && 0 < len(carriedNetworks) {
				var lines []*sidecartest.CaseLedgerLine
				lines, readErr = caseCarriedLines(ctx, carriedNetworks)
				readState.Lines = append(readState.Lines, lines...)
			}
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			state, err = readState, readErr
		})
	}()
	ledger := self.Ledgers().AddAfter("transfer", "bytes", func(ctx context.Context) (*sidecartest.CaseLedgerState, error) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return state, err
	})
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for i, network := range networks {
		if !slices.Contains(networks[:i], network) {
			self.witnessed = append(self.witnessed, &caseWitnessed{ledger: ledger, network: network})
		}
	}
	return ledger
}

// The rows a Team's day close writes beside its services' own: people at work, and sums of what other lines drew. None
// of them draws on a balance (model/team_usage_model.go).
var caseTeamDayMeters = append([]string{model.TeamMeterCreditWindow, model.TeamMeterCreditRunning}, model.TeamStripeMeters...)

// Each network's balance as it opened and as it is, and what every cause drew from it.
func caseTransferLedger(ctx context.Context, networks []*sidecart3.T3Network) (*sidecartest.CaseLedgerState, error) {
	if err := worldFlushServiceDebits(ctx); err != nil {
		return nil, err
	}
	state := &sidecartest.CaseLedgerState{OpeningAmounts: map[string]int64{}, Amounts: map[string]int64{}, CauseDraws: map[string]int64{}}
	networkNames := map[server.Id]string{}
	for _, network := range networks {
		networkNames[network.NetworkId] = network.Name
		state.OpeningAmounts[network.Name], state.Amounts[network.Name] = 0, 0
	}
	var returnErr error
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `
					SELECT network_id, 'opening' AS kind, '' AS meter, SUM(start_balance_byte_count)::bigint AS byte_count
						FROM transfer_balance GROUP BY network_id
					UNION ALL
					SELECT network_id, 'balance', '', SUM(balance_byte_count)::bigint
						FROM transfer_balance GROUP BY network_id
					UNION ALL
					SELECT network_id, 'usage', meter, SUM(quantity)::bigint
						FROM network_service_usage WHERE meter != ALL($1) GROUP BY network_id, meter
			`, caseTeamDayMeters)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var networkId server.Id
					var kind, meter string
					var byteCount int64
					server.Raise(result.Scan(&networkId, &kind, &meter, &byteCount))
					name, known := networkNames[networkId]
					if !known {
						// an account outside the case: a line there is a finding, and a balance nobody drew on is not
						name = networkId.String()
					}
					switch {
					case kind == "usage" && byteCount != 0:
						state.Lines = append(state.Lines, &sidecartest.CaseLedgerLine{
							Id: name + " " + meter, Cause: meter + " " + name, Account: name, Amount: -byteCount,
						})
					case kind == "opening" && known:
						state.OpeningAmounts[name] = byteCount
					case kind == "balance" && known:
						state.Amounts[name] = byteCount
					}
				}
			})
		})
	}, func(err error) {
		returnErr = err
	})
	return state, returnErr
}

// The balances one page of the transfer debits' flush takes.
const caseFlushBalanceCount = 64

// What the contracts of each network's own traffic through volunteers' exits drew on its balances, one line a network:
// what each settled contract paid. One still open holds a reservation beside the balance and draws nothing. A network
// with no contract at all is an error, since its traffic went to no exit.
func caseCarriedLines(ctx context.Context, networks []*sidecart3.T3Network) (lines []*sidecartest.CaseLedgerLine, returnErr error) {
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			for _, network := range networks {
				var contractCount, drawn int64
				result, err := conn.Query(ctx, `
						SELECT COUNT(*), COALESCE(SUM(transfer_escrow.payout_byte_count) FILTER (WHERE transfer_escrow.settled), 0)::bigint
						FROM transfer_escrow
						INNER JOIN transfer_balance ON transfer_balance.balance_id = transfer_escrow.balance_id
						WHERE transfer_balance.network_id = $1
				`, network.NetworkId)
				server.WithPgResult(result, err, func() {
					if result.Next() {
						server.Raise(result.Scan(&contractCount, &drawn))
					}
				})
				if contractCount == 0 {
					server.Raise(fmt.Errorf("no contract carried %s's traffic to an exit", network.Name))
				}
				if drawn != 0 {
					cause := "exits " + network.Name
					lines = append(lines, &sidecartest.CaseLedgerLine{Id: cause, Cause: cause, Account: network.Name, Amount: -drawn})
				}
			}
		})
	}, func(err error) {
		returnErr = err
	})
	return lines, returnErr
}

// One entry as a client held it, with the chain the client had verified through it.
type caseHeardEntry struct {
	*sidecar.BridgeConfigEntry
	chain []byte
}

// Hears client's log from now on: what it holds, then each entry as it lands, before the client goes on to the next page.
// A client lets go of the entries before min(its previous base, its newest base's fold + 1) (§7.9's retention row), and a
// policy's save folds through the tip where somebody joined since the last fold, so a close that read the log only at the
// end would find its first entries gone. The world's own devices are heard as they start to follow (listen), and an app
// as it says that it stands (hearCaseApp).
func (self *caseClose) followLog(client *sidecar.ConfigClient) {
	first := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if _, heard := self.heardClients[weak.Make(client)]; heard {
			return false
		}
		if self.heardClients == nil {
			self.heardClients = map[weak.Pointer[sidecar.ConfigClient]]uint64{}
			self.heardLogs = map[string]*caseHeardEntry{}
		}
		self.heardClients[weak.Make(client)] = 0
		return true
	}()
	if first {
		client.AddEntryCallback(func(*sidecar.SidecarAuthorityEntry) { self.keepLog(client) })
	}
	self.keepLog(client)
}

// Keeps what client, which followLog hears, holds of its log past what was read of it before.
func (self *caseClose) keepLog(client *sidecar.ConfigClient) {
	through := func() uint64 {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.heardClients[weak.Make(client)]
	}()
	version := client.Pin().GetVersion()
	if version <= through {
		return
	}
	entries := []*caseHeardEntry{}
	for _, entry := range client.BridgeEntries(through+1, version) {
		if chain, held := client.ChainAt(entry.N); held {
			entries = append(entries, &caseHeardEntry{BridgeConfigEntry: entry, chain: chain})
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, entry := range entries {
		if self.heardLogs[string(entry.chain)] == nil {
			self.heardLogs[string(entry.chain)] = entry
		}
		self.heardClients[weak.Make(client)] = max(self.heardClients[weak.Make(client)], entry.N)
	}
}

// Keeps what client holds of its log once it has caught up, for a case that reads the log before its close: the close
// needs no such call (followLog).
func (self *caseClose) hearLog(ctx context.Context, client *sidecar.ConfigClient) error {
	left := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.logsLeft[weak.Make(client)]
	}()
	if !left {
		if err := client.CatchUp(ctx); err != nil {
			return err
		}
	}
	self.followLog(client)
	return nil
}

// The entries of the log that a client verified through pin, oldest first: each is the one that the next entry's
// prev_chain names, down from the chain the client holds at pin, whichever client of the case held it. Those before one
// that nobody heard are left out.
func (self *caseClose) heardEntries(pin *bridge.AuthPin) ([]*caseHeardEntry, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	entries := []*caseHeardEntry{}
	chain := pin.GetChain()
	for n := pin.GetVersion(); 0 < n; n -= 1 {
		heard := self.heardLogs[string(chain)]
		if heard == nil {
			break
		}
		entry := &bridge.AuthEntry{}
		if err := proto.Unmarshal(heard.EntryBytes, entry); err != nil {
			return nil, fmt.Errorf("entry %d: %w", n, err)
		}
		if heard.N != n || entry.GetN() != n {
			return nil, fmt.Errorf("entry %d says that it is entry %d", n, entry.GetN())
		}
		entries = append(entries, heard)
		chain = entry.GetPrevChain()
	}
	slices.Reverse(entries)
	return entries, nil
}

// Reads client's log to its end for its record, right before the case takes the log from our servers with no store at home
// that client could read on from. They answer it nothing after that, and take no entry more (409 local_store).
func (self *caseClose) logLeaves(ctx context.Context, client *sidecar.ConfigClient) error {
	self.followLog(client)
	if err := client.CatchUp(ctx); err != nil {
		return err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.logsLeft == nil {
		self.logsLeft = map[weak.Pointer[sidecar.ConfigClient]]bool{}
	}
	self.logsLeft[weak.Make(client)] = true
	return nil
}

// The network's authorization log as client verified it, oldest first: every signed statement, by its type, a created
// repo's kind where it is not a general one, and its signer. What each entry proves is worked out again from its bytes: the chain from the entry before it to the one the
// client holds, and the signature under the key of a sidecar the verified state admits.
func (self *caseClose) authorityRecord(name string, client *sidecar.ConfigClient, signerNames map[sidecar.Id]string) *sidecartest.CaseRecord {
	self.followLog(client)
	record := self.Records().Add(name, func(ctx context.Context) ([]*sidecartest.CaseRecordEntry, error) {
		left := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.logsLeft[weak.Make(client)]
		}()
		if !left {
			if err := client.CatchUp(ctx); err != nil {
				return nil, err
			}
		}
		pin := client.Pin()
		self.followLog(client)
		state := client.State()
		entries := []*sidecartest.CaseRecordEntry{}
		read, err := self.heardEntries(pin)
		if err != nil {
			return nil, err
		}
		if tip := pin.GetVersion(); uint64(len(read)) != tip {
			return nil, fmt.Errorf("no client of the case was heard to hold entry %d of a log of %d", tip-uint64(len(read)), tip)
		}
		// each member's recovery key as the entries so far bind it: the log's own statement, itself an entry verified here
		recoveryKeySha256s := map[sidecar.Id][]byte{}
		// how many moves to our servers the entries so far named a device for
		moveUpCount := 0
		for _, each := range read {
			entry := &bridge.AuthEntry{}
			if err := proto.Unmarshal(each.EntryBytes, entry); err != nil {
				return nil, fmt.Errorf("entry %d: %w", each.N, err)
			}
			if entry.GetKind() != bridge.AuthEntryKindStatement {
				continue
			}
			signed := &bridge.Signed{}
			if err := proto.Unmarshal(entry.GetBody(), signed); err != nil {
				return nil, fmt.Errorf("entry %d's statement: %w", each.N, err)
			}
			// a pre-approved auth key's Delegation signs by its own 32-byte id, no sidecar's
			delegated := len(signed.GetSignerId()) == sha256.Size
			signerId, signerName := sidecar.Id{}, caseDelegationSigner
			if !delegated {
				var err error
				if signerId, err = sidecar.IdFromBytes(signed.GetSignerId()); err != nil {
					return nil, fmt.Errorf("entry %d's signer: %w", each.N, err)
				}
				if signerName = signerNames[signerId]; signerName == "" {
					signerName = signerId.String()
				}
			}
			recoveryKeySha256 := recoveryKeySha256s[signerId]
			if recoveryKeySha256 != nil {
				signerName = caseRecoverySigner
			}
			of, mayKind := "", ""
			kind := strings.ToLower(strings.TrimPrefix(bridge.SignedType(signed.GetType()).String(), "SIGNED_"))
			switch bridge.SignedType(signed.GetType()) {
			case bridge.SignedType_SIGNED_REPO_CREATE:
				create := &protocol.RepoCreate{}
				if err := proto.Unmarshal(signed.GetBody(), create); err != nil {
					return nil, fmt.Errorf("entry %d's repo: %w", each.N, err)
				}
				if repoKind := create.GetKind(); repoKind != protocol.RepoKind_REPO_KIND_GENERAL {
					kind += "(" + strings.ToLower(strings.TrimPrefix(repoKind.String(), "REPO_KIND_")) + ")"
					if repoKind == protocol.RepoKind_REPO_KIND_VAULT || repoKind == protocol.RepoKind_REPO_KIND_AGENTS {
						// the repo of the signer's member, or of a signer the state no longer admits
						of = signerId.String()
						if signer := state.Sidecar(signerId); signer != nil {
							of = signer.MemberId.String()
						}
					}
				}
			case bridge.SignedType_SIGNED_REPO_ADMIN:
				admin := &protocol.RepoAdmin{}
				if err := proto.Unmarshal(signed.GetBody(), admin); err != nil {
					return nil, fmt.Errorf("entry %d's repo admin: %w", each.N, err)
				}
				repoId, err := sidecar.IdFromBytes(admin.GetRepoId())
				if err != nil {
					return nil, fmt.Errorf("entry %d's repo: %w", each.N, err)
				}
				if admin.GetChange() == protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD && bytes.Equal(admin.GetSidecarId(), signed.GetSignerId()) {
					switch state.Repo(repoId).GetKind() {
					case protocol.RepoKind_REPO_KIND_MAILBOX:
						mayKind, of = caseMailboxAdminKind, signerId.String()+" in "+repoId.String()
					case protocol.RepoKind_REPO_KIND_VAULT:
						mayKind, of = caseVaultAdminKind, signerId.String()+" in "+repoId.String()
					}
				}
			case bridge.SignedType_SIGNED_INDEXER_SET:
				designation := &protocol.IndexerSet{}
				if err := proto.Unmarshal(signed.GetBody(), designation); err != nil {
					return nil, fmt.Errorf("entry %d's designation: %w", each.N, err)
				}
				switch {
				case designation.GetScope() != protocol.IndexerScope_INDEXER_SCOPE_HOSTED:
				case designation.GetRetire():
					mayKind, of = caseMoveUpEndKind, fmt.Sprintf("move %d", moveUpCount)
				default:
					moveUpCount++
				}
			case bridge.SignedType_SIGNED_DELEGATION:
				delegation := &protocol.Delegation{}
				if err := proto.Unmarshal(signed.GetBody(), delegation); err != nil {
					return nil, fmt.Errorf("entry %d's delegation: %w", each.N, err)
				}
				if forward := delegation.GetForward(); forward != nil && !delegated && bytes.Equal(forward.GetForwardSidecarId(), signed.GetSignerId()) {
					mayKind, of = caseForwardDelegationKind, signerId.String()
				}
			case bridge.SignedType_SIGNED_RECOVERY_BIND, bridge.SignedType_SIGNED_RECOVERY_REBIND:
				// a rebind's fields up to the key are a bind's, by number
				bind := &protocol.RecoveryBind{}
				if err := (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(signed.GetBody(), bind); err != nil {
					return nil, fmt.Errorf("entry %d's recovery binding: %w", each.N, err)
				}
				memberId, err := sidecar.IdFromBytes(bind.GetMemberId())
				if err != nil {
					return nil, fmt.Errorf("entry %d's member: %w", each.N, err)
				}
				recoveryKeySha256s[memberId] = bind.GetSigningKeySha256()
			}
			entries = append(entries, &sidecartest.CaseRecordEntry{
				Kind:    kind,
				Key:     "by " + signerName,
				MayKind: mayKind,
				Of:      of,
				Verify: func(ctx context.Context) error {
					digest, err := bridge.AuthChainDigest(entry.GetN(), entry.GetPrevChain(), entry.GetKind(), entry.GetTimeMs(), entry.GetBody())
					if err != nil {
						return err
					}
					if !bytes.Equal(each.chain, digest[:]) {
						return fmt.Errorf("entry %d is not on the chain the client verified", entry.GetN())
					}
					purpose, err := caseStatementPurpose(signed)
					if err != nil {
						return err
					}
					signedType := bridge.SignedType(signed.GetType())
					if recoveryKeySha256 != nil {
						return bridge.VerifyRecoverySigned(signed, purpose, signedType, recoveryKeySha256)
					}
					if delegated {
						// the statement carries the key, whose hash the Delegation's row holds
						row, keySha256 := state.Delegation(signed.GetSignerId()), bridge.SigningKeyHash(signed.GetPublicKey())
						if row == nil || !bytes.Equal(row.GetPubkeySha256(), keySha256[:]) {
							return fmt.Errorf("entry %d is signed by no Delegation the state holds", entry.GetN())
						}
						return bridge.VerifySigned(signed, purpose, signedType, bridge.SignedKeyAlgSigning, signed.GetPublicKey())
					}
					publicKey := state.IdentityKey(signerId)
					if len(publicKey) == 0 {
						return fmt.Errorf("entry %d is signed by %s, whom the state admits no key of", entry.GetN(), signerId)
					}
					return bridge.VerifySigned(signed, purpose, signedType, bridge.SignedKeyAlgSigning, publicKey)
				},
			})
		}
		return entries, nil
	})
	record.MayHold("repo_create(listeners)", "the first device that may write the network's config files its listeners repo "+
		"ten seconds after it first knows what it serves (DESIGN-COMPUTE 26.6), and a short case ends before")
	record.MayHold(caseMailboxAdminKind, "each consented device files its own RepoAdmin of its member's mailbox once it is seated in it, whichever "+
		"device turned mail on (DESIGN 15.7), and a short case ends before")
	record.MayHold(caseVaultAdminKind, "each consented device that signs for a person files its own RepoAdmin of its member's vault once it holds "+
		"the vault's key, whichever device made the vault (DESIGN 11.12), and a short case ends before")
	record.MayHold("repo_create(vault)", "the first of a member's devices to stand, an app or ur's daemon, makes the member's vault (DESIGN 11.12), "+
		"whichever that is, and a short case ends before")
	record.MayHold("repo_create(agents)", "a member's first device with a session of their own harness makes the member's agents repo for it, "+
		"whether or not the session registers an agent (DESIGN-COMPUTE 20.4), and a short session ends before")
	record.MayHold(caseForwardDelegationKind, "an app's device delegates forwarding to its own VPN component once that has given its keys "+
		"(DESIGN 18.6), and a short case ends before")
	record.MayHold(caseMoveUpEndKind, "a device whose storage moved to our servers says in the log that nothing comes from it any more once it has "+
		"deleted what it kept, ten minutes after the last repo at the earliest (DESIGN 11.12), and a short case ends before")
	return record
}

// Lets capture's scan pass each key a service keeps for itself, in the one Redis key its design gives it: a listener's
// lease key, which its listener is answered (D-SOCK-23), and the edges' daily keys (mx-1, tls-2).
func expectCaseServiceKeys(capture *sidecartest.PrivacyCapture) error {
	return errors.Join(
		capture.ExpectCredential("socket_ticket_lease_key", sidecartest.PrivacyClassHandler, WorldBlockSockets+" response body"),
		capture.ExpectCredential("socket_ticket_lease_key", sidecartest.PrivacyClassRedis, "redis {sg_"),
		capture.ExpectCredential("K_mxc_day", sidecartest.PrivacyClassRedis, "redis {vhk}mx:"),
		capture.ExpectCredential("tls_visitor_fleet_daily", sidecartest.PrivacyClassRedis, "redis {vhk}tls:"),
	)
}

// The signer a record entry names where a member's recovery key signed it (§7.9's Recovery).
const caseRecoverySigner = "a recovery code"

// The signer a record entry names where a pre-approved auth key's Delegation signed it (§7.9's scoped row).
const caseDelegationSigner = "a pre-approved key"

// The kind the close takes a device's own RepoAdmin of its member's mailbox by. Anyone else's, or of another repo, is
// stated as any statement is.
const caseMailboxAdminKind = "repo_admin(mailbox)"

// The kind the close takes a device's own RepoAdmin of its member's vault by, as the mailbox's.
const caseVaultAdminKind = "repo_admin(vault)"

// The kind the close takes a device's forwarding Delegation of itself by. One an admin signs for another's key, and one of
// a tag, stay statements like any other.
const caseForwardDelegationKind = "delegation(forwarding)"

// The kind the close takes the end of a device's designation for a move to our servers by, one for each such move. The
// designation itself is stated as any statement is, and so is an end that the case brings about.
const caseMoveUpEndKind = "indexer_set(moved up)"

// The purpose a statement of the authorization log is signed for, by its type (§6.11).
func caseStatementPurpose(signed *bridge.Signed) (string, error) {
	signedType := bridge.SignedType(signed.GetType())
	switch {
	case signedType == bridge.SignedType_SIGNED_AUDIT_OPT_IN || signedType == bridge.SignedType_SIGNED_AUDIT_OPT_OUT || signed.GetType()>>8 == 0x12:
		return bridge.SignedPurposeAuthority, nil
	case signed.GetType()>>8 == 0x11:
		return bridge.SignedPurposeAcl, nil
	case signed.GetType()>>8 == 0x19:
		return bridge.SignedPurposeBridge, nil
	}
	return "", fmt.Errorf("the authorization log takes no %s", signedType)
}

// The versions repo holds of each path, as "<path> v<n> by <signer>": what each write of the case landed as, counted
// from the path's first, whose own number is its push's base and one (§11.7). A push that landed twice is a version
// nobody wrote.
func caseFileVersions(ctx context.Context, repo *sidecar.EvsRepo, signerNames map[sidecar.Id]string, paths ...string) ([]string, error) {
	keys := []string{}
	for _, path := range paths {
		history, err := repo.History(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true})
		if err != nil {
			return nil, fmt.Errorf("the history of a path: %w", err)
		}
		if !history.Whole {
			return nil, errors.New("the history of a path is not whole")
		}
		for index, version := range history.Versions {
			signerName := signerNames[version.SignerSidecarId]
			if signerName == "" {
				signerName = version.SignerSidecarId.String()
			}
			// newest first
			keys = append(keys, caseFileVersion(path, uint64(len(history.Versions)-index), signerName))
		}
	}
	return keys, nil
}

// The refs `git ls-remote --refs` lists, each as "<ref> at <commit>".
func caseGitRefs(listRemote *exec.Cmd) ([]string, error) {
	out, err := listRemote.Output()
	if err != nil {
		return nil, err
	}
	refs := []string{}
	for _, line := range strings.Split(string(out), "\n") {
		if commit, ref, ok := strings.Cut(line, "\t"); ok {
			refs = append(refs, ref+" at "+commit)
		}
	}
	return refs, nil
}

func caseFileVersion(path string, version uint64, signerName string) string {
	return fmt.Sprintf("%s v%d by %s", path, version, signerName)
}

// One network of a case as the case's steps left it: what expect holds the world to.
type caseNetwork struct {
	network *sidecart3.T3Network
	// which of the network's stores this is, where its devices keep more than one, each with a log of its own; empty for
	// the only one
	store string
	// of a device still admitted at the close
	client *sidecar.ConfigClient
	// every device the network admitted, a revoked one too
	deviceNames map[sidecar.Id]string
	// a device this network never admitted, whose writes came in with a repo of another network's store: an export's, by
	// the lost device that made it
	signerNames map[sidecar.Id]string
	files       []*caseRepoFile
	// the least each meter drew beyond the files' bytes on evs, by its name: mail on mx, a mailbox's entries on evs,
	// which on Community count for nothing
	draws map[string]int64
	// a Community network: its files and its log are on a device of its own
	community bool
	// a relay may carry what its devices say to each other's sockets: on Community a device alone on its island that
	// another island's reached, and on hosted any device a stream reached. What several hosted devices say of their log's
	// heads needs no word of the case (case_close_witness_test.go)
	reached bool
	// why nothing but a relay draws on its balance, in place of draws and files: a case on a Net, about its log alone, whose
	// devices may ask each other for its head
	idle string
	// its devices went out through volunteers' exits, or into another network by its share, whose contracts draw on its
	// balance as they settle and stand on no meter: each network's are one line, "exits <network>"
	carried bool
	// why nothing counted its evs bytes where they passed: an evs that is a process of its own. Its draws are still held
	// to its files and its balances
	uncounted string
	// every signed statement of its log, as "<type> by <device>", in the log's order, a repo of a kind of its own as
	// "repo_create(vault) by <device>". A directory's, "repo_create(directory) by <device>", states the team record's that
	// the same device files right after it (owner decision 303), so a case names that one nowhere
	statements []string
	// of the signed statements too, those that a device files as soon as it can, beside what the case does meanwhile: each
	// stands somewhere in the log, and statements keeps the others' order
	anywhere []string
	// why its log holds nothing but its genesis, in place of statements: another person's network, which a refused step
	// must leave as it was
	unwritten string
	// why nothing of it is left to read: the case saw its hosted log and files deleted, so the close holds it to draws alone
	gone string
	// its store ended on a device of its own, whose files the close looks through once that device has stopped
	home bool
}

// One path a case wrote, by a device that still reads it at the close, with every version the case made, oldest first.
type caseRepoFile struct {
	repo     *sidecar.EvsRepo
	path     string
	versions []*caseFileWrite
}

// One version a device wrote of a file.
type caseFileWrite struct {
	deviceName string
	byteCount  int
}

// Holds the stores to nothing of a Community network: no object, log, repo or key of it, of its sidecars or of repoIds.
func (self *caseClose) keepsItsOwnStore(network *sidecart3.T3Network, sidecarIds []sidecar.Id, repoIds ...sidecar.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.communities = append(self.communities, &sidecartest.SchemaGuardCommunityNetwork{
		NetworkId: sidecar.Id(network.NetworkId), SidecarIds: sidecarIds, RepoIds: repoIds, MemberIds: []sidecar.Id{network.MemberId()},
	})
	self.settings.Close.NoObjectsReason = "a Community network keeps its files, its log and its keys on a device of its own"
}

// Holds the close to what the case did on each of its networks: each device admitted once, each write one version, the
// bytes drawn at least those written, or on Community none, and the log's statements. A case with more to say adds its
// own beside these.
func (self *caseClose) expect(networks ...*caseNetwork) {
	effects := self.Effects()
	t3Networks := []*sidecart3.T3Network{}
	for _, each := range networks {
		t3Networks = append(t3Networks, each.network)
	}
	ledger := self.transferLedger(t3Networks...)
	for _, each := range networks {
		if each.home {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.storeCameHome = true
			}()
		}
		// what the ledger names: a network pays once, however many stores its devices keep
		account := each.network.Name
		name := account
		if each.store != "" {
			name += " " + each.store
		}
		if each.gone != "" {
			for meter, least := range each.draws {
				ledger.DrawsAtLeast(meter+" "+account, account, least)
			}
			// its devices compared their heads while it was hosted
			self.witnesses(ledger, each.network, true, each.revocationCount())
			continue
		}
		admissions, versions := "admission to "+name, "file version in "+name
		for _, deviceName := range each.deviceNames {
			effects.Did(admissions, deviceName)
			self.Screens().Admitted(deviceName)
		}
		effects.Read(admissions, func(ctx context.Context) ([]string, error) {
			if err := each.client.CatchUp(ctx); err != nil {
				return nil, err
			}
			keys := []string{}
			for _, id := range each.client.State().SidecarIds() {
				keys = append(keys, cmp.Or(each.deviceNames[id], id.String()))
			}
			return keys, nil
		})
		// one path may stand in two repos, so where the case wrote several each file says which, in the order it names them
		repoIds := []sidecar.Id{}
		for _, file := range each.files {
			if !slices.Contains(repoIds, file.repo.RepoId()) {
				repoIds = append(repoIds, file.repo.RepoId())
			}
		}
		repoPrefix := func(file *caseRepoFile) string {
			if len(repoIds) == 1 {
				return ""
			}
			return fmt.Sprintf("repo %d's ", slices.Index(repoIds, file.repo.RepoId())+1)
		}
		written := int64(0)
		for _, file := range each.files {
			for index, write := range file.versions {
				effects.Did(versions, repoPrefix(file)+caseFileVersion(file.path, uint64(index+1), write.deviceName))
				written += int64(write.byteCount)
			}
		}
		if 0 < len(each.files) {
			effects.Read(versions, func(ctx context.Context) ([]string, error) {
				keys := []string{}
				names := maps.Clone(each.deviceNames)
				maps.Copy(names, each.signerNames)
				for _, file := range each.files {
					fileKeys, err := caseFileVersions(ctx, file.repo, names, file.path)
					if err != nil {
						return nil, err
					}
					for _, key := range fileKeys {
						keys = append(keys, repoPrefix(file)+key)
					}
				}
				return keys, nil
			})
		}
		self.witnesses(ledger, each.network, !each.community && !each.reached && 1 < len(each.deviceNames), each.revocationCount())
		if each.community {
			self.keepsItsOwnStore(each.network, slices.Collect(maps.Keys(each.deviceNames)), repoIds...)
			stores := slices.DeleteFunc(slices.Clone(networks), func(other *caseNetwork) bool { return other.network != each.network })
			if stores[0] == each {
				if least := each.draws[sidecar.QuotaMeterEvs]; 0 < least {
					// it came home from the hosted store, and drew for what it wrote there
					ledger.DrawsAtLeast(sidecar.QuotaMeterEvs+" "+account, account, least)
				} else {
					ledger.MovesNothing(sidecar.QuotaMeterEvs+" "+account, account)
				}
				// a device alone on its island has nobody to reach, so a relay carries nothing for it
				if slices.ContainsFunc(stores, func(store *caseNetwork) bool { return 1 < len(store.deviceNames) || store.reached }) {
					ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+account, account, self.settings.RelayMostByteCount)
				}
			}
			// its mail still passes the mail edges and its sites' visitors the TLS edge, which meter every network
			for _, meter := range []string{sidecar.QuotaMeterMx, sidecar.QuotaMeterSmtp, sidecar.QuotaMeterTls} {
				if least := each.draws[meter]; 0 < least {
					ledger.DrawsAtLeast(meter+" "+account, account, least)
				}
			}
		} else {
			draws := map[string]int64{}
			maps.Copy(draws, each.draws)
			if 0 < len(each.files) {
				draws[sidecar.QuotaMeterEvs] += written
			}
			for meter, least := range draws {
				ledger.DrawsAtLeast(meter+" "+account, account, least)
			}
			if each.idle != "" {
				for _, meter := range []string{sidecar.QuotaMeterEvs, sidecar.QuotaMeterMx, sidecar.QuotaMeterSmtp, sidecar.QuotaMeterTls} {
					ledger.MovesNothing(meter+" "+account, account)
				}
				ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+account, account, self.settings.RelayMostByteCount)
			}
			if each.reached {
				ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+account, account, self.settings.RelayMostByteCount)
			}
			if each.uncounted != "" {
				self.LeaveSourceOut(sidecartest.CaseCheckMoney, "what crossed evs for "+account, each.uncounted)
				func() {
					self.stateLock.Lock()
					defer self.stateLock.Unlock()
					self.uncountedNetworks = append(self.uncountedNetworks, each.network)
				}()
			}
			if each.carried {
				func() {
					self.stateLock.Lock()
					defer self.stateLock.Unlock()
					self.carriedNetworks = append(self.carriedNetworks, each.network)
				}()
				// a case may end before any of its contracts settles
				ledger.DrawsAtMost("exits "+account, account, self.settings.CarriedMostByteCount)
			}
		}
		record := self.authorityRecord(name, each.client, each.deviceNames)
		if each.unwritten != "" {
			record.HoldsNothing(each.unwritten)
		}
		for _, statement := range each.statements {
			kind, signer, _ := strings.Cut(statement, " ")
			record.Holds(kind, signer)
			if kind == "repo_create(directory)" {
				// the device that files a team's directory files its team record right after it (§7.5; owner decision 303)
				record.Holds("repo_create(team_record)", signer)
			}
		}
		for _, statement := range each.anywhere {
			kind, signer, _ := strings.Cut(statement, " ")
			record.HoldsAnywhere(kind, signer)
		}
	}
}

// Every sidecar the network has enrolled, once for each time its client was bound.
func caseEnrolledSidecars(ctx context.Context, networkId server.Id) (keys []string, returnErr error) {
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `
				SELECT sidecar_id FROM sidecar_identity_binding JOIN sidecar_identity USING (sidecar_id) WHERE network_id = $1
			`, networkId)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var sidecarId server.Id
					server.Raise(result.Scan(&sidecarId))
					keys = append(keys, sidecarId.String())
				}
			})
		})
	}, func(err error) {
		returnErr = err
	})
	return keys, returnErr
}

// Stands for a case's test, so the close's findings are read in place of failing this one.
type caseCloseRecorder struct {
	stateLock sync.Mutex
	cleanups  []func()
	errors    []string
}

func (self *caseCloseRecorder) Helper() {}

// Runs with the close's own cleanups and not with the test's.
func (self *caseCloseRecorder) Cleanup(cleanup func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.cleanups = append(self.cleanups, cleanup)
}

// Whether anything was found so far.
func (self *caseCloseRecorder) Failed() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return 0 < len(self.errors)
}

func (self *caseCloseRecorder) Skipped() bool { return false }

func (self *caseCloseRecorder) Logf(format string, args ...any) {}

// Keeps what a check found, for the close to report.
func (self *caseCloseRecorder) Errorf(format string, args ...any) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.errors = append(self.errors, fmt.Sprintf(format, args...))
}

// Ends the test it stands for, newest cleanup first, and returns what it was failed with.
func (self *caseCloseRecorder) end() []string {
	for {
		cleanup := func() func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if len(self.cleanups) == 0 {
				return nil
			}
			last := self.cleanups[len(self.cleanups)-1]
			self.cleanups = self.cleanups[:len(self.cleanups)-1]
			return last
		}()
		if cleanup == nil {
			break
		}
		cleanup()
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.errors)
}

// One fault of each of 10.3's kinds is planted where it would really stand, and the close names each, by its check, and
// nothing else. START-1 and STORE-1 show it silent on a world with none.
func TestE2eCaseCloseFindsEachPlantedFault(t *testing.T) {
	recorder := &caseCloseRecorder{}
	settings := defaultCaseCloseSettings("HARNESS-4")
	settings.Close.SettleTimeout = 5 * time.Second
	// every finding prints, so that none of the planted hides behind another
	settings.Close.FindingLimit = 1000
	closing := newCaseCloseFor(t, recorder, "HARNESS-4", settings)
	plantedLeaseKey := "{sg_" + server.NewId().String() + "_0123456789abcdef}ix"
	release := make(chan struct{})
	var listener net.Listener
	leftPath := ""
	child := exec.Command("/bin/sleep", "600")
	alarms := prometheus.NewCounter(prometheus.CounterOpts{Name: "case_planted_alarm_total", Help: "The close's own test."})
	if err := prometheus.Register(alarms); err != nil {
		t.Fatal(err)
	}
	defer prometheus.Unregister(alarms)
	keysSay := []string{}
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := NewWorld(t, func() *WorldSettings {
			settings := DefaultWorldSettings()
			settings.NetworkCount = 0
			closing.join(settings)
			return settings
		}())
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		var laptop *sidecar.SidecarSettings
		network, err := world.AddNetwork(ctx, "dana", 1, func(_ string, settings *sidecar.SidecarSettings) { laptop = settings })
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatal(err)
		}
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		evs, err := network.Owner().EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		repo := evs.Repo(repoId)
		capture := world.T3().Net().Capture()
		body := capture.CanaryText("note")
		if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: "note.txt", Content: strings.NewReader(body), Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		names := map[sidecar.Id]string{network.Owner().Sidecar().Identity().SidecarId: "laptop"}
		closing.Effects().Did("file version", caseFileVersion("note.txt", 1, "laptop"))
		closing.Effects().Read("file version", func(ctx context.Context) ([]string, error) {
			return caseFileVersions(ctx, repo, names, "note.txt")
		})
		ledger := closing.transferLedger(network.T3Network)
		ledger.DrawsAtLeast(sidecar.QuotaMeterEvs+" "+network.Name, network.Name, int64(len(body)))
		record := closing.authorityRecord("the network", network.Owner().Follower().Client(), names)
		record.Holds("repo_create", "by laptop")
		record.Holds("repo_admin", "by laptop")
		closing.Screens().Reads("laptop", "note", func(ctx context.Context) (string, error) {
			var content strings.Builder
			_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: "note.txt", Fresh: true}, &content)
			return content.String(), err
		})
		closing.Screens().Says("laptop", "note", body)

		// 1, privacy: the note in a frame its sender did not seal, which the exchange got from a client that never signed in
		sendUnsealed := func(text string) {
			t.Helper()
			exchangeConn, _, err := websocket.DefaultDialer.DialContext(ctx, world.T3().Exchange().PlatformUrl(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer exchangeConn.Close()
			unsealed, err := proto.Marshal(&connectprotocol.TransferFrame{
				TransferPath: &connectprotocol.TransferPath{DestinationId: connect.NewId().Bytes()},
				Pack:         &connectprotocol.Pack{Frames: []*connectprotocol.Frame{{MessageType: connectprotocol.MessageType_IpIpPacketToProvider, MessageBytes: []byte(text)}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := exchangeConn.WriteMessage(websocket.BinaryMessage, unsealed); err != nil {
				t.Fatal(err)
			}
			if err := exchangeConn.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			// until the exchange, which has read it by then, turns the client away
			if _, _, err := exchangeConn.ReadMessage(); err == nil {
				t.Fatal("the exchange answered a client that never signed in")
			}
		}
		sendUnsealed(body)
		// and in hexadecimal, in a store. 2, metadata: under a key family nobody has listed.
		server.Redis(ctx, func(client server.RedisClient) {
			server.Raise(client.Set(ctx, "case_planted:note", hex.EncodeToString([]byte(body)), time.Hour).Err())
		})
		// and in a push, whose topic class is the note
		if result := newCaseWakeVendor(world, pushservice.WakePlatformApns).Send(ctx, "case-planted-token",
			&pushservice.WakePayload{TopicClass: body, Version: 1}); result == nil {
			t.Fatal("the vendor took no push")
		}
		// and in what a native daemon logged to a file of the close's own
		daemonLogPath, readDaemonLog, err := closing.hearDaemon("")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(daemonLogPath, []byte("I opened "+body+"\nE case planted daemon error\nW Unexpected error: case planted daemon panic\nW case planted watchdog\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		readDaemonLog()
		// and auth keys in the answers api keeps, where only one that admits nobody may stand
		keysSay = plantCaseAuthKeys(ctx, t, capture, network.NetworkId)
		// 3, once: an effect of the case that no store holds
		closing.Effects().Did("file version", caseFileVersion("note.txt", 2, "laptop"))
		// 4, money: two accounts of one cause, and a byte of usage that no balance paid and that never crossed evs, which
		// the write's own is added to as evs stops
		ledger.MovesNothing(sidecar.QuotaMeterEvs+" "+network.Name, network.Name)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_service_usage (network_id, usage_day, meter, quantity) VALUES ($1, (now() AT TIME ZONE 'UTC')::date, $2, 1)
				ON CONFLICT (network_id, usage_day, meter) DO UPDATE SET quantity = network_service_usage.quantity + 1
			`, network.NetworkId, sidecar.QuotaMeterEvs))
		})
		// and a compute account whose lots and charges come to another balance, and one that has lost its balance's row
		unbooked, err := world.T3().AddNetwork(ctx, "unbooked")
		if err != nil {
			t.Fatal(err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO compute_lot (lot_id, network_id, kind, market, market_ref, amount_nano_usd, remaining_nano_usd, create_time)
				VALUES ($1, $2, $3, $4, 'case-planted', 1000, 700, now())
			`, server.NewId(), network.NetworkId, int16(computemodel.ComputeLotKindPurchase), int16(computemodel.ComputeMarketStripe)))
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO compute_charge_total (network_id, kind, provider, input_tokens, output_tokens, cached_tokens, seconds, egress_bytes,
					searches, amount_nano_usd, refunded_nano_usd, count, cache_write_tokens)
				VALUES ($1, $2, 1, 0, 0, 0, 0, 0, 0, 300, 0, 1, 0)
			`, network.NetworkId, int16(computemodel.ComputeChargeKindInference)))
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO compute_account (network_id, settled_nano_usd, state, negative_floor_nano_usd, version, update_time)
				VALUES ($1, 701, $2, 0, 1, now())
				ON CONFLICT (network_id) DO UPDATE SET settled_nano_usd = 701
			`, network.NetworkId, int16(computemodel.ComputeAccountStateActive)))
			// and a lot of a network deleted long ago, which is no fault
			for _, lotNetworkId := range []server.Id{unbooked.NetworkId, server.NewId()} {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO compute_lot (lot_id, network_id, kind, market, market_ref, amount_nano_usd, remaining_nano_usd, create_time)
					VALUES ($1, $2, $3, $4, $5, 500, 500, now())
				`, server.NewId(), lotNetworkId, int16(computemodel.ComputeLotKindPurchase), int16(computemodel.ComputeMarketStripe), "case-unbooked-"+lotNetworkId.String()))
			}
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM compute_account WHERE network_id = $1`, unbooked.NetworkId))
		})
		compute := closing.computeLedger(network.T3Network)
		compute.Moves("credits "+network.Name, network.Name, 1000)
		compute.Moves("inference "+network.Name, network.Name, -300)
		// 5, record: a statement the case made that the log does not hold
		record.Holds("sidecar_revoke", "by laptop")
		// 6, screen: words no device showed
		closing.Screens().Says("laptop", "note", "a line the note does not hold")
		// 7, surprises: a service's error line and a device's, beside the daemon's above, and an alarm that a metric counts
		alarms.Inc()
		glog.Errorf("case planted service error\n")
		// and a panic that a service recovered from, which server logs as information
		server.HandleError(func() {
			panic(errors.New("case planted panic"))
		})
		laptop.Log.Errorf("case planted device error")
		// 8, leftovers: a process, a goroutine, a listener, a file, and a lease its holder never gave back beside one that
		// ended
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		server.Redis(ctx, func(client server.RedisClient) {
			server.Raise(client.ZAdd(ctx, plantedLeaseKey,
				redis.Z{Score: float64(server.NowUtc().Add(time.Hour).UnixMilli()), Member: "held-listener"},
				redis.Z{Score: float64(server.NowUtc().Add(-time.Hour).UnixMilli()), Member: "ended-listener"}).Err())
			server.Raise(client.Expire(ctx, plantedLeaseKey, time.Hour).Err())
		})
		go func() {
			<-release
		}()
		if listener, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
		left, err := os.CreateTemp("", "case-planted-*.key")
		if err != nil {
			t.Fatal(err)
		}
		leftPath = left.Name()
		if err := left.Close(); err != nil {
			t.Fatal(err)
		}
		// 9, bounds: a bound this world cannot keep. 10, replay: a run whose record has no seed.
		closing.settings.Close.Bound = time.Second
		closing.Replay("seed", "")
		lateNote := capture.CanaryText("late note")
		closing.Screens().Showed("laptop", "late note", lateNote)
		closing.finish(ctx, t)
		// 1 again: what the exchange got after the world was scanned
		sendUnsealed(lateNote)
		// and in the store a device of a Community network held, which is read once the device has stopped
		held, err := os.MkdirTemp("", "case-held-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(held)
		store := filepath.Join(held, "ur", "store", network.NetworkId.String())
		if err := os.MkdirAll(store, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(store, "log"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		closing.readHeldStores("the nas", held)
	})
	findings := recorder.end()
	close(release)
	if err := child.Process.Kill(); err != nil {
		t.Error(err)
	}
	child.Wait()
	if err := listener.Close(); err != nil {
		t.Error(err)
	}
	if err := os.Remove(leftPath); err != nil {
		t.Error(err)
	}
	planted := []struct {
		check sidecartest.CaseCheck
		says  string
	}{
		{check: sidecartest.CaseCheckPrivacy, says: "note in CC3/redis"},
		{check: sidecartest.CaseCheckPrivacy, says: "note in CC2/frame"},
		{check: sidecartest.CaseCheckPrivacy, says: "a plaintext pack holding a IpIpPacketToProvider frame"},
		{check: sidecartest.CaseCheckPrivacy, says: "note in CC5/store the nas's store log"},
		{check: sidecartest.CaseCheckPrivacy, says: "pushes: a wake to apns: its topic class"},
		{check: sidecartest.CaseCheckPrivacy, says: "note in CC4/wake wake apns 0 body"},
		{check: sidecartest.CaseCheckPrivacy, says: "note in CC4/log native daemon 1"},
		{check: sidecartest.CaseCheckPrivacy, says: "world as it closed: canary text late note in CC2/frame"},
		{check: sidecartest.CaseCheckPrivacy, says: "world as it closed: unsealed frame"},
		{check: sidecartest.CaseCheckMetadata, says: "case_planted"},
		{check: sidecartest.CaseCheckOnce, says: "note.txt v2 by laptop"},
		{check: sidecartest.CaseCheckMoney, says: "bytes on the transfer ledger, and its lines come to"},
		{check: sidecartest.CaseCheckMoney, says: "holds 701 nanodollars on the compute ledger, and its lines come to 700"},
		{check: sidecartest.CaseCheckMoney, says: "the case says two different things of evs "},
		{check: sidecartest.CaseCheckMoney, says: "were counted for it where they passed"},
		{check: sidecartest.CaseCheckRecord, says: "sidecar_revoke"},
		{check: sidecartest.CaseCheckScreen, says: "a line the note does not hold"},
		{check: sidecartest.CaseCheckSurprises, says: "case planted service error"},
		{check: sidecartest.CaseCheckSurprises, says: "case planted device error"},
		{check: sidecartest.CaseCheckSurprises, says: "case planted panic"},
		{check: sidecartest.CaseCheckSurprises, says: "case planted daemon error"},
		{check: sidecartest.CaseCheckSurprises, says: "case planted daemon panic"},
		{check: sidecartest.CaseCheckSurprises, says: "case planted watchdog"},
		{check: sidecartest.CaseCheckSurprises, says: "case_planted_alarm_total"},
		{check: sidecartest.CaseCheckSurprises, says: "holds 701 nanodollars, and its lots and charges come to 700"},
		{check: sidecartest.CaseCheckSurprises, says: "holds 0 nanodollars, and its lots and charges come to "},
		{check: sidecartest.CaseCheckLeftovers, says: "TestE2eCaseCloseFindsEachPlantedFault"},
		{check: sidecartest.CaseCheckLeftovers, says: listener.Addr().String()},
		{check: sidecartest.CaseCheckLeftovers, says: "/bin/sleep"},
		{check: sidecartest.CaseCheckLeftovers, says: "case-planted-"},
		{check: sidecartest.CaseCheckLeftovers, says: "1 left, lease: a socket listener's lease " + plantedLeaseKey + " of held-listener"},
		{check: sidecartest.CaseCheckBounds, says: "over its bound of 1s"},
		{check: sidecartest.CaseCheckReplay, says: "holds no seed"},
	}
	for _, says := range keysSay {
		planted = append(planted, struct {
			check sidecartest.CaseCheck
			says  string
		}{check: sidecartest.CaseCheckPrivacy, says: says})
	}
	for _, fault := range planted {
		if !slices.ContainsFunc(findings, func(finding string) bool {
			return strings.HasPrefix(finding, "HARNESS-4: "+string(fault.check)+": ") && strings.Contains(finding, fault.says)
		}) {
			t.Errorf("the close found nothing of the planted %s fault %q", fault.check, fault.says)
		}
	}
	for _, finding := range findings {
		if !slices.ContainsFunc(planted, func(fault struct {
			check sidecartest.CaseCheck
			says  string
		}) bool {
			return strings.HasPrefix(finding, "HARNESS-4: "+string(fault.check)+": ") && strings.Contains(finding, fault.says)
		}) {
			t.Errorf("the close found what nobody planted: %s", finding)
		}
	}
	if t.Failed() {
		t.Logf("every finding:\n%s", strings.Join(findings, "\n"))
	}
}
