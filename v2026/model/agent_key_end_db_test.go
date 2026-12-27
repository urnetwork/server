package model

// Every way an agent key ends removes the clients it opened, and no other, and
// a client opened as the key ends is refused (agent_key_end.go). The api's test
// covers their tokens (api/agent_key_end_db_test.go). Needs the test database
// (server.DefaultTestEnv).

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

func agentKeyEndTestClient(t testing.TB, clientSession *session.ClientSession) server.Id {
	t.Helper()
	client, err := AuthNetworkClient(&AuthNetworkClientArgs{Description: "agent client", DeviceSpec: "agent"}, clientSession)
	if err != nil || client.Error != nil || client.ClientId == nil {
		t.Fatalf("client = %+v err = %v", client, err)
	}
	return *client.ClientId
}

func agentKeyEndTestKey(t testing.TB, owner *session.ClientSession, expire *time.Time) *CreateApiKeyResult {
	t.Helper()
	created, err := CreateApiKey(&CreateApiKeyArgs{Name: "agent", Agent: &AgentKeyPolicyArgs{SpendCapDayUsd: agentKeyDbTestFloat(1), ExpireTime: expire}}, owner)
	if err != nil || created.Error != nil {
		t.Fatalf("key = %+v err = %v", created, err)
	}
	return created
}

// Runs the key's task until it is pending no more, or only for a later time.
func agentKeyEndTestRun(t testing.TB, ctx context.Context) {
	t.Helper()
	taskWorker := task.NewTaskWorkerWithDefaults(ctx)
	defer taskWorker.Close()
	taskWorker.AddTargets(task.NewTaskTargetWithPost(RemoveEndedAgentKeyClients, RemoveEndedAgentKeyClientsPost))
	for range 40 {
		if _, _, _, err := taskWorker.EvalTasks(10); err != nil {
			t.Fatal(err)
		}
		if due := agentKeyEndTestCount(ctx, `SELECT count(*) FROM pending_task WHERE function_name LIKE '%RemoveEndedAgentKeyClients' AND run_at <= $1`, server.NowUtc()); due == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the key's task did not finish")
}

func agentKeyEndTestCount(ctx context.Context, sql string, args ...any) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&count))
	})
	return
}

func agentKeyEndTestExec(ctx context.Context, sql string, args ...any) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, sql, args...))
	})
}

// The root cause: only a revoke removed a key's clients, and only the ones its
// own request reached. A deletion, an expiry and the claim of the account by
// its verified owner left every one of them signed in.
func TestEndedAgentKeysClientsAreRemoved(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "agentend", userId)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "agentend", false, false))

		// the hour of the keys' expiry passes, for the key and for its task
		expires := server.NowUtc().Add(time.Hour)
		for _, c := range []struct {
			name   string
			expire *time.Time
			end    func(apiKeyId server.Id, clientId server.Id)
		}{
			{"deleted", nil, func(apiKeyId server.Id, clientId server.Id) {
				if err := DeleteApiKey(&apiKeyId, owner); err != nil {
					t.Fatal(err)
				}
			}},
			{"expired", &expires, func(apiKeyId server.Id, clientId server.Id) {
				agentKeyEndTestExec(ctx, `UPDATE account_api_key_policy SET expire_time = expire_time - interval '2 hours' WHERE api_key_id = $1`, apiKeyId)
				agentKeyEndTestExec(ctx, `UPDATE pending_task SET run_at = run_at - interval '2 hours'`)
			}},
			{"revoked, with a client its request did not reach", nil, func(apiKeyId server.Id, clientId server.Id) {
				if _, err := RevokeApiKey(&RevokeApiKeyArgs{ApiKeyId: apiKeyId}, owner); err != nil {
					t.Fatal(err)
				}
				agentKeyEndTestExec(ctx, `UPDATE network_client SET active = true WHERE client_id = $1`, clientId)
				agentKeyEndTestExec(ctx, `UPDATE pending_task SET run_at = run_at - interval '2 minutes'`)
			}},
			{"deleted before the task existed", nil, func(apiKeyId server.Id, clientId server.Id) {
				agentKeyEndTestExec(ctx, `DELETE FROM account_api_key WHERE api_key_id = $1`, apiKeyId)
				server.Tx(ctx, func(tx server.PgTx) {
					ScheduleAgentKeyEnds(session.NewLocalClientSession(ctx, "0.0.0.0:0", nil), tx)
				})
			}},
		} {
			ended := agentKeyEndTestKey(t, owner, c.expire)
			kept := agentKeyEndTestKey(t, owner, nil)
			endedClientId := agentKeyEndTestClient(t, agentKeyDbTestKeySession(ctx, networkId, userId, ended.Id))
			keptClientId := agentKeyEndTestClient(t, agentKeyDbTestKeySession(ctx, networkId, userId, kept.Id))
			ownerClientId := agentKeyEndTestClient(t, owner)

			c.end(ended.Id, endedClientId)
			agentKeyEndTestRun(t, ctx)

			if testingClientActive(ctx, endedClientId) {
				t.Errorf("%s: the key's client is still active", c.name)
			}
			if !testingClientActive(ctx, keptClientId) || !testingClientActive(ctx, ownerClientId) {
				t.Errorf("%s: a client of another credential was removed", c.name)
			}
		}
	})
}

