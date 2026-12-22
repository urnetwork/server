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
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar/protocol/bridge"
)

type caseCloseSettings struct {
	Close   *sidecartest.CaseCloseSettings
	Privacy *sidecartest.CasePrivacySettings
	// The events a device raises when something is wrong, beside every kind that ends in alarm.
	AlarmEventKinds []sidecar.SidecarEventKind
	// The Redis families a device or a block holds something under for as long as it lives, each with what it is.
	LeasePrefixes map[string]string
}

// A P0 case's: five minutes, or ten with caseCloseP1Settings.
func defaultCaseCloseSettings() *caseCloseSettings {
	closeSettings := sidecartest.DefaultCaseCloseSettings()
	closeSettings.Leftovers.RootDirectories = []string{os.TempDir()}
	// a test container runs nothing else as this user, and a device test's daemon may have left its parent
	closeSettings.Leftovers.CountOrphans = os.Getenv("UR_S12_PUBLIC_SDK") == "1"
	return &caseCloseSettings{
		Close:   closeSettings,
		Privacy: sidecartest.DefaultCasePrivacySettings(),
		AlarmEventKinds: []sidecar.SidecarEventKind{
			sidecar.SidecarEventRefused, sidecar.SidecarEventIndexMismatch, sidecar.SidecarEventIndexMalformed,
			sidecar.SidecarEventCredentialStore, sidecar.SidecarEventRecoveryUnseen,
		},
		LeasePrefixes: map[string]string{},
	}
}

