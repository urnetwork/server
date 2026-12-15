// External-package tests join the real authentication consumers without
// inverting server's package dependencies. Private children isolate once caches.
package server_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	bysession "github.com/urnetwork/server/session"
)

// Only explicitly generated roots reach the child's environment. No inherited
// credential, test proxy, or resolver setting can choose its signing authority.
func releaseGateSuiteAuthEnvironment(root, mode string) []string {
	values := []string{}
	for _, value := range os.Environ() {
		name, _, _ := strings.Cut(value, "=")
		if strings.HasPrefix(name, "WARP_") || strings.HasPrefix(name, "BRINGYOUR_") || strings.HasPrefix(name, "RELEASE_GATE_SUITE_AUTH_") || name == "APEX_CONTAINER_EVALUATION" {
			continue
		}
		values = append(values, value)
	}
	return append(values, "WARP_HOME="+root, "WARP_VAULT_HOME="+filepath.Join(root, "vault"), "WARP_CONFIG_HOME="+filepath.Join(root, "config"), "WARP_SITE_HOME="+filepath.Join(root, "site"),
		"WARP_ENV=local", "WARP_SERVICE=test", "WARP_DOMAIN=fixture.example", "WARP_HOST=fixture", "WARP_BLOCK=fixture", "RELEASE_GATE_SUITE_AUTH_CHILD="+mode)
}

// A fixed two minutes for the children fit an idle host and not a shared one:
// at load 65 to 80 on 2026-11-30 the fixture command alone ran past them
// (tip-check at sidecar 51feee81). The children follow the run's own deadline
// instead, so a slow host gets the whole run, and a hung child still fails
// here, with its output and the bound that stopped it, before the run's
// timeout panics with neither.
type releaseGateSuiteAuthChildSettings struct {
	// How long before the run's deadline the children are killed, leaving the
	// test time to report the failure and remove its directories. Non-positive
	// leaves a hung child to the run's own timeout, which reports neither.
	DeadlineMargin time.Duration
	// The children's budget when the run has no deadline (-timeout 0).
	// Non-positive stops them before they start.
	FallbackBudget time.Duration
}

// The same margin and fallback as monitor's migration fixture budget, which
// also follows the run's deadline.
func defaultReleaseGateSuiteAuthChildSettings() releaseGateSuiteAuthChildSettings {
	return releaseGateSuiteAuthChildSettings{
		DeadlineMargin: 30 * time.Second,
		FallbackBudget: 30 * time.Minute,
	}
}

// Both children share one budget. Its cause names the bound, so a child it
// stops is reported as stopped by it rather than as a bare kill.
func releaseGateSuiteAuthChildContext(parent context.Context, runDeadline time.Time, runHasDeadline bool, settings releaseGateSuiteAuthChildSettings) (context.Context, context.CancelFunc) {
	if runHasDeadline {
		return context.WithDeadlineCause(parent, runDeadline.Add(-settings.DeadlineMargin),
			fmt.Errorf("the children's budget, which ends %s before the run's deadline, ran out", settings.DeadlineMargin))
	}
	return context.WithTimeoutCause(parent, settings.FallbackBudget,
		fmt.Errorf("the children's %s budget for a run without a deadline ran out", settings.FallbackBudget))
}

// The actual CLI creates all keys. The child then runs the existing server
// loaders in a fresh process; no test callback supplies a successful verdict.
func runReleaseGateSuiteAuthChild(t *testing.T, mode string, mutate func(string)) {
	t.Helper()
	server.DisableReleaseGateSuiteCaseCompiler(t)
	serverSource, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	serverSource, err = filepath.EvalSymlinks(serverSource)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	runDeadline, runHasDeadline := t.Deadline()
	ctx, cancel := releaseGateSuiteAuthChildContext(t.Context(), runDeadline, runHasDeadline, defaultReleaseGateSuiteAuthChildSettings())
	defer cancel()
	// a child the budget stopped says so beside its own output
	budgetCause := func() string {
		if ctx.Err() == nil {
			return ""
		}
		return fmt.Sprintf(" (%v)", context.Cause(ctx))
	}
	command := server.ReleaseGateSuiteFixtureCommand(ctx, "--suite", "--parent", parent, "--server", serverSource,
		"--postgres-authority", "127.0.0.1:35431", "--redis-authority", "127.0.0.1:36371", "--path-only")
	command.Env = releaseGateSuiteAuthEnvironment(parent, "")
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		t.Fatalf("real complete fixture command: %v%s\n%s", err, budgetCause(), stderr.Bytes())
	}
	root := strings.TrimSuffix(string(output), "\n")
	if filepath.Dir(root) != parent || strings.Contains(root, "\n") {
		t.Fatal("fixture command returned a foreign root")
	}
	if mutate != nil {
		mutate(root)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, executable, "-test.run=^"+t.Name()+"$", "-test.count=1")
	child.Dir = serverSource
	child.Env = releaseGateSuiteAuthEnvironment(root, mode)
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("actual private authentication adapters: %v%s\n%s", err, budgetCause(), output)
	}
}