// The verified owner's claim of an account deletes its keys, and ends their
// clients with them. The clients the new owner opens, itself and with a key of
// its own, before and after the old key's task runs, are not touched.
func TestVerifierTakeoverEndsAgentKeyClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		userAuth := emailClaimTestAddress("agent-key-handover")
		networkId, userId := emailClaimSignUp(t, ctx, emailClaimTestSession(ctx, 11, nil), userAuth, "claimant-password")
		claimant := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "handover", false, false))
		agent := agentKeyEndTestKey(t, claimant, nil)
		clientId := agentKeyEndTestClient(t, agentKeyDbTestKeySession(ctx, networkId, userId, agent.Id))

		verifier := emailClaimTestSession(ctx, 13, nil)
		result := emailClaimVerify(t, verifier, userAuth, emailClaimCode(t, ctx, verifier, userAuth))
		if result.Error != nil || result.Network == nil {
			t.Fatalf("the verifier was not signed in: %+v", result)
		}
		ownerJwt, err := session.ParseByJwt(ctx, result.Network.ByJwt)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ownerJwt.NetworkId, networkId)
		newOwner := session.Testing_CreateClientSession(ctx, ownerJwt)
		newAgent := agentKeyEndTestKey(t, newOwner, nil)
		newOwnerClients := map[string]server.Id{
			"the new owner's client":       agentKeyEndTestClient(t, newOwner),
			"the new owner's key's client": agentKeyEndTestClient(t, agentKeyDbTestKeySession(ctx, networkId, userId, newAgent.Id)),
		}
		connect.AssertEqual(t, testingClientActive(ctx, clientId), true)

		agentKeyEndTestRun(t, ctx)
		// and the task worker's start finds nothing more to end
		server.Tx(ctx, func(tx server.PgTx) {
			ScheduleAgentKeyEnds(session.NewLocalClientSession(ctx, "0.0.0.0:0", nil), tx)
		})
		agentKeyEndTestRun(t, ctx)

		if testingClientActive(ctx, clientId) {
			t.Error("the old key's client is still active")
		}
		for name, newOwnerClientId := range newOwnerClients {
			if !testingClientActive(ctx, newOwnerClientId) {
				t.Errorf("%s was removed", name)
			}
		}
		again := agentKeyEndTestClient(t, agentKeyDbTestKeySession(ctx, networkId, userId, newAgent.Id))
		connect.AssertEqual(t, testingClientActive(ctx, again), true)
	})
}

// A key whose expiry was moved keeps its clients at the first time, and its
// task runs again at the new one.
func TestAgentKeyWithALaterExpiryKeepsItsClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "agentlater", userId)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "agentlater", false, false))

		first := server.NowUtc().Add(time.Hour)
		agent := agentKeyEndTestKey(t, owner, &first)
		clientId := agentKeyEndTestClient(t, agentKeyDbTestKeySession(ctx, networkId, userId, agent.Id))
		later := server.NowUtc().Add(48 * time.Hour)
		set, err := SetApiKeyPolicy(&SetApiKeyPolicyArgs{ApiKeyId: agent.Id, Policy: AgentKeyPolicyArgs{ExpireTime: &later}}, owner)
		if err != nil || set.Error != nil {
			t.Fatalf("policy = %+v err = %v", set, err)
		}
		// the first expiry passes
		agentKeyEndTestExec(ctx, `UPDATE pending_task SET run_at = run_at - interval '2 hours'`)
		agentKeyEndTestRun(t, ctx)

		connect.AssertEqual(t, testingClientActive(ctx, clientId), true)
		pending := agentKeyEndTestCount(ctx, `SELECT count(*) FROM pending_task WHERE function_name LIKE '%RemoveEndedAgentKeyClients' AND $1 < run_at`, server.NowUtc().Add(47*time.Hour))
		connect.AssertEqual(t, pending, 1)
	})
}

// A client admitted before the key ended, and created after, is refused in the
// transaction that would record it, and nothing of it stays.
func TestAgentKeyEndedAfterAdmissionOpensNoClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "agentrace", userId)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "agentrace", false, false))
		agent := agentKeyEndTestKey(t, owner, nil)
		keySession := agentKeyDbTestKeySession(ctx, networkId, userId, agent.Id)
		args := &AuthNetworkClientArgs{Description: "agent client", DeviceSpec: "agent"}

		admission, refused := agentKeyClientAdmission(args, keySession)
		if refused != nil || admission.agentKeyId == nil {
			t.Fatalf("the live key was refused: %+v", refused)
		}
		if err := DeleteApiKey(&agent.Id, owner); err != nil {
			t.Fatal(err)
		}
		before := agentKeyEndTestCount(ctx, `SELECT count(*) FROM network_client WHERE network_id = $1`, networkId)
		result, err := mintNetworkClient(args, keySession, nil, false, admission)
		connect.AssertEqual(t, err, nil)
		if result.Error == nil || result.Error.AgentKeyRefused != AgentKeyRefusalRevoked || result.ClientId != nil {
			t.Fatalf("the ended key opened a client: %+v", result)
		}
		connect.AssertEqual(t, agentKeyEndTestCount(ctx, `SELECT count(*) FROM network_client WHERE network_id = $1`, networkId), before)
	})
}
