//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-17 (QD-1526, QD-1627, QD-1723): what a maintainer of the evidence verifier checks before a release, on synthetic
// reports and the build's own metadata. An enclave's guest carries the certificate table its host gave beside a report
// the cloud's key signed, byte for byte, and none beside any other, and a device refuses such a report without it. The
// verifier ur.io's page links, run in Node, answers as the native one does and prints nothing. And the page's size
// limit comes from one whole measurement with its reason, plus 10%.
//
// No person, device or host takes part, so of 10.3's checks only the qualification line and a clean end apply. The
// machine's hardware, AMD's and Intel's certificates and the broker that never answers are stand-ins; the guest, the
// verifiers and the release's own size rule are the product's.

package sidecare2e

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/pagesize"
)

const (
	attach17Image = "computetest-1"
	// the configfs-tsm attributes and providers the kernel names
	attach17Inblob, attach17Outblob, attach17Auxblob = "inblob", "outblob", "auxblob"
	attach17Provider, attach17Generation             = "provider", "generation"
	attach17Sev, attach17Tdx                         = "sev_guest", "tdx_guest"
)

// See the file's comment.
func TestE2eUserAttach17(t *testing.T) {
	run := newUserVariantRun(t, "ATTACH-17", "default")
	page := os.Getenv("UR_ATTACH17_VERIFIER")
	if page == "" {
		t.Skip("not run: requires a program built for a page, sidecar/sidecartest/cmd/attestverify as js/wasm, in UR_ATTACH17_VERIFIER")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	// 1.
	bench := newAttach17Bench(t)
	bench.readsTables(ctx, t)
	bench.readsAnAttach(ctx, t)
	bench.readsDamaged(ctx, t)
	// 2.
	attach17Modules(t)
	if run.Chaos {
		// the page is closed before its verifier answers, and opened again
		stopped := bench.pageCommand(ctx, t, page, bench.collateral.all())
		if err := stopped.Start(); err != nil {
			t.Fatal(err)
		}
		if err := stopped.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		if err := stopped.Wait(); err == nil || stopped.ProcessState.Exited() {
			t.Fatalf("the page ended by itself before it was closed: %v", err)
		}
		run.AddFaults(1)
	}
	bench.readsInAPage(ctx, t, page)
	// 3.
	attach17Sizes(t)
	run.Complete()
}

// One report as a device reads it, and what the native verifier answered.
type attach17Case struct {
	Name     string                  `json:"name"`
	Evidence *sidecar.AttestEvidence `json:"evidence"`
	Scheme   sidecar.AttestScheme    `json:"scheme"`
	Expected *sidecar.AttestExpected `json:"expected"`
	verdict  *attach17Verdict
}

// What a verifier answered for one case.
type attach17Verdict struct {
	Name   string   `json:"name"`
	Passed bool     `json:"passed"`
	Checks []string `json:"checks"`
	Error  string   `json:"error"`
	Signer string   `json:"signer"`
}

// The maintainer's bench: the vendors' stand-in, the policy that pins one synthetic image on both CPUs, and the verifiers
// a desk builds over them.
type attach17Bench struct {
	tee        *computetest.FakeTeeEvidence
	policy     *sidecar.ComputePolicy
	provider   string
	payload    []byte
	collateral *attach17Collateral
	attest     *sidecar.AttestVerifier
	enclave    *sidecar.EnclaveVerifier
	cases      []*attach17Case
}

// Signs a policy that pins the image's two profiles, and builds the verifiers over a cache whose answers are kept.
func newAttach17Bench(t testing.TB) *attach17Bench {
	t.Helper()
	tee, err := computetest.NewFakeTeeEvidence(&computetest.FakeTeeEvidenceArgs{Seed: t.Name(), Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tee.Close)
	payload := (&computetest.FakeEnclaveImage{Version: attach17Image, Payload: []byte("ATTACH-17's agents' image")}).PayloadRootSha256()
	self := &attach17Bench{tee: tee, provider: string(computeservice.ComputeProviderIdReference), payload: payload[:]}

	signer, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: t.Name(), Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	policy := signer.NewPolicy(1)
	tee.ApplyPolicy(policy)
	profiles := []*sidecar.ComputePolicyProfile{
		tee.TdxProfile("attach17-tdx", tee.TdxImage(attach17Image), false), tee.SnpProfile("attach17-snp", tee.SnpImage(attach17Image)),
	}
	for _, profile := range profiles {
		profile.GuestVersion, profile.PayloadRootSha256 = attach17Image, hex.EncodeToString(self.payload)
	}
	policy.Providers = append(policy.Providers, &sidecar.ComputePolicyProvider{
		Id: self.provider, Cpus: []string{sidecar.ComputePolicyCpuTdx, sidecar.ComputePolicyCpuSnp},
		Schemes: []string{sidecar.ComputePolicySchemeEnclave, sidecar.ComputePolicySchemeEnclaveSession}, Label: sidecar.ComputeLabelAp,
		Roots: []*sidecar.ComputePolicyProviderRoot{}, Models: []*sidecar.ComputePolicyModel{}, Profiles: profiles,
	})
	signed, err := signer.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	self.policy = signed.Policy

	self.collateral = &attach17Collateral{next: tee.HttpClient().Transport, answers: map[string]*attach17Answer{}}
	client, err := sidecar.NewAttestCollateralClient(&sidecar.AttestCollateralClientArgs{
		CacheUrl: tee.CollateralUrl(), CacheHttpClient: &http.Client{Transport: self.collateral},
	})
	if err != nil {
		t.Fatal(err)
	}
	current := func() (*sidecar.ComputePolicy, error) { return self.policy, nil }
	if self.attest, err = sidecar.NewAttestVerifier(&sidecar.AttestVerifierArgs{Policy: current, Collateral: client}); err != nil {
		t.Fatal(err)
	}
	if self.enclave, err = sidecar.NewEnclaveVerifier(&sidecar.EnclaveVerifierArgs{Attest: self.attest, Policy: current}); err != nil {
		t.Fatal(err)
	}
	return self
}

// Reads one piece of evidence natively, keeps it for the page, and answers what the verifier said.
func (self *attach17Bench) read(ctx context.Context, one *attach17Case) *attach17Verdict {
	pass, err := self.attest.Verify(ctx, one.Evidence, one.Scheme, one.Expected)
	one.verdict = &attach17Verdict{Name: one.Name, Passed: err == nil && pass != nil, Checks: sidecar.AttestChecksOf(err)}
	if err != nil {
		one.verdict.Error = err.Error()
	}
	if one.verdict.Passed && pass.Snp != nil {
		one.verdict.Signer = pass.Snp.Signer
	}
	self.cases = append(self.cases, one)
	return one.verdict
}

// A machine whose hardware signs with signer, or an Intel one where it is empty.
func (self *attach17Bench) machine(signer string) *attach17Machine {
	return &attach17Machine{tee: self.tee, signer: signer, entries: map[string]map[string][]byte{}}
}

// Three machines boot the enclave's guest, each beside a host that hands it a certificate table. Only the one whose
// report the cloud's key signed passes it on, and its report is refused without it.
func (self *attach17Bench) readsTables(ctx context.Context, t testing.TB) {
	t.Helper()
	ownKey := self.machine(sidecar.AttestSnpSignerVcek)
	for _, c := range []struct {
		name    string
		machine *attach17Machine
		signer  string
		// whether the guest passes the host's table on
		carried bool
	}{
		{name: "vlek", machine: self.machine(sidecar.AttestSnpSignerVlek), signer: sidecar.AttestSnpSignerVlek, carried: true},
		{name: "vcek", machine: ownKey, signer: sidecar.AttestSnpSignerVcek},
		{name: "tdx", machine: self.machine("")},
	} {
		guest := self.boot(ctx, t, c.machine)
		nonce, answer := guest.answer(ctx, t, self.enclave)
		report, table := c.machine.newest()
		if len(table) == 0 {
			t.Fatalf("the %s machine's host handed no table", c.name)
		}
		if !bytes.Equal(answer.GetEvidence(), report) {
			t.Errorf("the %s machine's report changed on its way", c.name)
		}
		if carried := answer.GetCertificateTable(); c.carried && !bytes.Equal(carried, table) || !c.carried && len(carried) != 0 {
			t.Errorf("the %s machine's answer carries a table of %d bytes, and its host gave %d, carried %t", c.name, len(carried), len(table), c.carried)
		}
		one := guest.evidence(self.provider, c.name, nonce, answer)
		if verdict := self.read(ctx, one); !verdict.Passed || verdict.Signer != c.signer {
			t.Errorf("the %s machine's evidence: %+v", c.name, verdict)
		}
		verified, err := self.enclave.Verify(ctx, guest.verify(self.provider, nonce, answer))
		if err != nil {
			t.Fatalf("a desk reads the %s machine's evidence: %v", c.name, err)
		}
		if (verified.Pass.Snp != nil) != (c.signer != "") || (verified.Pass.Tdx != nil) != (c.signer == "") {
			t.Errorf("a desk read the %s machine as snp %t, tdx %t", c.name, verified.Pass.Snp != nil, verified.Pass.Tdx != nil)
		}
		if !c.carried {
			continue
		}

		// a host that keeps the table back, or hands the one that proves a chip's own key
		_, others := ownKey.report(t)
		for label, change := range map[string]func(){
			"vlek without its table":     func() { c.machine.host = func([]byte) []byte { return nil } },
			"vlek beside a vcek's table": func() { c.machine.host = func([]byte) []byte { return others } },
		} {
			change()
			nonce, answer := guest.answer(ctx, t, self.enclave)
			verdict := self.read(ctx, guest.evidence(self.provider, label, nonce, answer))
			if verdict.Passed || !slices.Equal(verdict.Checks, []string{sidecar.AttestTeeCheckFormat}) || !strings.Contains(verdict.Error, "certificate table") {
				t.Errorf("a report signed by the cloud's key, %s: %+v", label, verdict)
			}
			_, err := self.enclave.Verify(ctx, guest.verify(self.provider, nonce, answer))
			if sidecar.EnclaveVerifyCheckOf(err) != sidecar.EnclaveVerifyCheckAttest {
				t.Errorf("a desk read %s and answered %v", label, err)
			}
		}
	}
}

// A report bound to an SSH session, as an attach and a setup ask for, needs its table the same way.
func (self *attach17Bench) readsAnAttach(ctx context.Context, t testing.TB) {
	t.Helper()
	nonce, err := self.enclave.Nonce()
	if err != nil {
		t.Fatal(err)
	}
	exchange, bootstrap := bytes.Repeat([]byte{0x71}, 32), bytes.Repeat([]byte{0x17}, 32)
	bound, err := sidecar.AttestReportDataEnclaveSession(nonce, exchange)
	if err != nil {
		t.Fatal(err)
	}
	measurement := self.tee.SnpImage(attach17Image)
	report, err := self.tee.SnpReport(&computetest.FakeSnpReportArgs{Signer: sidecar.AttestSnpSignerVlek, Measurement: &measurement, ReportData: bound})
	if err != nil {
		t.Fatal(err)
	}
	for name, table := range map[string][]byte{"attach": report.CertificateTable, "attach without its table": nil} {
		verdict := self.read(ctx, &attach17Case{Name: name, Scheme: sidecar.AttestSchemeEnclaveSession,
			Evidence: &sidecar.AttestEvidence{Provider: self.provider, Cpu: sidecar.ComputePolicyCpuSnp, Quote: report.Report, CertificateTable: table, InstanceId: "attach17-1"},
			Expected: &sidecar.AttestExpected{Nonce: nonce, ExchangeHash: exchange, BootstrapSha256: bootstrap}})
		if table != nil && (!verdict.Passed || verdict.Signer != sidecar.AttestSnpSignerVlek) ||
			table == nil && (verdict.Passed || !slices.Equal(verdict.Checks, []string{sidecar.AttestTeeCheckFormat})) {
			t.Errorf("a server's report on %s: %+v", name, verdict)
		}
	}
}

// Reports nothing can be read from.
func (self *attach17Bench) readsDamaged(ctx context.Context, t testing.TB) {
	t.Helper()
	for _, whole := range slices.Clone(self.cases) {
		if !whole.verdict.Passed {
			continue
		}
		evidence := *whole.Evidence
		evidence.Quote = evidence.Quote[:len(evidence.Quote)/2]
		verdict := self.read(ctx, &attach17Case{Name: whole.Name + " cut short", Evidence: &evidence, Scheme: whole.Scheme, Expected: whole.Expected})
		if verdict.Passed || !slices.Equal(verdict.Checks, []string{sidecar.AttestTeeCheckFormat}) {
			t.Errorf("half of the %s machine's report: %+v", whole.Name, verdict)
		}
	}
}

// The verifier a page links reads every case as the native one did, prints nothing beside its answer, and passes none
// whose certificates it cannot have.
func (self *attach17Bench) readsInAPage(ctx context.Context, t testing.TB, page string) {
	t.Helper()
	for name, collateral := range map[string]map[string]*attach17Answer{"the vendors' certificates": self.collateral.all(), "no certificates": {}} {
		cmd := self.pageCommand(ctx, t, page, collateral)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("the page's verifier with %s: %v\n%s", name, err, stderr.Bytes())
		}
		// a logger writes as the libraries start, or as they verify
		if stderr.Len() != 0 {
			t.Errorf("the page's verifier with %s wrote beside its answer:\n%s", name, stderr.Bytes())
		}
		answer := &struct {
			Goos     string             `json:"goos"`
			Goarch   string             `json:"goarch"`
			Modules  []*attach17Module  `json:"modules"`
			Verdicts []*attach17Verdict `json:"verdicts"`
		}{}
		if !bytes.HasPrefix(stdout.Bytes(), []byte("{")) {
			t.Fatalf("the page's verifier with %s printed something before its answer:\n%s", name, stdout.Bytes())
		}
		decoder := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
		if err := decoder.Decode(answer); err != nil {
			t.Fatalf("the page's verifier with %s answered: %v\n%s", name, err, stdout.Bytes())
		}
		if _, err := decoder.Token(); err != io.EOF {
			t.Errorf("the page's verifier with %s printed something after its answer:\n%s", name, stdout.Bytes())
		}
		if answer.Goos != "js" || answer.Goarch != "wasm" || len(answer.Verdicts) != len(self.cases) {
			t.Fatalf("a %s/%s build read %d of %d cases", answer.Goos, answer.Goarch, len(answer.Verdicts), len(self.cases))
		}
		attach17Selected(t, "the page's build", answer.Modules, "./")
		for index, one := range self.cases {
			got, want := answer.Verdicts[index], one.verdict
			if len(collateral) == 0 {
				if got.Passed || len(got.Checks) == 0 {
					t.Errorf("with %s the page read %s and answered %+v", name, one.Name, got)
				}
				continue
			}
			if got.Name != want.Name || got.Passed != want.Passed || !slices.Equal(got.Checks, want.Checks) || got.Signer != want.Signer {
				t.Errorf("the page read %s as %+v, and the native verifier as %+v", one.Name, got, want)
			}
		}
	}
}

// Node running the page's verifier on the cases so far, with these answers of the vendors' cache.
func (self *attach17Bench) pageCommand(ctx context.Context, t testing.TB, page string, collateral map[string]*attach17Answer) *exec.Cmd {
	t.Helper()
	input, err := json.Marshal(map[string]any{"now_ms": time.Now().UnixMilli(), "policy": self.policy, "cache_url": self.tee.CollateralUrl(),
		"collateral": collateral, "cases": self.cases})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "input.json")
	if err := os.WriteFile(path, input, 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := exec.CommandContext(ctx, "go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatalf("find the toolchain's Node runtime: %v", err)
	}
	// V8's optimizer gives up on the largest function of a page's build under Node, and takes the process with it
	cmd := exec.CommandContext(ctx, "node", "--liftoff-only", filepath.Join(strings.TrimSpace(string(root)), "lib/wasm/wasm_exec_node.js"), page, path)
	// the runtime hands its program at most a few KiB of environment
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	return cmd
}

// One answer of the vendors' certificate cache.
type attach17Answer struct {
	Status int         `json:"status"`
	Header http.Header `json:"header"`
	Body   []byte      `json:"body"`
}

// The way to the vendors' cache, which keeps every answer by its url.
type attach17Collateral struct {
	next      http.RoundTripper
	stateLock sync.Mutex
	answers   map[string]*attach17Answer
}

// Passes the request on, and keeps the answer.
func (self *attach17Collateral) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := self.next.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.answers[request.URL.String()] = &attach17Answer{Status: response.StatusCode, Header: response.Header.Clone(), Body: body}
	response.Body = io.NopCloser(bytes.NewReader(body))
	return response, nil
}

