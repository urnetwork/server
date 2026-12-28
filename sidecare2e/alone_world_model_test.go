//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_model_test.go -- the model of the journeys (alone_world_test.go): what it says is written down beforehand by
// the journey, everything else is a provider's own wire format. One script answers behind every way to a model:
//
//	private  Chutes' sealed route: evidence of each instance over the device's own TLS, keys and one-use nonces, the body
//	         and the streamed answer sealed between the app and the instance
//	keys     an OpenAI-compatible service under a person's own key
//
// A script belongs to a talk, a word that the person's text carries. Each request whose text has that word takes the
// talk's next turn that fits its newest message. A request that no turn fits fails, and is kept for the journey to read:
// the model never makes something up. It only speaks: what an app does about it is the app's.

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What the model says once.
type aloneModelTurn struct {
	// What the newest message must be: "say", the person's or another agent's words; "result", a tool's; empty takes both.
	After string `json:"after"`
	// What the newest message must hold; empty takes any.
	Has   string            `json:"has"`
	Think string            `json:"think"`
	Text  string            `json:"text"`
	Calls []*aloneModelCall `json:"calls"`
	// Holds the answer open after its text until the journey lets it go on or the app hangs up.
	Hold bool `json:"hold"`
	// Refuses with this status instead of answering.
	Status int `json:"status"`
}

type aloneModelCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// What the model was asked, for the journey to read.
type aloneModelAsk struct {
	Model string `json:"model"`
	// The person's own key the request came with, by the name the journey gave it.
	Key   string   `json:"key,omitempty"`
	Role  string   `json:"role"`
	Text  string   `json:"text"`
	Tools []string `json:"tools"`
	// How many messages and bytes it was given.
	Messages int `json:"messages"`
	Bytes    int `json:"bytes"`
	// Whether a turn answered it, and whether the app was there to the end.
	Answered bool `json:"answered"`
	Whole    bool `json:"whole"`
}

type aloneModelTalk struct {
	turns []*aloneModelTurn
	asks  []*aloneModelAsk
	// what the harness asked by itself and no turn was for
	beside []*aloneModelAsk
	// all that the last request brought, its older messages too
	newest []byte
	// closed when the journey lets a held answer go on
	release chan struct{}
}

type aloneModel struct {
	stateLock sync.Mutex
	talks     map[string]*aloneModelTalk
	// requests of no talk
	strangers []*aloneModelAsk
	// what no request may hold (alone_world_service_test.go)
	watched aloneModelWatch
}

// What a harness asks a model by itself, beside its work: whether a delivery is good, what a mentor says to it, and a long
// talk in short. A journey about one of these has a turn whose Has fits it. In every other the answer lets the work go on,
// and the talk's asks don't have it.
var aloneHarnessAsks = []struct{ has, answer string }{
	{has: "Independently judge the delivery.", answer: `{"pass":true,"severity":"none","criteria":["Is it what was asked for?"],"reasons":[]}`},
	{has: "Check the answer against the task. Say PASS if it meets the criteria", answer: "PASS"},
	{has: "Grade the result. Take the person's words first", answer: "[]"},
	{has: "Summarize the conversation above for your own later use", answer: "The talk so far."},
	// what the run leaves open, as a push that waits for the person
	{has: "File each with thread_file and say why it's left.", answer: "It is left for you."},
}

// The harness' own ask of request, nil for its work.
func aloneHarnessAsk(request *aloneModelRequest) *aloneModelTurn {
	for i, message := range request.Messages {
		if message.Role != "system" && i != len(request.Messages)-1 {
			continue
		}
		text := aloneModelText(message.Content)
		for _, own := range aloneHarnessAsks {
			if strings.Contains(text, own.has) {
				return &aloneModelTurn{Text: own.answer}
			}
		}
	}
	return nil
}

func newAloneModel() *aloneModel {
	return &aloneModel{talks: map[string]*aloneModelTalk{}}
}

