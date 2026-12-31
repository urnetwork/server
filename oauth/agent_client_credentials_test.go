package oauth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

func TestAgentKeyClientId(t *testing.T) {
	apiKeyId := server.NewId()
	clientId := AgentKeyClientId(apiKeyId)
	connect.AssertEqual(t, strings.HasPrefix(clientId, AgentKeyClientIdPrefix), true)
	parsed, ok := AgentKeyIdOfClientId(clientId)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, parsed, apiKeyId)
	// the key's id is taken in either spelling, and both name one client
	plainId := AgentKeyClientIdPrefix + strings.ReplaceAll(apiKeyId.String(), "-", "")
	parsed, ok = AgentKeyIdOfClientId(plainId)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, parsed, apiKeyId)
	connect.AssertEqual(t, sameAgentKeyClientId(clientId, plainId), true)
	connect.AssertEqual(t, sameAgentKeyClientId(clientId, AgentKeyClientId(server.NewId())), false)
	connect.AssertEqual(t, sameAgentKeyClientId(clientId, "another client"), false)
	for _, other := range []string{"", "urn_agent_", "urn_agent_nope", "https://client.example/meta.json", strings.ToUpper(clientId)} {
		_, ok := AgentKeyIdOfClientId(other)
		connect.AssertEqual(t, ok, false)
	}
}

func agentClientCredentialsTestResponse(t *testing.T, form url.Values, basicId string, basicSecret string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if basicId != "" {
		r.SetBasicAuth(url.QueryEscape(basicId), url.QueryEscape(basicSecret))
	}
	w := httptest.NewRecorder()
	TokenHandler(w, r)
	body := map[string]any{}
	json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

// The grant is for an agent key's own client only, and needs its key. These
// refusals come before any key is read.
func TestAgentClientCredentialsRefusesOtherClients(t *testing.T) {
	status, body := agentClientCredentialsTestResponse(t, url.Values{"grant_type": {GrantTypeClientCredentials}}, "", "")
	connect.AssertEqual(t, status, http.StatusBadRequest)
	connect.AssertEqual(t, body["error"], "invalid_client")

	status, body = agentClientCredentialsTestResponse(t, url.Values{
		"grant_type":    {GrantTypeClientCredentials},
		"client_id":     {"https://client.example/meta.json"},
		"client_secret": {"urn_x"},
	}, "", "")
	connect.AssertEqual(t, status, http.StatusBadRequest)
	connect.AssertEqual(t, body["error"], "unauthorized_client")

	// one method only
	status, body = agentClientCredentialsTestResponse(t, url.Values{
		"grant_type":    {GrantTypeClientCredentials},
		"client_secret": {"urn_x"},
	}, AgentKeyClientId(server.NewId()), "urn_y")
	connect.AssertEqual(t, status, http.StatusUnauthorized)
	connect.AssertEqual(t, body["error"], "invalid_client")
}
