package server

// §22.9's file-cluster suite's own rules (EVSB-M2-17), on the fake store file_cluster_transport_test.go keeps: FS-63's
// refusal, a cluster with two pools failing the suite with nothing written; a cluster with no hooks or host control
// not passing, its FS-114 and host cases not run; a cluster of one host refused before any request (QD-756); a
// lifecycle rule and an unstamped build each failing; and a report naming settle_passed_build only for a run where
// every case ran and passed; and a case's last watch failing a write or DELETE that its client gave up and that lands
// behind the case's last request; and a case that stopped hosts ending on a whole cluster. The cases themselves run
// on T3's real clusters in file_cluster_suite_t3_test.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest"
)

// The fake store's requests through a transport that answers a bucket's lifecycle as lifecycle says, as the fake
// store does not.
type fileClusterSuiteLifecycleTransport struct {
	base      http.RoundTripper
	lifecycle string
}

func (self *fileClusterSuiteLifecycleTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if _, ok := request.URL.Query()["lifecycle"]; ok {
		if self.lifecycle == "" {
			return fakeS3Error(request, http.StatusNotFound, "NoSuchLifecycleConfiguration"), nil
		}
		return fakeS3Response(request, http.StatusOK, http.Header{"Content-Type": {"application/xml"}}, []byte(self.lifecycle)), nil
	}
	return self.base.RoundTrip(request)
}

// The hosts of the fake target: T3's metadata shape, 4 hosts of 2 drives.
var fileClusterSuiteTestEndpoints = []string{"host-a.example:9000", "host-b.example:9000", "host-c.example:9000", "host-d.example:9000"}

// Admin info of one pool whose set every host of the fake target serves two drives of, each host on commitId, in
// madmin's JSON as MinIO fills it.
func fileClusterSuiteFakeAdminInfo(commitId string) []byte {
	servers := []map[string]any{}
	for _, endpoint := range fileClusterSuiteTestEndpoints {
		servers = append(servers, map[string]any{
			"state":       "online",
			"endpoint":    endpoint,
			"commitID":    commitId,
			"poolNumber":  1,
			"poolNumbers": []int{1},
			"drives": []map[string]any{
				{"endpoint": "d1", "state": "ok", "pool_index": 0, "used_inodes": 10, "free_inodes": 90},
				{"endpoint": "d2", "state": "ok", "pool_index": 0, "used_inodes": 10, "free_inodes": 90},
			},
		})
	}
	body, err := json.Marshal(map[string]any{
		"mode":    "online",
		"backend": map[string]any{"backendType": "Erasure", "totalSets": []int{1}},
		"servers": servers,
		"pools":   map[string]any{"0": map[string]any{"0": map[string]any{"rawUsage": 100, "rawCapacity": 1000}}},
	})
	if err != nil {
		panic(fmt.Sprintf("the fake admin info: %v", err))
	}
	return body
}

// A fake store of one pool that 4 hosts serve, each on commitId.
func newFileClusterSuiteFakeStore(commitId string) *fakeS3 {
	store := newFakeS3(1, commitId)
	store.adminInfo = fileClusterSuiteFakeAdminInfo(commitId)
	return store
}

// A suite target on store: meta-1 at 4 hosts of 2 drives, with neither hooks nor host control.
func newFileClusterSuiteFakeTarget(store *fakeS3, lifecycle string) *FileClusterSuiteTarget {
	config := fileClusterTestConfigs(fileClusterSuiteTestEndpoints...)[0]
	settings := DefaultFileClusterSuiteSettings()
	settings.WaitLimit = 5 * time.Second
	target := &FileClusterSuiteTarget{
		Config:        config,
		DrivesPerHost: 2,
		Settings:      settings,
		newBaseTransport: func(tls bool) (http.RoundTripper, error) {
			return &fileClusterSuiteLifecycleTransport{base: store.transport("any"), lifecycle: lifecycle}, nil
		},
	}
	for _, endpoint := range fileClusterSuiteTestEndpoints {
		target.Hosts = append(target.Hosts, &FileClusterSuiteHost{Endpoint: endpoint})
	}
	return target
}

