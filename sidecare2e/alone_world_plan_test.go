//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_plan_test.go -- the company whose plan a person pays for already (T23, T61; COMPUTE 30). It is made up: the journeys'
// policy names it where a release's names ChatGPT, with the release's other values, and no account of anybody is behind it.
//
//	auth.chatgpt.plan.example  registers a device, asks the person, gives, renews and ends a login (computetest's issuer)
//	api.chatgpt.plan.example   the plan's models, and its answers from the journey's script (alone_world_model_test.go)
//
// Whether a build signs in to a plan at all is its own (sidecar's PlanSettings.SignInOn), and nothing here changes it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	alonePlanSignInHost = "auth.chatgpt.plan.example"
	alonePlanApiHost    = "api.chatgpt.plan.example"
	alonePlanModel      = "journey-plan-1"
	// the name of the plan's asks in the script's record, where a person's own key has its name
	alonePlanKey = "plan"
)

// The company's names in the container, beside aloneServiceNames.
var alonePlanHosts = []string{alonePlanSignInHost, alonePlanApiHost}

// Puts the made-up company where the release's policy has the real one.
func alonePlanPolicy(t testing.TB, document *sidecar.ComputePolicy) {
	t.Helper()
	plans := []*sidecar.PlanDefinition{}
	if err := json.Unmarshal(document.Plans, &plans); err != nil {
		t.Fatal(err)
	}
	for _, plan := range plans {
		if plan.Id != sidecar.PlanIdChatGpt {
			t.Fatalf("the release's policy names a plan that has no company here: %s", plan.Id)
		}
		plan.Hosts = sidecar.PlanHosts{Issuer: "https://" + alonePlanSignInHost, Api: "https://" + alonePlanApiHost}
		plan.SignIn.ClientId = "journeys-browser-registration"
		// those that this issuer knows
		plan.SignIn.Scopes = []string{"openid", "profile", "email", "offline_access", "fixture_plan"}
	}
	encoded, err := json.Marshal(plans)
	if err != nil {
		t.Fatal(err)
	}
	document.Plans = encoded
}

// How a plan says that its limit is reached.
func alonePlanLimitCode(policy *sidecar.ComputePolicy) (string, error) {
	plans := []*sidecar.PlanDefinition{}
	if err := json.Unmarshal(policy.Plans, &plans); err != nil {
		return "", err
	}
	for _, plan := range plans {
		if plan.Id == sidecar.PlanIdChatGpt && len(plan.Errors.Limit) != 0 {
			return plan.Errors.Limit[0], nil
		}
	}
	return "", errors.New("the policy names no code for a plan's limit")
}

type alonePlan struct {
	model  *aloneModel
	issuer *computetest.FakePlanIssuer
	// the issuer's own service, behind the container's name for it
	pages     http.Handler
	limitCode string

	stateLock sync.Mutex
	// the person of each device that registered: whoever sits at it
	persons []string
	// by the talk's word: until when the plan answers nothing, and the login that asked last
	limits map[string]time.Time
	logins map[string]string
}

func newAlonePlan(t testing.TB, model *aloneModel, policy *sidecar.ComputePolicy, internet *aloneServices) *alonePlan {
	t.Helper()
	issuer, err := computetest.NewFakePlanIssuer(&computetest.FakePlanIssuerArgs{Kind: computetest.FakePlanChatGpt, Clock: sidecar.RealClock{}, Seed: alonePolicySeed})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(issuer.Close)
	self := &alonePlan{model: model, issuer: issuer, limits: map[string]time.Time{}, logins: map[string]string{}}
	if self.limitCode, err = alonePlanLimitCode(policy); err != nil {
		t.Fatal(err)
	}
	self.pages = &httputil.ReverseProxy{Transport: issuer.HttpClient().Transport, Rewrite: func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme, r.Out.URL.Host = "https", alonePlanSignInHost
	}}
	internet.services[alonePlanSignInHost] = http.HandlerFunc(self.serveSignIn)
	internet.services[alonePlanApiHost] = http.HandlerFunc(self.serveApi)
	return self
}

