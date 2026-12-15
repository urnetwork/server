//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Both ordinary Codex sessions use the same installed profile and local model.
// Each request must finish with its own scripted answer and response ID.
func TestE2eUserGate3ConcurrentLocalSessions(t *testing.T) {
	executable := os.Getenv("UR_GATEWAY_FIXTURE_CLI")
	if !filepath.IsAbs(executable) {
		t.Fatal("UR_GATEWAY_FIXTURE_CLI must point to the pinned absolute CLI path")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-gateway-sessions", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		gatewaySessionRecords(t, ctx, world, network)

		cases := []struct{ session, prompt, answer string }{
			{"fixture-garden", "Name the flower in the fixture garden.", "The fixture garden contains a tulip."},
			{"fixture-kitchen", "Name the fruit in the fixture kitchen.", "The fixture kitchen contains a pear."},
		}
		turns := make([]*computetest.ScriptedTurn, len(cases))
		for i, sample := range cases {
			stall := computetest.NewScriptedStall(0)
			defer stall.Release()
			turns[i] = &computetest.ScriptedTurn{
				Match: &computetest.ScriptedMatch{Model: computetest.ScriptedModelDefaultName, UserText: sample.prompt},
				Text:  []string{sample.answer},
				Usage: &sidecar.InferUsage{InputTokens: 13, OutputTokens: 9},
				Stall: stall,
			}
		}
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: turns})
		if err != nil {
			t.Fatal(err)
		}
		router, err := model.Router(nil)
		if err != nil {
			t.Fatal(err)
		}
		cli := newUserGatewayCli(t, ctx, executable, network.Owner().Sidecar(), router)
		cli.confirm(t, ctx, "set the models key?", "models", "set", "--harness=codex", "--tier=model", computetest.ScriptedModelDefaultName)
		cli.confirm(t, ctx, "write these changes", "install-harness", "codex", "--gateway")
		profile := readUserGatewayProfile(t, filepath.Join(cli.home, ".codex", "ur.config.toml"))
		endpoint, err := url.Parse(profile.baseUrl)
		if err != nil || endpoint.Scheme != "http" || endpoint.Path != "/v1" || endpoint.User != nil ||
			endpoint.RawQuery != "" || endpoint.Fragment != "" || !net.ParseIP(endpoint.Hostname()).IsLoopback() ||
			profile.command != executable || profile.model != computetest.ScriptedModelDefaultName {
			t.Fatal("the installed profile did not point to the pinned loopback model")
		}

		type result struct {
			answer, responseID string
			err                error
		}
		results := make([]chan result, len(cases))
		requests := make([]*http.Request, len(cases))
		for i, sample := range cases {
			output, err := cli.command(ctx, profile.command, profile.args...).Output()
			if err != nil {
				t.Fatalf("obtain the installed credential for session %d: %v", i, err)
			}
			token := strings.TrimSpace(string(output))
			if !strings.HasPrefix(token, sidecar.GatewayTokenPrefix) || strings.ContainsAny(token, " \r\n\t") {
				t.Fatal("the credential command did not return one local token")
			}
			body := fmt.Sprintf(`{"model":%q,"store":false,"stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}]}`, profile.model, sample.prompt)
			request, err := http.NewRequest(http.MethodPost, profile.baseUrl+"/responses", strings.NewReader(body))
			if err != nil {
				t.Fatal("construct the loopback Responses request")
			}
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "text/event-stream")
			request.Header.Set("Session-Id", sample.session)
			request.Header.Set("Authorization", "Bearer "+token)
			requests[i] = request
			results[i] = make(chan result, 1)
		}
		transport := &http.Transport{}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
		requestCtx, stopRequests := context.WithTimeout(ctx, 20*time.Second)
		var pending sync.WaitGroup
		defer func() {
			stopRequests()
			pending.Wait()
		}()
		for i, request := range requests {
			pending.Add(1)
			go func(request *http.Request, output chan<- result) {
				defer pending.Done()
				answer, responseID, err := readGatewayConcurrentTurn(client, request)
				output <- result{answer, responseID, err}
			}(request.WithContext(requestCtx), results[i])
		}
		for i, turn := range turns {
			select {
			case <-turn.Stall.Reached():
			case result := <-results[i]:
				t.Fatalf("session %d completed before both model turns were active: %v", i, result.err)
			case <-requestCtx.Done():
				t.Fatalf("both model turns did not become active: %v", requestCtx.Err())
			}
		}
		for _, turn := range turns {
			turn.Stall.Release()
		}
		responseIDs := make(map[string]bool)
		for i, sample := range cases {
			select {
			case result := <-results[i]:
				if result.err != nil || result.answer != sample.answer || responseIDs[result.responseID] {
					t.Fatalf("session %d did not receive its own completed turn: %v", i, result.err)
				}
				responseIDs[result.responseID] = true
			case <-requestCtx.Done():
				t.Fatalf("session %d did not complete: %v", i, requestCtx.Err())
			}
		}
		calls := model.Calls()
		if len(calls) != len(cases) || model.Remaining() != 0 {
			t.Fatal("the local model did not consume exactly the two fixture prompts")
		}
		var sharedRun sidecar.Id
		for i, call := range calls {
			if call.Err != nil || call.Request.RunId == nil || call.Request.Binding == nil ||
				call.Request.Binding.Handle != "" || *call.Request.RunId == (sidecar.Id{}) {
				t.Fatal("a local call did not use the installed profile's unbound grant")
			}
			if i == 0 {
				sharedRun = *call.Request.RunId
			} else if *call.Request.RunId != sharedRun {
				t.Fatal("the installed profile's unbound calls did not share the grant's run")
			}
		}
		t.Log("Both ordinary local streams overlapped and retained their own answer and response ID within the shared unbound run.")
	})
}

func readGatewayConcurrentTurn(client *http.Client, request *http.Request) (string, string, error) {
	response, err := client.Do(request)
	if err != nil {
		return "", "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("Responses returned HTTP %d", response.StatusCode)
	}
	return readGatewayConcurrentTurnBody(response.Body)
}

func readGatewayConcurrentTurnBody(body io.Reader) (string, string, error) {
	var answer strings.Builder
	var responseID, completedText string
	lines := bufio.NewScanner(body)
	for lines.Scan() {
		data, ok := strings.CutPrefix(lines.Text(), "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var event struct {
			Type     string `json:"type"`
			Delta    string `json:"delta"`
			Response struct {
				ID     string `json:"id"`
				Output []struct {
					Type    string `json:"type"`
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
				} `json:"output"`
			} `json:"response"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return "", "", fmt.Errorf("decode a local Responses frame: %w", err)
		}
		switch event.Type {
		case "response.output_text.delta":
			answer.WriteString(event.Delta)
		case "response.completed":
			if responseID != "" || len(event.Response.Output) != 1 ||
				event.Response.Output[0].Type != "message" || len(event.Response.Output[0].Content) != 1 ||
				event.Response.Output[0].Content[0].Type != "output_text" {
				return "", "", fmt.Errorf("the local Responses stream did not produce one completed text item")
			}
			responseID = event.Response.ID
			completedText = event.Response.Output[0].Content[0].Text
		}
	}
	if err := lines.Err(); err != nil {
		return "", "", err
	}
	if responseID == "" || completedText != answer.String() {
		return "", "", fmt.Errorf("the local Responses stream did not complete")
	}
	return answer.String(), responseID, nil
}
