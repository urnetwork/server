package model_test

// The token endpoint of TestAgentKeysOnTheDatabase (agent_key_model_db_test.go).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
)

func init() {
	model.AgentKeyOAuthForTest.InstallSigner = oauth.Testing_InstallSigner
	model.AgentKeyOAuthForTest.Token = func(keyId server.Id, apiKey string) (int, map[string]any) {
		form := url.Values{
			"grant_type":    {oauth.GrantTypeClientCredentials},
			"client_id":     {oauth.AgentKeyClientId(keyId)},
			"client_secret": {apiKey},
			"scope":         {"mcp:read mcp:fetch offline_access"},
		}
		r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		oauth.TokenHandler(w, r)
		body := map[string]any{}
		json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body
	}
	model.AgentKeyOAuthForTest.Claims = func(accessToken string) (keyId server.Id, networkId server.Id, expireTime time.Time, err error) {
		claims, err := oauth.VerifyAccessToken(accessToken, oauth.DefaultResource)
		if err != nil {
			return
		}
		return *claims.ApiKeyId, claims.NetworkId, claims.ExpiresAt.Time, nil
	}
}
