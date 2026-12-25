package main

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A visibly synthetic key: test data never holds a deployment's key.
var testingLogIdKey = []byte("synthetic-log-id-key-for-tests-only-0123456789")

// `log id-hash` prints, for each identifier, the token the services' logs give
// it under the deployment's key in the period holding --at and in the period
// before it, and a LogQL filter matching either; the token is exactly what
// the services' scrubber writes for a line naming the identifier.
func TestLogIdHashPrintsTheServicesTokens(t *testing.T) {
	t.Cleanup(server.Vault.PushSimpleResource(server.LogVaultResourceName, []byte("id_hash_key: "+base64.StdEncoding.EncodeToString(testingLogIdKey)+"\n")))
	networkId := server.NewId()
	email := "synthetic.buyer@example.com"
	opts, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, []string{"log", "id-hash", "--at=2026-12-08T12:00:00Z", networkId.String(), email}, "synthetic")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if code := logIdHashCommand(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}

	at := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	week := 7 * 24 * time.Hour
	hasher := connect.NewLogIdHasher(&connect.LogIdHashSettings{Key: testingLogIdKey, RotationPeriod: week})
	current := hasher.HashId(connect.Id(networkId), at)
	previous := hasher.HashId(connect.Id(networkId), at.Add(-week))
	if !strings.Contains(stdout.String(), networkId.String()+" "+current+" "+previous+"\n") {
		t.Fatalf("the id's tokens are missing: %s", stdout.String())
	}
	if !strings.Contains(stdout.String(), "loki |~ `h:("+strings.TrimPrefix(current, "h:")+"|"+strings.TrimPrefix(previous, "h:")+")`") {
		t.Fatalf("the loki filter is missing: %s", stdout.String())
	}
	if !strings.Contains(stdout.String(), email+" "+hasher.HashEmail(email, at)+" ") {
		t.Fatalf("the email's token is missing: %s", stdout.String())
	}
	// the same token the services' scrubber writes for a line naming the id
	if scrubbed := string(hasher.Scrub([]byte("[auth]network "+networkId.String()+"\n"), at)); scrubbed != "[auth]network "+current+"\n" {
		t.Fatalf("the scrubber wrote %q", scrubbed)
	}
}

// Text the scrubber leaves as written has no token, and without a key there
// is no token at all; both exit 1 and say why.
func TestLogIdHashRefusesWhatHasNoToken(t *testing.T) {
	t.Cleanup(server.Vault.PushSimpleResource(server.LogVaultResourceName, []byte("id_hash_key: "+base64.StdEncoding.EncodeToString(testingLogIdKey)+"\n")))
	opts, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, []string{"log", "id-hash", "not an identifier"}, "synthetic")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if code := logIdHashCommand(opts, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "is not one identifier") {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}

	t.Cleanup(server.Vault.PushSimpleResource(server.LogVaultResourceName, []byte("id_hash_key: \"\"\n")))
	opts, err = (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, []string{"log", "id-hash", server.NewId().String()}, "synthetic")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := logIdHashCommand(opts, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "no log id key") {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
}
