// A stream's fence ends after every record it closes, whoever writes them.
package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// When each of a stream's records expires, in Redis's own milliseconds; -2 for
// a record that is not stored.
func streamRecordExpireMillis(t testing.TB, ctx context.Context, streamId server.Id) (binding int64, participants int64, fence int64) {
	t.Helper()
	if err := server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
		for suffix, millis := range map[string]*int64{"b": &binding, "p": &participants, "r": &fence} {
			var err error
			if *millis, err = r.Do(ctx, "PEXPIRETIME", streamAuthorityKey(streamId, suffix)).Int64(); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return
}

func requireStreamFenceEndsLast(t testing.TB, ctx context.Context, streamId server.Id, after string) {
	t.Helper()
	binding, participants, fence := streamRecordExpireMillis(t, ctx, streamId)
	if fence < 0 {
		t.Fatalf("after %s the stream has no fence", after)
	}
	if fence < binding || fence < participants {
		t.Fatalf("after %s the fence ends at %d, before the binding (%d) or the participants (%d)", after, fence, binding, participants)
	}
}

func requireStreamOutcome(t testing.TB, ctx context.Context, streamId server.Id, want StreamAuthorizationOutcome, after string) {
	t.Helper()
	answer, err := AuthorizeStream(ctx, streamId, server.NowUtc())
	if err != nil {
		t.Fatal(err)
	}
	if answer.Outcome != want || answer.Allowed != (want == StreamAuthorizationOutcomeLive) {
		t.Fatalf("after %s the read says %d (allowed %v), want %d", after, answer.Outcome, answer.Allowed, want)
	}
}

// One connection per client, authorized for a minute.
func connectStreamTestClients(t testing.TB, ctx context.Context, clientIds []server.Id, generations []server.Id) {
	t.Helper()
	for i, clientId := range clientIds {
		credential := session.NewByJwt(server.NewId(), server.NewId(), "stream-fence", false, false).Client(server.NewId(), clientId)
		if err := session.PublishConnectionAuthority(ctx, credential, generations[i], 1, server.NowUtc().Add(time.Minute), time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
}

// The scripts that write a stream's records, in every order the platform runs
// them once the stream is withdrawn: the withdrawal, later publications and
// another read. The read stays withdrawn through a renewed first connection.
func TestStreamFenceEndsAfterTheRecordsItCloses(t *testing.T) {
	env := server.DefaultTestEnv()
	env.ApplyDbMigrations = false
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		streamId := server.NewId()
		clientIds, generations := []server.Id{server.NewId(), server.NewId()}, []server.Id{server.NewId(), server.NewId()}
		key := newStreamKey(clientIds[0], clientIds[1], nil)
		requireStreamOutcome(t, ctx, streamId, StreamAuthorizationOutcomeMissing, "nothing")

		server.Raise(storeStreamParticipants(ctx, streamId, key))
		requireStreamOutcome(t, ctx, streamId, StreamAuthorizationOutcomeNotBound, "the publication")
		connectStreamTestClients(t, ctx, clientIds, generations)
		requireStreamOutcome(t, ctx, streamId, StreamAuthorizationOutcomeLive, "both connections")

		server.Raise(session.RetireConnectionAuthority(ctx, clientIds[0], generations[0]))
		requireStreamOutcome(t, ctx, streamId, StreamAuthorizationOutcomeWithdrawn, "a lost connection")
		requireStreamFenceEndsLast(t, ctx, streamId, "the withdrawal")

		connectStreamTestClients(t, ctx, clientIds, generations)
		requireStreamOutcome(t, ctx, streamId, StreamAuthorizationOutcomeWithdrawn, "the first connection's renewal")
		for _, ahead := range []time.Duration{time.Hour, 8 * time.Hour, 8*time.Hour + 30*time.Minute, time.Hour} {
			server.Raise(storeStreamParticipantsUntil(ctx, streamId, key, time.Now().Add(ahead).UnixMilli()))
			requireStreamFenceEndsLast(t, ctx, streamId, "a publication "+ahead.String()+" ahead")
			requireStreamOutcome(t, ctx, streamId, StreamAuthorizationOutcomeWithdrawn, "a publication "+ahead.String()+" ahead")
		}

		// a lost binding leaves the fence to refuse a new one
		server.Raise(server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
			return r.Del(ctx, streamAuthorityKey(streamId, "b")).Err()
		}))
		requireStreamOutcome(t, ctx, streamId, StreamAuthorizationOutcomeWithdrawn, "a lost binding")
		if binding, _, _ := streamRecordExpireMillis(t, ctx, streamId); binding != -2 {
			t.Fatal("a fenced stream was bound again")
		}
	})
}

// The stream's own end sets the fence too, and a replay of its creation that
// publishes the same stream again is refused while the fence lives.
func TestStreamRemovalFenceEndsAfterTheRecordsItCloses(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		contractId := server.NewId()
		clientIds, generations := []server.Id{server.NewId(), server.NewId()}, []server.Id{server.NewId(), server.NewId()}
		ctx := WithAddStreamBinding(t.Context(), clientIds[0], clientIds[1], nil)
		streamId := AddToStream(ctx, contractId, clientIds[0], clientIds[1], nil)
		connectStreamTestClients(t, ctx, clientIds, generations)
		requireStreamOutcome(t, ctx, streamId, StreamAuthorizationOutcomeLive, "both connections")

		if removedId, ok := RemoveFromStream(ctx, contractId); !ok || removedId != streamId {
			t.Fatal("the last contract did not end its stream")
		}
		if _, hops := GetStreamHops(ctx, clientIds[0]); len(hops) != 0 {
			t.Fatal("an ended stream is still listed")
		}
		requireStreamFenceEndsLast(t, ctx, streamId, "the stream's end")
		requireStreamOutcome(t, ctx, streamId, StreamAuthorizationOutcomeWithdrawn, "the stream's end")

		if replayedId := AddToStream(ctx, contractId, clientIds[0], clientIds[1], nil); replayedId != streamId {
			t.Fatal("the replay started another stream")
		}
		requireStreamFenceEndsLast(t, ctx, streamId, "a replayed creation")
		requireStreamOutcome(t, ctx, streamId, StreamAuthorizationOutcomeWithdrawn, "a replayed creation")
	})
}
