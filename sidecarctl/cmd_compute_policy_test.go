// `sidecarctl compute policy build|sitting|attach|verify|publish|status` with software keys in place of the release keys
// (ATTEST-M12-02): the commands pin test keys of both kinds in place of this build's, and the test signs each sitting's
// statement as factury/release does, so a policy is built, signed, verified and published round trip, a week's next
// built on it, and the staging policy signed under its own namespace; each refusal the commands name, and this build's
// own pins, which refuse whatever the test keys sign.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect/releasesig"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The test sitting: 2026-12-01 10:00 UTC.
var testComputePolicySitting = time.Date(2026, time.December, 1, 10, 0, 0, 0, time.UTC)

// A stream of bytes that repeats for its label: SHA-256 of it and a counter, block after block.
type testComputePolicyStream struct {
	label   string
	counter uint64
	buffer  []byte
}

// More of the stream.
func (self *testComputePolicyStream) Read(out []byte) (int, error) {
	for len(self.buffer) < len(out) {
		block := sha256.New()
		block.Write([]byte("urnetwork-server sidecarctl compute policy test " + self.label))
		binary.Write(block, binary.BigEndian, self.counter)
		self.counter += 1
		self.buffer = block.Sum(self.buffer)
	}
	count := copy(out, self.buffer)
	self.buffer = self.buffer[count:]
	return count, nil
}

