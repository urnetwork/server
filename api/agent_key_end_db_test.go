package api

// End to end through the router the api serves, against the database: when an
// agent key ends, by its deletion or its expiry, the client tokens it minted
// stop, as they do on its revoke (model/agent_key_end.go).

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/task"
)

// agentKeyEndWorker runs the task that ends a key's clients, as the task
// worker does.
func agentKeyEndWorker(t testing.TB, ctx context.Context) *task.TaskWorker {
	t.Helper()
	taskWorker := task.NewTaskWorkerWithDefaults(ctx)
	t.Cleanup(taskWorker.Close)
	taskWorker.AddTargets(task.NewTaskTargetWithPost(model.RemoveEndedAgentKeyClients, model.RemoveEndedAgentKeyClientsPost))
	return taskWorker
}

// The root cause: a key's deletion and its expiry ended the key and left its
// clients, so their tokens kept signing in for as long as they live, and a
// deleted key's token could open more proxies. Only the revoke removed them.
func TestDeletedAgentKeysClientTokensStop(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for _, c := range []struct {
			name string
			end  func(self *agentKeyDbFixture)
		}{
			{"deleted", func(self *agentKeyDbFixture) {
				self.call(t, http.MethodPost, "/account/api-key/remove", self.root(), map[string]any{"id": self.agentKeyId}, http.StatusOK, nil)
			}},
			{"expired", func(self *agentKeyDbFixture) {
				expire := server.NowUtc().Add(time.Hour)
				var set model.SetApiKeyPolicyResult
				self.call(t, http.MethodPost, "/account/api-key/policy", self.root(), map[string]any{"id": self.agentKeyId, "policy": map[string]any{"expire_time": expire}}, http.StatusOK, &set)
				if set.Error != nil || set.Policy == nil || set.Policy.ExpireTime == nil {
					t.Fatalf("policy = %+v", set)
				}
				// the hour passes, for the key and for its task
				server.Tx(self.ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(self.ctx, `UPDATE account_api_key_policy SET expire_time = expire_time - interval '2 hours' WHERE api_key_id = $1`, self.agentKeyId))
					server.RaisePgResult(tx.Exec(self.ctx, `UPDATE pending_task SET run_at = run_at - interval '2 hours'`))
				})
			}},
		} {
			ctx, cancel := context.WithCancel(context.Background())
			self := newAgentKeyDbFixture(t, ctx, agentKeyDbTestCaps())
			clientId, clientJwt := self.mintClient(t, self.agent(), nil)
			childClientId, childJwt := self.mintClient(t, "Bearer "+clientJwt, &clientId)
			ownerClientId, ownerJwt := self.mintClient(t, self.root(), nil)
			for _, token := range []string{clientJwt, childJwt, ownerJwt} {
				if w := self.serve(http.MethodPost, "/network/find-providers2", "Bearer "+token, map[string]any{"specs": []any{}, "count": 1}); w.Code != http.StatusOK {
					t.Fatalf("%s: before the end a client token answers %d %q, want 200", c.name, w.Code, w.Body.String())
				}
			}

			c.end(self)

			// before the task runs, the token opens nothing more
			var refused model.AuthNetworkClientResult
			self.call(t, http.MethodPost, "/network/auth-client", "Bearer "+clientJwt, map[string]any{
				"description": "agent", "device_spec": "agent", "proxy_config": map[string]any{},
			}, http.StatusOK, &refused)
			if refused.Error == nil || refused.Error.AgentKeyRefused != model.AgentKeyRefusalRevoked {
				t.Errorf("%s: the ended key's client opened a proxy: %+v", c.name, refused)
			}

			taskWorker := agentKeyEndWorker(t, ctx)
			for range 40 {
				if _, _, _, err := taskWorker.EvalTasks(10); err != nil {
					t.Fatal(err)
				}
				if self.count(t, `SELECT count(*) FROM network_client WHERE client_id = $1 AND active`, clientId) == 0 {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			for _, ended := range []struct {
				name     string
				clientId server.Id
				token    string
			}{{"the client", clientId, clientJwt}, {"its child", childClientId, childJwt}} {
				self.requireClientActive(t, ended.clientId, false, c.name+": "+ended.name)
				if w := self.serve(http.MethodPost, "/network/find-providers2", "Bearer "+ended.token, map[string]any{"specs": []any{}, "count": 1}); w.Code != http.StatusUnauthorized {
					t.Errorf("%s: %s's token answers %d, want 401", c.name, ended.name, w.Code)
				}
			}
			self.requireClientActive(t, ownerClientId, true, c.name+": the network's own client")
			cancel()
		}
	})
}
