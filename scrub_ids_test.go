package server

// Tests of the identifier half of the process scrubber (scrub.go): no line a
// service writes reaches its descriptors with an unhashed identifier (owner
// 2026-12-08: "Make no logs true - logs should not include unhashed ids. We
// need to update this everywhere."). Each runs the real descriptor redirect
// (ScrubProcessLogs) with the deployment key pushed into the vault, as a
// service's main runs it, and writes as a service writes: through glog, and
// through the raw descriptor as the runtime writes a crash.

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"
)

// A visibly synthetic key: test data never holds a deployment's key.
var testingLogIdKey = []byte("synthetic-log-id-key-for-tests-only-0123456789")

func testingLogVaultYaml() string {
	return "id_hash_key: " + base64.StdEncoding.EncodeToString(testingLogIdKey) + "\n"
}

// The tokens value can have when it is scrubbed between before and after: the
// token of each period in that span (one, unless the span crosses a period's
// end).
func testingLogTokens(kind connect.LogIdKind, value []byte, before time.Time, after time.Time) []string {
	hasher := connect.NewLogIdHasher(&connect.LogIdHashSettings{
		Key:            testingLogIdKey,
		RotationPeriod: connect.DefaultLogIdHashSettings().RotationPeriod,
	})
	return []string{
		string(hasher.Token(kind, value, before)),
		string(hasher.Token(kind, value, after)),
	}
}

// Writes all of text to the raw descriptor, as the runtime and glog do. A signal, as the scheduler sends itself, ends a
// write into a full pipe after what the pipe took, and the rest would never be written.
func testingWriteStderr(t *testing.T, text string) {
	t.Helper()
	for rest := []byte(text); 0 < len(rest); {
		n, err := syscall.Write(2, rest)
		if err != nil && !errors.Is(err, syscall.EINTR) {
			t.Fatal(err)
		}
		rest = rest[max(n, 0):]
	}
}

