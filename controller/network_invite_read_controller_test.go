//go:build sidecar_pending

package controller

import (
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Guesses at invites run out for one address, whatever they name, and one invite's reads for every address together.
func TestReadingInvitesIsLimited(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const invite = "ur-invite-aaaaaaaaaaaaaaaaaaaaaaaaaa-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		read := func(address string, bearer string, settings *NetworkInviteReadSettings) error {
			clientSession := session.NewLocalClientSession(ctx, address, nil)
			defer clientSession.Cancel()
			result, err := readNetworkMemberInviteWithSettings(&model.ReadNetworkMemberInviteArgs{InviteBearer: bearer}, clientSession, settings)
			if err == nil && (result.Error == nil || result.Error.Code != model.NetworkInviteCodeInvalid) {
				t.Errorf("an invite that never was: %+v", result)
			}
			return err
		}
		if (&model.ReadNetworkMemberInviteArgs{InviteBearer: invite}).InviteId() == nil {
			t.Fatal("the test's bearer doesn't parse")
		}
		byAddress := &NetworkInviteReadSettings{AddressLimit: 2, AddressLookback: time.Minute}
		for i := range 2 {
			if err := read("192.0.2.21:1", "no invite", byAddress); err != nil {
				t.Fatalf("read %d: %v", i, err)
			}
		}
		requireEnrollRefusal(t, read("192.0.2.21:2", invite, byAddress), http.StatusTooManyRequests, "rate_limited")
		if err := read("198.51.100.21:1", invite, byAddress); err != nil {
			t.Fatalf("another address: %v", err)
		}

		byInvite := &NetworkInviteReadSettings{InviteLimit: 2, InviteLookback: time.Minute}
		for i, address := range []string{"192.0.2.31:1", "198.51.100.31:1"} {
			if err := read(address, invite, byInvite); err != nil {
				t.Fatalf("read %d: %v", i, err)
			}
		}
		requireEnrollRefusal(t, read("203.0.113.31:1", invite, byInvite), http.StatusTooManyRequests, "rate_limited")
	})
}