// Adds turns to a talk, after those it has.
func (self *aloneModel) script(talk string, turns []*aloneModelTurn) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.talks[talk] == nil {
		self.talks[talk] = &aloneModelTalk{release: make(chan struct{})}
	}
	self.talks[talk].turns = append(self.talks[talk].turns, turns...)
}

// What the talk's model was asked so far, what the harness asked it beside, and the turns nobody came for.
func (self *aloneModel) heard(talk string) (asks []aloneModelAsk, beside []aloneModelAsk, left int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	copied := func(from []*aloneModelAsk) []aloneModelAsk {
		asks := []aloneModelAsk{}
		for _, ask := range from {
			asks = append(asks, *ask)
		}
		return asks
	}
	if found := self.talks[talk]; found != nil {
		return copied(found.asks), copied(found.beside), len(found.turns)
	}
	return copied(self.strangers), copied(nil), 0
}

func (self *aloneModel) letGo(talk string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	found := self.talks[talk]
	if found == nil {
		return errors.New("no such talk")
	}
	close(found.release)
	found.release = make(chan struct{})
	return nil
}

// A chat completion's request, as far as the script reads it.
type aloneModelRequest struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Tools []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

func aloneModelText(content json.RawMessage) string {
	text := ""
	if json.Unmarshal(content, &text) == nil {
		return text
	}
	parts := []struct {
		Text string `json:"text"`
	}{}
	if json.Unmarshal(content, &parts) != nil {
		return ""
	}
	for _, part := range parts {
		text += part.Text
	}
	return text
}

// Whether the talk's last request held text anywhere.
func (self *aloneModel) holds(talk string, text string) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	found := self.talks[talk]
	return found != nil && bytes.Contains(found.newest, []byte(text))
}