// A 40 hex digit commit as the fork's release stamps it.
const fileClusterSuiteTestCommit = "80a987bd32f8ea6f5206d19d6c3266ca5a751c08"

func fileClusterSuiteCaseOf(report *FileClusterSuiteReport, name string) *FileClusterSuiteCase {
	for _, c := range report.Cases {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// FS-63's suite refusal: a cluster with more than one pool fails the suite before any write, every later case not run.
func TestFileClusterSuiteRefusesTwoPoolsBeforeAnyWrite(t *testing.T) {
	store := newFakeS3(2, fileClusterSuiteTestCommit)
	report, err := RunFileClusterSuite(t.Context(), newFileClusterSuiteFakeTarget(store, ""))
	if err != nil {
		t.Fatal(err)
	}
	if c := fileClusterSuiteCaseOf(report, "one-pool"); c == nil || c.Outcome != FileClusterSuiteFail || !strings.Contains(c.Detail, "2 pools") {
		t.Fatalf("the pool case: %+v", c)
	}
	for _, c := range report.Cases {
		if c.Name != "one-pool" && c.Name != "one-build" && c.Outcome != FileClusterSuiteNotRun {
			t.Errorf("%s ran on a two-pool cluster: %+v", c.Name, c)
		}
	}
	for _, request := range store.takeRequests() {
		if request.method == http.MethodPut || request.method == http.MethodDelete || request.method == http.MethodPost {
			t.Errorf("a %s reached a two-pool cluster", request.method)
		}
	}
	if report.Passed() {
		t.Error("a two-pool cluster passed")
	}
	if build, ok := report.SettlePassedBuild(); ok {
		t.Errorf("a two-pool cluster's build %q recorded", build)
	}
}

// The one-pool twin, with no barrier hooks and no host control: the checks pass, the FS-114 and host cases do not
// run, and the suite does not pass, so a production cluster's run alone records no build.
func TestFileClusterSuiteWithoutHooksDoesNotPass(t *testing.T) {
	store := newFileClusterSuiteFakeStore(fileClusterSuiteTestCommit)
	report, err := RunFileClusterSuite(t.Context(), newFileClusterSuiteFakeTarget(store, ""))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one-pool", "one-build", "no-lifecycle-rule"} {
		if c := fileClusterSuiteCaseOf(report, name); c == nil || c.Outcome != FileClusterSuitePass {
			t.Errorf("%s: %+v", name, c)
		}
	}
	for _, spec := range fileClusterSuiteCases() {
		c := fileClusterSuiteCaseOf(report, spec.name)
		if c == nil || c.Outcome != FileClusterSuiteNotRun || c.Detail == "" {
			t.Errorf("%s with no hooks or control: %+v", spec.name, c)
		}
	}
	if report.Build != fileClusterSuiteTestCommit {
		t.Errorf("the build %q", report.Build)
	}
	if report.Passed() {
		t.Error("a run with cases not run passed")
	}
	if _, ok := report.SettlePassedBuild(); ok {
		t.Error("a run with cases not run named a build")
	}
	if text := report.String(); !strings.Contains(text, "not passed: record no settle_passed_build") {
		t.Errorf("the report:\n%s", text)
	}
}

// QD-756: a cluster of one host is no cluster the suite runs on. Its target is refused before any request reaches
// the store, from the hosts file and from a target built by hand, and the refusal names the rule.
func TestFileClusterSuiteRefusesAClusterOfOneHost(t *testing.T) {
	store := newFakeS3(1, fileClusterSuiteTestCommit)
	target := newFileClusterSuiteFakeTarget(store, "")
	target.Config = fileClusterTestConfigs("host-a.example:9000")[0]
	target.Hosts = target.Hosts[:1]
	target.DrivesPerHost = 8
	report, err := RunFileClusterSuite(t.Context(), target)
	if !errors.Is(err, ErrFileClusterConfig) || report != nil {
		t.Fatalf("a target of one host: %+v, %v", report, err)
	}
	for _, part := range []string{"one host", "4 hosts", "§19.6"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("the refusal does not say %q: %v", part, err)
		}
	}
	if requests := store.takeRequests(); len(requests) != 0 {
		t.Errorf("%d requests reached a cluster of one host", len(requests))
	}

	entry := &FileClusterSuiteHostsEntry{DrivesPerHost: 8, Hooks: []string{"127.0.0.1:52311"}, Containers: []string{"sidecar-test-fc-a"}}
	if _, err := NewFileClusterSuiteTarget(fileClusterTestConfigs("127.0.0.1:52301")[0], entry, nil); !errors.Is(err, ErrFileClusterConfig) || !strings.Contains(err.Error(), "one host") {
		t.Errorf("a hosts file entry for a cluster of one host: %v", err)
	}

	// two hosts are a cluster the suite starts on
	two := newFileClusterSuiteFakeTarget(store, "")
	two.Config = fileClusterTestConfigs(fileClusterSuiteTestEndpoints[:2]...)[0]
	two.Hosts = two.Hosts[:2]
	if _, err := RunFileClusterSuite(t.Context(), two); err != nil {
		t.Errorf("a target of two hosts: %v", err)
	}
}

