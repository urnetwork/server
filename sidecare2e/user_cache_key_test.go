//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-8's direct half: the routing key the gateway gives a provider in place of a harness's own. ur installs the
// gateway for Codex; a stand-in executable named codex asks the installed profile's command for its key, as Codex does,
// so the gateway binds a living process; and the pinned release's recorded request goes out on that key.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance"
)

// A harness's system text, past the shortest prefix any of the providers keeps.
var userCache8Head = "You are a coding agent in /work/example.\n" + strings.Repeat("Read the fixture's notes in order before you answer Dana. ", 200)

// The pinned Codex release's recorded sessions.
func userCache8Transcript(t *testing.T) *conformance.Transcript {
	t.Helper()
	locate := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "github.com/urnetwork/sidecar")
	locate.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	directory, err := locate.Output()
	if err != nil {
		t.Fatalf("locate the recorded Codex requests: %v", err)
	}
	transcripts, err := conformance.LoadTranscripts(filepath.Join(strings.TrimSpace(string(directory)), "sidecartest", "conformance", "testdata"), conformance.HarnessCodex)
	if err != nil {
		t.Fatal(err)
	}
	transcript := conformance.TranscriptOfRole(transcripts, conformance.TranscriptRoleCurrent)
	if transcript == nil || len(transcript.Sessions) == 0 || len(transcript.Sessions[0].Requests) == 0 {
		t.Fatal("the current Codex release has no recorded request")
	}
	return transcript
}