// The turn that answers body, its talk's release and the record of the request; no turn where none fits.
func (self *aloneModel) take(body []byte, key string) (*aloneModelTurn, *aloneModelRequest, *aloneModelAsk, chan struct{}, error) {
	self.watched.look(body)
	request := &aloneModelRequest{}
	if err := json.Unmarshal(body, request); err != nil || len(request.Messages) == 0 {
		return nil, nil, nil, nil, fmt.Errorf("a request without messages: %v", err)
	}
	newest := request.Messages[len(request.Messages)-1]
	// what came since the model's last answer: the harness may put a word of its own after the results of the tools, and
	// after what somebody said
	fresh, results, said := []string{}, []string{}, []string{}
	for _, message := range slices.Backward(request.Messages) {
		if message.Role == "assistant" {
			break
		}
		fresh = append(fresh, aloneModelText(message.Content))
		if message.Role == "tool" {
			results = append(results, aloneModelText(message.Content))
		} else {
			said = append(said, aloneModelText(message.Content))
		}
	}
	ask := &aloneModelAsk{Model: request.Model, Key: key, Role: newest.Role, Text: aloneModelText(newest.Content), Tools: []string{}, Messages: len(request.Messages), Bytes: len(body)}
	for _, tool := range request.Tools {
		ask.Tools = append(ask.Tools, tool.Function.Name)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	name, talk := "", (*aloneModelTalk)(nil)
	for word, candidate := range self.talks {
		for _, message := range request.Messages {
			// the longest word, should one hold another
			if len(name) < len(word) && strings.Contains(string(message.Content), word) {
				name, talk = word, candidate
			}
		}
	}
	if talk == nil {
		self.strangers = append(self.strangers, ask)
		return nil, request, ask, nil, nil
	}
	talk.newest = bytes.Clone(body)
	own := aloneHarnessAsk(request)
	// what was said that turn answers, where a word of the harness came after it
	words := func(turn *aloneModelTurn) string {
		if i := slices.IndexFunc(said, func(text string) bool { return strings.Contains(text, turn.Has) }); own == nil && 0 <= i {
			return said[i]
		}
		return ""
	}
	fits := func(turn *aloneModelTurn) bool {
		switch {
		case own != nil && turn.Has == "":
			return false
		case turn.After == "result":
			return len(results) != 0 && slices.ContainsFunc(fresh, func(text string) bool { return strings.Contains(text, turn.Has) })
		case turn.After == "say" && newest.Role == "tool":
			return false
		}
		return strings.Contains(ask.Text, turn.Has) || turn.After == "say" && words(turn) != ""
	}
	for i, turn := range talk.turns {
		if !fits(turn) {
			continue
		}
		if turn.After == "result" {
			ask.Role, ask.Text = "tool", results[0]
		} else if text := words(turn); turn.After == "say" && text != "" {
			ask.Text = text
		}
		talk.turns = slices.Delete(talk.turns, i, i+1)
		talk.asks = append(talk.asks, ask)
		ask.Answered = true
		return turn, request, ask, talk.release, nil
	}
	if own != nil {
		talk.beside = append(talk.beside, ask)
		ask.Answered = true
		return own, request, ask, talk.release, nil
	}
	talk.asks = append(talk.asks, ask)
	return nil, request, ask, nil, nil
}

// Writes turn as the API's stream, one event a write. promptTokens and the running count stand in each event.
func (self *aloneModel) stream(ctx context.Context, turn *aloneModelTurn, model string, promptTokens int, release chan struct{}, write func(event []byte, tokens int) error) (int, error) {
	tokens, id := 0, "chatcmpl-"+sidecar.NewId().String()
	event := func(delta map[string]any, finish any) error {
		data, err := json.Marshal(map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
			"usage":   map[string]any{"prompt_tokens": promptTokens, "completion_tokens": tokens, "total_tokens": promptTokens + tokens}})
		if err != nil {
			return err
		}
		return write(append(append([]byte("data: "), data...), "\n\n"...), tokens)
	}
	for _, part := range []struct{ field, text string }{{"reasoning_content", turn.Think}, {"content", turn.Text}} {
		for _, word := range strings.SplitAfter(part.text, " ") {
			if word == "" {
				continue
			}
			tokens++
			if err := event(map[string]any{part.field: word}, nil); err != nil {
				return tokens, err
			}
		}
	}
	if turn.Hold {
		select {
		case <-release:
		case <-ctx.Done():
			return tokens, ctx.Err()
		}
	}
	for i, call := range turn.Calls {
		tokens++
		arguments := string(call.Arguments)
		if arguments == "" {
			arguments = "{}"
		}
		if err := event(map[string]any{"tool_calls": []map[string]any{{"index": i, "id": "call_" + strings.ReplaceAll(sidecar.NewId().String(), "-", ""),
			"type": "function", "function": map[string]any{"name": call.Name, "arguments": arguments}}}}, nil); err != nil {
			return tokens, err
		}
	}
	finish := "stop"
	if 0 < len(turn.Calls) {
		finish = "tool_calls"
	}
	if err := event(map[string]any{}, finish); err != nil {
		return tokens, err
	}
	return tokens, write([]byte("data: [DONE]\n\n"), tokens)
}

func (self *aloneModel) whole(ask *aloneModelAsk) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	ask.Whole = true
}

// The identifiers of the private model: the name an app shows, and the provider's own.
const (
	aloneModelName    = "journey-27b"
	aloneModelChuteId = "7f0d2f1a-93b5-5b1e-8a6e-0f1d3c5b7a92"
	aloneModelHost    = "api.chutes.ai"
)

// One instance of the private model: its key and the one-use nonces it handed out.
type aloneInstance struct {
	id        string
	key       *mlkem.DecapsulationKey768
	stateLock sync.Mutex
	nonces    map[string]bool
}

// The private model's provider, at its own host name.
type alonePrivateProvider struct {
	model     *aloneModel
	chip      *computetest.FakeTeeEvidence
	root      *x509.Certificate
	leaf      *x509.Certificate
	leafKey   *rsa.PrivateKey
	image     *computetest.FakeTdxMeasurements
	instances []*aloneInstance
	// the provider's key of our own server
	apiKey string
}

