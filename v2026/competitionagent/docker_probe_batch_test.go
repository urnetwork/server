//go:build linux

// A fixed synthetic Docker role exercises batching, per-query admission and
// fail-closed result assembly without opening a daemon or a production file.
package competitionagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// Separate fixture images and daemon digests catch cross-wired facts.
type dockerAuditFixture struct {
	hostContent []byte
	profile     *dockerEngineProfile
	queries     [][]string
	answers     []string
}

// The document has the same projected keys as a real protected host check.
func newDockerAuditFixture() dockerAuditFixture {
	postgres := "fixture.example/postgres@sha256:" + strings.Repeat("a", 64)
	redis := "fixture.example/redis@sha256:" + strings.Repeat("b", 64)
	return dockerAuditFixture{
		hostContent: []byte(`{"schema":1,"postgres_image":"` + postgres + `","redis_image":"` + redis + `"}`),
		profile: &dockerEngineProfile{Schema: Schema, Kind: "sim-latency-private-engine-profile/v1",
			BoundarySha256: strings.Repeat("c", 64), EngineSha256: strings.Repeat("d", 64)},
		queries: [][]string{
			{"version", "--format", "{{.Server.Version}}"},
			{"info", "--format", "{{.CgroupVersion}}"},
			{"info", "--format", "{{json .SecurityOptions}}"},
			{"image", "inspect", "--format", "{{.Id}}", postgres},
			{"image", "inspect", "--format", "{{.Id}}", redis},
		},
		answers: []string{"29.2.1\n", "2\n", "[\"name=userns\",\"name=seccomp\"]\n",
			"sha256:" + strings.Repeat("e", 64) + "\n", "sha256:" + strings.Repeat("f", 64) + "\n"},
	}
}

// The production collector sends exactly the five unchanged fixed queries.
func (self dockerAuditFixture) collect(ctx context.Context, t *testing.T) *dockerHostAudit {
	t.Helper()
	config := &Config{DockerSocketPath: "/synthetic/private/docker.sock"}
	client := &DockerClientConfig{DockerConfigurationDirectory: "/synthetic/protected/docker-client-config"}
	calls := 0
	audit, err := collectDockerHostAudit(ctx, self.hostContent, self.profile, func(_ context.Context, arguments []string) ([]byte, error) {
		if calls >= len(self.queries) || !reflect.DeepEqual(arguments, self.queries[calls]) {
			t.Fatalf("unexpected private Docker fact query %d: %v", calls, arguments)
		}
		if _, err := dockerProbeArguments(config, client, arguments); err != nil {
			t.Fatal("batch bypassed the single-query allowlist", err)
		}
		answer := self.answers[calls]
		calls++
		return []byte(answer), nil
	})
	if err != nil || calls != len(self.queries) {
		t.Fatalf("incomplete audit: calls=%d err=%v", calls, err)
	}
	return audit
}

// Each invocation observes actual fact changes; successes never seed a cache.
func TestDockerHostAuditBindsTheCompleteLiveTuple(t *testing.T) {
	fixture := newDockerAuditFixture()
	audit := fixture.collect(t.Context(), t)
	if audit.Schema != Schema || audit.Kind != "sim-latency-private-docker-host-audit/v1" ||
		audit.EngineProfile != fixture.profile || audit.HostCheckConfigurationSha256 != digestDockerBytes(fixture.hostContent) ||
		audit.ServerVersion != "29.2.1" || audit.CgroupVersion != "2" || string(audit.SecurityOptions) != `["name=userns","name=seccomp"]` ||
		audit.PostgresImage != fixture.queries[3][4] || audit.RedisImage != fixture.queries[4][4] ||
		audit.PostgresImageId+"\n" != fixture.answers[3] || audit.RedisImageId+"\n" != fixture.answers[4] {
		t.Fatalf("incorrect Docker fact tuple: %+v", audit)
	}
	fixture.answers[0] = "29.3.7\n"
	next := fixture.collect(t.Context(), t)
	if next.ServerVersion != "29.3.7" || audit.ServerVersion != "29.2.1" {
		t.Fatal("one observation reused or mutated another observation")
	}
}

// Even the first daemon query is refused for an ambiguous or mutable image.
func TestDockerHostAuditRefusesUnpinnedInputsBeforeQueries(t *testing.T) {
	fixture := newDockerAuditFixture()
	for _, content := range [][]byte{
		[]byte(`{"schema":1,"postgres_image":"latest","redis_image":"mutable-tag"}`),
		[]byte(strings.Replace(string(fixture.hostContent), `"redis_image":`, `"redis_image":"latest","redis_image":`, 1)),
		[]byte(strings.Replace(string(fixture.hostContent), `"redis_image":`, `"Redis_Image":`, 1)),
	} {
		result, err := collectDockerHostAudit(t.Context(), content, fixture.profile, func(context.Context, []string) ([]byte, error) {
			t.Fatal("invalid audit input reached a daemon query")
			return nil, nil
		})
		if err == nil || result != nil {
			t.Fatal("accepted an invalid private Docker input")
		}
	}
}