// QD-254: a bucket with a lifecycle rule fails the suite.
func TestFileClusterSuiteFailsALifecycleRule(t *testing.T) {
	lifecycle := `<LifecycleConfiguration><Rule><ID>expire</ID><Status>Enabled</Status><Filter><Prefix></Prefix></Filter>` +
		`<Expiration><Days>1</Days></Expiration></Rule></LifecycleConfiguration>`
	report, err := RunFileClusterSuite(t.Context(), newFileClusterSuiteFakeTarget(newFileClusterSuiteFakeStore(fileClusterSuiteTestCommit), lifecycle))
	if err != nil {
		t.Fatal(err)
	}
	if c := fileClusterSuiteCaseOf(report, "no-lifecycle-rule"); c == nil || c.Outcome != FileClusterSuiteFail {
		t.Fatalf("a lifecycle rule: %+v", c)
	}
}

// settle_passed_build names a commit: a build admin info does not show as one, as an unstamped build's, fails.
func TestFileClusterSuiteNamesOnlyAStampedCommit(t *testing.T) {
	for _, build := range []string{"DEVELOPMENT.GOGET", "", "80A987BD32F8EA6F5206D19D6C3266CA5A751C08", "80a987bd"} {
		report, err := RunFileClusterSuite(t.Context(), newFileClusterSuiteFakeTarget(newFileClusterSuiteFakeStore(build), ""))
		if err != nil {
			t.Fatal(err)
		}
		if c := fileClusterSuiteCaseOf(report, "one-build"); c == nil || c.Outcome != FileClusterSuiteFail || report.Build != "" {
			t.Errorf("build %q: %+v, report build %q", build, c, report.Build)
		}
	}
}

// A report names its build only when every case ran and passed.
func TestFileClusterSuiteReportNamesItsBuildOnlyWhenWhole(t *testing.T) {
	passed := func() *FileClusterSuiteReport {
		return &FileClusterSuiteReport{
			ClusterId: "meta-1",
			Build:     fileClusterSuiteTestCommit,
			Cases:     []*FileClusterSuiteCase{{Name: "a", Outcome: FileClusterSuitePass}, {Name: "b", Outcome: FileClusterSuitePass}},
		}
	}
	if build, ok := passed().SettlePassedBuild(); !ok || build != fileClusterSuiteTestCommit {
		t.Errorf("a whole run: %q %v", build, ok)
	}
	if text := passed().String(); !strings.Contains(text, "passed: settle_passed_build: "+fileClusterSuiteTestCommit) {
		t.Errorf("a whole run's report:\n%s", text)
	}
	for _, outcome := range []FileClusterSuiteOutcome{FileClusterSuiteFail, FileClusterSuiteNotRun} {
		report := passed()
		report.Cases[1].Outcome = outcome
		if _, ok := report.SettlePassedBuild(); ok || report.Passed() {
			t.Errorf("a run with a case %s named its build", outcome)
		}
	}
	report := passed()
	report.Build = ""
	if _, ok := report.SettlePassedBuild(); ok {
		t.Error("a run with no one build named one")
	}
	if (&FileClusterSuiteReport{Build: fileClusterSuiteTestCommit}).Passed() {
		t.Error("a run of no cases passed")
	}
}