// Release keys of both kinds from label, the same every run.
func testComputePolicyKeys(t *testing.T, label string) *sidecar.ComputePolicySigningKeys {
	t.Helper()
	keys, err := sidecar.NewComputePolicySigningKeys(sha256.Sum256([]byte("urnetwork-server sidecarctl compute policy test key " + label)))
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// A test's world: its directories, the test keys, a fake clock, and settings pinning the test release keys.
type testComputePolicyWorld struct {
	directory string
	// the serving tree, the staging serving tree, the release's copy's directory and the ticket host's store
	tree        string
	stagingTree string
	release     string
	store       string
	clock       *sidecartest.FakeClock
	settings    *computePolicyCommandSettings
	// the owner's and the build machine's keys the settings pin, and a pair they do not
	releaseKeys *sidecar.ComputePolicySigningKeys
	builderKeys *sidecar.ComputePolicySigningKeys
	otherKeys   *sidecar.ComputePolicySigningKeys
	// how many signatures were asked for
	signCount int
}

// A world at the test sitting, its tree, release directory and store made and empty.
func newTestComputePolicyWorld(t *testing.T) *testComputePolicyWorld {
	t.Helper()
	directory := t.TempDir()
	world := &testComputePolicyWorld{
		directory:   directory,
		tree:        filepath.Join(directory, "tree"),
		stagingTree: filepath.Join(directory, "staging-tree"),
		release:     filepath.Join(directory, "attest_policy_release"),
		store:       filepath.Join(directory, "store"),
		clock:       sidecartest.NewFakeClock(testComputePolicySitting),
		releaseKeys: testComputePolicyKeys(t, "release"),
		builderKeys: testComputePolicyKeys(t, "builder"),
		otherKeys:   testComputePolicyKeys(t, "other release"),
	}
	for _, path := range []string{world.tree, world.stagingTree, world.release, world.store} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	settings := defaultComputePolicyCommandSettings()
	releaseKeys := world.releaseKeys.Public()
	settings.releaseKeys = &releaseKeys
	world.builderKeys.MlDsa87Context = sidecar.ComputePolicyBuilderContext
	builderKeys := world.builderKeys.Public()
	settings.builderKeys = &builderKeys
	settings.clock = world.clock
	settings.productionDenyFile = filepath.Join(directory, "production-deny.txt")
	if err := os.WriteFile(settings.productionDenyFile, []byte("Fixture registry entry\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// the fixtures' synthetic display identities; this build's own list approves none (K-109)
	settings.productionApproved = []string{"teetest", "directtest"}
	settings.random = &testComputePolicyStream{label: "batch ids"}
	world.settings = settings
	return world
}

// Signs the statement of the sitting in directory with keys, as factury/release's compute-policy does.
func (self *testComputePolicyWorld) signStatement(t *testing.T, directory string, keys *sidecar.ComputePolicySigningKeys) {
	t.Helper()
	self.signCount += 1
	sigLines, err := keys.SignLines(testComputePolicyRead(t, filepath.Join(directory, "statement")))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "statement.sigs"), releasesig.RenderSigs(sigLines), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Signs the policy at path with the release keys and flags in a sitting of its own, and puts its .sig beside it; a
// refusal is the sitting's, whose output comes back with it.
func (self *testComputePolicyWorld) sign(t *testing.T, path string, flags ...string) (string, error) {
	t.Helper()
	directory := filepath.Join(t.TempDir(), "sitting")
	out, err := self.run("sitting", append([]string{directory, "--policy=" + path}, flags...)...)
	if err != nil {
		if testComputePolicyExists(directory) {
			t.Errorf("a refused sitting was written: %v", err)
		}
		return out, err
	}
	self.signStatement(t, directory, self.releaseKeys)
	out += self.must(t, "attach", directory)
	signatures, err := filepath.Glob(filepath.Join(directory, "*.json.sig"))
	if err != nil || len(signatures) != 1 {
		t.Fatalf("attach wrote %q, %v", signatures, err)
	}
	if err := os.WriteFile(path+".sig", testComputePolicyRead(t, signatures[0]), 0o644); err != nil {
		t.Fatal(err)
	}
	return out, nil
}

// Signs the policy at path, which must be signable.
func (self *testComputePolicyWorld) mustSign(t *testing.T, path string, flags ...string) string {
	t.Helper()
	out, err := self.sign(t, path, flags...)
	if err != nil {
		t.Fatalf("signing %s: %v\n%s", path, err, out)
	}
	return out
}

// Builds, signs and publishes the staging tree's next policy, with build's and publish's flags of the test, and answers
// what the commands printed.
func (self *testComputePolicyWorld) publishStaging(t *testing.T, buildFlags []string, publishFlags []string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "staging.json")
	out := self.must(t, "build", append([]string{path, "--staging"}, buildFlags...)...)
	out += self.mustSign(t, path, "--staging")
	return out + self.must(t, "publish", append([]string{path, "--staging", "--tree=" + self.stagingTree}, publishFlags...)...)
}

// Runs one of the policy's commands, by the words after compute policy, with the world's settings.
func (self *testComputePolicyWorld) run(words string, args ...string) (string, error) {
	out := &bytes.Buffer{}
	commands := map[string]func(args []string, settings *computePolicyCommandSettings, out io.Writer) error{
		"build":           runComputePolicyBuildWithSettings,
		"sitting":         runComputePolicySittingWithSettings,
		"attach":          runComputePolicyAttachWithSettings,
		"verify":          runComputePolicyVerifyWithSettings,
		"publish":         runComputePolicyPublishWithSettings,
		"status":          runComputePolicyStatusWithSettings,
		"tickets release": runComputePolicyTicketsReleaseWithSettings,
	}
	err := commands[words](args, self.settings, out)
	return out.String(), err
}

// Runs a command that must succeed.
func (self *testComputePolicyWorld) must(t *testing.T, words string, args ...string) string {
	t.Helper()
	out, err := self.run(words, args...)
	if err != nil {
		t.Fatalf("compute policy %s %q: %v\n%s", words, args, err, out)
	}
	return out
}

// byteCount bytes in lowercase hex that stand for a value somebody measured, the same for label every run: the pipeline
// refuses what is written down in tests, and anything that repeats (sidecar's attest_policy_build_values.go).
func testComputePolicyMeasured(label string, byteCount int) string {
	value := []byte{}
	for counter := byte(0); len(value) < byteCount; counter += 1 {
		block := sha256.Sum256(append([]byte("sidecarctl test value "+label), counter))
		value = append(value, block[:]...)
	}
	return hex.EncodeToString(value[:byteCount])
}

// What no check shows of the TEE provider's machines, as its disclosure has to say.
const testComputePolicyGpuSentence = "We can’t prove that the GPU is in the same machine as the processor we checked. For that we rely on teetest."

// The first policy's change set: a TEE provider with a model and a reproduced profile, a direct provider, two
// disclosures and the support line, every value synthetic, the TEE provider's disclosure saying the external audit is
// pending as a production release's must until it passes, and whose word puts the GPU into its machine.
const testComputePolicyFirstChanges = `{
  "roots": {"intel_sgx": ["%[2]s"], "amd_arks": [], "nvidia_device": [], "nvidia_nras": ["%[3]s"]},
  "tcb": {"tdx": {"statuses": ["UpToDate"], "advisories": [], "min_tcb_evaluation_data_number": 17},
    "snp": {"min_firmware": [], "policy_bits_set": 0, "policy_bits_clear": 0}, "max_ages": []},
  "providers": [{
    "id": "teetest", "cpus": ["tdx"], "schemes": ["chutes-e2e-v1"], "label": "AP", "roots": [],
    "models": [{"model": "test-model-27b", "provider_model_id": "chute-test-0001"}],
    "profiles": [{"id": "teetest-2026.12.1", "guest_version": "test-1", "cpu": "tdx",
      "mrtd": "%[1]s", "rtmr0": "%[1]s", "rtmr1": "%[1]s", "rtmr2": "%[1]s", "rtmr3": "%[1]s",
      "xfam": "", "measurement": "", "single_socket": false, "gpu_model": "b200", "gpu_count": 1, "payload_root_sha256": "",
      "expires_ms": 1830000000000, "replayed": [], "review": "reproduced", "review_list_sha256": ""}]
  }],
  "direct": {"providers": [{"slug": "directtest", "api_host": "api.directtest.example", "receiver_hotkey": "5Ctestreceiver", "netuid": 4201,
    "targets": [{"method": "POST", "path": "/v1/chat/completions"}],
    "models": [{"model": "test-model-35b", "provider_model_id": "test/test-model-35b", "aliases": [], "zero_retention": true, "upstreams": []}]}],
    "limited_use": ["teetest-test-model-27b"]},
  "support": {"host": "feedback.test.example", "subprocessors": [{"name": "Test triage", "purpose": "reads support's entries for triage", "retention": "30 days", "hosts": ["model.test.example"]}]},
  "disclosures": [
    {"change": "fact", "disclosure": {"id": "inference:teetest", "version": 1, "revision": 0, "grace_days": 14, "since_ms": 0,
      "locales": [{"locale": "en", "summary": "Synthetic test text one.", "exposed": ["Synthetic exposed one.", "` + testComputePolicyGpuSentence + `", "The external audit of the code on your device that checks the TEE is still pending."], "private": ["Synthetic private one."]}]}},
    {"change": "fact", "disclosure": {"id": "support:urnetwork", "version": 1, "revision": 0, "grace_days": 0, "since_ms": 0,
      "locales": [{"locale": "en", "summary": "Synthetic support text one.", "exposed": ["Test triage reads it and keeps it 30 days."], "private": ["Synthetic private one."]}]}}
  ]
}`

// The same over Intel's root at intelRoot.
func testComputePolicyFirstChangesOver(intelRoot string) string {
	return fmt.Sprintf(testComputePolicyFirstChanges, testComputePolicyMeasured("register", 48), intelRoot, testComputePolicyMeasured("nras certificate", 32))
}

// Writes a change set into the world's directory as name, and answers its path.
func (self *testComputePolicyWorld) writeChanges(t *testing.T, name string, changes string) string {
	t.Helper()
	path := filepath.Join(self.directory, name)
	if err := os.WriteFile(path, []byte(changes), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// The first policy's change set's file.
func (self *testComputePolicyWorld) firstChanges(t *testing.T) string {
	t.Helper()
	return self.writeChanges(t, "first-changes.json", testComputePolicyFirstChangesOver(testComputePolicyMeasured("intel root", 32)))
}

// A value left as zeros or as nothing is refused before anything is written, for staging as for production, each in
// words that name its line and what belongs there.
func TestComputePolicyBuildSaysWhichValuesAreMissing(t *testing.T) {
	world := newTestComputePolicyWorld(t)
	changes := testComputePolicyFirstChangesOver(strings.Repeat("00", 32))
	changes = strings.Replace(changes, `"min_tcb_evaluation_data_number": 17`, `"min_tcb_evaluation_data_number": 0`, 1)
	changes = strings.Replace(changes, `"direct": {`, `"search": {"host": "search.test.example"}, "direct": {`, 1)
	path := world.writeChanges(t, "missing-changes.json", changes)
	for _, staging := range []string{"--staging=false", "--staging"} {
		work := filepath.Join(world.directory, "missing.json")
		out, err := world.run("build", work, "--changes="+path, staging)
		if err == nil {
			t.Fatalf("%s: built:\n%s", staging, out)
		}
		for _, says := range []string{
			"roots.intel_sgx is all zeros: put in the SHA-256 of Intel's root certificate",
			"tcb.tdx.min_tcb_evaluation_data_number is 0 or missing",
			"search is no line a device can read, which needs asset, payer, signer_key and engines, each with its engine, host and ceiling_amount",
		} {
			if !strings.Contains(err.Error(), says) {
				t.Errorf("%s: %v doesn't say %q", staging, err, says)
			}
		}
		if testComputePolicyExists(work) {
			t.Errorf("%s: a refused policy was written", staging)
		}
	}
}

// Builds, signs and publishes the first policy into the tree, and answers its working file's path.
func (self *testComputePolicyWorld) publishFirst(t *testing.T) string {
	t.Helper()
	path := filepath.Join(self.directory, "work-1.json")
	self.must(t, "build", path, "--changes="+self.firstChanges(t))
	self.mustSign(t, path)
	self.must(t, "publish", path, "--tree="+self.tree, "--release="+self.release)
	return path
}

// The file at path.
func testComputePolicyRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Whether a file exists at path.
func testComputePolicyExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// A policy built, signed under ur-compute-policy by the test release keys, verified and
// published into the tree and the release's copy; the week after, the next built on the tree's copy with a listed
// profile and a revocation, signed and published above it, the release's copy moving with it; each verifying as a
// device of this build verifies it.
func TestComputePolicyCommandsRoundTrip(t *testing.T) {
	world := newTestComputePolicyWorld(t)
	first := filepath.Join(world.directory, "work-1.json")
	out := world.must(t, "build", first, "--changes="+world.firstChanges(t))
	if !strings.Contains(out, "built version 1 into "+first) || !strings.Contains(out, "provider teetest added whole") ||
		!strings.Contains(out, "support line replaced") {
		t.Errorf("build printed:\n%s", out)
	}
	if testComputePolicyExists(first + ".sig") {
		t.Fatal("build signed")
	}
	out = world.mustSign(t, first)
	if !strings.Contains(out, "signed version 1") || !strings.Contains(out, sidecar.ComputePolicyNamespace) || world.signCount != 1 {
		t.Errorf("sign printed:\n%s", out)
	}
	out = world.must(t, "verify", first)
	if !strings.Contains(out, "version 1 verifies") || !strings.Contains(out, "90.0 days from now") {
		t.Errorf("verify printed:\n%s", out)
	}
	world.must(t, "publish", first, "--tree="+world.tree, "--release="+world.release)
	document := testComputePolicyRead(t, first)
	if !bytes.Equal(testComputePolicyRead(t, filepath.Join(world.tree, "1.json")), document) ||
		!bytes.Equal(testComputePolicyRead(t, filepath.Join(world.tree, "1.json.sig")), testComputePolicyRead(t, first+".sig")) ||
		!bytes.Equal(testComputePolicyRead(t, filepath.Join(world.release, "compute-policy.json")), document) {
		t.Fatal("publish did not put the signed bytes into the tree and the release's copy")
	}

	world.clock.AdvanceTo(testComputePolicySitting.Add(7 * 24 * time.Hour))
	changes := world.writeChanges(t, "second-changes.json", fmt.Sprintf(`{
	  "profiles": [{"provider": "teetest", "profile": {"id": "teetest-2026.12.2", "guest_version": "test-2", "cpu": "tdx",
	    "mrtd": "%[1]s", "rtmr0": "%[1]s", "rtmr1": "%[1]s", "rtmr2": "%[1]s", "rtmr3": "%[1]s", "gpu_model": "b200", "gpu_count": 1, "expires_ms": 1830000000000,
	    "replayed": [], "review": "listed", "review_list_sha256": "%[2]s"}}],
	  "revoke": {"profiles": ["teetest-2026.12.1"], "chips": [], "gpu_serials": []}
	}`, testComputePolicyMeasured("next register", 48), testComputePolicyMeasured("review list", 32)))
	second := filepath.Join(world.directory, "work-2.json")
	out = world.must(t, "build", second, "--previous="+filepath.Join(world.tree, "1.json"), "--changes="+changes)
	if !strings.Contains(out, "built version 2") || !strings.Contains(out, "profile teetest-2026.12.2 added under teetest") ||
		!strings.Contains(out, "profile teetest-2026.12.1 revoked") {
		t.Errorf("the second build printed:\n%s", out)
	}
	world.mustSign(t, second)
	world.must(t, "publish", second, "--tree="+world.tree, "--release="+world.release)
	builder := newComputePolicyCommandBuilder(world.settings, false)
	policy, err := readComputePolicyVerified(builder, filepath.Join(world.tree, "2.json"), world.settings)
	if err != nil {
		t.Fatal(err)
	}
	if !policy.ProfileRevoked("teetest-2026.12.1") || policy.Provider("teetest").Profile("teetest-2026.12.2") == nil ||
		!policy.NotAfter().Equal(testComputePolicySitting.Add(97*24*time.Hour)) {
		t.Errorf("version 2: %s", policy.Document())
	}
	copied, err := readComputePolicyVerified(builder, filepath.Join(world.release, "compute-policy.json"), world.settings)
	if err != nil || copied.Version != 2 {
		t.Fatalf("the release's copy: %v, %v", copied, err)
	}
	if !testComputePolicyExists(filepath.Join(world.tree, "1.json")) {
		t.Error("publish removed the version before it from the tree")
	}
}

// attach writes nothing it did not verify as a device does: a statement signed by keys this build does not pin, by one
// key of the two, over other bytes, or for the other namespace, and a document changed after its sitting. The good
// signature then passes, and again over the same directory changes nothing.
func TestComputePolicyAttachChecksWhatCameBack(t *testing.T) {
	world := newTestComputePolicyWorld(t)
	path := filepath.Join(world.directory, "work-1.json")
	world.must(t, "build", path, "--changes="+world.firstChanges(t))
	directory := filepath.Join(world.directory, "sitting")
	out := world.must(t, "sitting", directory, "--policy="+path, "--tickets=1")
	statement := testComputePolicyRead(t, filepath.Join(directory, "statement"))
	if !strings.Contains(out, "policy version 1") || !strings.Contains(out, "35 tickets") || !strings.Contains(out, computePolicySha256(statement)) {
		t.Errorf("sitting printed:\n%s", out)
	}
	signature := filepath.Join(directory, "1.json.sig")
	refused := func(name string) {
		t.Helper()
		if _, err := world.run("attach", directory, "--store="+world.store); err == nil {
			t.Errorf("%s: no refusal", name)
		}
		if testComputePolicyExists(signature) || len(world.storeBatches(t)) != 0 {
			t.Fatalf("%s: a refused signature was written", name)
		}
	}
	refused("no signature yet")
	world.signStatement(t, directory, world.otherKeys)
	refused("keys this build does not pin")
	lines, err := world.releaseKeys.SignLines(statement)
	if err != nil {
		t.Fatal(err)
	}
	sigsPath := filepath.Join(directory, "statement.sigs")
	for i, line := range lines {
		if err := os.WriteFile(sigsPath, releasesig.RenderSigs([]releasesig.SigLine{line}), 0o644); err != nil {
			t.Fatal(err)
		}
		refused(fmt.Sprintf("signature %d alone", i))
	}
	otherLines, err := world.releaseKeys.SignLines(bytes.Replace(statement, []byte("ur-compute-policy\n"), []byte("ur-compute-policy-staging\n"), 1))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sigsPath, releasesig.RenderSigs(otherLines), 0o644); err != nil {
		t.Fatal(err)
	}
	refused("a signature over other bytes")

	world.signStatement(t, directory, world.releaseKeys)
	document := testComputePolicyRead(t, filepath.Join(directory, "1.json"))
	for _, name := range []string{"1.json", "tickets"} {
		changed := filepath.Join(directory, name)
		if name == "tickets" {
			tickets, err := filepath.Glob(filepath.Join(directory, "tickets", "*", "2026-12-02.ticket"))
			if err != nil || len(tickets) != 1 {
				t.Fatalf("%q, %v", tickets, err)
			}
			changed = tickets[0]
		}
		before := testComputePolicyRead(t, changed)
		if err := os.WriteFile(changed, append(bytes.Clone(before), ' '), 0o644); err != nil {
			t.Fatal(err)
		}
		refused(name + " changed after the sitting")
		if err := os.WriteFile(changed, before, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := world.run("attach", directory); err == nil || testComputePolicyExists(signature) {
		t.Errorf("a batch with no --store: %v", err)
	}
	out = world.must(t, "attach", directory, "--store="+world.store)
	if !strings.Contains(out, "signed version 1 by the release keys") || !strings.Contains(out, "35 tickets") || len(world.storeBatches(t)) != 1 {
		t.Errorf("attach printed:\n%s", out)
	}
	builder := newComputePolicyCommandBuilder(world.settings, false)
	if _, err := builder.Verify(document, testComputePolicyRead(t, signature)); err != nil {
		t.Error(err)
	}
	out = world.must(t, "attach", directory, "--store="+world.store)
	if !strings.Contains(out, "already holds this signature") || !strings.Contains(out, "already holds batch") {
		t.Errorf("attach again printed:\n%s", out)
	}
}

// A sitting names what it signs: neither a policy nor tickets, a batch's flags without a batch, tickets for another
// version than its policy's, and a directory that exists are refused, and nothing is written.
func TestComputePolicySittingRefusals(t *testing.T) {
	world := newTestComputePolicyWorld(t)
	path := filepath.Join(world.directory, "work-1.json")
	world.must(t, "build", path, "--changes="+world.firstChanges(t))
	directory := filepath.Join(world.directory, "sitting")
	usageErr := &sidecarctlUsageError{}
	for _, args := range [][]string{
		{directory},
		{directory, "--policy=" + path, "--revocation"},
		{directory, "--policy=" + path, "--tickets=2"},
		{directory, "--policy=" + path, "--expires=tomorrow", "--tickets=1"},
		{"--policy=" + path},
	} {
		if _, err := world.run("sitting", args...); !errors.As(err, &usageErr) || testComputePolicyExists(directory) {
			t.Errorf("%q: %v", args, err)
		}
	}
	world.must(t, "sitting", directory, "--policy="+path)
	if _, err := world.run("sitting", directory, "--policy="+path); err == nil {
		t.Error("a sitting over one that exists")
	}
	record := filepath.Join(directory, "sitting.json")
	if err := os.WriteFile(record, []byte(`{"staging":false,"policy_version":1,"batch":"","documents":[{"file":"../work-1.json","salt":""}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	world.signStatement(t, directory, world.releaseKeys)
	if _, err := world.run("attach", directory); err == nil || !strings.Contains(err.Error(), "outside its directory") {
		t.Errorf("a record that names a file outside: %v", err)
	}
}

// A policy signed under earlier operator settings still verifies as a device verifies it. A production
// sitting and publish check the current registry before anything is signed or either publication target touched.
func TestComputePolicyProductionDenyRegistry(t *testing.T) {
	const pathMarker = "registry-path-fixture"
	const entry = "Fixture registry entry"
	const deniedText = "Synthetic exposed one."
	directory := t.TempDir()
	writeRegistry := func(name string, text string) string {
		t.Helper()
		path := filepath.Join(directory, name+"-"+pathMarker)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	notAFile := filepath.Join(directory, "directory-"+pathMarker)
	if err := os.Mkdir(notAFile, 0o700); err != nil {
		t.Fatal(err)
	}
	safeRegistry := writeRegistry("safe", entry+"\r\nAnother fixture\r\n")
	defaults := defaultComputePolicyCommandSettings()
	safeLink := filepath.Join(directory, "link-"+pathMarker)
	if err := os.Symlink(filepath.Base(safeRegistry), safeLink); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name            string
		path            string
		loadError       string
		commandError    string
		wantIdentifiers string
	}{
		{name: "unset", loadError: "set " + computePolicyProductionDenyFileEnv},
		{name: "relative", path: pathMarker, loadError: "absolute path"},
		{name: "missing", path: filepath.Join(directory, "missing-"+pathMarker), loadError: "readable regular file"},
		{name: "directory", path: notAFile, loadError: "readable regular file"},
		{name: "empty", path: writeRegistry("empty", ""), loadError: "nonempty identifier"},
		{name: "blank line", path: writeRegistry("blank", entry+"\n\n"), loadError: "nonempty identifier"},
		{name: "invalid UTF-8", path: writeRegistry("invalid", entry+"\xff"), loadError: "UTF-8"},
		{name: "byte order mark", path: writeRegistry("bom", "\ufeff"+entry), loadError: "byte order mark"},
		{name: "oversized", path: writeRegistry("large", entry+strings.Repeat("x", defaults.productionDenyFileMaxByteCount)), loadError: "at most 16384 bytes"},
		{name: "too many identifiers", path: writeRegistry("many", strings.Repeat(entry+"\n", defaults.productionDenyMaxIdentifierCount+1)), loadError: "at most 64 identifiers"},
		{name: "punctuation alone", path: writeRegistry("punctuation", "--"), commandError: "deny configuration is invalid"},
		{name: "duplicate once folded", path: writeRegistry("folded", "Fixture-registry entry\nfixture registry_ENTRY"), commandError: "deny configuration is invalid"},
		{name: "matching text with other separators", path: writeRegistry("separators", "synthetic_exposed-ONE"), commandError: "contains staging-only text"},
		{name: "duplicate identifier", path: writeRegistry("duplicate", entry+"\n"+strings.ToUpper(entry)), commandError: "deny configuration is invalid"},
		{name: "whitespace", path: writeRegistry("space", entry+" "), commandError: "deny configuration is invalid"},
		{name: "control character", path: writeRegistry("control", entry+"\x00"), commandError: "deny configuration is invalid"},
		{name: "matching text", path: writeRegistry("match", strings.ToUpper(deniedText)), commandError: "contains staging-only text"},
		{name: "safe", path: safeRegistry, wantIdentifiers: entry + "\nAnother fixture"},
		{name: "safe symlink", path: safeLink, wantIdentifiers: entry + "\nAnother fixture"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			readSettings := defaultComputePolicyCommandSettings()
			readSettings.productionDenyFile = test.path
			identifiers, err := readComputePolicyProductionDenyFile(readSettings)
			if test.loadError != "" {
				if err == nil || !strings.Contains(err.Error(), test.loadError) || identifiers != nil {
					t.Fatalf("reading the registry: %v, %v", identifiers, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if test.wantIdentifiers != "" && strings.Join(identifiers, "\n") != test.wantIdentifiers {
				t.Fatalf("reading CRLF lines: %q", identifiers)
			}
			world := newTestComputePolicyWorld(t)
			signed := filepath.Join(world.directory, "signed.json")
			unsigned := filepath.Join(world.directory, "unsigned.json")
			world.must(t, "build", signed, "--changes="+world.firstChanges(t))
			world.mustSign(t, signed)
			if err := os.WriteFile(unsigned, testComputePolicyRead(t, signed), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(computePolicyProductionDenyFileEnv, test.path)
			world.settings.productionDenyFile = defaultComputePolicyCommandSettings().productionDenyFile
			world.must(t, "verify", signed)

			signCount := world.signCount
			signOut, signErr := world.sign(t, unsigned)
			publishOut, publishErr := world.run("publish", signed, "--tree="+world.tree, "--release="+world.release)
			wantError := test.loadError
			if test.commandError != "" {
				wantError = test.commandError
			}
			if wantError == "" {
				if signErr != nil || world.signCount != signCount+1 || !testComputePolicyExists(unsigned+".sig") {
					t.Errorf("production signing with a safe registry: %v\n%s", signErr, signOut)
				}
				if publishErr != nil {
					t.Fatalf("production publication with a safe registry: %v\n%s", publishErr, publishOut)
				}
				for _, path := range []string{filepath.Join(world.tree, "1.json"), filepath.Join(world.release, "compute-policy.json")} {
					if !bytes.Equal(testComputePolicyRead(t, path), testComputePolicyRead(t, signed)) {
						t.Errorf("publication changed %s", path)
					}
				}
				return
			}
			for _, result := range []struct {
				command string
				out     string
				err     error
			}{{"sign", signOut, signErr}, {"publish", publishOut, publishErr}} {
				if result.out != "" || result.err == nil || !strings.Contains(result.err.Error(), wantError) {
					t.Errorf("%s: %v\n%s", result.command, result.err, result.out)
				}
				if result.err != nil {
					message := strings.ToLower(result.err.Error())
					if strings.Contains(message, pathMarker) || strings.Contains(message, strings.ToLower(entry)) ||
						strings.Contains(message, strings.ToLower(deniedText)) {
						t.Errorf("%s disclosed registry data: %v", result.command, result.err)
					}
				}
			}
			if world.signCount != signCount || testComputePolicyExists(unsigned+".sig") {
				t.Error("a refused signing invoked the signer or wrote a signature")
			}
			for _, path := range []string{world.tree, world.release} {
				if entries, err := os.ReadDir(path); err != nil || len(entries) != 0 {
					t.Errorf("publication changed a refused destination: %v, %v", entries, err)
				}
			}
		})
	}
}

// A FIFO with no writer must be refused without waiting for another process to open it.
func TestComputePolicyProductionDenyRegistryRefusesFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fifo-registry-path-fixture")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		identifiers []string
		err         error
	}
	done := make(chan outcome, 1)
	settings := defaultComputePolicyCommandSettings()
	settings.productionDenyFile = path
	go func() {
		identifiers, err := readComputePolicyProductionDenyFile(settings)
		done <- outcome{identifiers, err}
	}()
	select {
	case result := <-done:
		if result.identifiers != nil || result.err == nil ||
			result.err.Error() != "the production policy deny file must be a readable regular file" {
			t.Fatalf("unexpected FIFO result: %v", result.err)
		}
	case <-time.After(5 * time.Second):
		// Release an open waiting for a writer on a regression path before failing.
		if writer, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			writer.Close()
		}
		t.Fatal("opening the production policy deny file blocked on a FIFO")
	}
}

// With the commands' own default this build's release keys are pinned, so whatever the test keys signed is refused: not
// attached, verified, published or built on.
func TestComputePolicyCommandsPinTheReleaseKeys(t *testing.T) {
	world := newTestComputePolicyWorld(t)
	published := world.publishFirst(t)
	world.settings.releaseKeys = nil
	path := filepath.Join(world.directory, "unpinned.json")
	world.must(t, "build", path, "--changes="+world.firstChanges(t))
	directory := filepath.Join(world.directory, "sitting")
	world.must(t, "sitting", directory, "--policy="+path)
	world.signStatement(t, directory, world.releaseKeys)
	if _, err := world.run("attach", directory); !errors.Is(err, sidecar.ErrComputePolicyRefused) {
		t.Errorf("attach: %v", err)
	}
	for _, words := range []string{"verify", "publish"} {
		args := []string{published}
		if words == "publish" {
			args = append(args, "--tree="+world.tree)
		}
		if _, err := world.run(words, args...); !errors.Is(err, sidecar.ErrComputePolicyRefused) {
			t.Errorf("%s: %v", words, err)
		}
	}
	if _, err := world.run("build", filepath.Join(world.directory, "next.json"), "--previous="+filepath.Join(world.tree, "1.json")); err == nil {
		t.Error("build took a previous policy no release key verifies")
	}
	if out, err := world.run("status", world.tree); err == nil || !strings.Contains(out, "none in") {
		t.Errorf("status: %v\n%s", err, out)
	}
}

// publish puts a version only above the tree's newest and the release's copy: an older version is refused, the same
// one again does nothing, the same version with other bytes is a conflict, and a policy past its not_after is not
// published.
func TestComputePolicyPublishRefusesAVersionNotAboveTheTree(t *testing.T) {
	world := newTestComputePolicyWorld(t)
	first := world.publishFirst(t)
	out := world.must(t, "publish", first, "--tree="+world.tree, "--release="+world.release)
	if !strings.Contains(out, "already serves version 1") || !strings.Contains(out, "already version 1") {
		t.Errorf("publishing the same again printed:\n%s", out)
	}
	second := filepath.Join(world.directory, "work-2.json")
	world.must(t, "build", second, "--previous="+filepath.Join(world.tree, "1.json"))
	world.mustSign(t, second)
	world.must(t, "publish", second, "--tree="+world.tree, "--release="+world.release)
	if _, err := world.run("publish", first, "--tree="+world.tree); err == nil || !strings.Contains(err.Error(), "not above the tree's newest, 2") {
		t.Errorf("an older version into the tree: %v", err)
	}
	if _, err := world.run("publish", first, "--release="+world.release); err == nil || !strings.Contains(err.Error(), "older than the release's copy") {
		t.Errorf("an older version into the release's copy: %v", err)
	}
	other := filepath.Join(world.directory, "work-2-other.json")
	world.must(t, "build", other, "--previous="+filepath.Join(world.tree, "1.json"), "--not-after="+testComputePolicySitting.Add(30*24*time.Hour).Format(time.RFC3339))
	world.mustSign(t, other)
	if _, err := world.run("publish", other, "--tree="+world.tree); err == nil || !strings.Contains(err.Error(), "other bytes") {
		t.Errorf("version 2 with other bytes: %v", err)
	}
	world.clock.AdvanceTo(testComputePolicySitting.Add(91 * 24 * time.Hour))
	if _, err := world.run("publish", second, "--tree="+world.tree); err == nil || !strings.Contains(err.Error(), "past its not_after") {
		t.Errorf("a policy past its not_after: %v", err)
	}
	if _, err := world.run("publish", second); err == nil {
		t.Error("publish with neither --tree nor --release")
	}
}

// build takes a previous policy only as a device would: one with no .sig beside it, one signed by keys this build
// does not pin, or a staging policy, is refused, and nothing is written. Each refusal of the builder's is the
// command's: a version not above the previous, and a not_after past 90 days.
func TestComputePolicyBuildRefusesAPreviousThatDoesNotVerify(t *testing.T) {
	world := newTestComputePolicyWorld(t)
	world.publishFirst(t)
	unsigned := filepath.Join(world.directory, "unsigned.json")
	world.must(t, "build", unsigned, "--changes="+world.firstChanges(t))
	other := filepath.Join(world.directory, "other-keys.json")
	world.must(t, "build", other, "--changes="+world.firstChanges(t))
	signatures, err := world.otherKeys.Sign(&testComputePolicyStream{label: "salt"}, sidecar.ComputePolicyNamespace, testComputePolicySitting, testComputePolicyRead(t, other))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other+".sig", signatures[0], 0o644); err != nil {
		t.Fatal(err)
	}
	world.publishStaging(t, []string{"--changes=" + world.firstChanges(t)}, nil)
	for _, previous := range []string{unsigned, other, filepath.Join(world.stagingTree, "1.json")} {
		out := filepath.Join(world.directory, "next-"+filepath.Base(filepath.Dir(previous))+"-"+filepath.Base(previous))
		if _, err := world.run("build", out, "--previous="+previous); err == nil || testComputePolicyExists(out) {
			t.Errorf("a previous of %s: %v", previous, err)
		}
	}
	lower := filepath.Join(world.directory, "lower.json")
	if _, err := world.run("build", lower, "--previous="+filepath.Join(world.tree, "1.json"), "--version=1"); !errors.Is(err, sidecar.ErrComputePolicyBuildRefused) {
		t.Errorf("version 1 again: %v", err)
	}
	late := testComputePolicySitting.Add(91 * 24 * time.Hour).Format(time.RFC3339)
	if _, err := world.run("build", lower, "--previous="+filepath.Join(world.tree, "1.json"), "--not-after="+late); !errors.Is(err, sidecar.ErrComputePolicyBuildRefused) {
		t.Errorf("not_after past 90 days: %v", err)
	}
	if testComputePolicyExists(lower) {
		t.Error("a refused build was written")
	}
	if _, err := world.run("build", filepath.Join(world.tree, "1.json"), "--changes="+world.firstChanges(t)); err == nil {
		t.Error("build wrote over a file that exists")
	}
}

// The staging policy is signed under ur-compute-policy-staging by the same keys, expiring 7 days after it is built: a
// staging build's verifier takes it and a production build's refuses it, its release's copy is
// compute-policy-staging.json, the next week's is built on it, and a production sitting's policy is refused for staging.
func TestComputePolicyStagingSignsUnderTheStagingNamespace(t *testing.T) {
	world := newTestComputePolicyWorld(t)
	world.settings.productionDenyFile = "unusable-relative-registry-fixture"
	out := world.publishStaging(t, []string{"--changes=" + world.firstChanges(t)}, []string{"--release=" + world.release})
	if !strings.Contains(out, "built version 1") || !strings.Contains(out, "under "+sidecar.ComputePolicyStagingNamespace) {
		t.Errorf("the staging sitting printed:\n%s", out)
	}
	published := filepath.Join(world.stagingTree, "1.json")
	out = world.must(t, "verify", published, "--staging")
	if !strings.Contains(out, "7.0 days from now") {
		t.Errorf("verify --staging printed:\n%s", out)
	}
	publishedTree := t.TempDir()
	world.must(t, "publish", published, "--tree="+publishedTree, "--staging")
	if !bytes.Equal(testComputePolicyRead(t, filepath.Join(publishedTree, "1.json")), testComputePolicyRead(t, published)) {
		t.Error("staging publication changed the policy")
	}
	if _, err := world.run("verify", published); !errors.Is(err, sidecar.ErrComputePolicyRefused) {
		t.Errorf("a production build's verifier took the staging policy: %v", err)
	}
	if !bytes.Equal(testComputePolicyRead(t, filepath.Join(world.release, "compute-policy-staging.json")), testComputePolicyRead(t, published)) ||
		testComputePolicyExists(filepath.Join(world.release, "compute-policy.json")) {
		t.Error("the staging copy is not compute-policy-staging.json alone")
	}
	world.clock.AdvanceTo(testComputePolicySitting.Add(7 * 24 * time.Hour))
	world.publishStaging(t, []string{"--previous=" + published}, []string{"--release=" + world.release})
	builder := newComputePolicyCommandBuilder(world.settings, true)
	second, err := readComputePolicyVerified(builder, filepath.Join(world.stagingTree, "2.json"), world.settings)
	if err != nil || second.Provider("teetest") == nil || !second.NotAfter().Equal(testComputePolicySitting.Add(14*24*time.Hour)) {
		t.Fatalf("the next week's: %v, %v", second, err)
	}
	production := filepath.Join(world.directory, "work-1.json")
	world.must(t, "build", production, "--changes="+world.firstChanges(t))
	if _, err := world.sign(t, production, "--staging"); !errors.Is(err, sidecar.ErrComputePolicyBuildRefused) {
		t.Errorf("a policy of 90 days in a staging sitting: %v", err)
	}
}

// status prints the days to the newest policy's not_after and to the newest ticket's horizon: none paging the day
// after a sitting, the horizon paging within 10 days once a sitting is missed, and status failing once it has passed.
func TestComputePolicyStatusReportsTheHorizon(t *testing.T) {
	world := newTestComputePolicyWorld(t)
	world.publishFirst(t)
	world.signBatch(t, "1")
	world.clock.AdvanceTo(time.Date(2026, time.December, 2, 0, 0, 0, 0, time.UTC))
	world.must(t, "tickets release", "--store="+world.store, "--tree="+world.tree)
	out := world.must(t, "status", world.tree, "--store="+world.store)
	if !strings.Contains(out, "policy: version 1") || !strings.Contains(out, "89.4 days left") ||
		!strings.Contains(out, "released: the ticket from 2026-12-02T00:00:00Z") || !strings.Contains(out, "34.4 days left") ||
		!strings.Contains(out, "published until: 2026-12-05T00:00:00Z\n") ||
		!strings.Contains(out, "due: 2027-01-05T10:00:00Z") || !strings.Contains(out, "store: 34 unreleased tickets") || strings.Contains(out, "page:") {
		t.Errorf("the day after the sitting:\n%s", out)
	}
	world.clock.AdvanceTo(testComputePolicySitting.Add(25 * 24 * time.Hour))
	if out = world.must(t, "status", world.tree, "--store="+world.store); !strings.Contains(out, "10.0 days left") || strings.Contains(out, "page:") {
		t.Errorf("10 days before the horizon:\n%s", out)
	}
	world.clock.AdvanceTo(testComputePolicySitting.Add(26 * 24 * time.Hour))
	out = world.must(t, "status", world.tree, "--store="+world.store)
	if !strings.Contains(out, "9.0 days left") || !strings.Contains(out, "page: the newest signed ticket is within 10.0 days") {
		t.Errorf("a missed sitting:\n%s", out)
	}
	world.clock.AdvanceTo(testComputePolicySitting.Add(35 * 24 * time.Hour))
	out, err := world.run("status", world.tree, "--store="+world.store)
	if err == nil || !strings.Contains(out, "page: the newest signed ticket") {
		t.Errorf("past the horizon: %v\n%s", err, out)
	}
}

// The first policy's change set without the external audit's pending line.
func (self *testComputePolicyWorld) firstChangesWithoutAuditLine(t *testing.T) string {
	t.Helper()
	changes := testComputePolicyFirstChangesOver(testComputePolicyMeasured("intel root", 32))
	withoutLine := strings.Replace(changes, `, "`+sidecar.ComputePolicyExternalAuditLine+`"`, "", 1)
	if withoutLine == changes {
		t.Fatal("the fixture carries no audit line to drop")
	}
	return self.writeChanges(t, "first-changes-without-audit.json", withoutLine)
}

// Wants a refusal from a production command naming want, with nothing signed or published.
func (self *testComputePolicyWorld) wantProductionRefusal(t *testing.T, name string, out string, err error, want string, signCount int, unsigned string) {
	t.Helper()
	if err == nil || !errors.Is(err, sidecar.ErrComputePolicyBuildRefused) || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: %v\n%s; want a refusal naming %q", name, err, out, want)
	}
	if self.signCount != signCount || (unsigned != "" && testComputePolicyExists(unsigned+".sig")) {
		t.Errorf("%s: a refused policy was signed", name)
	}
	for _, path := range []string{self.tree, self.release} {
		if entries, readErr := os.ReadDir(path); readErr != nil || len(entries) != 0 {
			t.Errorf("%s: a refused policy was published into %s: %v", name, path, entries)
		}
	}
}

// Production sign and publish hold a policy to a production release's rules through the commands' own entry, with
// synthetic fixtures: this build's approved display identities, none until K-109, refuse every policy naming a
// provider; while the external audit is pending a TEE provider's disclosure without its line is refused, and once it
// has passed one with the line is, a new version dropping it then signing; a revision of words cannot drop it; and
// publish refuses what sign would. The staging policy carries what production refuses (Q-TEEP-8).
func TestComputePolicyProductionReleaseRules(t *testing.T) {
	t.Run("this build's approvals", func(t *testing.T) {
		world := newTestComputePolicyWorld(t)
		world.settings.productionApproved = defaultComputePolicyCommandSettings().productionApproved
		unsigned := filepath.Join(world.directory, "work-1.json")
		world.must(t, "build", unsigned, "--changes="+world.firstChanges(t))
		out, err := world.sign(t, unsigned)
		world.wantProductionRefusal(t, "sign", out, err, "teetest, which no recorded agreement approves", 0, unsigned)
	})
	t.Run("a direct provider not approved", func(t *testing.T) {
		world := newTestComputePolicyWorld(t)
		world.settings.productionApproved = []string{"teetest"}
		unsigned := filepath.Join(world.directory, "work-1.json")
		world.must(t, "build", unsigned, "--changes="+world.firstChanges(t))
		out, err := world.sign(t, unsigned)
		world.wantProductionRefusal(t, "sign", out, err, "the direct provider directtest", 0, unsigned)
	})
	t.Run("the audit's line missing while pending", func(t *testing.T) {
		world := newTestComputePolicyWorld(t)
		unsigned := filepath.Join(world.directory, "work-1.json")
		world.must(t, "build", unsigned, "--changes="+world.firstChangesWithoutAuditLine(t))
		out, err := world.sign(t, unsigned)
		world.wantProductionRefusal(t, "sign", out, err, "does not say the external audit is pending", 0, unsigned)

		// staging signs the same changes, with no approval and the registry unusable
		world.settings.productionApproved = nil
		world.settings.productionDenyFile = "unusable-relative-registry-fixture"
		world.publishStaging(t, []string{"--changes=" + world.firstChangesWithoutAuditLine(t)}, nil)
		if !testComputePolicyExists(filepath.Join(world.stagingTree, "1.json.sig")) {
			t.Error("staging did not sign what production refuses")
		}
	})
	t.Run("the audit passed", func(t *testing.T) {
		world := newTestComputePolicyWorld(t)
		first := world.publishFirst(t)
		world.settings.externalAuditPassed = true
		resigned := filepath.Join(world.directory, "resigned.json")
		if err := os.WriteFile(resigned, testComputePolicyRead(t, first), 0o600); err != nil {
			t.Fatal(err)
		}
		signCount := world.signCount
		if out, err := world.sign(t, resigned); err == nil ||
			!strings.Contains(err.Error(), "still says the external audit is pending") || world.signCount != signCount {
			t.Errorf("sign after the audit passed: %v\n%s", err, out)
		}

		world.clock.AdvanceTo(testComputePolicySitting.Add(7 * 24 * time.Hour))
		disclosure := func(change string, version int, revision int, summary string) string {
			return fmt.Sprintf(`{"disclosures": [{"change": %q, "disclosure": {"id": "inference:teetest", "version": %d, "revision": %d,
			  "grace_days": 14, "since_ms": 0, "locales": [{"locale": "en", "summary": %q,
			  "exposed": ["Synthetic exposed one.", %q], "private": ["Synthetic private one."]}]}}]}`, change, version, revision, summary, testComputePolicyGpuSentence)
		}
		words := filepath.Join(world.directory, "work-words.json")
		if out, err := world.run("build", words, "--previous="+filepath.Join(world.tree, "1.json"),
			"--changes="+world.writeChanges(t, "words.json", disclosure("words", 1, 1, "Synthetic test text two."))); err == nil ||
			!strings.Contains(err.Error(), "an external audit's line came or went") {
			t.Errorf("a revision of words dropped the audit's line: %v\n%s", err, out)
		}
		second := filepath.Join(world.directory, "work-2.json")
		out := world.must(t, "build", second, "--previous="+filepath.Join(world.tree, "1.json"),
			"--changes="+world.writeChanges(t, "audited.json", disclosure("fact", 2, 0, "Synthetic test text one.")))
		if !strings.Contains(out, "disclosure inference:teetest: version 2, a fact changed") {
			t.Errorf("the audit's version printed:\n%s", out)
		}
		world.mustSign(t, second)
		world.must(t, "publish", second, "--tree="+world.tree, "--release="+world.release)
		builder := newComputePolicyCommandBuilder(world.settings, false)
		published, err := readComputePolicyVerified(builder, filepath.Join(world.release, "compute-policy.json"), world.settings)
		if err != nil || published.Version != 2 || published.Disclosure("inference:teetest").Version != 2 {
			t.Fatalf("the release's copy after the audit: %v, %v", published, err)
		}
	})
	t.Run("publish refuses what sign would", func(t *testing.T) {
		world := newTestComputePolicyWorld(t)
		signed := filepath.Join(world.directory, "work-1.json")
		world.must(t, "build", signed, "--changes="+world.firstChanges(t))
		world.mustSign(t, signed)
		world.settings.productionApproved = []string{"directtest"}
		out, err := world.run("publish", signed, "--tree="+world.tree, "--release="+world.release)
		world.wantProductionRefusal(t, "publish", out, err, "the TEE provider teetest", world.signCount, "")
		if !strings.Contains(fmt.Sprint(err), "nothing was published") {
			t.Errorf("publish's refusal: %v", err)
		}
	})
}