// The children's budget is the run's, less the margin: tip-check's 20 minutes
// give them far more than the two a loaded host overran, and the budget still
// ends before the run's own timeout, saying why. A run whose deadline is
// nearer than the margin leaves them none, and a run without a deadline gives
// them the fallback.
func TestReleaseGateServicesSuiteAuthChildBudgetFollowsTheRunDeadline(t *testing.T) {
	settings := defaultReleaseGateSuiteAuthChildSettings()
	runDeadline := time.Now().Add(20 * time.Minute)
	ctx, cancel := releaseGateSuiteAuthChildContext(t.Context(), runDeadline, true, settings)
	budgetEnd, ok := ctx.Deadline()
	cancel()
	if !ok || !budgetEnd.Equal(runDeadline.Add(-settings.DeadlineMargin)) {
		t.Fatalf("children's budget ends %s, %t; the run's deadline is %s", budgetEnd, ok, runDeadline)
	}

	ctx, cancel = releaseGateSuiteAuthChildContext(t.Context(), time.Now().Add(settings.DeadlineMargin/2), true, settings)
	defer cancel()
	select {
	case <-ctx.Done():
	default:
		t.Fatal("a run deadline nearer than the margin left the children a budget")
	}
	if cause := context.Cause(ctx); cause == nil || !strings.Contains(cause.Error(), "before the run's deadline") {
		t.Fatalf("a spent budget does not say which bound stopped the children: %v", cause)
	}

	before := time.Now()
	ctx, cancel = releaseGateSuiteAuthChildContext(t.Context(), time.Time{}, false, settings)
	budgetEnd, ok = ctx.Deadline()
	cancel()
	if !ok || budgetEnd.Before(before.Add(settings.FallbackBudget)) || time.Now().Add(settings.FallbackBudget).Before(budgetEnd) {
		t.Fatalf("children's budget without a run deadline ends %s, %t; want %s from now", budgetEnd, ok, settings.FallbackBudget)
	}
}