// A stopped host's ports stay its own until it starts again: nobody else can listen or connect from them, a dial is
// refused as by a lost host, and Docker finds them free. A port that another program takes in the moment between is
// tried again, and any other refusal of Docker's ends the start at once.
func TestFileClusterSuiteDockerHostKeepsItsPortsWhileItIsDown(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("the layouts run on Linux and macOS")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	directory := t.TempDir()
	calls := filepath.Join(directory, "calls")
	refusals := filepath.Join(directory, "refusals")
	docker := filepath.Join(directory, "docker")
	script := "#!/bin/sh\necho \"$*\" >> " + calls + "\nif [ \"$1\" = start ] && [ -s " + refusals + " ]; then head -n 1 " + refusals +
		"; sed 1d " + refusals + " > " + refusals + ".left; mv " + refusals + ".left " + refusals + "; exit 1; fi\n"
	if err := os.WriteFile(docker, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	host := NewFileClusterSuiteDockerHost("sidecar-test-fc-a", docker, address, "store.example:9000")
	host.RetryInterval = time.Millisecond
	// the container's own listener goes with it
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if err := host.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if other, err := net.Listen("tcp4", address); err == nil {
		other.Close()
		t.Errorf("another program took %s while its host was down", address)
	}
	dialer := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: listener.Addr().(*net.TCPAddr).Port}}
	target, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	if conn, err := dialer.DialContext(t.Context(), "tcp4", target.Addr().String()); err == nil {
		conn.Close()
		t.Errorf("a connection went out from %s while its host was down", address)
	}
	if conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp4", address); !errors.Is(err, syscall.ECONNREFUSED) {
		if err == nil {
			conn.Close()
		}
		t.Errorf("a dial of the host that is down: %v, want it refused", err)
	}
	taken := "Error response from daemon: ports are not available: listen tcp4 " + address + ": bind: address already in use\n"
	if err := os.WriteFile(refusals, []byte(taken+taken), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := host.Start(t.Context()); err != nil {
		t.Fatalf("a start that Docker refused twice for a taken port: %v", err)
	}
	again, err := net.Listen("tcp4", address)
	if err != nil {
		t.Fatalf("the started host finds its port taken: %v", err)
	}
	again.Close()
	if err := os.WriteFile(refusals, []byte("Error response from daemon: No such container: sidecar-test-fc-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := host.Start(t.Context()); err == nil || !strings.Contains(err.Error(), "No such container") {
		t.Errorf("a container that is gone: %v", err)
	}
	made, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if want := "kill sidecar-test-fc-a\n" + strings.Repeat("start sidecar-test-fc-a\n", 4); string(made) != want {
		t.Errorf("docker was asked:\n%swant:\n%s", made, want)
	}
}

// The hosts file names every host's hook and container or none, and its drive timeout reaches the settings.
func TestFileClusterSuiteHostsFile(t *testing.T) {
	text := []byte(`clusters:
  meta-1:
    drives_per_host: 2
    drive_timeout: 5s
    hooks: [127.0.0.1:52111, 127.0.0.1:52112]
    containers: [sidecar-test-fc-a, sidecar-test-fc-b]
  meta-2:
    drives_per_host: 2
    hooks: [127.0.0.1:52311, 127.0.0.1:52312]
`)
	hostsFile, err := ParseFileClusterSuiteHostsFile(text)
	if err != nil {
		t.Fatal(err)
	}
	config := fileClusterTestConfigs("127.0.0.1:52101", "127.0.0.1:52102")[0]
	target, err := NewFileClusterSuiteTarget(config, hostsFile.Clusters["meta-1"], nil)
	if err != nil {
		t.Fatal(err)
	}
	if target.Settings.DriveTimeout != 5*time.Second || len(target.Hosts) != 2 || target.Hosts[1].HookAddress != "127.0.0.1:52112" {
		t.Fatalf("the target: %+v %+v", target.Settings, target.Hosts)
	}
	if docker, ok := target.Hosts[0].Control.(*FileClusterSuiteDockerHost); !ok || docker.Container != "sidecar-test-fc-a" {
		t.Errorf("host 0's control: %+v", target.Hosts[0].Control)
	}
	three := fileClusterTestConfigs("127.0.0.1:52301", "127.0.0.1:52302", "127.0.0.1:52303")[0]
	if _, err := NewFileClusterSuiteTarget(three, hostsFile.Clusters["meta-2"], nil); !errors.Is(err, ErrFileClusterConfig) || !strings.Contains(err.Error(), "hooks and containers") {
		t.Errorf("two hooks for three hosts: %v", err)
	}
	if _, err := NewFileClusterSuiteTarget(three, nil, nil); !errors.Is(err, ErrFileClusterConfig) {
		t.Errorf("no entry: %v", err)
	}
	if _, err := ParseFileClusterSuiteHostsFile([]byte("clusters: [")); err == nil {
		t.Error("a hosts file that does not parse")
	}
	// the vault file's shape parses as LoadFileClusters reads it
	configs, err := ParseFileClusterConfigs([]byte(`clusters:
  meta-1: {kind: metadata, first: true, endpoints: [127.0.0.1:52101], access_key: a, secret_key: s, bucket: b, region: us-east-1}
`))
	if err != nil || len(configs) != 1 || !bytes.Equal([]byte(configs[0].Bucket), []byte("b")) {
		t.Errorf("the clusters file: %+v %v", configs, err)
	}
}

// The fake store's requests, with land run ahead of the HEAD of fileClusterSuiteLateKey numbered landHead: a request
// that its client had given up reaching the store then.
type fileClusterSuiteLateTransport struct {
	base      http.RoundTripper
	landHead  int64
	land      func()
	headCount atomic.Int64
}

func (self *fileClusterSuiteLateTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method == http.MethodHead && request.URL.Path == "/"+fileClusterSuiteLateKey && self.headCount.Add(1) == self.landHead {
		self.land()
	}
	return self.base.RoundTrip(request)
}

// A run on store of the parts a case's last watch uses, land reaching the store ahead of the HEAD numbered landHead.
func newFileClusterSuiteLateRun(t *testing.T, store *fakeS3, landHead int64, land func()) *fileClusterSuiteRun {
	t.Helper()
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	clusters, err := newFileClusters(t.Context(), fileClusterTestConfigs("host-a.example:9000"), fileClusterTestSettings(clock), func(tls bool) (http.RoundTripper, error) {
		return &fileClusterSuiteLateTransport{base: store.transport("any"), landHead: landHead, land: land}, nil
	}, func() *SidecarConfig { return &SidecarConfig{} })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(clusters.Close)
	awaitFirstCheck(t, clock)
	settings := DefaultFileClusterSuiteSettings()
	settings.PollInterval = time.Millisecond
	cluster := clusters.clusterIdClusters["meta-1"]
	return &fileClusterSuiteRun{settings: settings, clusters: clusters, cluster: cluster, hostClusters: []*FileCluster{cluster}}
}

const fileClusterSuiteLateKey = "meta-bucket/late/_"

// Sets the object the store holds at fileClusterSuiteLateKey, nil for none.
func (self *fakeS3) setLate(object *fakeS3Object) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if object == nil {
		delete(self.objects, fileClusterSuiteLateKey)
	} else {
		self.objects[fileClusterSuiteLateKey] = object
	}
}