func newAlonePrivateProvider(model *aloneModel, chip *computetest.FakeTeeEvidence, apiKey string) (*alonePrivateProvider, error) {
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	leafKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	certificate := func(name string, public any, issuer *x509.Certificate, isCa bool) (*x509.Certificate, error) {
		serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
		if err != nil {
			return nil, err
		}
		template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: name, Organization: []string{"urnetwork journeys"}},
			NotBefore: time.Now().Add(-24 * time.Hour), NotAfter: time.Now().Add(365 * 24 * time.Hour), IsCA: isCa,
			BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign}
		if issuer == nil {
			issuer = template
		}
		der, err := x509.CreateCertificate(rand.Reader, template, issuer, public, rootKey)
		if err != nil {
			return nil, err
		}
		return x509.ParseCertificate(der)
	}
	self := &alonePrivateProvider{model: model, chip: chip, leafKey: leafKey, image: chip.TdxImage("journey"), apiKey: apiKey}
	if self.root, err = certificate("sek8s-vm-root-ca", rootKey.Public(), nil, true); err != nil {
		return nil, err
	}
	if self.leaf, err = certificate("attestation-service", leafKey.Public(), self.root, false); err != nil {
		return nil, err
	}
	for i := range 3 {
		key, err := mlkem.GenerateKey768()
		if err != nil {
			return nil, err
		}
		self.instances = append(self.instances, &aloneInstance{id: fmt.Sprintf("instance-%d", i+1), key: key, nonces: map[string]bool{}})
	}
	return self, nil
}

// The provider's line of the signed policy.
func (self *alonePrivateProvider) policy(line *sidecar.ComputePolicyProvider) {
	root := sha256.Sum256(self.root.Raw)
	line.Roots = []*sidecar.ComputePolicyProviderRoot{{Name: "sek8s-vm-root-ca", Sha256: hex.EncodeToString(root[:])}}
	line.Models = []*sidecar.ComputePolicyModel{{Model: aloneModelName, ProviderModelId: aloneModelChuteId}}
	line.Profiles = []*sidecar.ComputePolicyProfile{self.chip.TdxProfile("chutes-journey-1", self.image, false)}
	endpoint := func(path string) sidecar.ComputePolicyTeeEndpoint {
		return sidecar.ComputePolicyTeeEndpoint{Host: aloneModelHost, Path: path}
	}
	line.Transport = &sidecar.ComputePolicyTeeTransport{InstanceList: endpoint("/e2e/instances/{model}"), Evidence: endpoint("/chutes/{model}/evidence"),
		Invoke: endpoint("/e2e/invoke"), Envelope: sidecar.InferChutesStreamEnvelopeId, BindingScheme: sidecar.ComputePolicySchemeChutesE2e,
		InvokeHeaders: []string{"x-chute-id", "x-instance-id", "x-e2e-nonce", "x-e2e-stream"}}
}

