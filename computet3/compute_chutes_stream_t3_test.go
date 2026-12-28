//go:build sidecar_pending && sidecar_testhooks

// Chutes as compute_gamma.yml opens it (computeservice's ChutesGammaAuthority) on the installed host, the private
// PostgreSQL and the ledger's real Redis scripts: closed until its gate is recorded, a call settled by what was made of
// its answer (owner decision 1283), a refused one given back, one nobody can settle given up a day later, and the hourly
// balance taking in what was served. The provider is synthetic; its answers have Chutes' published form.
package computet3

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
)

// What the synthetic Chutes answers the next call with: status alone, or a stream of text that ends whole or breaks off;
// status 0 is a connection that ends without an answer.
type computeT3ChutesStream struct {
	status int
	text   string
	breaks bool
	// the account's units held when the last call came in
	held int64
}

// One call on the invoke route: both holds stand and the operation is marked as sent before it comes in, and it asks for
// the counts.
func (self *computeT3ChutesStream) invoke(t3 *computeT3, req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	envelope, err := io.ReadAll(req.Body)
	if err != nil || string(envelope) != "sealed" || req.Header.Get("X-E2E-Stream") != "true" ||
		req.Header.Get("X-E2E-Path") != "/v1/chat/completions" || req.Header.Get("X-E2EE-Usage-Passthrough") != "true" {
		return nil, fmt.Errorf("unexpected sealed request: %v %v", err, req.Header)
	}
	self.held = t3.queryInt(`SELECT held_units FROM compute_usdc_account`)
	if t3.queryInt(`SELECT COUNT(*) FROM compute_tee_grant WHERE dispatched AND finished IS NULL`) != 1 {
		t3.t.Error("a call came in before its operation was marked as sent")
	}
	if self.status == 0 {
		return nil, errors.New("the connection ended")
	}
	var body io.Reader = strings.NewReader(self.text)
	if self.breaks {
		body = io.MultiReader(body, &computeT3BrokenBody{})
	}
	return &http.Response{Request: req, StatusCode: self.status, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(body)}, nil
}

// The rest of an answer whose connection ended.
type computeT3BrokenBody struct{}

func (self *computeT3BrokenBody) Read([]byte) (int, error) {
	return 0, io.ErrUnexpectedEOF
}

// An answer of output tokens to a prompt of 100: Chutes' running count before each piece.
func computeT3ChutesAnswer(output int) string {
	piece := base64.StdEncoding.EncodeToString(make([]byte, 280))
	text := "data: {\"e2e_init\": \"AAAA\"}\n\n"
	for count := 1; count <= output; count += 1 {
		text += fmt.Sprintf("data: {\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":%d,\"total_tokens\":%d}}\n\ndata: {\"e2e\": %q}\n\n", count, 100+count, piece)
	}
	return text
}

