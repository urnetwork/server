package api

// End to end through the router the api serves, against the database: when an
// agent key ends, by its deletion or its expiry, the client tokens it minted
// stop, as they do on its revoke (model/agent_key_end.go).

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/task"
)

// The root cause: a key's deletion and its expiry ended the key and left its
// clients, so their tokens kept signing in for as long as they live, and a
// deleted key's token could open more proxies. Only the revoke removed them.
func TestDeletedAgentKeysClientTokensStop(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		// a read that signs the client token in: a route that is public, as
		// find-providers2 is, answers a dead token too
		tokenStatus := func(self *agentKeyDbFixture, token string) int {
			return self.serve(http.MethodGet, "/preferences", "Bearer "+token, nil).Code
		}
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
				if status := tokenStatus(self, token); status != http.StatusOK {
					t.Fatalf("%s: before the end a client token answers %d, want 200", c.name, status)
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

			taskWorker := task.NewTaskWorkerWithDefaults(ctx)
			taskWorker.AddTargets(task.NewTaskTargetWithPost(model.RemoveEndedAgentKeyClients, model.RemoveEndedAgentKeyClientsPost))
			for range 40 {
				if _, _, _, err := taskWorker.EvalTasks(10); err != nil {
					t.Fatal(err)
				}
				if self.count(t, `SELECT count(*) FROM network_client WHERE client_id = $1 AND active`, clientId) == 0 {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			taskWorker.Close()
			for _, ended := range []struct {
				name  string
				token string
			}{{"the client", clientJwt}, {"its child", childJwt}} {
				if status := tokenStatus(self, ended.token); status != http.StatusUnauthorized {
					t.Errorf("%s: %s's token answers %d, want 401", c.name, ended.name, status)
				}
			}
			if status := tokenStatus(self, ownerJwt); status != http.StatusOK {
				t.Errorf("%s: the network's own client's token answers %d, want 200", c.name, status)
			}
			self.requireClientActive(t, clientId, false, c.name+": the client")
			self.requireClientActive(t, childClientId, false, c.name+": its child")
			self.requireClientActive(t, ownerClientId, true, c.name+": the network's own client")
			cancel()
		}
	})
}
