package model

// POST /device/add is idempotent through its code (owner decision,
// 2026-12-11): an add of a code the caller's network holds already, a resend
// of an add whose answer was lost, is answered as the add that took the code
// was, and records no attempt against the network's limit of adds. Before,
// the resend was answered "Invalid code." and spent one of the network's ten
// adds in 30 minutes.

import (
	"context"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

func deviceAddTestAttempts(ctx context.Context, networkId server.Id) int {
	var count int
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM device_add_history WHERE network_id = $1`, networkId).Scan(&count))
	})
	return count
}

// A network and its admin's session, with one device.
func deviceAddTestNetwork(ctx context.Context, name string) (server.Id, server.Id, *session.ClientSession) {
	networkId := server.NewId()
	userId := server.NewId()
	Testing_CreateNetwork(ctx, networkId, name, userId)
	Testing_CreateDevice(ctx, networkId, server.NewId(), server.NewId(), "device"+name, "spec"+name)
	clientSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, name, false, false))
	return networkId, userId, clientSession
}

// The root cause for an adopt code: the add resent after its answer was lost
// is answered as the add was, and the network's attempts count the add once.
func TestDeviceAddResentForAnAdoptCodeAnswersTheAddAndSpendsNoAttempt(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, _, clientSession := deviceAddTestNetwork(ctx, "adoptresend")
		adopt, err := DeviceCreateAdoptCode(
			&DeviceCreateAdoptCodeArgs{DeviceName: "adopted", DeviceSpec: "specadopted"},
			session.Testing_CreateClientSession(ctx, nil),
		)
		if err != nil || adopt.Error != nil || adopt.AdoptCode == "" {
			t.Fatalf("no adopt code: %v %+v", err, adopt.Error)
		}

		first, err := DeviceAdd(&DeviceAddArgs{Code: adopt.AdoptCode}, clientSession)
		if err != nil || first.Error != nil {
			t.Fatalf("the add failed: %v %+v", err, first.Error)
		}
		resent, err := DeviceAdd(&DeviceAddArgs{Code: adopt.AdoptCode}, clientSession)
		if err != nil {
			t.Fatal(err)
		}

		if resent.Error != nil || resent.CodeType != CodeTypeAdopt || resent.Code != adopt.AdoptCode || resent.DeviceName != first.DeviceName || resent.DurationMinutes <= 0 {
			t.Fatalf("the resent add was answered %+v (error %+v), not as the add %+v", resent, resent.Error, first)
		}
		if attempts := deviceAddTestAttempts(ctx, networkId); attempts != 1 {
			t.Fatalf("an add and its resend recorded %d attempts, want one", attempts)
		}
	})
}

// The root cause for a share code: the add resent after its answer was lost
// is answered as the add was, and the network's attempts count the add once.
func TestDeviceAddResentForAShareCodeAnswersTheAddAndSpendsNoAttempt(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		sourceNetworkId := server.NewId()
		sourceUserId := server.NewId()
		sourceClientId := server.NewId()
		Testing_CreateNetwork(ctx, sourceNetworkId, "shareresendsource", sourceUserId)
		Testing_CreateDevice(ctx, sourceNetworkId, server.NewId(), sourceClientId, "shared", "specshared")
		sourceSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(sourceNetworkId, sourceUserId, "shareresendsource", false, false))
		share, err := DeviceCreateShareCode(&DeviceCreateShareCodeArgs{ClientId: sourceClientId, DeviceName: "shared"}, sourceSession)
		if err != nil || share.Error != nil || share.ShareCode == "" {
			t.Fatalf("no share code: %v %+v", err, share.Error)
		}
		guestNetworkId, _, guestSession := deviceAddTestNetwork(ctx, "shareresendguest")

		first, err := DeviceAdd(&DeviceAddArgs{Code: share.ShareCode}, guestSession)
		if err != nil || first.Error != nil {
			t.Fatalf("the add failed: %v %+v", err, first.Error)
		}
		resent, err := DeviceAdd(&DeviceAddArgs{Code: share.ShareCode}, guestSession)
		if err != nil {
			t.Fatal(err)
		}

		if resent.Error != nil || *resent != *first {
			t.Fatalf("the resent add was answered %+v (error %+v), not as the add %+v", resent, resent.Error, first)
		}
		if attempts := deviceAddTestAttempts(ctx, guestNetworkId); attempts != 1 {
			t.Fatalf("an add and its resend recorded %d attempts, want one", attempts)
		}
	})
}

// A code another network holds is refused, and spends an attempt, as before:
// only the network that holds a code gets the add again.
func TestDeviceAddOfACodeAnotherNetworkHoldsIsRefused(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, _, ownerSession := deviceAddTestNetwork(ctx, "adoptowner")
		otherNetworkId, _, otherSession := deviceAddTestNetwork(ctx, "adoptother")
		adopt, err := DeviceCreateAdoptCode(
			&DeviceCreateAdoptCodeArgs{DeviceName: "adopted", DeviceSpec: "specadopted"},
			session.Testing_CreateClientSession(ctx, nil),
		)
		if err != nil || adopt.Error != nil {
			t.Fatalf("no adopt code: %v %+v", err, adopt)
		}
		if first, err := DeviceAdd(&DeviceAddArgs{Code: adopt.AdoptCode}, ownerSession); err != nil || first.Error != nil {
			t.Fatalf("the add failed: %v %+v", err, first)
		}

		other, err := DeviceAdd(&DeviceAddArgs{Code: adopt.AdoptCode}, otherSession)
		if err != nil {
			t.Fatal(err)
		}
		if other.Error == nil {
			t.Fatalf("another network's add of a held code was answered %+v", other)
		}
		if attempts := deviceAddTestAttempts(ctx, otherNetworkId); attempts != 1 {
			t.Fatalf("a refused add recorded %d attempts, want one", attempts)
		}
	})
}