// A missing, canceled or malformed fact never returns earlier successful facts.
func TestDockerHostAuditRefusesPartialResults(t *testing.T) {
	for _, failure := range []string{"query", "canceled", "options", "digest"} {
		fixture := newDockerAuditFixture()
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		sentinel := errors.New("synthetic lookup failure")
		audit, err := collectDockerHostAudit(ctx, fixture.hostContent, fixture.profile, func(_ context.Context, _ []string) ([]byte, error) {
			call := calls
			calls++
			if call == 2 {
				switch failure {
				case "query":
					return nil, sentinel
				case "options":
					return json.RawMessage(`{"security_options":[]}`), nil
				}
			}
			if call == 4 {
				switch failure {
				case "canceled":
					cancel()
				case "digest":
					return []byte("not-a-content-digest\n"), nil
				}
			}
			return []byte(fixture.answers[call]), nil
		})
		cancel()
		if err == nil || audit != nil || failure == "query" && (!errors.Is(err, sentinel) || calls != 3) ||
			failure == "canceled" && !errors.Is(err, context.Canceled) || failure == "options" && calls != 3 {
			t.Fatalf("failed audit returned authority: failure=%s calls=%d audit=%+v err=%v", failure, calls, audit, err)
		}
	}
}

// A protected generation must still hold after all five live reads. No
// bytes, not even a partial response, may be published before that check.
func TestDockerHostAuditClosesProtectedGenerationBeforePublishing(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		wantReads  int
		wantCloses int
	}{
		{name: "stable", wantReads: 5, wantCloses: 1},
		{name: "changed role", wantReads: 5, wantCloses: 1},
		{name: "changed client", wantReads: 5, wantCloses: 1},
		{name: "changed profile", wantReads: 5, wantCloses: 1},
		{name: "invalid pinned file", wantReads: 5, wantCloses: 1},
		{name: "canceled at last read", wantReads: 5},
		{name: "canceled during close", wantReads: 5, wantCloses: 1},
		{name: "failed read", wantReads: 3},
		{name: "missing close"},
		{name: "oversized response", wantReads: 5},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture := newDockerAuditFixture()
			opening := dockerHostAuditGeneration{roleSha256: strings.Repeat("1", 64), profile: *fixture.profile,
				client: DockerClientConfig{Schema: Schema, DockerConfigurationDirectory: "/synthetic/protected/docker-client-config"}}
			closing := opening
			var output bytes.Buffer
			var reads, closes int
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			query := func(_ context.Context, arguments []string) ([]byte, error) {
				if reads >= len(fixture.queries) || !reflect.DeepEqual(arguments, fixture.queries[reads]) || closes != 0 || output.Len() != 0 {
					t.Fatalf("unexpected Docker read %d before publication: %v", reads, arguments)
				}
				answer := fixture.answers[reads]
				reads++
				if reads == 3 {
					switch scenario.name {
					case "changed role":
						closing.roleSha256 = strings.Repeat("2", 64)
					case "changed client":
						closing.client.DockerConfigurationDirectory += "-changed"
					case "changed profile":
						closing.profile.EngineSha256 = strings.Repeat("3", 64)
					case "failed read":
						return nil, errors.New("synthetic Docker query failure")
					}
				}
				if reads == len(fixture.queries) && scenario.name == "canceled at last read" {
					cancel()
				}
				return []byte(answer), nil
			}
			observe := func(context.Context) (dockerHostAuditGeneration, error) {
				if reads != len(fixture.queries) || closes != 0 || output.Len() != 0 {
					t.Fatalf("closing check out of order: reads=%d closes=%d bytes=%d", reads, closes, output.Len())
				}
				closes++
				switch scenario.name {
				case "invalid pinned file":
					return dockerHostAuditGeneration{}, errors.New("synthetic pinned-file digest mismatch")
				case "canceled during close":
					cancel()
				}
				return closing, nil
			}
			if scenario.name == "missing close" {
				observe = nil
			}
			maximum := DefaultAgentSettings().DiagnosticBytes
			if scenario.name == "oversized response" {
				maximum = 16
			}
			err := writeDockerHostAudit(ctx, opening, fixture.hostContent, query, observe, maximum, &output)
			if reads != scenario.wantReads || closes != scenario.wantCloses {
				t.Fatalf("wrong Docker read/close count: reads=%d closes=%d err=%v", reads, closes, err)
			}
			if scenario.name != "stable" {
				if err == nil || output.Len() != 0 {
					t.Fatalf("failed audit emitted positive output: err=%v bytes=%d", err, output.Len())
				}
				if ctx.Err() != nil && !errors.Is(err, context.Canceled) {
					t.Fatalf("did not preserve canceled audit: %v", err)
				}
				return
			}
			var audit dockerHostAudit
			if err != nil || decodeStrict(output.Bytes(), &audit) != nil || audit.EngineProfile == nil || *audit.EngineProfile != opening.profile ||
				audit.HostCheckConfigurationSha256 != digestDockerBytes(fixture.hostContent) || audit.RedisImageId+"\n" != fixture.answers[4] {
				t.Fatalf("stable generation did not return the complete audit: err=%v bytes=%d", err, output.Len())
			}
		})
	}
}