// Runs write with this process's stdout and stderr scrubbed by ScrubProcessLogs,
// the vault's log.yml being logVaultYaml, and returns what reached the
// descriptors. Both descriptors are captured: glog writes to os.Stderr, which
// go test -json points at os.Stdout.
func captureScrubbedProcessOutput(t *testing.T, logVaultYaml string, write func()) string {
	t.Helper()
	// the deployment's resource is log.yml (LogVaultResourceName)
	t.Cleanup(Vault.PushSimpleResource("log.yml", []byte(logVaultYaml)))

	capturePath := t.TempDir() + "/scrubbed"
	capture, err := os.OpenFile(capturePath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	savedStdout, err := dupFd(1)
	if err != nil {
		t.Fatal(err)
	}
	savedStderr, err := dupFd(2)
	if err != nil {
		t.Fatal(err)
	}
	realStdout := os.Stdout
	realStderr := os.Stderr
	restoreDescriptors := func() {
		dup2(savedStdout, 1)
		dup2(savedStderr, 2)
		closeFd(savedStdout)
		closeFd(savedStderr)
		os.Stdout = realStdout
		os.Stderr = realStderr
	}
	if err := dup2(int(capture.Fd()), 1); err != nil {
		restoreDescriptors()
		t.Fatal(err)
	}
	if err := dup2(int(capture.Fd()), 2); err != nil {
		restoreDescriptors()
		t.Fatal(err)
	}

	restore, err := ScrubProcessLogs()
	if err != nil {
		restoreDescriptors()
		t.Fatalf("ScrubProcessLogs: %v", err)
	}
	func() {
		defer func() {
			restore()
			restoreDescriptors()
		}()
		write()
	}()

	captured, err := os.ReadFile(capturePath)
	if err != nil {
		t.Fatal(err)
	}
	return string(captured)
}

// One identifier a service logs, as written, and the kind and canonical
// value its token is computed from.
type testingLoggedIdentifier struct {
	raw   string
	kind  connect.LogIdKind
	value []byte
}

func testingLoggedIdentifiers() []testingLoggedIdentifier {
	networkId := connect.NewId()
	userId := connect.NewId()
	clientId := connect.NewId()
	contractId := connect.NewId()
	identifiers := []testingLoggedIdentifier{
		{raw: networkId.String(), kind: connect.LogIdKindId, value: networkId[:]},
		{raw: userId.String(), kind: connect.LogIdKindId, value: userId[:]},
		{raw: clientId.String(), kind: connect.LogIdKindId, value: clientId[:]},
		{raw: strings.ToUpper(contractId.String()), kind: connect.LogIdKindId, value: contractId[:]},
	}
	for _, other := range []struct {
		raw  string
		kind connect.LogIdKind
	}{
		{raw: "synthetic.buyer@example.com", kind: connect.LogIdKindEmail},
		{raw: "+1 555-555-0100", kind: connect.LogIdKindPhone},
		{raw: "0x" + strings.Repeat("5ec7e7", 7)[:40], kind: connect.LogIdKindWallet},
		{raw: strings.Repeat("Syn7hetic", 5)[:44], kind: connect.LogIdKindWallet},
		{raw: "0x" + strings.Repeat("5ec7e7", 11)[:64], kind: connect.LogIdKindChain},
		{raw: strings.Repeat("Syn7hetic", 10)[:88], kind: connect.LogIdKindChain},
		{raw: "cus_Syn7heticBuyer01", kind: connect.LogIdKindPayment},
		{raw: "cs_test_a1Syn7heticSession0001", kind: connect.LogIdKindPayment},
		{raw: "GPA.0000-0000-0000-00001", kind: connect.LogIdKindPayment},
		{raw: "2000000000001101", kind: connect.LogIdKindPayment},
		{raw: testingOnboardingToken(networkId), kind: connect.LogIdKindToken},
		{raw: "bc1q" + strings.Repeat("synthet", 6)[:38], kind: connect.LogIdKindWallet},
	} {
		identifiers = append(identifiers, testingLoggedIdentifier{raw: other.raw, kind: other.kind, value: []byte(other.raw)})
	}
	return identifiers
}

// An onboarding link's token for networkId (onboarding SignToken's shape:
// base64url JSON, a dot, a base64url signature), with a synthetic signature.
func testingOnboardingToken(networkId connect.Id) string {
	claims := `{"n":"` + networkId.String() + `","s":"e1","e":1765195200}`
	return base64.RawURLEncoding.EncodeToString([]byte(claims)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte("synthetic-signature-for-tests-01"))
}

// Reports whether output holds one of tokens.
func containsAnyToken(output string, tokens []string) bool {
	for _, token := range tokens {
		if strings.Contains(output, token) {
			return true
		}
	}
	return false
}

// The composed path: a service logs every kind of identifier through glog,
// in the contexts its lines hold them, and what reaches its descriptors has
// each one's keyed token and none of them raw.
func TestScrubProcessLogsHashesIdentifiersLoggedThroughGlog(t *testing.T) {
	identifiers := testingLoggedIdentifiers()
	before := time.Now()
	output := captureScrubbedProcessOutput(t, testingLogVaultYaml(), func() {
		glog.Infof("[auth]email changed network_id=%s user_id=%s\n", identifiers[0].raw, identifiers[1].raw)
		glog.Infof("[log]feedback log stored at logs/network_%s/feedback.zip for client %s\n", identifiers[0].raw, identifiers[2].raw)
		glog.Warningf("[contract]close %s failed\n", identifiers[3].raw)
		glog.Infof("[sub]create balance code: %s\n", identifiers[4].raw)
		glog.Infof(`[task]eval {"user_auth":"%s"}`+"\n", identifiers[5].raw)
		glog.Infof("[wallet]address %s and %s\n", identifiers[6].raw, identifiers[7].raw)
		glog.Errorf("[x402]tx %s signature %s\n", identifiers[8].raw, identifiers[9].raw)
		glog.Infof("[stripe]customer %s session %s\n", identifiers[10].raw, identifiers[11].raw)
		glog.Infof("[play]order %s, [apple]transaction %s\n", identifiers[12].raw, identifiers[13].raw)
		glog.Infof("[onboarding]feedback token %s refused, [wallet]bitcoin %s\n", identifiers[14].raw, identifiers[15].raw)
	})
	after := time.Now()

	for _, identifier := range identifiers {
		if strings.Contains(output, identifier.raw) || strings.Contains(strings.ToLower(output), strings.ToLower(identifier.raw)) {
			t.Errorf("%s %q reached the descriptor: %q", identifier.kind, identifier.raw, output)
		}
		if tokens := testingLogTokens(identifier.kind, identifier.value, before, after); !containsAnyToken(output, tokens) {
			t.Errorf("%s %q has no token %v in %q", identifier.kind, identifier.raw, tokens, output)
		}
	}
	// the lines keep their text
	for _, want := range []string{"[auth]email changed network_id=h:", "logs/network_h:", "[contract]close h:", `"user_auth":"h:`} {
		if !strings.Contains(output, want) {
			t.Errorf("the scrubbed output lacks %q: %q", want, output)
		}
	}
}

// Without a key, identifiers are never logged raw: each becomes its kind's
// marker, and the process says once that it has no key.
func TestScrubProcessLogsWithoutKeyDropsIdentifiers(t *testing.T) {
	networkId := connect.NewId().String()
	email := "synthetic.buyer@example.com"
	output := captureScrubbedProcessOutput(t, "id_hash_key: \"\"\n", func() {
		glog.Infof("[auth]network %s buyer %s\n", networkId, email)
	})
	if strings.Contains(output, networkId) || strings.Contains(output, email) {
		t.Fatalf("an identifier reached the descriptor without a key: %q", output)
	}
	if !strings.Contains(output, "[auth]network [id] buyer [email]\n") {
		t.Fatalf("the identifiers were not dropped for markers: %q", output)
	}
	if !strings.Contains(output, "[scrub]no log id key") {
		t.Fatalf("the process did not say it has no key: %q", output)
	}
}

// No over-redaction: text that only looks like an identifier reaches the
// descriptor exactly as written -- commit and content hashes, timestamps,
// versions, module paths, stack offsets, catalog ids, counts -- while the id
// on the same line is hashed.
func TestScrubProcessLogsKeepsLookalikes(t *testing.T) {
	lookalikes := []string{
		"build 3f9c1e0d7a4b6c2e8f1a5d3b7c9e2f4a6b8d0c1e and 3f9c1e0",
		"sha256 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		"md5 d41d8cd98f00b204e9800998ecf8427e",
		"at 2026-12-08T12:00:00.123Z took 1.234s, 1765195200123456789 ns",
		"go golang.org/x/net@v0.50.0 connect@v0.0.0-20261208120000-3f9c1e0d7a4b",
		"main.handle(0xc000123456, 0x1a) +0x1a",
		"price price_1Syn7heticPrice01 of prod_Syn7heticProduct01",
		"3 in_progress, offset +0100, uptime +86400000ms",
		"func controller.stripeFulfillCheckoutLineItemsForSale",
		"version 2026.12.8-123456789 user@localhost path@v1.2.3",
	}
	ids := []connect.Id{}
	before := time.Now()
	output := captureScrubbedProcessOutput(t, testingLogVaultYaml(), func() {
		for _, lookalike := range lookalikes {
			id := connect.NewId()
			ids = append(ids, id)
			glog.Infof("[test]%s for %s\n", lookalike, id)
		}
	})
	after := time.Now()
	for i, lookalike := range lookalikes {
		tokens := testingLogTokens(connect.LogIdKindId, ids[i][:], before, after)
		found := false
		for _, token := range tokens {
			if strings.Contains(output, "] [test]"+lookalike+" for "+token+"\n") {
				found = true
			}
		}
		if !found {
			t.Errorf("the line with %q was not kept as written with its id hashed: %q", lookalike, output)
		}
	}
}

// A crash dump keeps its addresses (the latch, scrub.go) but not its
// identifiers: the panic's value is where an error naming a network prints
// one.
func TestScrubProcessLogsHashesIdentifiersInACrashDump(t *testing.T) {
	networkId := connect.NewId()
	before := time.Now()
	output := captureScrubbedProcessOutput(t, testingLogVaultYaml(), func() {
		dump := "panic: network " + networkId.String() + " is gone\n\n" +
			"goroutine 1 [running]:\n" +
			"main.handle(0xc000123456, 203.0.113.9)\n"
		// the runtime writes a crash to the raw descriptor
		testingWriteStderr(t, dump)
	})
	after := time.Now()
	if strings.Contains(output, networkId.String()) {
		t.Fatalf("the crash dump's id reached the descriptor: %q", output)
	}
	tokens := testingLogTokens(connect.LogIdKindId, networkId[:], before, after)
	if !containsAnyToken(output, tokens) || !strings.Contains(output, "goroutine 1 [running]:\n") {
		t.Fatalf("the crash dump lost its token or its stack: %q", output)
	}
	// and its addresses are scrubbed like any other line's, its frame's hex
	// kept
	if strings.Contains(output, "203.0.113.9") || !strings.Contains(output, "main.handle(0xc000123456, [scrubbed])\n") {
		t.Fatalf("the crash dump's address was not scrubbed, or its frame changed: %q", output)
	}
}

// A line longer than the scrubber's bound is forwarded in parts, and an id
// that the forced flush falls inside is carried whole, never split into
// fragments the hasher cannot recognize.
func TestScrubProcessLogsHashesAnIdAcrossABoundedFlush(t *testing.T) {
	// the scrubber's bound on a line held for its newline
	// (LogScrubSettings.MaxLineSize)
	maxLineSize := 64 * 1024
	for _, offset := range []int{20, 8, 1} {
		id := connect.NewId()
		raw := strings.Repeat("x", maxLineSize-offset) + " " + id.String() + " tail\n"
		before := time.Now()
		output := captureScrubbedProcessOutput(t, testingLogVaultYaml(), func() {
			testingWriteStderr(t, raw)
		})
		after := time.Now()
		tokens := testingLogTokens(connect.LogIdKindId, id[:], before, after)
		idText := id.String()
		if strings.Contains(output, idText[:8]) || strings.Contains(output, idText[24:]) || !containsAnyToken(output, tokens) {
			t.Fatalf("offset %d: the id split at the bounded flush was not hashed whole (token %v): %q", offset, tokens, output[max(0, len(output)-200):])
		}
	}
}

// A token longer than the carry, which a forced flush falls inside, is carried
// whole and hashed: the cut moves to its start however far back that is, where
// the window for the other shapes would have split it and logged its rest.
func TestScrubProcessLogsHashesALongTokenAcrossABoundedFlush(t *testing.T) {
	// the scrubber's bound on a line held for its newline
	// (LogScrubSettings.MaxLineSize)
	maxLineSize := 64 * 1024
	networkId := connect.NewId()
	claims := `{"n":"` + networkId.String() + `","note":"` + strings.Repeat("synthetic ", 300) + `"}`
	token := base64.RawURLEncoding.EncodeToString([]byte(claims)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte("synthetic-signature-for-tests-01"))
	if len(token) <= 4*connect.LogIdMaxTokenLength {
		t.Fatalf("the token is %d bytes, too short to reach past the carry", len(token))
	}
	for _, before := range []int{len(token) / 2, connect.LogIdMaxTokenLength + 1, 64} {
		raw := strings.Repeat("x", maxLineSize-before) + " " + token + " tail\n"
		start := time.Now()
		output := captureScrubbedProcessOutput(t, testingLogVaultYaml(), func() {
			testingWriteStderr(t, raw)
		})
		end := time.Now()
		tokens := testingLogTokens(connect.LogIdKindToken, []byte(token), start, end)
		if strings.Contains(output, token[:24]) || strings.Contains(output, token[len(token)-24:]) || !containsAnyToken(output, tokens) {
			t.Fatalf("%d bytes before the flush: the token was not hashed whole (token %v): %q", before, tokens, output[max(0, len(output)-200):])
		}
	}
}

// The child of TestCommandLogsReportsAPanicInMainScrubbed: a main that
// scrubs its logs, as every service's does, and panics with an error naming a
// network.
func TestCommandLogsPanicInMainChild(t *testing.T) {
	networkId := os.Getenv("URNETWORK_SCRUB_PANIC_CHILD_NETWORK_ID")
	if networkId == "" {
		t.Skip("run by TestCommandLogsReportsAPanicInMainScrubbed")
	}
	logs := ScrubCommandLogs()
	defer logs.Flush()
	panic(fmt.Errorf("synthetic failure for network %s", networkId))
}

// A panic that ends main is reported through the scrubber: the runtime
// reported it only after the deferred Flush had put the original descriptors
// back, with the panic's value as written.
func TestCommandLogsReportsAPanicInMainScrubbed(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	vaultHome := t.TempDir()
	if err := os.WriteFile(vaultHome+"/log.yml", []byte(testingLogVaultYaml()), 0600); err != nil {
		t.Fatal(err)
	}
	networkId := connect.NewId()
	child := exec.Command(executable, "-test.run=^TestCommandLogsPanicInMainChild$", "-test.count=1")
	child.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		// a test binary reads a vault only below its temp directory
		"TMPDIR=" + os.TempDir(),
		"GOTMPDIR=" + os.Getenv("GOTMPDIR"),
		"HOME=" + t.TempDir(),
		"WARP_HOME=" + t.TempDir(),
		"WARP_VAULT_HOME=" + vaultHome,
		"URNETWORK_SCRUB_PANIC_CHILD_NETWORK_ID=" + networkId.String(),
	}
	before := time.Now()
	output, err := child.CombinedOutput()
	after := time.Now()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 2 {
		t.Fatalf("the child ended with %v, want the panic status 2: %q", err, output)
	}
	if strings.Contains(string(output), networkId.String()) {
		t.Fatalf("the panic's id reached the descriptor: %q", output)
	}
	tokens := testingLogTokens(connect.LogIdKindId, networkId[:], before, after)
	found := false
	for _, token := range tokens {
		if strings.Contains(string(output), "panic: synthetic failure for network "+token+"\n") {
			found = true
		}
	}
	if !found || !strings.Contains(string(output), "goroutine ") {
		t.Fatalf("the panic was not reported with its token and stack (tokens %v): %q", tokens, output)
	}
}