// A write that lands behind the case's last DELETE, once every host has answered 404, fails the case.
func TestFileClusterSuiteFailsAWriteThatComesBackBehindItsDelete(t *testing.T) {
	store := newFakeS3(1, fileClusterSuiteTestCommit)
	run := newFileClusterSuiteLateRun(t, store, 3, func() { store.setLate(&fakeS3Object{body: []byte("late"), etag: "late"}) })
	err := run.expectStaysAbsent(t.Context(), "late/_")
	if err == nil || !strings.Contains(err.Error(), "came back behind its DELETE") {
		t.Fatalf("a write behind its DELETE: %v", err)
	}
}

// A DELETE that takes the object a case ends with fails the case.
func TestFileClusterSuiteFailsADeleteGivenUpThatTakesTheObject(t *testing.T) {
	store := newFakeS3(1, fileClusterSuiteTestCommit)
	store.setLate(&fakeS3Object{body: []byte("kept"), etag: "kept"})
	run := newFileClusterSuiteLateRun(t, store, 3, func() { store.setLate(nil) })
	err := run.expectStays(t.Context(), "late/_", []byte("kept"))
	if err == nil || !strings.Contains(err.Error(), "may not take") {
		t.Fatalf("a DELETE given up that took the object: %v", err)
	}
}

