//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// An assistant of another company, as Claude or ChatGPT is one, that a person gives their computer's address to (owner
// decisions 1596 and 1597). It does what such a client does and knows nothing of ours: it reads who issues the tokens from
// the address's own refusal, registers, sends the person's browser there with PKCE, redeems the code and calls tools over
// MCP's streamable HTTP. All of it goes over our edge, as any visitor's connection.

import (
	"cmp"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Where the assistant's own site takes the person back.
const aloneAssistantReturn = "https://assistant.example/connected"

type aloneAssistant struct {
	address  string
	issuer   string
	tokenUrl string
	clientId string
	verifier string
	state    string
	// the page that waits for the person's yes, in their browser
	waits string
	token string
}

type aloneAssistants struct {
	edge *aloneEdge

	stateLock sync.Mutex
	byName    map[string]*aloneAssistant
}

func newAloneAssistants(edge *aloneEdge) *aloneAssistants {
	return &aloneAssistants{edge: edge, byName: map[string]*aloneAssistant{}}
}

func (self *aloneAssistants) named(name string) *aloneAssistant {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.byName[name]
}

var (
	aloneAssistantMetadata = regexp.MustCompile(`resource_metadata="([^"]+)"`)
	aloneAssistantForm     = regexp.MustCompile(`name="form" value="([^"]+)"`)
	aloneAssistantCode     = regexp.MustCompile(`class="code">([0-9]+)<`)
)

func aloneAssistantAnswer(response *http.Response, err error, want int, into any) (string, error) {
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if response.StatusCode != want {
		return "", fmt.Errorf("%s answers %d: %s", response.Request.URL.Path, response.StatusCode, body)
	}
	if into != nil {
		return "", json.Unmarshal(body, into)
	}
	return string(body), nil
}

func (self *aloneAssistants) get(ctx context.Context, client *http.Client, address string, into any) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return "", err
	}
	response, err := client.Do(request)
	return aloneAssistantAnswer(response, err, http.StatusOK, into)
}

// Up to the page that shows the person their code.
func (self *aloneAssistants) connect(ctx context.Context, name string, browser string, address string, areas []string) (code string, err error) {
	client := self.edge.visitor("")
	assistant := &aloneAssistant{address: address, state: cryptorand.Text(), verifier: cryptorand.Text() + cryptorand.Text()}
	response, err := client.Post(address, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		return "", err
	}
	response.Body.Close()
	challenge := aloneAssistantMetadata.FindStringSubmatch(response.Header.Get("WWW-Authenticate"))
	if response.StatusCode != http.StatusUnauthorized || challenge == nil {
		return "", fmt.Errorf("%s answers a stranger %d", address, response.StatusCode)
	}
	resource := struct {
		Resource string   `json:"resource"`
		Issuers  []string `json:"authorization_servers"`
	}{}
	if _, err := self.get(ctx, client, challenge[1], &resource); err != nil {
		return "", err
	}
	if resource.Resource != address || len(resource.Issuers) != 1 {
		return "", fmt.Errorf("the resource is %+v", resource)
	}
	assistant.issuer = resource.Issuers[0]
	metadata := struct {
		Issuer    string `json:"issuer"`
		Authorize string `json:"authorization_endpoint"`
		Token     string `json:"token_endpoint"`
		Register  string `json:"registration_endpoint"`
	}{}
	if _, err := self.get(ctx, client, assistant.issuer+"/.well-known/oauth-authorization-server", &metadata); err != nil {
		return "", err
	}
	if metadata.Issuer != assistant.issuer {
		return "", fmt.Errorf("the issuer is %q", metadata.Issuer)
	}
	assistant.tokenUrl = metadata.Token
	registration, err := json.Marshal(map[string]any{"client_name": name, "redirect_uris": []string{aloneAssistantReturn}, "token_endpoint_auth_method": "none"})
	if err != nil {
		return "", err
	}
	registered := struct {
		ClientId string `json:"client_id"`
	}{}
	response, err = client.Post(metadata.Register, "application/json", strings.NewReader(string(registration)))
	if _, err := aloneAssistantAnswer(response, err, http.StatusCreated, &registered); err != nil {
		return "", err
	}
	assistant.clientId = registered.ClientId

	// from here on it's the person's browser
	person := self.edge.visitor(browser)
	digest := sha256.Sum256([]byte(assistant.verifier))
	page, err := self.get(ctx, person, metadata.Authorize+"?"+url.Values{"response_type": {"code"}, "client_id": {assistant.clientId},
		"redirect_uri": {aloneAssistantReturn}, "state": {assistant.state}, "resource": {address},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(digest[:])}, "code_challenge_method": {"S256"}}.Encode(), nil)
	if err != nil {
		return "", err
	}
	form := aloneAssistantForm.FindStringSubmatch(page)
	if form == nil {
		return "", fmt.Errorf("the page asks nothing: %s", page)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, metadata.Authorize,
		strings.NewReader(url.Values{"form": {form[1]}, "area": areas, "days": {"7"}, "act": {"yes"}}.Encode()))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", assistant.issuer)
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	response, err = person.Do(request)
	if err != nil {
		return "", err
	}
	response.Body.Close()
	if response.StatusCode != http.StatusSeeOther {
		return "", fmt.Errorf("the page's Continue answers %d", response.StatusCode)
	}
	waits, err := response.Location()
	if err != nil {
		return "", err
	}
	assistant.waits = waits.String()
	page, err = self.get(ctx, person, assistant.waits, nil)
	if err != nil {
		return "", err
	}
	shown := aloneAssistantCode.FindStringSubmatch(page)
	if shown == nil {
		return "", fmt.Errorf("the page shows no code: %s", page)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.byName[name] = assistant
	return shown[1], nil
}