func TestComputeTeeChutesStreamHost(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		service := newComputeT3GammaService(t, 1_000_000_000, "usage: stream")
		chutes := &computeT3ChutesStream{}
		world := &computeT3Tee{ledger: newComputeT3Direct(t3), gamma: service, stream: chutes}
		world.ledger.fund(10_000_000)
		engine, client := world.install(t)
		service.waitForHour(t)

		held := func() int64 { return t3.queryInt(`SELECT held_units FROM compute_usdc_account`) }
		unreflected := func() int64 { return t3.queryInt(`SELECT unreflected_units FROM compute_usdc_account`) }
		call := func() *sidecar.ComputeTeeInvokeTestArgs {
			return &sidecar.ComputeTeeInvokeTestArgs{Model: "chutes-test-model-27b-low", RequestId: sidecar.NewId(), AgentId: &world.ledger.agentId,
				CatalogVersion: 1, InstanceId: "first", Nonce: "same", MaxInputTokens: 1, MaxOutputTokens: 1, Stream: true, Envelope: []byte("sealed")}
		}
		prepare := func(args *sidecar.ComputeTeeInvokeTestArgs) error {
			_, err := client.Prepare(t3.ctx, args.Model, args.RequestId, args.AgentId, 1)
			return err
		}
		// the synthetic provider gives the same two nonces at each ask, and each is good for one grant
		forgetGrants := func() { t3.mustExec(`DELETE FROM compute_tee_grant WHERE finished IS NOT NULL OR op_key IS NULL`) }

		// the file, the signer and a fresh balance alone sell nothing: no real call is recorded
		args := call()
		var refusal *sidecar.ComputeServiceError
		if err := prepare(args); !errors.As(err, &refusal) || refusal.Code != string(computeservice.ComputeRefusalCapacity) || world.providerReads != 0 {
			t.Fatalf("Chutes was open before its gate: %v, %d reads", err, world.providerReads)
		}
		gate, _ := computeservice.ComputeProviderGateOf(computeservice.ComputeProviderIdChutes)
		store := computeservice.NewComputeProviderStore(t3.db, nil)
		record := func(passed bool) {
			t.Helper()
			if _, err := store.RecordGate(t3.ctx, computeservice.ComputeProviderIdChutes, &computeservice.ComputeProviderGateResult{
				Gate: gate, Passed: passed, By: "operator"}, service.clock.Now()); err != nil {
				t.Fatal(err)
			}
			service.clock.Advance(11 * time.Second)
		}
		record(true)

		// a refusal gives both holds back, and the same request runs on its next grant, settled at the catalog's prices for
		// the person and without the markup on the account
		if err := prepare(args); err != nil {
			t.Fatal(err)
		}
		chutes.status = http.StatusTooManyRequests
		reply, err := client.Invoke(t3.ctx, args)
		if err != nil || reply.Refused != http.StatusTooManyRequests || reply.ChargeId != nil || chutes.held != 1167 || held() != 0 || unreflected() != 0 {
			t.Fatalf("a refused call: %v %+v, %d held then, %d now", err, reply, chutes.held, held())
		}
		chutes.status, chutes.text = http.StatusOK, computeT3ChutesAnswer(40)
		args.Nonce = "second"
		reply, err = client.Invoke(t3.ctx, args)
		if err != nil || reply.ReadError != nil || string(reply.Answer) != chutes.text || reply.ChargeId == nil || reply.Usage.InputTokens != 100 ||
			reply.Usage.OutputTokens != 40 || reply.Usage.ChargeNanoUsd != 180 || held() != 0 || unreflected() != 150 {
			t.Fatalf("a whole answer: %v %+v, %d held, %d unreflected", err, reply, held(), unreflected())
		}

		// an answer that Chutes itself broke off costs nothing (ComputeTeeBrokerSettings.ChargeBrokenOff), and both holds go
		// back at once
		forgetGrants()
		args = call()
		if err := prepare(args); err != nil {
			t.Fatal(err)
		}
		chutes.text, chutes.breaks = computeT3ChutesAnswer(7), true
		reply, err = client.Invoke(t3.ctx, args)
		if err != nil || reply.Refused != 0 || string(reply.Answer) != chutes.text || reply.ChargeId != nil || reply.Usage != nil || held() != 0 || unreflected() != 150 {
			t.Fatalf("a broken answer: %v %+v, %d held, %d unreflected", err, reply, held(), unreflected())
		}

		// the next hour's balance has taken in what was served by then
		service.clock.Advance(time.Hour)
		service.waitForHour(t)
		if unreflected() != 0 {
			t.Fatalf("%d units served an hour ago are still set against the balance", unreflected())
		}

		// a call that got no answer may have run: it stays held, and is given up at no charge a day later
		client = world.signIn()
		forgetGrants()
		args = call()
		if err := prepare(args); err != nil {
			t.Fatal(err)
		}
		chutes.status, chutes.breaks = 0, false
		reply, err = client.Invoke(t3.ctx, args)
		if err != nil || reply.ChargeId != nil || reply.Refused != 0 || held() != 1167 {
			t.Fatalf("a call without an answer: %v %+v, %d held", err, reply, held())
		}
		if err := engine.RecoverTeeCharges(t3.ctx); err == nil && t3.queryInt(`SELECT COUNT(*) FROM compute_tee_grant WHERE finished IS NOT NULL AND dispatched`) != 0 {
			t.Fatal("a call that may have run was given up at once")
		}
		service.clock.Advance(24*time.Hour + time.Minute)
		// the host's own recovery runs at each minute of that day too, so either of the two gives the call up
		until := time.Now().Add(time.Minute)
		for engine.RecoverTeeCharges(t3.ctx) != nil || held() != 0 {
			if time.Now().After(until) {
				t.Fatalf("a day later %d units are still held", held())
			}
			time.Sleep(50 * time.Millisecond)
		}
		if unreflected() != 0 {
			t.Fatal("a call nobody could settle was charged")
		}

		// a gate that failed since closes Chutes again
		record(false)
		client = world.signIn()
		if err := prepare(call()); !errors.As(err, &refusal) || refusal.Code != string(computeservice.ComputeRefusalCapacity) {
			t.Fatalf("Chutes is open after its gate failed: %v", err)
		}
	})
}