// Every answer so far.
func (self *attach17Collateral) all() map[string]*attach17Answer {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	answers := map[string]*attach17Answer{}
	for url, answer := range self.answers {
		answers[url] = answer
	}
	return answers
}

// A machine's kernel, its hardware the vendors' stand-in: configfs-tsm's report entries, whose outblob is a report on
// what was written to inblob, and whose auxblob is the table the host gave.
type attach17Machine struct {
	tee *computetest.FakeTeeEvidence
	// the endorsement key that signs, empty for an Intel machine
	signer string
	// what the host makes of the table; nil hands it on
	host func(table []byte) []byte

	stateLock      sync.Mutex
	entries        map[string]map[string][]byte
	quoted, handed []byte
}

// A report over nothing, and the table that belongs to it.
func (self *attach17Machine) report(t testing.TB) ([]byte, []byte) {
	t.Helper()
	quote, table, err := self.quote([64]byte{})
	if err != nil {
		t.Fatal(err)
	}
	return quote, table
}

// The hardware's report on data, and the table beside it. An Intel machine has none of its own, and its host hands one
// all the same.
func (self *attach17Machine) quote(data [64]byte) ([]byte, []byte, error) {
	if self.signer == "" {
		quote, err := self.tee.TdxQuote(&computetest.FakeTdxQuoteArgs{Measurements: self.tee.TdxImage(attach17Image), ReportData: data})
		return quote, []byte("a table no TDX quote has"), err
	}
	measurement := self.tee.SnpImage(attach17Image)
	report, err := self.tee.SnpReport(&computetest.FakeSnpReportArgs{Signer: self.signer, Measurement: &measurement, ReportData: data})
	if err != nil {
		return nil, nil, err
	}
	return report.Report, report.CertificateTable, nil
}