func (self *alonePrivateProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fail := func(err error) {
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /chutes/" + aloneModelChuteId + "/evidence":
		answer, err := self.evidence(r.URL.Query().Get("nonce"))
		if err != nil {
			fail(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(answer)
	case "GET /e2e/instances/" + aloneModelChuteId:
		if r.Header.Get("Authorization") != "Bearer "+self.apiKey {
			http.Error(w, "not our server", http.StatusUnauthorized)
			return
		}
		instances := []map[string]any{}
		for _, instance := range self.instances {
			instances = append(instances, map[string]any{"instance_id": instance.id, "nonces": instance.mint(2),
				"e2e_pubkey": base64.StdEncoding.EncodeToString(instance.key.EncapsulationKey().Bytes())})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"instances": instances})
	case "POST /e2e/invoke":
		if r.Header.Get("Authorization") != "Bearer "+self.apiKey {
			http.Error(w, "not our server", http.StatusUnauthorized)
			return
		}
		self.invoke(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (self *aloneInstance) mint(count int) []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	minted := []string{}
	for range count {
		nonce := sidecar.NewId().String()
		self.nonces[nonce] = true
		minted = append(minted, nonce)
	}
	return minted
}

func (self *aloneInstance) spend(nonce string) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	defer delete(self.nonces, nonce)
	return self.nonces[nonce]
}

// Every instance's quote over the device's nonce, its own key and its certificate.
func (self *alonePrivateProvider) evidence(nonce string) ([]byte, error) {
	raw, err := hex.DecodeString(nonce)
	if err != nil {
		return nil, err
	}
	spki := sha256.Sum256(self.leaf.RawSubjectPublicKeyInfo)
	entries := []map[string]any{}
	for i, instance := range self.instances {
		reportData, err := sidecar.AttestReportDataChutesE2e(raw, instance.key.EncapsulationKey().Bytes(), spki[:])
		if err != nil {
			return nil, err
		}
		// each on a chip of its own
		quote, err := self.chip.TdxQuote(&computetest.FakeTdxQuoteArgs{Platform: fmt.Sprintf("journey-%d", i+1), Measurements: self.image, ReportData: reportData})
		if err != nil {
			return nil, err
		}
		quoted := base64.StdEncoding.EncodeToString(quote)
		body, err := json.Marshal(map[string]any{"evidence": map[string]any{"tdx_quote": quoted, "nvtrust_evidence": []any{}}, "nonce": nonce})
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(body)
		signature, err := rsa.SignPKCS1v15(rand.Reader, self.leafKey, crypto.SHA256, digest[:])
		if err != nil {
			return nil, err
		}
		chain := ""
		for _, certificate := range []*x509.Certificate{self.leaf, self.root} {
			chain += string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw}))
		}
		entries = append(entries, map[string]any{"instance_id": instance.id, "tee_type": "tdx", "quote": quoted, "gpu_evidence": []any{}, "certificate": chain,
			"signature": base64.StdEncoding.EncodeToString(signature), "attested_body": base64.StdEncoding.EncodeToString(body)})
	}
	return json.Marshal(map[string]any{"evidence": entries, "failed_instance_ids": []string{}, "excluded_instance_ids": []string{}})
}

func aloneSealedCipher(secret []byte, kemCiphertext []byte, label string) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, secret, kemCiphertext[:16], label, chacha20poly1305.KeySize)
	if err != nil {
		return nil, err
	}
	return chacha20poly1305.New(key)
}

// Opens a request sealed to instance: its body and the key its answer is sealed to.
func (self *aloneInstance) open(envelope []byte) ([]byte, *mlkem.EncapsulationKey768, error) {
	if len(envelope) < mlkem.CiphertextSize768+chacha20poly1305.NonceSize {
		return nil, nil, errors.New("a short frame")
	}
	kemCiphertext, sealed := envelope[:mlkem.CiphertextSize768], envelope[mlkem.CiphertextSize768:]
	secret, err := self.key.Decapsulate(kemCiphertext)
	if err != nil {
		return nil, nil, err
	}
	aead, err := aloneSealedCipher(secret, kemCiphertext, "e2e-req-v1")
	if err != nil {
		return nil, nil, err
	}
	packed, err := aead.Open(nil, sealed[:chacha20poly1305.NonceSize], sealed[chacha20poly1305.NonceSize:], nil)
	if err != nil {
		return nil, nil, err
	}
	reader, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, nil, err
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, nil, err
	}
	named := struct {
		Key []byte `json:"e2e_response_pk"`
	}{}
	if err := json.Unmarshal(body, &named); err != nil {
		return nil, nil, err
	}
	key, err := mlkem.NewEncapsulationKey768(named.Key)
	return body, key, err
}