// The sign-in, its page answered by the person who opened it: opening it is their yes, since the journey asked them before.
func (self *alonePlan) serveSignIn(w http.ResponseWriter, r *http.Request) {
	address := "https://" + alonePlanSignInHost + r.URL.Path
	switch {
	case r.Method == http.MethodPost && address == self.issuer.RegistrationEndpoint():
		self.register(w, r)
	case r.Method == http.MethodGet && address == self.issuer.AuthorizationEndpoint():
		person := self.personOf(r.URL.Query().Get("client_id"))
		if person == "" {
			http.Error(w, "no device registered this client", http.StatusBadRequest)
			return
		}
		redirect, err := self.issuer.SignIn(r.Context(), address+"?"+r.URL.RawQuery, &computetest.FakeOauthConsent{User: person})
		if err != nil || redirect.Url == "" {
			http.Error(w, fmt.Sprintf("the sign-in isn't one: %v %+v", err, redirect), http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, redirect.Url, http.StatusFound)
	default:
		self.pages.ServeHTTP(w, r)
	}
}

// computetest's issuer wants to hear who sits at the device, which no device says. Each device here has a person of its own.
func (self *alonePlan) register(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	form := r.PostForm
	person := "person-" + form.Get("ext_agent_host_id")
	if form.Has("person") {
		http.Error(w, "a device names its person", http.StatusBadRequest)
		return
	}
	if err := func() error {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, known := range self.persons {
			if known == person {
				return nil
			}
		}
		if err := self.issuer.AddPerson(person); err != nil {
			return err
		}
		self.persons = append(self.persons, person)
		return nil
	}(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	form.Set("person", person)
	encoded := form.Encode()
	forwarded := r.Clone(r.Context())
	forwarded.Body, forwarded.ContentLength = io.NopCloser(strings.NewReader(encoded)), int64(len(encoded))
	forwarded.Header.Set("Content-Length", strconv.Itoa(len(encoded)))
	self.pages.ServeHTTP(w, forwarded)
}

func (self *alonePlan) personOf(clientId string) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, person := range self.persons {
		if registration, ok := self.issuer.Registration(person); ok && registration.ClientId == clientId {
			return person
		}
	}
	return ""
}

func alonePlanRefuse(w http.ResponseWriter, status int, problem map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": problem})
}

func (self *alonePlan) serveApi(w http.ResponseWriter, r *http.Request) {
	login := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !self.issuer.CheckAccessToken(login) {
		alonePlanRefuse(w, http.StatusUnauthorized, map[string]any{"code": "invalid_token", "message": "the login isn't one"})
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /v1/models":
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []computetest.FakePlanModel{{Id: alonePlanModel, Visible: true, ContextWindow: 200_000}}})
	case "POST /v1/responses":
		self.respond(w, r, login)
	default:
		alonePlanRefuse(w, http.StatusNotFound, map[string]any{"code": "not_found", "message": "Unknown request URL"})
	}
}

// A Responses request, as far as the script reads it.
type alonePlanRequest struct {
	Model string `json:"model"`
	Store *bool  `json:"store"`
	Input []struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
		Output  string          `json:"output"`
	} `json:"input"`
	Tools []struct {
		Name string `json:"name"`
	} `json:"tools"`
}

// The same request in the words that the script reads (aloneModelRequest).
func (self *alonePlanRequest) script() ([]byte, error) {
	messages, tools := []map[string]any{}, []map[string]any{}
	for _, item := range self.Input {
		switch {
		case item.Type == "reasoning":
		case item.Type == "function_call":
			messages = append(messages, map[string]any{"role": "assistant", "content": ""})
		case item.Type == "function_call_output":
			messages = append(messages, map[string]any{"role": "tool", "content": item.Output})
		case item.Role != "":
			messages = append(messages, map[string]any{"role": item.Role, "content": item.Content})
		default:
			return nil, fmt.Errorf("an input that is neither words nor a tool's: %q", item.Type)
		}
	}
	for _, tool := range self.Tools {
		tools = append(tools, map[string]any{"function": map[string]any{"name": tool.Name}})
	}
	return json.Marshal(map[string]any{"model": self.Model, "stream": true, "messages": messages, "tools": tools})
}

func (self *alonePlan) respond(w http.ResponseWriter, r *http.Request, login string) {
	body, err := io.ReadAll(r.Body)
	request := &alonePlanRequest{}
	if err == nil {
		err = json.Unmarshal(body, request)
	}
	if err != nil || request.Model != alonePlanModel || request.Store == nil || *request.Store {
		alonePlanRefuse(w, http.StatusBadRequest, map[string]any{"code": "invalid_request", "message": fmt.Sprintf("no request for this plan: %v", err)})
		return
	}
	if reset, limited := self.asked(string(body), login); limited {
		w.Header().Set("Retry-After", strconv.FormatInt(int64(time.Until(reset)/time.Second)+1, 10))
		alonePlanRefuse(w, http.StatusTooManyRequests, map[string]any{"code": self.limitCode, "message": "the plan's limit is reached", "reset_at": reset.Unix()})
		return
	}
	script, err := request.script()
	if err != nil {
		alonePlanRefuse(w, http.StatusBadRequest, map[string]any{"code": "invalid_request", "message": err.Error()})
		return
	}
	turn, _, ask, release, err := self.model.take(script, alonePlanKey)
	switch {
	case err != nil:
		alonePlanRefuse(w, http.StatusBadRequest, map[string]any{"code": "invalid_request", "message": err.Error()})
	case turn == nil:
		alonePlanRefuse(w, http.StatusInternalServerError, map[string]any{"code": "no_turn", "message": "the script has no turn for this"})
	case turn.Status != 0:
		alonePlanRefuse(w, turn.Status, map[string]any{"code": "refused", "message": "refused by the script"})
	default:
		if self.stream(w, r, turn, len(body)/4+1, release) == nil {
			self.model.whole(ask)
		}
	}
}