// The last report asked for, and the table its host handed beside it.
func (self *attach17Machine) newest() ([]byte, []byte) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.quoted, self.handed
}

// See sidecar.EnclaveGuestConfigfs.
func (self *attach17Machine) Mkdir(name string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.entries[name] = map[string][]byte{}
	return nil
}

// See sidecar.EnclaveGuestConfigfs.
func (self *attach17Machine) WriteAttribute(name string, attribute string, data []byte) error {
	if attribute != attach17Inblob || len(data) != 64 {
		return os.ErrInvalid
	}
	quote, table, err := self.quote([64]byte(data))
	if err != nil {
		return err
	}
	if self.host != nil {
		table = self.host(table)
	}
	provider := attach17Sev
	if self.signer == "" {
		provider = attach17Tdx
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	entry := self.entries[name]
	entry[attach17Outblob], entry[attach17Provider], entry[attach17Generation] = quote, []byte(provider+"\n"), []byte("1\n")
	if table != nil {
		entry[attach17Auxblob] = table
	}
	self.quoted, self.handed = quote, table
	return nil
}

// See sidecar.EnclaveGuestConfigfs.
func (self *attach17Machine) ReadAttribute(name string, attribute string, maxByteCount int) ([]byte, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	data, ok := self.entries[name][attribute]
	if !ok {
		return nil, os.ErrNotExist
	}
	if maxByteCount < len(data) {
		return nil, os.ErrInvalid
	}
	return bytes.Clone(data), nil
}

// See sidecar.EnclaveGuestConfigfs.
func (self *attach17Machine) Remove(name string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.entries, name)
	return nil
}