// Chutes' streamed route on the instance the headers name.
func (self *alonePrivateProvider) invoke(w http.ResponseWriter, r *http.Request) {
	index := slices.IndexFunc(self.instances, func(instance *aloneInstance) bool { return instance.id == r.Header.Get("X-Instance-Id") })
	if index < 0 || r.Header.Get("X-Chute-Id") != aloneModelChuteId || r.Header.Get("X-E2E-Stream") != "true" || !self.instances[index].spend(r.Header.Get("X-E2E-Nonce")) {
		http.Error(w, "another chute, instance or mode, or a nonce that was used", http.StatusForbidden)
		return
	}
	envelope, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	body, key, err := self.instances[index].open(envelope)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	turn, _, ask, release, err := self.model.take(body, "")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if turn == nil {
		http.Error(w, "the script has no turn for this", http.StatusInternalServerError)
		return
	}
	if turn.Status != 0 {
		http.Error(w, "refused by the script", turn.Status)
		return
	}
	secret, kemCiphertext := key.Encapsulate()
	aead, err := aloneSealedCipher(secret, kemCiphertext, "e2e-stream-v1")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	promptTokens := len(body)/4 + 1
	w.Header().Set("Content-Type", "text/event-stream")
	flush := http.NewResponseController(w)
	if _, err := fmt.Fprintf(w, "data: {\"e2e_init\": %q}\n\n", base64.StdEncoding.EncodeToString(kemCiphertext)); err != nil {
		return
	}
	_, err = self.model.stream(r.Context(), turn, aloneModelChuteId, promptTokens, release, func(event []byte, tokens int) error {
		nonce := make([]byte, chacha20poly1305.NonceSize)
		rand.Read(nonce)
		// the counts the broker bills by, then the sealed piece
		if _, err := fmt.Fprintf(w, "data: {\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d,\"total_tokens\":%d}}\n\ndata: {\"e2e\": %q}\n\n",
			promptTokens, tokens, promptTokens+tokens, base64.StdEncoding.EncodeToString(aead.Seal(nonce, nonce, event, nil))); err != nil {
			return err
		}
		return flush.Flush()
	})
	if err == nil {
		self.model.whole(ask)
	}
}

// A service with a list of models and chat completions under a person's own key: what most companies offer.
type aloneKeyService struct {
	model     *aloneModel
	stateLock sync.Mutex
	// names by key, as the journeys made them
	keys map[string]string
}

func (self *aloneKeyService) allow(key string, name string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.keys[key] = name
}

func (self *aloneKeyService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := func() string {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.keys[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	}()
	w.Header().Set("Content-Type", "application/json")
	if name == "" {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"message":"Incorrect API key provided","type":"invalid_request_error","code":"invalid_api_key"}}`)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /v1/models":
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []map[string]any{{"id": "journey-own-1", "object": "model", "created": 1_750_000_000, "owned_by": "journeys"}}})
	case "POST /v1/chat/completions":
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		turn, request, ask, release, err := self.model.take(body, name)
		switch {
		case err != nil:
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		case turn == nil:
			http.Error(w, "the script has no turn for this", http.StatusInternalServerError)
			return
		case turn.Status != 0:
			http.Error(w, "refused by the script", turn.Status)
			return
		}
		promptTokens := len(body)/4 + 1
		if !request.Stream {
			tokens := len(strings.Fields(turn.Text)) + 1
			json.NewEncoder(w).Encode(map[string]any{"id": "chatcmpl-1", "object": "chat.completion", "model": request.Model,
				"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": turn.Text}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": promptTokens, "completion_tokens": tokens, "total_tokens": promptTokens + tokens}})
			self.model.whole(ask)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flush := http.NewResponseController(w)
		if _, err := self.model.stream(r.Context(), turn, request.Model, promptTokens, release, func(event []byte, _ int) error {
			if _, err := w.Write(event); err != nil {
				return err
			}
			return flush.Flush()
		}); err == nil {
			self.model.whole(ask)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":{"message":"Unknown request URL","type":"invalid_request_error"}}`)
	}
}
