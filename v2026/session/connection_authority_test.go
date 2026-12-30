package session

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A retired connection authority stays retired: a publication of the same
// generation that reaches Redis after the retirement (a renewal on its way
// when the transport ended) publishes nothing, and other generations of the
// client publish as before.
func TestConnectionAuthorityRetiredGenerationIsNotRepublished(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		clientId := server.NewId()
		credential := &ByJwt{NetworkId: server.NewId(), UserId: server.NewId(), ClientId: &clientId}
		generation := server.NewId()
		now := server.NowUtc()
		if err := PublishConnectionAuthority(ctx, credential, generation, 1, now.Add(AuthorizationLeaseDuration), time.Time{}); err != nil {
			t.Fatal(err)
		}
		if authority, err := ReadConnectionAuthority(ctx, clientId, &generation, server.NowUtc()); err != nil || authority == nil {
			t.Fatal("the published authority was not read", authority, err)
		}
		if err := RetireConnectionAuthority(ctx, clientId, generation); err != nil {
			t.Fatal(err)
		}
		// the late renewal of the retired generation
		if err := PublishConnectionAuthority(ctx, credential, generation, 1, now.Add(AuthorizationLeaseDuration), time.Time{}); err != nil {
			t.Fatal(err)
		}
		if authority, err := ReadConnectionAuthority(ctx, clientId, &generation, server.NowUtc()); err != nil || authority != nil {
			t.Fatal("a publication after the retirement republished the retired generation", authority, err)
		}
		if authority, err := ReadConnectionAuthority(ctx, clientId, nil, server.NowUtc()); err != nil || authority != nil {
			t.Fatal("a publication after the retirement republished the client's authority", authority, err)
		}
		// the record of retired generations expires with its hold
		var retiredExpireMillis int64
		if err := server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
			var err error
			retiredExpireMillis, err = r.Do(ctx, "PEXPIRETIME", connectionAuthorityWriteKeys(clientId)[2]).Int64()
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if latest := server.NowUtc().Add(connectionAuthorityRetiredHold).UnixMilli(); retiredExpireMillis <= 0 || latest < retiredExpireMillis {
			t.Fatal("the retired generations do not expire with their hold", retiredExpireMillis, latest)
		}

		next := server.NewId()
		if err := PublishConnectionAuthority(ctx, credential, next, 1, server.NowUtc().Add(AuthorizationLeaseDuration), time.Time{}); err != nil {
			t.Fatal(err)
		}
		if authority, err := ReadConnectionAuthority(ctx, clientId, nil, server.NowUtc()); err != nil || authority == nil || authority.Generation != next {
			t.Fatal("the client's next generation was not published", authority, err)
		}
	})
}