// An enclave's guest that has its keys and waits for its broker.
type attach17Guest struct {
	guest     *sidecar.EnclaveGuest
	bootstrap []byte
	named     *protocol.EnclaveBootstrap
}

// The broker of a guest that is only asked for evidence: it takes the first post and answers none.
type attach17Broker struct {
	asked chan struct{}
	once  sync.Once
}

// See sidecar.EnclaveGuestBroker.
func (self *attach17Broker) Exchange(ctx context.Context, _ *protocol.EnclaveVmEvidencePost) (*protocol.EnclaveVmEvidencePoll, error) {
	self.once.Do(func() { close(self.asked) })
	<-ctx.Done()
	return nil, ctx.Err()
}

// Boots the enclave's guest on machine as far as its wait for the broker, by when it has its keys.
func (self *attach17Bench) boot(ctx context.Context, t testing.TB, machine *attach17Machine) *attach17Guest {
	t.Helper()
	settings := sidecar.DefaultEnclaveGuestSettings()
	bootstrap, err := sidecar.NewEnclaveBootstrap(&sidecar.EnclaveBootstrapArgs{EnclaveId: sidecar.NewEnclaveId(), Incarnation: 1, NetworkId: sidecar.NewId(),
		Role: protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, ImageVersion: attach17Image, PayloadRootSha256: self.payload,
		BrokerUrl: "https://compute.attach17.example", SidecarId: sidecar.NewId()}, settings.Formats)
	if err != nil {
		t.Fatal(err)
	}
	named, err := sidecar.ParseEnclaveBootstrap(bootstrap, settings.Formats)
	if err != nil {
		t.Fatal(err)
	}
	launch := t.TempDir()
	for name, content := range map[string][]byte{sidecar.EnclaveLaunchBootstrapFileName: bootstrap, sidecar.EnclaveLaunchVmTokenFileName: []byte("attach17-synthetic-token")} {
		if err := os.WriteFile(filepath.Join(launch, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	broker := &attach17Broker{asked: make(chan struct{})}
	guest, err := sidecar.NewEnclaveGuest(&sidecar.EnclaveGuestArgs{
		Settings: settings, Launch: &sidecar.EnclaveLaunchDirectory{Path: launch, Settings: settings},
		Quoter: &sidecar.EnclaveGuestConfigfsQuoter{Configfs: machine, Settings: settings},
		Broker: func(*sidecar.EnclaveGuestBrokerTarget, []byte) (sidecar.EnclaveGuestBroker, error) {
			return broker, nil
		},
		Firewall: sidecar.NewEnclaveHostFirewall(&sidecar.EnclaveHostFirewallArgs{System: &enclaveRoomFirewall{}}), TunInterface: enclaveWorldTun,
		Enroll: func(context.Context, *sidecar.SidecarEnrollCredential) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	booting, stop := context.WithCancel(ctx)
	ended := make(chan error, 1)
	go func() { ended <- guest.Boot(booting) }()
	t.Cleanup(func() {
		stop()
		<-ended
	})
	select {
	case <-broker.asked:
	case err := <-ended:
		ended <- err
		t.Fatalf("the guest ended before it had its keys: %v", err)
	}
	return &attach17Guest{guest: guest, bootstrap: bootstrap, named: named}
}

// The guest's answer to a nonce the desk draws.
func (self *attach17Guest) answer(ctx context.Context, t testing.TB, verifier *sidecar.EnclaveVerifier) ([]byte, *protocol.EnclaveEvidenceAnswer) {
	t.Helper()
	nonce, err := verifier.Nonce()
	if err != nil {
		t.Fatal(err)
	}
	answer, err := self.guest.Evidence(ctx, nonce)
	if err != nil {
		t.Fatalf("the enclave's evidence: %v", err)
	}
	return nonce, answer
}

// What a desk gives its enclave verifier for the answer.
func (self *attach17Guest) verify(provider string, nonce []byte, answer *protocol.EnclaveEvidenceAnswer) *sidecar.EnclaveVerifyArgs {
	return &sidecar.EnclaveVerifyArgs{Approved: &protocol.EnclaveFields{Provider: provider, EnclaveId: self.named.GetEnclaveId()}, Provider: provider,
		Bootstrap: self.bootstrap, Nonce: nonce, Answer: answer}
}

// The answer as the verifier below the desk's takes it, which is the one a page links.
func (self *attach17Guest) evidence(provider string, name string, nonce []byte, answer *protocol.EnclaveEvidenceAnswer) *attach17Case {
	digest, keys, cpu := sidecar.EnclaveBootstrapSha256(self.bootstrap), answer.GetKeys(), sidecar.ComputePolicyCpuSnp
	if name == "tdx" {
		cpu = sidecar.ComputePolicyCpuTdx
	}
	return &attach17Case{Name: name, Scheme: sidecar.AttestSchemeEnclave,
		Evidence: &sidecar.AttestEvidence{Provider: provider, Cpu: cpu, Quote: answer.GetEvidence(), CertificateTable: answer.GetCertificateTable(),
			InstanceId: sidecar.EnclaveIncarnationInstanceId(self.named)},
		Expected: &sidecar.AttestExpected{Nonce: nonce, BootstrapSha256: digest[:], EnclaveKeys: &sidecar.AttestEnclaveKeys{
			Provisioning: keys.GetProvisioningPublicKey(), SshHost: keys.GetSshHostPublicKey(), Identity: keys.GetIdentityPublicKey(),
			Client: keys.GetClientPublicKey(), Reader: keys.GetReaderPublicKey()}}}
}

// One module a build linked, and what stands in its place.
type attach17Module struct {
	Path           string `json:"path"`
	Version        string `json:"version"`
	Replace        string `json:"replace"`
	ReplaceVersion string `json:"replace_version"`
}

// The two verifier libraries and the silent logger they write to, each from Sidecar's own copies.
var attach17Libraries = map[string]string{
	"github.com/google/go-sev-guest": "third_party/go-sev-guest", "github.com/google/go-tdx-guest": "third_party/go-tdx-guest",
	"github.com/google/logger": "third_party/logger",
}

// Fails unless the build linked Sidecar's copies, sidecar being where its module names Sidecar's folder.
func attach17Selected(t testing.TB, build string, modules []*attach17Module, sidecarPath string) {
	t.Helper()
	found := map[string]*attach17Module{}
	for _, module := range modules {
		found[module.Path] = module
	}
	for path, folder := range attach17Libraries {
		// go names a folder's version (devel), or gives it none
		module := found[path]
		if module == nil || module.Replace != sidecarPath+folder || module.ReplaceVersion != "" && module.ReplaceVersion != "(devel)" {
			t.Errorf("%s links %s as %+v, not Sidecar's %s", build, path, module, folder)
		}
	}
}

// What the native builds linked, and that every module of the two checkouts that takes the libraries takes the logger.
func attach17Modules(t testing.TB) {
	t.Helper()
	modules := func(build *debug.BuildInfo) []*attach17Module {
		linked := []*attach17Module{}
		for _, module := range build.Deps {
			one := &attach17Module{Path: module.Path, Version: module.Version}
			if module.Replace != nil {
				one.Replace, one.ReplaceVersion = module.Replace.Path, module.Replace.Version
			}
			linked = append(linked, one)
		}
		return linked
	}
	own, ok := debug.ReadBuildInfo()
	if !ok {
		t.Fatal("this binary holds no build information")
	}
	attach17Selected(t, "the server's build", modules(own), "../sidecar/")
	command, err := buildinfo.ReadFile(os.Getenv("UR_START3_CLI"))
	if err != nil {
		t.Fatalf("read what ur was built of: %v", err)
	}
	attach17Selected(t, "ur", modules(command), "../")

	replaced := regexp.MustCompile(`(?m)^(?:replace)?\s*(github\.com/google/\S+) => (\S+)$`)
	source := userCache2Module(t)
	for path, prefix := range map[string]string{
		filepath.Join(source, "go.mod"): "./", filepath.Join(source, "cli/go.mod"): "../", filepath.Join(source, "smtpproof/go.mod"): "../",
		filepath.Join(source, "mlsinterop/go.mod"): "../", "../go.mod": "../sidecar/",
	} {
		text, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		named := map[string]string{}
		for _, line := range replaced.FindAllStringSubmatch(string(text), -1) {
			named[line[1]] = line[2]
		}
		for library, folder := range attach17Libraries {
			if named[library] != prefix+folder {
				t.Errorf("%s takes %s from %q, not %s", path, library, named[library], prefix+folder)
			}
		}
	}
}

// Holds synthetic records of the page's size to the rule that check holds the page to, and then the record it stands on.
func attach17Sizes(t testing.TB) {
	t.Helper()
	const stripped, gate = 1000003, 1100004 // 10% more is 1100003.3
	rule := &pagesize.Rule{MaxByteCount: gate, MarginPercent: 10, StartRunCount: 5}
	path := filepath.Join(userCache2Module(t), "check/testdata/page_leg_spike.json")
	recorded, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// what the rule finds in the recorded measurement once change made it another
	hold := func(change func(record map[string]any, full map[string]any)) (*pagesize.Record, []string) {
		t.Helper()
		record := map[string]any{}
		if err := json.Unmarshal(recorded, &record); err != nil {
			t.Fatal(err)
		}
		builds, _ := record["builds"].([]any)
		index := slices.IndexFunc(builds, func(build any) bool { return build.(map[string]any)["name"] == "full" })
		if index < 0 {
			t.Fatal("the recorded measurement has no full build")
		}
		full := builds[index].(map[string]any)
		record["reason"] = "a synthetic part was added"
		full["stripped_byte_count"], full["unstripped_byte_count"], record["gate_byte_count"] = stripped, stripped+1, gate
		change(record, full)
		text, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		made := filepath.Join(t.TempDir(), "record.json")
		if err := os.WriteFile(made, text, 0o600); err != nil {
			t.Fatal(err)
		}
		read, err := pagesize.ReadRecord(made)
		if err != nil {
			return nil, []string{err.Error()}
		}
		return read, read.BaselineFindings(rule)
	}
	if read, findings := hold(func(map[string]any, map[string]any) {}); read == nil || len(findings) != 0 || pagesize.GateByteCount(stripped, 10) != gate {
		t.Errorf("a whole synthetic measurement sets no gate: %q", findings)
	}
	for size, passes := range map[int64]bool{stripped: true, gate: true, gate + 1: false} {
		if findings := rule.SizeFindings(size); (len(findings) == 0) != passes {
			t.Errorf("a build of %d B under a gate of %d B: %q", size, gate, findings)
		}
	}
	for _, c := range []struct {
		name   string
		change func(record map[string]any, full map[string]any)
		want   string
	}{
		{name: "a gate under its margin", want: "rounded up, is 1100004 B", change: func(record map[string]any, _ map[string]any) { record["gate_byte_count"] = gate - 1 }},
		{name: "a gate over its margin", want: "rounded up, is 1100004 B", change: func(record map[string]any, _ map[string]any) { record["gate_byte_count"] = gate + 1 }},
		{name: "a wider margin", want: "margin is 12%", change: func(record map[string]any, _ map[string]any) { record["gate_margin_percent"] = 12 }},
		{name: "no reason", want: "gives no reason for its measurement", change: func(record map[string]any, _ map[string]any) { delete(record, "reason") }},
		{name: "a size in words", want: "cannot unmarshal string", change: func(_ map[string]any, full map[string]any) { full["stripped_byte_count"] = "about 110.9 MB" }},
		{name: "an estimated size", want: "is no measurement", change: func(record map[string]any, full map[string]any) {
			full["stripped_byte_count"], record["gate_byte_count"] = 110900000, 121990000
			delete(full, "unstripped_byte_count")
			delete(full, "start_milliseconds")
		}},
		{name: "no size", want: "no measured stripped size", change: func(_ map[string]any, full map[string]any) { delete(full, "stripped_byte_count") }},
	} {
		if _, findings := hold(c.change); len(findings) != 1 || !strings.Contains(findings[0], c.want) {
			t.Errorf("a record with %s, wanted %q alone: %q", c.name, c.want, findings)
		}
	}
	own, err := pagesize.ReadRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	if findings := own.BaselineFindings(rule); len(findings) != 0 {
		t.Errorf("the page's own record sets no gate: %q", findings)
	}
}