// Keeps whose login asked for each talk that body is of, and says until when that talk's plan has reached its limit.
func (self *alonePlan) asked(body string, login string) (reset time.Time, limited bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for talk, until := range self.limits {
		if strings.Contains(body, talk) {
			self.logins[talk] = login
			if time.Now().Before(until) {
				return until, true
			}
		}
	}
	return time.Time{}, false
}

// Writes turn as the plan's stream of events, numbered from 0.
func (self *alonePlan) stream(w http.ResponseWriter, r *http.Request, turn *aloneModelTurn, promptTokens int, release chan struct{}) error {
	w.Header().Set("Content-Type", "text/event-stream")
	flush, sequence := http.NewResponseController(w), 0
	frame := func(kind string, data map[string]any) error {
		data["type"], data["sequence_number"] = kind, sequence
		sequence++
		encoded, err := json.Marshal(data)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, encoded); err != nil {
			return err
		}
		return flush.Flush()
	}
	id, output, tokens := "resp_"+sidecar.NewId().String(), []map[string]any{}, 1
	response := map[string]any{"id": id, "object": "response", "created_at": time.Now().Unix(), "model": alonePlanModel, "status": "in_progress", "store": false, "output": output}
	if err := frame("response.created", map[string]any{"response": response}); err != nil {
		return err
	}
	if turn.Text != "" {
		for _, word := range strings.SplitAfter(turn.Text, " ") {
			if word == "" {
				continue
			}
			tokens++
			if err := frame("response.output_text.delta", map[string]any{"output_index": len(output), "content_index": 0, "delta": word}); err != nil {
				return err
			}
		}
		output = append(output, map[string]any{"id": "msg_" + id, "type": "message", "role": "assistant", "status": "completed",
			"content": []map[string]any{{"type": "output_text", "text": turn.Text, "annotations": []any{}}}})
	}
	if turn.Hold {
		select {
		case <-release:
		case <-r.Context().Done():
			return r.Context().Err()
		}
	}
	for i, call := range turn.Calls {
		tokens++
		arguments := string(call.Arguments)
		if arguments == "" {
			arguments = "{}"
		}
		output = append(output, map[string]any{"id": fmt.Sprintf("fc_%s_%d", id, i), "type": "function_call", "status": "completed",
			"call_id": "call_" + strings.ReplaceAll(sidecar.NewId().String(), "-", ""), "name": call.Name, "arguments": arguments})
	}
	response["status"], response["output"] = "completed", output
	response["usage"] = map[string]any{"input_tokens": promptTokens, "output_tokens": tokens, "total_tokens": promptTokens + tokens,
		"input_tokens_details": map[string]any{"cached_tokens": 0}, "output_tokens_details": map[string]any{"reasoning_tokens": 0}}
	return frame("response.completed", map[string]any{"response": response})
}

// See aloneControlled.
func (self *alonePlan) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	// a talk on the plan, whose limit is reached for so many seconds from now on: 0 is a plan that answers
	of("/plan/limit", func(ctx context.Context, value func(name string) string) (string, error) {
		seconds, err := strconv.Atoi(value("seconds"))
		if err != nil || seconds < 0 || len(value("talk")) < 8 {
			return "", errors.New("a plan's limit needs a talk's word and the seconds until its reset")
		}
		// a reset is told in whole seconds
		reset := time.Now().Truncate(time.Second).Add(time.Duration(seconds) * time.Second)
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.limits[value("talk")] = reset
		return strconv.FormatInt(reset.UnixMilli(), 10), nil
	})
	// whether the company still takes the login that asked last for the talk
	of("/plan/login", func(ctx context.Context, value func(name string) string) (string, error) {
		self.stateLock.Lock()
		login, ok := self.logins[value("talk")]
		self.stateLock.Unlock()
		if !ok {
			return "", errors.New("no login asked for this talk")
		}
		return strconv.FormatBool(self.issuer.CheckAccessToken(login)), nil
	})
}
