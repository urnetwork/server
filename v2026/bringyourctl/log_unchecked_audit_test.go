package main

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// `log unchecked-audit` finds the samples that name a revoked id, from the
// lines as the services' scrubber writes them, and says whether each
// acceptance came after the revocation: by the client, its root, its session
// or its network, and for a network only for a credential issued before the
// network's revocation. Tokens rotate weekly, so each sample is matched in its
// own period, including a line hashed just after a period's end.
func TestLogUncheckedAuditFindsRevokedIdsInTheServicesSamples(t *testing.T) {
	t.Cleanup(server.Vault.PushSimpleResource(server.LogVaultResourceName, []byte("id_hash_key: "+base64.StdEncoding.EncodeToString(testingLogIdKey)+"\n")))
	week := 7 * 24 * time.Hour
	hasher := connect.NewLogIdHasher(&connect.LogIdHashSettings{Key: testingLogIdKey, RotationPeriod: week})

	revokedClientId := server.NewId()
	revokedNetworkId := server.NewId()
	revokedRootId := server.NewId()
	revokedSessionId := server.NewId()
	otherNetworkId := server.NewId()
	at := func(text string) time.Time {
		parsed, err := time.Parse(time.RFC3339, text)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	issued := at("2026-12-01T00:00:00Z")

	// each sample's line as a service writes it, hashed at writeTime
	lines := []string{"2026-12-13T14:00:00Z connect g1 [session]12 credentials accepted without their revocation check since the last report"}
	write := func(sample session.UncheckedAcceptanceSample, writeTime time.Time) {
		scrubbed := strings.TrimSpace(string(hasher.Scrub([]byte(sample.LogLine()+"\n"), writeTime)))
		lines = append(lines, sample.At.Format(time.RFC3339)+" connect g1 "+scrubbed)
	}
	client := func(sampleAt time.Time, clientId server.Id, rootClientId string, networkId server.Id, issueTime time.Time) session.UncheckedAcceptanceSample {
		return session.UncheckedAcceptanceSample{At: sampleAt, Path: "lease", Credential: "client", Reason: "first", ClientId: clientId.String(), RootClientId: rootClientId, NetworkId: networkId.String(), IssueTime: issueTime}
	}
	for _, sample := range []session.UncheckedAcceptanceSample{
		client(at("2026-12-13T14:59:59Z"), revokedClientId, "", otherNetworkId, issued),
		// the second of the revocation counts as after it
		client(at("2026-12-13T15:00:00Z"), revokedClientId, "", otherNetworkId, issued),
		client(at("2026-12-13T15:20:00Z"), revokedClientId, "", otherNetworkId, issued),
		// the network's sign out covers a credential issued before it, not after
		client(at("2026-12-13T15:30:00Z"), server.NewId(), "", revokedNetworkId, issued),
		client(at("2026-12-13T16:30:00Z"), server.NewId(), "", revokedNetworkId, issued),
		client(at("2026-12-13T16:30:00Z"), server.NewId(), "", revokedNetworkId, at("2026-12-13T16:10:00Z")),
		// a child of a revoked root
		client(at("2026-12-13T14:30:00Z"), server.NewId(), revokedRootId.String(), otherNetworkId, issued),
		// a session listed without a revocation time
		{At: at("2026-12-13T15:00:00Z"), Path: "api", Credential: "session", Reason: "sampled", SessionId: revokedSessionId.String(), NetworkId: otherNetworkId.String(), IssueTime: issued},
		// no revoked id
		client(at("2026-12-13T15:40:00Z"), server.NewId(), "", otherNetworkId, issued),
		// the next week's period
		client(at("2026-12-17T01:00:00Z"), revokedClientId, "", otherNetworkId, issued),
	} {
		write(sample, sample.At.Add(200*time.Millisecond))
	}
	// a period's last second, hashed in the next period
	write(client(at("2026-12-16T23:59:59Z"), revokedClientId, "", otherNetworkId, issued), at("2026-12-17T00:00:00Z").Add(500*time.Millisecond))
	if hasher.PeriodStart(at("2026-12-16T23:59:59Z")).Equal(hasher.PeriodStart(at("2026-12-17T00:00:01Z"))) {
		t.Fatal("the fixture's period boundary moved")
	}
	// a service without the key names ids by markers
	lines = append(lines, "2026-12-13T15:50:00Z api g1 "+session.UncheckedAcceptanceSampleTag+" at=2026-12-13T15:50:00Z path=api credential=client reason=first client=[id] root=- session=- network=[id] issued=2026-12-01T00:00:00Z")
	for _, line := range lines {
		if strings.Contains(line, revokedClientId.String()) || strings.Contains(line, revokedNetworkId.String()) {
			t.Fatalf("the fixture's line was not scrubbed: %s", line)
		}
	}

	directory := t.TempDir()
	samplesPath := filepath.Join(directory, "samples.log")
	if err := os.WriteFile(samplesPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	revokedPath := filepath.Join(directory, "revoked.txt")
	revoked := strings.Join([]string{
		"# revoked in the window",
		revokedClientId.String() + " 2026-12-13T15:00:00.400Z",
		revokedNetworkId.String() + " 2026-12-13T16:00:00Z  # sign out everywhere",
		revokedRootId.String() + " 2026-12-13T14:00:00Z",
		revokedSessionId.String(),
		"",
	}, "\n")
	if err := os.WriteFile(revokedPath, []byte(revoked), 0o600); err != nil {
		t.Fatal(err)
	}

	opts, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, []string{"log", "unchecked-audit", "--revoked=" + revokedPath, "--samples=" + samplesPath}, "synthetic")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if code := logUncheckedAuditCommand(opts, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	output := stdout.String()
	for _, want := range []string{
		"2026-12-13T14:59:59Z path=lease credential=client reason=first client=" + revokedClientId.String() + " revoked=2026-12-13T15:00:00.4Z verdict=before\n",
		"2026-12-13T15:00:00Z path=lease credential=client reason=first client=" + revokedClientId.String() + " revoked=2026-12-13T15:00:00.4Z verdict=after\n",
		"2026-12-13T15:20:00Z path=lease credential=client reason=first client=" + revokedClientId.String() + " revoked=2026-12-13T15:00:00.4Z verdict=after\n",
		"2026-12-13T15:30:00Z path=lease credential=client reason=first network=" + revokedNetworkId.String() + " revoked=2026-12-13T16:00:00Z verdict=before\n",
		"2026-12-13T16:30:00Z path=lease credential=client reason=first network=" + revokedNetworkId.String() + " revoked=2026-12-13T16:00:00Z verdict=after\n",
		"2026-12-13T16:30:00Z path=lease credential=client reason=first network=" + revokedNetworkId.String() + " revoked=2026-12-13T16:00:00Z verdict=issued-after\n",
		"2026-12-13T14:30:00Z path=lease credential=client reason=first root=" + revokedRootId.String() + " revoked=2026-12-13T14:00:00Z verdict=after\n",
		"2026-12-13T15:00:00Z path=api credential=session reason=sampled session=" + revokedSessionId.String() + " revoked=- verdict=unknown\n",
		"2026-12-17T01:00:00Z path=lease credential=client reason=first client=" + revokedClientId.String() + " revoked=2026-12-13T15:00:00.4Z verdict=after\n",
		"2026-12-16T23:59:59Z path=lease credential=client reason=first client=" + revokedClientId.String() + " revoked=2026-12-13T15:00:00.4Z verdict=after\n",
		"12 samples read, 1 of them without the key's tokens; 10 name one of 4 revoked ids: 6 after its revocation, 2 before it, 1 issued after a network's revocation, 1 with no revocation time\n",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("the audit does not print %q:\n%s", want, output)
		}
	}
	if strings.Count(output, "verdict=") != 10 {
		t.Errorf("the audit printed %d matches, want 10:\n%s", strings.Count(output, "verdict="), output)
	}
}

// The revoked list must read as ids with optional times; a line that does not
// is refused with its line number, before any sample is read.
func TestLogUncheckedAuditRefusesAnUnreadableRevokedList(t *testing.T) {
	t.Cleanup(server.Vault.PushSimpleResource(server.LogVaultResourceName, []byte("id_hash_key: "+base64.StdEncoding.EncodeToString(testingLogIdKey)+"\n")))
	directory := t.TempDir()
	for _, test := range []struct {
		revoked string
		want    string
	}{
		{revoked: "not-an-id\n", want: "line 1: \"not-an-id\" is not an id"},
		{revoked: "# header\n" + server.NewId().String() + " yesterday\n", want: "line 2:"},
		{revoked: server.NewId().String() + " 2026-12-13T15:00:00Z extra\n", want: "line 1: want an id and a revocation time"},
	} {
		revokedPath := filepath.Join(directory, "revoked.txt")
		if err := os.WriteFile(revokedPath, []byte(test.revoked), 0o600); err != nil {
			t.Fatal(err)
		}
		opts, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, []string{"log", "unchecked-audit", "--revoked=" + revokedPath}, "synthetic")
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		var stdout, stderr bytes.Buffer
		if code := logUncheckedAuditCommand(opts, strings.NewReader(""), &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), test.want) {
			t.Errorf("%q: exit %d: %s", test.revoked, code, stderr.String())
		}
	}
}
