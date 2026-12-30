//go:build sidecar_pending

package controller

// What api keeps in Redis of the reads of an invitation, against §2.8's list, which says what our servers can see (I-18).

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// One read leaves the count of its caller's address and the count of its invite, and api-3's store names the family of each.
func TestReadingAnInviteLeavesWhatTheMetadataListNames(t *testing.T) {
	const listPath = "../../sidecar/metadata_list.yml"
	listBytes, err := os.ReadFile(listPath)
	if errors.Is(err, os.ErrNotExist) {
		t.Skipf("no sidecar checkout beside the server (%s)", listPath)
	}
	if err != nil {
		t.Fatal(err)
	}
	_, row, _ := strings.Cut(string(listBytes), "\napi-3:\n")
	_, store, _ := strings.Cut(row, "  store: ")
	store, _, _ = strings.Cut(store, "\n")

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientSession := session.NewLocalClientSession(ctx, "192.0.2.41:1", nil)
		defer clientSession.Cancel()
		args := &model.ReadNetworkMemberInviteArgs{InviteBearer: "ur-invite-aaaaaaaaaaaaaaaaaaaaaaaaaa-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
		if _, err := readNetworkMemberInviteWithSettings(args, clientSession, &NetworkInviteReadSettings{
			AddressLimit: 2, AddressLookback: time.Minute, InviteLimit: 2, InviteLookback: time.Minute,
		}); err != nil {
			t.Fatal(err)
		}
		rateLimitClient, err := server.NewRateLimitClient(clientSession.ClientAddress)
		if err != nil {
			t.Fatal(err)
		}
		byAddress, _ := server.IpRateLimitAttemptRedisKeys(networkInviteReadRateLimitKeyPrefix, "", rateLimitClient.IpHashHex())
		_, byInvite := server.IpRateLimitAttemptRedisKeys(networkInviteReadRateLimitKeyPrefix, "invite_"+args.InviteId().String(), rateLimitClient.IpHashHex())
		for _, kept := range []struct {
			what string
			key  string
			name string
		}{
			{what: "the caller's address", key: byAddress, name: "POST /network/member-invite-read's"},
			{what: "the invite", key: byInvite, name: "{invite_<invite_id>}"},
		} {
			server.Redis(ctx, func(r server.RedisClient) {
				if count, err := r.Exists(ctx, kept.key).Result(); err != nil || count != 1 {
					t.Errorf("a read left no count of %s under %s: %v", kept.what, kept.key, err)
				}
			})
			if !strings.Contains(store, kept.name) {
				t.Errorf("the list does not name %s, the count of %s", kept.name, kept.what)
			}
		}
	})
}
