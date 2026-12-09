package model

import (
	"context"
	"fmt"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// A seedphrase sign-up draws a random word-word-NN network name. The
// 2026-12-07 correctness audit of Main found the draw made once, outside the
// transaction: when another network held the name, the insert met
// network_network_name_key, server.Tx's rerun repeated the same name, and
// the sign-up answered 500. A taken name is drawn again, and the network,
// its token and the result carry the name created.
func TestSeedphraseSignupDrawsAnotherNameWhenItsNameIsTaken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		takenName := fmt.Sprintf("taken-%s", server.NewId().String()[:13])
		Testing_CreateNetwork(ctx, server.NewId(), takenName, server.NewId())
		freeName := fmt.Sprintf("free-%s", server.NewId().String()[:13])

		draws := []string{takenName, freeName}
		drawCount := 0
		settings := DefaultNetworkCreateSeedphraseSettings()
		settings.GenerateName = func() (string, error) {
			name := draws[min(drawCount, len(draws)-1)]
			drawCount += 1
			return name, nil
		}

		clientSession := session.NewLocalClientSession(ctx, "192.0.2.51:40051", nil)
		defer clientSession.Cancel()
		var result *NetworkCreateResult
		var err error
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("the sign-up whose first drawn name is taken raised: %v", r)
				}
			}()
			result, err = networkCreateWithSeedphraseSettings(NetworkCreateArgs{Terms: true}, clientSession, settings)
		}()
		if err != nil || result == nil || result.Error != nil || result.Network == nil || result.Network.ByJwt == nil {
			t.Fatalf("seedphrase sign-up = %+v, %v", result, err)
		}
		if drawCount != 2 {
			t.Fatalf("names drawn = %d, want 2", drawCount)
		}
		if result.Network.NetworkName != freeName {
			t.Fatalf("the result names the network %q, want %q", result.Network.NetworkName, freeName)
		}
		claims, err := session.ParseByJwt(ctx, *result.Network.ByJwt)
		if err != nil || claims.NetworkName != freeName {
			t.Fatalf("the token names the network %+v, %v, want %q", claims, err, freeName)
		}
		var networkName string
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT network_name FROM network WHERE network_id = $1`, result.Network.NetworkId).Scan(&networkName))
		})
		if networkName != freeName {
			t.Fatalf("the network is named %q, want %q", networkName, freeName)
		}
	})
}

// A sign-up whose every draw is taken stops after its NameAttempts draws and
// answers with the sign-up's error rather than raising; each refused attempt
// rolled back whole, so it left no seedphrase user behind.
func TestSeedphraseSignupStopsAfterItsNameAttempts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		takenName := fmt.Sprintf("taken-%s", server.NewId().String()[:13])
		Testing_CreateNetwork(ctx, server.NewId(), takenName, server.NewId())

		drawCount := 0
		settings := DefaultNetworkCreateSeedphraseSettings()
		settings.NameAttempts = 3
		settings.GenerateName = func() (string, error) {
			drawCount += 1
			return takenName, nil
		}

		clientSession := session.NewLocalClientSession(ctx, "192.0.2.52:40052", nil)
		defer clientSession.Cancel()
		result, err := networkCreateWithSeedphraseSettings(NetworkCreateArgs{Terms: true}, clientSession, settings)
		if err != nil || result == nil || result.Error == nil || result.Network != nil {
			t.Fatalf("seedphrase sign-up with only taken names = %+v, %v, want its error", result, err)
		}
		if drawCount != 3 {
			t.Fatalf("names drawn = %d, want 3", drawCount)
		}
		var seedphraseUsers int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM network_user WHERE user_name = $1 AND auth_type = $2`, takenName, AuthTypeSeedphrase).Scan(&seedphraseUsers))
		})
		if seedphraseUsers != 0 {
			t.Fatalf("refused attempts left %d seedphrase users", seedphraseUsers)
		}
	})
}