// A write that replaces the object a case ends with fails the case, though it holds the same bytes.
func TestFileClusterSuiteFailsAWriteGivenUpThatReplacesTheObject(t *testing.T) {
	store := newFakeS3(1, fileClusterSuiteTestCommit)
	store.setLate(&fakeS3Object{body: []byte("kept"), etag: "kept"})
	run := newFileClusterSuiteLateRun(t, store, 3, func() { store.setLate(&fakeS3Object{body: []byte("kept"), etag: "late"}) })
	err := run.expectStays(t.Context(), "late/_", []byte("kept"))
	if err == nil || !strings.Contains(err.Error(), "another object") {
		t.Fatalf("a write given up that replaced the object: %v", err)
	}
}

// The twin: nothing lands, and both watches end well once their time is over.
func TestFileClusterSuiteWatchEndsWhereNothingLands(t *testing.T) {
	store := newFakeS3(1, fileClusterSuiteTestCommit)
	run := newFileClusterSuiteLateRun(t, store, 0, nil)
	run.settings.GivenUpWatch = 20 * time.Millisecond
	if err := run.expectStaysAbsent(t.Context(), "late/_"); err != nil {
		t.Fatal(err)
	}
	store.setLate(&fakeS3Object{body: []byte("kept"), etag: "kept"})
	if err := run.expectStays(t.Context(), "late/_", []byte("kept")); err != nil {
		t.Fatal(err)
	}
}

// A host's process that a test stops and starts, and its control port: its cluster's other drives are out of its reach
// for the first shortLooks times the port is asked since the start.
type fileClusterSuiteRestartedHost struct {
	driveCount int
	shortLooks int64
	startCount atomic.Int64
	lookCount  atomic.Int64
	// the drives the port last said the host reaches
	online atomic.Int64
}

func (self *fileClusterSuiteRestartedHost) Stop(ctx context.Context) error {
	self.online.Store(0)
	return nil
}

func (self *fileClusterSuiteRestartedHost) Start(ctx context.Context) error {
	self.startCount.Add(1)
	self.lookCount.Store(0)
	return nil
}

func (self *fileClusterSuiteRestartedHost) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	online := self.driveCount
	if self.lookCount.Add(1) <= self.shortLooks {
		online = self.driveCount / 2
	}
	self.online.Store(int64(online))
	json.NewEncoder(w).Encode(map[string]any{"online": online})
}

// A case that stopped hosts hands the next one a whole cluster: its restart ends once each host reaches every drive of
// the cluster again, and not when all of them answer a LIST, which hosts still short of each other's drives do.
func TestFileClusterSuiteRestartWaitsUntilEveryHostReachesEveryDrive(t *testing.T) {
	store := newFakeS3(1, fileClusterSuiteTestCommit)
	run := newFileClusterSuiteLateRun(t, store, 0, nil)
	run.settings.WaitLimit = 30 * time.Second
	run.target = &FileClusterSuiteTarget{DrivesPerHost: 2}
	hosts := []*fileClusterSuiteRestartedHost{}
	for _, shortLooks := range []int64{0, 3} {
		host := &fileClusterSuiteRestartedHost{driveCount: 4, shortLooks: shortLooks}
		control := httptest.NewServer(host)
		t.Cleanup(control.Close)
		hosts = append(hosts, host)
		run.target.Hosts = append(run.target.Hosts, &FileClusterSuiteHost{Control: host})
		run.hooks = append(run.hooks, &fileClusterSuiteHook{address: control.Listener.Addr().String(), client: control.Client(), settings: run.settings})
	}
	restart, err := run.stopHosts(t.Context(), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := restart(); err != nil {
		t.Fatal(err)
	}
	for index, host := range hosts {
		if host.startCount.Load() != 1 || host.online.Load() != 4 {
			t.Errorf("host %d, started %d times, reaches %d of the cluster's 4 drives as the case ends", index, host.startCount.Load(), host.online.Load())
		}
	}
}
