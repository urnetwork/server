package handlers

// Agent keys and their usage (sidecar DESIGN-MCP.md §51.5, §51.12;
// model/agent_key_model.go, model/agent_usage_model.go).

import (
	"net/http"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// POST /account/api-key/revoke {id}: one-switch revoke.
func RevokeApiKey(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.RevokeApiKey, w, r)
}

// POST /account/api-key/policy {id, policy}: an agent key's caps, locations,
// expiry and payment cap.
func SetApiKeyPolicy(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.SetApiKeyPolicy, w, r)
}

// GET /account/usage?key=&from=&to=: per key per UTC day, counts only.
func GetApiKeyUsage(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	args := &model.GetApiKeyUsageArgs{
		From: query.Get("from"),
		To:   query.Get("to"),
	}
	badKey := false
	if key := query.Get("key"); key != "" {
		if apiKeyId, err := server.ParseId(key); err == nil {
			args.ApiKeyId = &apiKeyId
		} else {
			badKey = true
		}
	}
	router.WrapRequireAuth(
		func(clientSession *session.ClientSession) (*model.GetApiKeyUsageResult, error) {
			if badKey {
				return &model.GetApiKeyUsageResult{Error: &model.GetApiKeyUsageError{Message: "key is a key id."}}, nil
			}
			return model.GetApiKeyUsage(args, clientSession)
		},
		w,
		r,
	)
}