// One case's close, its world and what it hears of it.
type caseClose struct {
	*sidecartest.CaseClose
	settings *caseCloseSettings
	// the world's capture once there is one, the case's canaries and every key the test hook saw in it
	capture *sidecartest.PrivacyCapture
	logDir  string

	stateLock sync.Mutex
	world     *World
	// what every service wrote, from its files, once read
	serviceLog []byte
	// the lease keys that stood once every device and block had closed
	leaseKeys []string
	leasesErr error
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
// now is not the case's. settings nil takes a P0's.
func newCaseClose(t *testing.T, caseId string, settings *caseCloseSettings) *caseClose {
	t.Helper()
	return newCaseCloseFor(t, t, caseId, settings)
}

// As newCaseClose, judged by reporter: t for a case, a recorder for the close's own test.
func newCaseCloseFor(t testing.TB, reporter sidecartest.CaseReporter, caseId string, settings *caseCloseSettings) *caseClose {
	t.Helper()
	if settings == nil {
		settings = defaultCaseCloseSettings()
	}
	self := &caseClose{settings: settings}
	self.captureServiceLog(t, reporter)
	for _, root := range settings.Close.Leftovers.RootDirectories {
		if relative, err := filepath.Rel(root, self.logDir); err == nil {
			settings.Close.Leftovers.SharedPathReasons[relative] = "the close's own copy of the services' log, which it removes last"
		}
	}
	self.CaseClose = sidecartest.NewCaseClose(reporter, caseId, settings.Close)
	self.listenServices(t)
	self.recordRun()
	return self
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
	surprises.Collect(func(ctx context.Context) error {
		log, err := self.readServiceLog()
		if err != nil {
			return fmt.Errorf("the services' log: %w", err)
		}
		for _, line := range strings.Split(string(log), "\n") {
			if line != "" {
				surprises.LogLine("services", line)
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
	sidecarSettings.ErrorTee = func(name string, line string) { surprises.Error(name, line) }
	sidecarSettings.EventTee = func(name string, event sidecar.SidecarEvent) {
		surprises.Listen(name, true)
		if self.alarms(event.Kind) {
			surprises.Alarm(name, string(event.Kind), string(event.Reason))
		}
	}
	sidecarSettings.ApiTee = func(request *http.Request, body []byte, status int, answer []byte) {
		capture := self.currentCapture()
		if capture == nil {
			return
		}
		head := &bytes.Buffer{}
		fmt.Fprintf(head, "%s %s\n", request.Method, request.URL.RequestURI())
		request.Header.Write(head)
		capture.Add(sidecartest.PrivacyClassHandler, "api request head", head.Bytes())
		capture.Add(sidecartest.PrivacyClassHandler, "api request body", body)
		capture.Add(sidecartest.PrivacyClassHandler, "api response body", answer)
	}
}

func (self *caseClose) alarms(kind sidecar.SidecarEventKind) bool {
	return strings.HasSuffix(string(kind), "alarm") || slices.Contains(self.settings.AlarmEventKinds, kind)
}

func (self *caseClose) currentCapture() *sidecartest.PrivacyCapture {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.capture
}

// Keeps what a block's server is asked and answers (CC1). An upgraded connection carries frames the exchange and the
// sockets service seal, and is the head alone here.
func (self *caseClose) wrap(name string, handler http.Handler) http.Handler {
	capture := self.currentCapture()
	kept := capture.WrapHandler(name, handler)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "" {
			kept.ServeHTTP(w, r)
			return
		}
		head := &bytes.Buffer{}
		fmt.Fprintf(head, "%s %s\n", r.Method, r.URL.RequestURI())
		r.Header.Write(head)
		capture.Add(sidecartest.PrivacyClassHandler, name+" request head", head.Bytes())
		handler.ServeHTTP(w, r)
	})
}

// Takes the world's capture and stores as the close's sources, before its blocks start (NewWorld).
func (self *caseClose) watch(t testing.TB, world *World) {
	t.Helper()
	capture := world.T3().Net().Capture()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.world, self.capture = world, capture
	}()
	// a caller's bearer is in the traffic of the server that checks it, and a minted token in the answer that mints it
	kindPrefixes := []string{"a bearer sent to "}
	for _, key := range world.T3().Api().Settings().SecretAnswerKeys {
		kindPrefixes = append(kindPrefixes, key+" from ")
	}
	sourcePrefixes := []string{"api "}
	for _, name := range WorldBlockNames() {
		sourcePrefixes = append(sourcePrefixes, name+" request head")
	}
	for _, kindPrefix := range kindPrefixes {
		for _, sourcePrefix := range sourcePrefixes {
			if err := capture.ExpectCredential(kindPrefix, sidecartest.PrivacyClassHandler, sourcePrefix); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := sidecart3.CaptureStores(world.T3().Net(), nil); err != nil {
		t.Fatalf("the stores' capture: %v", err)
	}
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
	self.OnStall(func() string { return strings.Join(world.progressLines(nil), "\n") })
	// once every device and block has closed, and before the stores go
	world.T3().OnClose(func() {
		keys, err := sidecart3.RedisKeyNames(sidecartest.InspectContext(context.Background()), nil)
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.leasesErr = err
		self.leaseKeys = keys
	})
}

// Turns on every check the world itself feeds, but those the case has already left out: the privacy scan of its traffic,
// stores, logs and metrics, then of what its services logged as they stopped; the metadata guard over its stores; and
// the surprises, leftovers, bounds and replay of the process. What only the case knows, once, money, record and screen,
// it turns on or leaves out itself.
func (self *caseClose) turnOnWorld(t testing.TB) {
	t.Helper()
	world := func() *World {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.world
	}()
	if world == nil {
		t.Fatal("the close has no world: give it to NewWorld in WorldSettings.CaseClose")
	}
	if !self.LeftOut(sidecartest.CaseCheckPrivacy) {
		self.ScanPrivacy("world", self.currentCapture(), self.settings.Privacy)
		self.ScanPrivacyAfter("services' log", self.currentCapture(), func(ctx context.Context) ([]*sidecartest.PrivacyItem, error) {
			log, err := self.readServiceLog()
			if err != nil {
				return nil, err
			}
			return []*sidecartest.PrivacyItem{{Class: sidecartest.PrivacyClassLog, Name: "services", Body: log}}, nil
		})
	}
	if !self.LeftOut(sidecartest.CaseCheckMetadata) {
		self.GuardStores("world", func(ctx context.Context) (*sidecartest.SchemaGuardStores, []*sidecartest.SchemaGuardCommunityNetwork, error) {
			keys, err := sidecart3.RedisKeyNames(ctx, nil)
			if err != nil {
				return nil, nil, err
			}
			return &sidecartest.SchemaGuardStores{Blobs: world.T3().Net().Host().Blobs, RedisKeys: keys}, nil, nil
		})
	}
	self.Leftovers().Gone("lease", self.leasesLeft)
	for _, check := range []sidecartest.CaseCheck{
		sidecartest.CaseCheckSurprises, sidecartest.CaseCheckLeftovers, sidecartest.CaseCheckBounds, sidecartest.CaseCheckReplay,
	} {
		if !self.LeftOut(check) {
			self.TurnOn(check)
		}
	}
}

// Leaves out each of checks for one reason, which names what the case has none of or where it is read instead.
func (self *caseClose) leaveOut(reason string, checks ...sidecartest.CaseCheck) {
	for _, check := range checks {
		self.LeaveOut(check, reason)
	}
}

// The case's last step: turns on every check it has not left out, and reads its world. What it said of its effects,
// ledgers, records and screens is what the first four are judged by, and one it said nothing for is a finding.
func (self *caseClose) finish(ctx context.Context, t testing.TB) {
	t.Helper()
	for _, check := range []sidecartest.CaseCheck{
		sidecartest.CaseCheckOnce, sidecartest.CaseCheckMoney, sidecartest.CaseCheckRecord, sidecartest.CaseCheckScreen,
	} {
		if !self.LeftOut(check) {
			self.TurnOn(check)
		}
	}
	self.turnOnWorld(t)
	self.CheckWorld(ctx)
}

// The leases that stood once every device and block of the world had closed.
func (self *caseClose) leasesLeft(ctx context.Context) ([]string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.leasesErr != nil {
		return nil, self.leasesErr
	}
	left := []string{}
	for _, key := range self.leaseKeys {
		for prefix, what := range self.settings.LeasePrefixes {
			if strings.HasPrefix(key, prefix) {
				left = append(left, what+" "+key)
			}
		}
	}
	return left, nil
}

// The transfer ledger of networks as it stands at the close: each meter's applied usage is a line, by the cause "<meter>
// <network name>", and each network's balances are its account. The usage and the balances are two tables that one
// flush writes, read in one statement; what is still in the debit journal is in neither.
func (self *caseClose) transferLedger(networks ...*sidecart3.T3Network) *sidecartest.CaseLedger {
	return self.Ledgers().Add("transfer", "bytes", func(ctx context.Context) (*sidecartest.CaseLedgerState, error) {
		inspect := sidecartest.InspectContext(ctx)
		if err := worldFlushServiceDebits(inspect); err != nil {
			return nil, err
		}
		state := &sidecartest.CaseLedgerState{OpeningAmounts: map[string]int64{}, Amounts: map[string]int64{}}
		networkNames := map[server.Id]string{}
		for _, network := range networks {
			networkNames[network.NetworkId] = network.Name
			state.OpeningAmounts[network.Name], state.Amounts[network.Name] = 0, 0
		}
		var returnErr error
		server.HandleError(func() {
			server.Db(inspect, func(conn server.PgConn) {
				result, err := conn.Query(inspect, `
					SELECT network_id, 'opening' AS kind, '' AS meter, SUM(start_balance_byte_count)::bigint AS byte_count
						FROM transfer_balance GROUP BY network_id
					UNION ALL
					SELECT network_id, 'balance', '', SUM(balance_byte_count)::bigint
						FROM transfer_balance GROUP BY network_id
					UNION ALL
					SELECT network_id, 'usage', meter, SUM(quantity)::bigint
						FROM network_service_usage GROUP BY network_id, meter
				`)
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
	})
}

// The network's authorization log as client verified it, oldest first: every signed statement, by its type and its
// signer. What each entry proves is worked out again from its bytes: the chain from the entry before it to the one the
// client holds, and the signature under the key of a sidecar the verified state admits.
func (self *caseClose) authorityRecord(name string, client *sidecar.ConfigClient, signerNames map[sidecar.Id]string) *sidecartest.CaseRecord {
	return self.Records().Add(name, func(ctx context.Context) ([]*sidecartest.CaseRecordEntry, error) {
		if err := client.CatchUp(ctx); err != nil {
			return nil, err
		}
		state := client.State()
		tip := client.Pin().GetVersion()
		entries := []*sidecartest.CaseRecordEntry{}
		read := client.BridgeEntries(1, tip)
		if len(read) == 0 || read[0].N != 1 || uint64(len(read)) != tip {
			return nil, fmt.Errorf("the client keeps %d entries of a log of %d", len(read), tip)
		}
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
			signerId, err := sidecar.IdFromBytes(signed.GetSignerId())
			if err != nil {
				return nil, fmt.Errorf("entry %d's signer: %w", each.N, err)
			}
			signerName := signerNames[signerId]
			if signerName == "" {
				signerName = signerId.String()
			}
			entries = append(entries, &sidecartest.CaseRecordEntry{
				Kind: strings.ToLower(strings.TrimPrefix(bridge.SignedType(signed.GetType()).String(), "SIGNED_")),
				Key:  "by " + signerName,
				Verify: func(ctx context.Context) error {
					chain, held := client.ChainAt(entry.GetN())
					digest, err := bridge.AuthChainDigest(entry.GetN(), entry.GetPrevChain(), entry.GetKind(), entry.GetTimeMs(), entry.GetBody())
					if err != nil {
						return err
					}
					if !held || !bytes.Equal(chain, digest[:]) {
						return fmt.Errorf("entry %d is not on the chain the client verified", entry.GetN())
					}
					publicKey := state.IdentityKey(signerId)
					if len(publicKey) == 0 {
						return fmt.Errorf("entry %d is signed by %s, whom the state admits no key of", entry.GetN(), signerId)
					}
					return caseVerifyStatement(signed, publicKey)
				},
			})
		}
		return entries, nil
	})
}

// signed under publicKey, an identity key, by the purpose its type is signed for (§6.11).
func caseVerifyStatement(signed *bridge.Signed, publicKey []byte) error {
	signedType := bridge.SignedType(signed.GetType())
	purpose := ""
	switch {
	case signedType == bridge.SignedType_SIGNED_AUDIT_OPT_IN || signedType == bridge.SignedType_SIGNED_AUDIT_OPT_OUT || signed.GetType()>>8 == 0x12:
		purpose = bridge.SignedPurposeAuthority
	case signed.GetType()>>8 == 0x11:
		purpose = bridge.SignedPurposeAcl
	default:
		return fmt.Errorf("the authorization log takes no %s", signedType)
	}
	return bridge.VerifySigned(signed, purpose, signedType, bridge.SignedKeyAlgSigning, publicKey)
}

// The versions repo holds of each path, as "<path> v<version> by <signer>": what each write of the case landed as. A
// push that landed twice is a version nobody wrote.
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
		for _, version := range history.Versions {
			signerName := signerNames[version.SignerSidecarId]
			if signerName == "" {
				signerName = version.SignerSidecarId.String()
			}
			keys = append(keys, caseFileVersion(path, version.Version, signerName))
		}
	}
	return keys, nil
}

func caseFileVersion(path string, version uint64, signerName string) string {
	return fmt.Sprintf("%s v%d by %s", path, version, signerName)
}

// One network of a case as the case's steps left it: what expect holds the world to.
type caseNetwork struct {
	network *sidecart3.T3Network
	// of a device still admitted at the close
	client *sidecar.ConfigClient
	// every device the network admitted, a revoked one too
	deviceNames map[sidecar.Id]string
	files       []*caseRepoFile
	// each signed statement of its log, as "<type> by <device>", with how many it holds
	statementCounts map[string]int
}

// One path a case wrote, by a device that still reads it at the close, with every version the case made, oldest first.
type caseRepoFile struct {
	repo     *sidecar.EvsRepo
	path     string
	versions []*caseFileWrite
}

type caseFileWrite struct {
	deviceName string
	byteCount  int
}

// Holds the close to what the case did on each of its networks: each device admitted once, each write one version, the
// bytes drawn at least those written, and the log's statements. A case with more to say adds its own beside these.
func (self *caseClose) expect(networks ...*caseNetwork) {
	effects := self.Effects()
	t3Networks := []*sidecart3.T3Network{}
	for _, each := range networks {
		t3Networks = append(t3Networks, each.network)
	}
	ledger := self.transferLedger(t3Networks...)
	for _, each := range networks {
		name := each.network.Name
		admissions, versions := "admission to "+name, "file version in "+name
		for _, deviceName := range each.deviceNames {
			effects.Did(admissions, deviceName)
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
		written := int64(0)
		for _, file := range each.files {
			for index, write := range file.versions {
				effects.Did(versions, caseFileVersion(file.path, uint64(index+1), write.deviceName))
				written += int64(write.byteCount)
			}
		}
		if 0 < len(each.files) {
			effects.Read(versions, func(ctx context.Context) ([]string, error) {
				keys := []string{}
				for _, file := range each.files {
					fileKeys, err := caseFileVersions(ctx, file.repo, each.deviceNames, file.path)
					if err != nil {
						return nil, err
					}
					keys = append(keys, fileKeys...)
				}
				return keys, nil
			})
			ledger.DrawsAtLeast(sidecar.QuotaMeterEvs+" "+name, name, written)
		}
		record := self.authorityRecord(name, each.client, each.deviceNames)
		for statement, count := range each.statementCounts {
			kind, signer, _ := strings.Cut(statement, " ")
			for range count {
				record.Holds(kind, signer)
			}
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

func (self *caseCloseRecorder) Cleanup(cleanup func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.cleanups = append(self.cleanups, cleanup)
}

func (self *caseCloseRecorder) Failed() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return 0 < len(self.errors)
}

func (self *caseCloseRecorder) Skipped() bool { return false }

func (self *caseCloseRecorder) Logf(format string, args ...any) {}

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
	settings := defaultCaseCloseSettings()
	settings.Close.SettleTimeout = 5 * time.Second
	closing := newCaseCloseFor(t, recorder, "HARNESS-4", settings)
	release := make(chan struct{})
	var listener net.Listener
	leftPath := ""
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
		closing.transferLedger(network.T3Network).DrawsAtLeast(sidecar.QuotaMeterEvs+" "+network.Name, network.Name, int64(len(body)))
		record := closing.authorityRecord("the network", network.Owner().Follower().Client(), names)
		record.Holds("repo_create", "by laptop")
		record.Holds("repo_admin", "by laptop")
		closing.Screens().Reads("laptop", "note", func(ctx context.Context) (string, error) {
			var content strings.Builder
			_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: "note.txt", Fresh: true}, &content)
			return content.String(), err
		})
		closing.Screens().Says("laptop", "note", body)

		// 1, privacy: the note in hexadecimal, in a store. 2, metadata: under a key family nobody has listed.
		server.Redis(ctx, func(client server.RedisClient) {
			server.Raise(client.Set(ctx, "case_planted:note", hex.EncodeToString([]byte(body)), time.Hour).Err())
		})
		// 3, once: an effect of the case that no store holds
		closing.Effects().Did("file version", caseFileVersion("note.txt", 2, "laptop"))
		// 4, money: usage that no balance paid
		server.Tx(ctx, func(tx server.PgTx) {
			tag := server.RaisePgResult(tx.Exec(ctx, `UPDATE network_service_usage SET quantity = quantity + 1 WHERE network_id = $1 AND meter = $2`,
				network.NetworkId, sidecar.QuotaMeterEvs))
			if tag.RowsAffected() == 0 {
				t.Fatal("the network's write was not metered, so the planted usage reaches no line")
			}
		})
		// 5, record: a statement the case made that the log does not hold
		record.Holds("sidecar_revoke", "by laptop")
		// 6, screen: words no device showed
		closing.Screens().Says("laptop", "note", "a line the note does not hold")
		// 7, surprises: a service's error line and a device's
		glog.Errorf("case planted service error\n")
		laptop.Log.Errorf("case planted device error")
		// 8, leftovers: a goroutine, a listener and a file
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
		closing.finish(ctx, t)
	})
	findings := recorder.end()
	close(release)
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
		{sidecartest.CaseCheckPrivacy, "note"},
		{sidecartest.CaseCheckMetadata, "case_planted"},
		{sidecartest.CaseCheckOnce, "note.txt v2 by laptop"},
		{sidecartest.CaseCheckMoney, "dana"},
		{sidecartest.CaseCheckRecord, "sidecar_revoke"},
		{sidecartest.CaseCheckScreen, "a line the note does not hold"},
		{sidecartest.CaseCheckSurprises, "case planted service error"},
		{sidecartest.CaseCheckSurprises, "case planted device error"},
		{sidecartest.CaseCheckLeftovers, "TestE2eCaseCloseFindsEachPlantedFault"},
		{sidecartest.CaseCheckLeftovers, listener.Addr().String()},
		{sidecartest.CaseCheckLeftovers, "case-planted-"},
		{sidecartest.CaseCheckBounds, "over its bound of 1s"},
		{sidecartest.CaseCheckReplay, "holds no seed"},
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