// The recorded first request on model as the count-th of one conversation, and the cache key Codex wrote in it.
func userCache8CodexBody(t testing.TB, transcript *conformance.Transcript, model string, count int) (json.RawMessage, string) {
	t.Helper()
	body := map[string]any{}
	if err := json.Unmarshal(transcript.Sessions[0].Requests[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	key, _ := body["prompt_cache_key"].(string)
	input, _ := body["input"].([]any)
	if key == "" || len(input) != 2 {
		t.Fatal("the recorded Codex request has no cache key of its own")
	}
	body["model"] = model
	input[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] = userCache8Head
	for step := 1; step < count; step++ {
		input = append(input,
			map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": fmt.Sprintf("Step %d is done.", step)}}},
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": fmt.Sprintf("Go on with step %d.", step+1)}}})
	}
	body["input"] = input
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return encoded, key
}

// Dana's Codex as the gateway sees it: a process named codex that runs its profile's credential command as its child.
type userCache8Codex struct {
	transcript *conformance.Transcript
	profile    *userGatewayProfile
	cmd        *exec.Cmd
	input      io.WriteCloser
	output     *bufio.Reader
	session    string
	// The conversation's requests so far, by model.
	counts map[string]int
}

// Installs the gateway for Codex on model from a terminal, acknowledging what it asks to.
func installUserCache8Codex(t testing.TB, ctx context.Context, cli *userGatewayCli, model string) {
	t.Helper()
	cli.confirm(t, ctx, "set the models key?", "models", "set", "--harness=codex", "--tier=model", model)
	(&userGateDesk{t: t, ctx: ctx, cli: cli}).installGateway("codex")
}

// Gives the close what ur's status shows on device, which must name each of harnesses.
func showUserCache8Status(t testing.TB, ctx context.Context, closing *caseClose, cli *userGatewayCli, device string, harnesses ...string) {
	t.Helper()
	output, err := cli.command(ctx, cli.executable, "gateway", "status", "--json").Output()
	if err != nil {
		t.Fatalf("ur gateway status: %v", err)
	}
	const what = "ur gateway status"
	closing.Screens().Showed(device, what, string(output))
	closing.Screens().Says(device, what, harnesses...)
}

// Starts Codex on its installed profile, in the conversation session.
func startUserCache8Codex(t testing.TB, ctx context.Context, cli *userGatewayCli, transcript *conformance.Transcript, session string) *userCache8Codex {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nwhile read -r word; do \"$@\"; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	self := &userCache8Codex{transcript: transcript, session: session, counts: map[string]int{},
		profile: readUserGatewayProfile(t, filepath.Join(cli.home, ".codex", "ur.config.toml"))}
	self.cmd = cli.command(ctx, path, append([]string{self.profile.command}, self.profile.args...)...)
	self.cmd.Stderr = os.Stderr
	input, err := self.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := self.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	self.input, self.output = input, bufio.NewReader(output)
	if err := self.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// the stand-in ends when its input does, however the case ends
	t.Cleanup(func() { input.Close() })
	return self
}

// Sends Codex's next request of its conversation on model and returns the key it wrote in it.
func (self *userCache8Codex) call(t testing.TB, ctx context.Context, model string) string {
	t.Helper()
	self.counts[model]++
	body, key := userCache8CodexBody(t, self.transcript, model, self.counts[model])
	replay := *self.transcript
	replay.Sessions = []*conformance.TranscriptSession{{Id: self.session, Requests: []*conformance.TranscriptRequest{{
		Name: fmt.Sprintf("%s call %d", model, self.counts[model]), Body: body,
		Expect: &conformance.TranscriptExpect{Status: http.StatusOK, Output: []string{"message"}},
	}}}}
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	report, err := conformance.Run(ctx, &replay, &conformance.Target{
		// the manifest's path carries the version the profile's base URL ends in
		BaseUrl: strings.TrimSuffix(self.profile.baseUrl, "/v1"),
		Client:  &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		Token: func(context.Context, *conformance.TranscriptSession) (string, error) {
			if _, err := io.WriteString(self.input, "key\n"); err != nil {
				return "", err
			}
			line, err := self.output.ReadString('\n')
			if err == nil && !strings.HasPrefix(line, sidecar.GatewayTokenPrefix) {
				err = fmt.Errorf("the profile's command answered no gateway token")
			}
			return strings.TrimSpace(line), err
		},
	})
	if err != nil {
		t.Fatalf("Codex's call %d on %s: %v", self.counts[model], model, err)
	}
	if !report.Passed() {
		t.Fatalf("Codex's call %d on %s: %v", self.counts[model], model, report.Failures())
	}
	return key
}

// Ends the process, which ends its run.
func (self *userCache8Codex) end(t testing.TB) {
	t.Helper()
	self.input.Close()
	if err := self.cmd.Wait(); err != nil {
		t.Fatalf("end Codex: %v", err)
	}
}

// Dana's and Bo's Codex send the same recorded request to a provider on an account they share, on a model of each kind
// that takes a routing key. The provider gets a key of each member's run, and never Codex's.
func TestE2eUserCache8Direct(t *testing.T) {
	requireUserSdkFixture(t)
	stock := readUserCacheStockRun(t, "CACHE-8")
	closing := newUserCacheClose(t, stock)
	transcript := userCache8Transcript(t)
	keyed := func(cache *protocol.InferCatalogCache) *protocol.InferCatalogCache {
		cache.RoutingKey = protocol.InferCatalogCacheRoutingKey_INFER_CATALOG_CACHE_ROUTING_KEY_PROMPT_CACHE_KEY
		return cache
	}
	older := &userCacheFormsModel{id: "gpt-5-fixture", family: "synthetic-o", api: sidecar.InferApiChatCompletions, cache: keyed(userCacheFormsAutomatic())}
	newer := &userCacheFormsModel{id: "gpt-5.6-fixture", family: "synthetic-o", api: sidecar.InferApiResponses,
		cache: keyed(userCacheFormsMarked(map[time.Duration]int64{30 * time.Minute: 125}))}
	models := []*userCacheFormsModel{older, newer}
	respond := func(*computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
		return &computetest.FakeInferenceTurn{Deltas: []string{"The step is done."}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 8}}
	}
	executable := buildUserGatewayUr(t)
	runUserCacheFormsCase(t, newUserCacheFormsSeller(models, respond), time.Time{}, func(ctx context.Context, world *userCacheFormsWorld) {
		t := world.t
		// by run and model
		keys := map[string]string{}
		check := func(run string, model *userCacheFormsModel, codexKey string, session string) {
			call := world.provider.Calls()[len(world.provider.Calls())-1]
			if call.DeclaredModel != model.id || call.State != computetest.FakeInferenceCallFinished {
				t.Fatalf("%s's call reached %s and ended as %s", run, call.DeclaredModel, call.State)
			}
			request := readUserCacheFormsRequest(t, model.api, call.Body)
			key := ""
			if err := json.Unmarshal(request.members["prompt_cache_key"], &key); err != nil {
				t.Fatalf("%s's call on %s carries no routing key: %v", run, model.id, err)
			}
			at := bytes.Index(call.Body, []byte("[ur:"))
			if at < 0 {
				t.Fatalf("%s's call on %s carries no salt", run, model.id)
			}
			line, _, _ := bytes.Cut(call.Body[at:], []byte("]"))
			if want, err := sidecar.InferCacheSaltRoutingKey(string(line) + "]"); err != nil || key != want {
				t.Fatalf("%s's routing key on %s is not its run's: %q, %v", run, model.id, key, err)
			}
			for _, own := range []string{codexKey, session} {
				if key == own || bytes.Contains(call.Body, []byte(own)) {
					t.Fatalf("%s's call on %s carries Codex's own %s", run, model.id, own)
				}
			}
			if before, ok := keys[run]; ok && before != key {
				t.Fatalf("%s's run has two routing keys", run)
			}
			keys[run] = key
		}
		people, billed := []*userCacheFormsDevice{}, map[*userCacheFormsDevice][]*computetest.FakeInferenceCall{}
		for _, name := range []string{"dana", "bo"} {
			device, earlier := newUserCacheFormsDevice(t, ctx, world, name+"-cache-key"), len(world.provider.Calls())
			people = append(people, device)
			cli := newUserGatewayCli(t, ctx, executable, device.device.Sidecar(), device.Router)
			installUserCache8Codex(t, ctx, cli, newer.name())
			// a conversation each: a process that names an earlier one's session carries on its run
			for run, session := range map[string]string{
				name + "'s first":  "3f6ab3ac-84d2-4f05-a511-000000000082",
				name + "'s second": "3f6ab3ac-84d2-4f05-a511-000000000083",
			} {
				stock.at(uint64(len(keys)), 4, func() { world.cut(ctx, run+" run", people...) })
				codex := startUserCache8Codex(t, ctx, cli, transcript, session)
				for _, model := range []*userCacheFormsModel{older, newer, older, newer} {
					check(run, model, codex.call(t, ctx, model.name()), session)
				}
				codex.end(t)
			}
			showUserCache8Status(t, ctx, closing, cli, name, "codex")
			billed[device] = world.provider.Calls()[earlier:]
			if len(billed[device]) != 8 {
				t.Fatalf("%s's two runs made %d calls", name, len(billed[device]))
			}
			device.requireRecord(t, ctx, len(billed[device]))
		}
		distinct := map[string]bool{}
		for _, key := range keys {
			distinct[key] = true
		}
		if len(distinct) != 4 {
			t.Fatalf("four runs of two members share routing keys: %d are distinct", len(distinct))
		}
		if refused := world.provider.Refusals(); len(refused) != 0 {
			t.Fatalf("the seller refused %d requests, the first %+v", len(refused), refused[0])
		}
		world.checkCharges(ctx, billed)
		const reason = "Codex's own terminal alone shows its conversation, and the stand-in for it has none"
		world.requirePrivate(closing, map[string]string{"a head": "Read the fixture's notes in order", "a prompt": "Go on with step", "an answer": "The step is done."},
			map[string]string{"a head": reason, "a prompt": reason, "an answer": reason})
		closing.finish(ctx, t)
		stock.finish(t)
	})
}
