package model

// The adopt code budgets (device_adopt_code_limit.go, idempotency item 18),
// against Redis and the database through deviceCreateAdoptCode, with the
// budgets' clock moved by the test instead of waiting for a window. Besides
// the settings and that clock, they use only what the code before the change
// has, and they fail there: nothing limited adopt codes, and every request
// stored one.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// One adopt code request for deviceName from clientAddress at now, which must
// store a code when it is admitted.
func deviceAdoptCodeTestCreate(t testing.TB, ctx context.Context, clientAddress string, deviceName string, now time.Time, settings *DeviceAdoptCodeLimitSettings) error {
	t.Helper()
	clientSession := session.Testing_CreateClientSession(ctx, nil)
	clientSession.ClientAddress = clientAddress
	result, err := deviceCreateAdoptCode(&DeviceCreateAdoptCodeArgs{DeviceName: deviceName, DeviceSpec: "adopt-limit"}, clientSession, now, settings)
	if err == nil && (result == nil || result.AdoptCode == "" || result.AdoptSecret == "") {
		t.Fatalf("an admitted request made no code: %+v", result)
	}
	return err
}

// The refusal of an adopt code request: a 429 that waits the longer window.
func deviceAdoptCodeTestRequireRefused(t testing.TB, err error, settings *DeviceAdoptCodeLimitSettings, what string) {
	t.Helper()
	var rateLimit interface{ RetryAfterSeconds() int }
	if err == nil || !strings.HasPrefix(err.Error(), "429 ") || !errors.As(err, &rateLimit) {
		t.Fatalf("%s: err = %v, want a 429 refusal", what, err)
	}
	if got, want := rateLimit.RetryAfterSeconds(), int(max(settings.AddressWindow, settings.GlobalWindow)/time.Second); got != want {
		t.Fatalf("%s: retry after %d s, want %d s", what, got, want)
	}
}

// One client network, a /29, gets AddressLimit adopt codes in AddressWindow,
// from any of its addresses. The next request is refused with a 429 and
// stores nothing; another client network is admitted, and so is a request
// whose address cannot be read. A refused request counts too, so the client
// network stays refused until the window has passed since the codes it spent,
// and is admitted again then.
func TestAdoptCodesOfOneClientNetworkAreLimited(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultDeviceAdoptCodeLimitSettings()
		now := server.NowUtc()
		deviceName := "adopt-limit-" + server.NewId().String()
		stored := func() int {
			return countRows(ctx, `SELECT COUNT(*) FROM device_adopt WHERE device_name = $1`, deviceName)
		}

		// 203.0.113.8/29
		for i := range settings.AddressLimit {
			if err := deviceAdoptCodeTestCreate(t, ctx, fmt.Sprintf("203.0.113.%d:4000", 8+i%8), deviceName, now, settings); err != nil {
				t.Fatalf("code %d of the budget was refused: %v", i+1, err)
			}
		}
		err := deviceAdoptCodeTestCreate(t, ctx, "203.0.113.15:4001", deviceName, now, settings)
		deviceAdoptCodeTestRequireRefused(t, err, settings, "the code past the budget")
		if count := stored(); count != settings.AddressLimit {
			t.Fatalf("%d codes stored, want the %d of the budget", count, settings.AddressLimit)
		}

		if err := deviceAdoptCodeTestCreate(t, ctx, "198.51.100.9:4000", deviceName, now, settings); err != nil {
			t.Fatalf("another client network was refused: %v", err)
		}
		if err := deviceAdoptCodeTestCreate(t, ctx, "", deviceName, now, settings); err != nil {
			t.Fatalf("a request whose address cannot be read was refused: %v", err)
		}

		err = deviceAdoptCodeTestCreate(t, ctx, "203.0.113.9:4002", deviceName, now.Add(settings.AddressWindow-time.Millisecond), settings)
		deviceAdoptCodeTestRequireRefused(t, err, settings, "a code just before the window passed")
		if err := deviceAdoptCodeTestCreate(t, ctx, "203.0.113.10:4003", deviceName, now.Add(settings.AddressWindow), settings); err != nil {
			t.Fatalf("the client network was refused once the window passed: %v", err)
		}
		if count := stored(); count != settings.AddressLimit+3 {
			t.Fatalf("%d codes stored, want %d", count, settings.AddressLimit+3)
		}
	})
}

// All callers together get GlobalLimit adopt codes in GlobalWindow, so many
// client networks cannot spread a flood thin under their own budgets: past it
// a client network whose own budget is whole is refused, until the window has
// passed.
func TestAdoptCodesOfAllCallersShareACeiling(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultDeviceAdoptCodeLimitSettings()
		settings.GlobalLimit = 3
		now := server.NowUtc()
		deviceName := "adopt-ceiling-" + server.NewId().String()

		// each from a /29 of its own
		for i := range settings.GlobalLimit {
			if err := deviceAdoptCodeTestCreate(t, ctx, fmt.Sprintf("198.51.100.%d:4000", 8*i+1), deviceName, now, settings); err != nil {
				t.Fatalf("code %d of the ceiling was refused: %v", i+1, err)
			}
		}
		err := deviceAdoptCodeTestCreate(t, ctx, "198.51.100.25:4000", deviceName, now, settings)
		deviceAdoptCodeTestRequireRefused(t, err, settings, "a code past the ceiling")
		if count := countRows(ctx, `SELECT COUNT(*) FROM device_adopt WHERE device_name = $1`, deviceName); count != settings.GlobalLimit {
			t.Fatalf("%d codes stored, want the %d of the ceiling", count, settings.GlobalLimit)
		}
		if err := deviceAdoptCodeTestCreate(t, ctx, "198.51.100.33:4000", deviceName, now.Add(settings.GlobalWindow), settings); err != nil {
			t.Fatalf("a code once the window passed was refused: %v", err)
		}
	})
}