// Generated resources must authenticate real tokens and preserve the strict
// expiration and disjoint OAuth/platform-key boundaries, not merely parse yaml.
func TestReleaseGateServicesSuiteAuthenticationAdapters(t *testing.T) {
	if os.Getenv("RELEASE_GATE_SUITE_AUTH_CHILD") == "" {
		runReleaseGateSuiteAuthChild(t, "positive", nil)
		return
	}
	if os.Getenv("RELEASE_GATE_SUITE_AUTH_CHILD") != "positive" {
		t.Fatal("unexpected authentication child mode")
	}
	claims := bysession.NewByJwt(server.NewId(), server.NewId(), "fixture-network", false, false)
	parsed, err := bysession.ParseByJwt(t.Context(), claims.Testing_Sign())
	if err != nil || parsed.NetworkId != claims.NetworkId || parsed.UserId != claims.UserId {
		t.Fatalf("genuine platform authentication failed: %v", err)
	}
	oauthKey := oauth.SigningKey()
	kid, err := oauth.SignerPairKid(&oauthKey.RsaKey.PublicKey, oauthKey.MlDsaKey.PublicKey())
	if err != nil || kid != oauthKey.Kid || oauth.Issuer() != "https://auth.fixture.example" || len(oauth.VerificationKeys()) != 1 {
		t.Fatalf("dedicated OAuth authority differs: %v", err)
	}
	foreign, err := gojwt.NewWithClaims(oauth.SigningMethodPair, claims).SignedString(oauthKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bysession.ParseByJwt(t.Context(), foreign); err == nil {
		t.Fatal("OAuth signer acquired platform authority")
	}
	for _, missing := range []bool{false, true} {
		changed := *claims
		changed.ExpiresAt = gojwt.NewNumericDate(time.Unix(1, 0))
		if missing {
			changed.ExpiresAt = nil
		}
		if _, err := bysession.ParseByJwt(t.Context(), changed.Testing_Sign()); err == nil {
			t.Fatalf("strict expiration boundary relaxed: missing=%t", missing)
		}
	}
	proxyId := server.NewId()
	signed := model.SignProxyId(proxyId)
	if parsed, err := model.ParseSignedProxyId(signed); err != nil || parsed != proxyId {
		t.Fatalf("real proxy signing resource failed: %v", err)
	}
	changed := "0" + signed[1:]
	if signed[0] == '0' {
		changed = "1" + signed[1:]
	}
	if _, err := model.ParseSignedProxyId(changed); err == nil {
		t.Fatal("changed proxy identity retained authority")
	}
	proxyConfig := model.LoadServerProxyConfig()
	if len(proxyConfig.Hosts) != 1 || len(proxyConfig.Hosts["proxy.fixture.example"]["fixture"]) != 5 || len(proxyConfig.Secrets) != 1 {
		t.Fatal("real proxy client allocator has no complete synthetic host block")
	}
	wgBytes, err := base64.StdEncoding.DecodeString(proxyConfig.Wg.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	wgKey, err := ecdh.X25519().NewPrivateKey(wgBytes)
	if err != nil || base64.StdEncoding.EncodeToString(wgKey.PublicKey().Bytes()) != proxyConfig.Wg.PublicKey {
		t.Fatalf("proxy WireGuard key pair differs: %v", err)
	}
	plain := []byte("synthetic private handoff")
	sealed, err := server.WgHandoffSeal(plain)
	if err != nil {
		t.Fatal(err)
	}
	opened, authenticated, err := server.WgHandoffOpen(sealed)
	if err != nil || !authenticated || !bytes.Equal(opened, plain) {
		t.Fatalf("real private handoff encryption failed: %v", err)
	}
	if _, _, err := server.WgHandoffOpen(sealed + "x"); err == nil {
		t.Fatal("changed handoff retained authority")
	}
	if server.ClientIpHashForAddr(netip.MustParseAddr("192.0.2.7")) == ([32]byte{}) {
		t.Fatal("client address hash lacks private key material")
	}
	settings := controller.VerifySettings()
	if len(settings.EgressHashKey) != 32 || settings.SeedRateHardLimit != 40 || settings.ExtendRateHardLimit != 400 || settings.ActiveTrailsHardLimit != 32 {
		t.Fatal("real observed-egress feeder settings lack finite private authority")
	}
	keys, err := controller.GetVerifyKeys(nil)
	if err != nil || len(keys.Keys) != 1 || keys.Keys[0].ServerKeyId != 0 || len(keys.Keys[0].PublicKey) != 32 {
		t.Fatalf("actual public proof-signing key loader failed: %v", err)
	}
}

// Replacing only the private key leaves the original kid wrong. The actual
// loader must refuse that mismatch, even though both keys are genuine
// RSA-3072 and ML-DSA-65 pairs, the only OAuth signer alg (D-TEAM-43).
func TestReleaseGateServicesSuiteRejectsChangedOauthKey(t *testing.T) {
	if os.Getenv("RELEASE_GATE_SUITE_AUTH_CHILD") == "" {
		runReleaseGateSuiteAuthChild(t, "changed-oauth", func(root string) {
			key := oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetMcp)
			rsaDer, err := x509.MarshalPKCS8PrivateKey(key.RsaKey)
			if err != nil {
				t.Fatal(err)
			}
			mlDsaDer, err := x509.MarshalPKCS8PrivateKey(key.MlDsaKey)
			if err != nil {
				t.Fatal(err)
			}
			encoded := append(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rsaDer}),
				pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: mlDsaDer})...)
			if err := os.WriteFile(filepath.Join(root, "vault", "fixture-oauth.key"), encoded, 0600); err != nil {
				t.Fatal(err)
			}
		})
		return
	}
	if os.Getenv("RELEASE_GATE_SUITE_AUTH_CHILD") != "changed-oauth" {
		t.Fatal("unexpected authentication child mode")
	}
	defer func() {
		failure := recover()
		if failure == nil || !strings.Contains(fmt.Sprint(failure), "thumbprint") {
			t.Errorf("changed OAuth key did not fail exact authority: %v", failure)
		}
	}()
	oauth.SigningKey()
}