// The person's browser waits until it is sent back; the assistant redeems what it brings. "in", or the refusal's name.
func (self *aloneAssistants) finish(ctx context.Context, name string, browser string) (string, error) {
	assistant := self.named(name)
	if assistant == nil {
		return "", errors.New("nothing was asked for " + name)
	}
	person := self.edge.visitor(browser)
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, assistant.waits, nil)
		if err != nil {
			return "", err
		}
		response, err := person.Do(request)
		if err != nil {
			return "", err
		}
		response.Body.Close()
		if response.StatusCode == http.StatusFound {
			back, err := response.Location()
			if err != nil {
				return "", err
			}
			query := back.Query()
			if !strings.HasPrefix(back.String(), aloneAssistantReturn+"?") || query.Get("state") != assistant.state || query.Get("iss") != assistant.issuer {
				return "", fmt.Errorf("the browser is sent to %s", back.Host)
			}
			if refused := query.Get("error"); refused != "" {
				return refused, nil
			}
			tokens := struct {
				Access string `json:"access_token"`
			}{}
			response, err := self.edge.visitor("").PostForm(assistant.tokenUrl, url.Values{"grant_type": {"authorization_code"}, "code": {query.Get("code")},
				"redirect_uri": {aloneAssistantReturn}, "client_id": {assistant.clientId}, "code_verifier": {assistant.verifier}, "resource": {assistant.address}})
			if _, err := aloneAssistantAnswer(response, err, http.StatusOK, &tokens); err != nil {
				return "", err
			}
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			assistant.token = tokens.Access
			return "in", nil
		}
		if response.StatusCode != http.StatusOK {
			return "", fmt.Errorf("the page that waits answers %d", response.StatusCode)
		}
		select {
		case <-ctx.Done():
			return "", context.Cause(ctx)
		case <-time.After(time.Second):
		}
	}
}

// One tool called. status is 0 where nothing answers at the address.
func (self *aloneAssistants) call(ctx context.Context, name string, tool string, arguments string) (status int, text string, failed bool, err error) {
	assistant := self.named(name)
	if assistant == nil || assistant.token == "" {
		return 0, "", false, errors.New(name + " was never let in")
	}
	message := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, cmp.Or(arguments, "{}"))
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, assistant.address, strings.NewReader(message))
	if err != nil {
		return 0, "", false, err
	}
	request.Header.Set("Authorization", "Bearer "+assistant.token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Mcp-Protocol-Version", "2025-06-18")
	response, err := self.edge.visitor("").Do(request)
	if err != nil {
		return 0, "", false, nil
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil || response.StatusCode != http.StatusOK {
		return response.StatusCode, string(body), true, err
	}
	// one JSON answer, or the last event of a stream
	if strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		data := ""
		for _, line := range strings.Split(string(body), "\n") {
			if rest, ok := strings.CutPrefix(line, "data:"); ok {
				data = strings.TrimSpace(rest)
			}
		}
		body = []byte(data)
	}
	answer := struct {
		Result *struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}{}
	if err := json.Unmarshal(body, &answer); err != nil {
		return 0, "", false, fmt.Errorf("%s answers %q", tool, body)
	}
	if answer.Error != nil {
		return http.StatusOK, answer.Error.Message, true, nil
	}
	if answer.Result == nil {
		return 0, "", false, fmt.Errorf("%s answers %q", tool, body)
	}
	texts := []string{}
	for _, content := range answer.Result.Content {
		texts = append(texts, content.Text)
	}
	return http.StatusOK, strings.Join(texts, "\n"), answer.Result.IsError, nil
}

func (self *aloneAssistants) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	bounded := func(ctx context.Context) (context.Context, context.CancelFunc) {
		return context.WithTimeout(ctx, self.edge.stack.settings.Tls.VisitTimeout)
	}
	// the person gives the assistant address in the browser of that name, and lets it read areas: the code they are shown
	of("/assistant/connect", func(ctx context.Context, value func(name string) string) (string, error) {
		ctx, cancel := bounded(ctx)
		defer cancel()
		return self.connect(ctx, value("name"), value("browser"), value("address"), strings.Split(value("areas"), " "))
	})
	of("/assistant/finish", func(ctx context.Context, value func(name string) string) (string, error) {
		ctx, cancel := bounded(ctx)
		defer cancel()
		return self.finish(ctx, value("name"), value("browser"))
	})
	of("/assistant/call", func(ctx context.Context, value func(name string) string) (string, error) {
		ctx, cancel := bounded(ctx)
		defer cancel()
		status, text, failed, err := self.call(ctx, value("name"), value("tool"), value("arguments"))
		if err != nil {
			return "", err
		}
		answer, err := json.Marshal(map[string]any{"status": status, "text": text, "failed": failed})
		return string(answer), err
	})
}
