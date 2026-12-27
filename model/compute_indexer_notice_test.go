//go:build sidecar_pending

package model

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// A keeper's start of the indexer enclave is told once to each Owner and Admin of a Team and to nobody else in it, by the
// ids and the time alone, and logged with the device that made it. The next start is told of again.
func TestIndexerRestartedNotice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		person := func(label string) *keyNoticePerson { return newKeyNoticePerson(tb, ctx, newKeyNoticeEmail(label)) }
		owner, admin := person("owner"), person("admin")
		team := newKeyNoticeTeam(tb, ctx, owner)
		addNoticeTeamMember(tb, ctx, team, admin, NetworkMemberRoleAdmin)
		for _, role := range []NetworkMemberRole{NetworkMemberRoleMember, NetworkMemberRoleNetworkAdmin, NetworkMemberRoleItAdmin, NetworkMemberRoleBillingAdmin, NetworkMemberRoleAuditor} {
			addNoticeTeamMember(tb, ctx, team, person(string(role)), role)
		}
		restart := &IndexerRestarted{StartTime: time.Date(2026, 12, 27, 3, 4, 5, 0, time.UTC), EnclaveId: server.NewId(), SidecarId: server.NewId()}
		tell := func(incarnation int64) {
			tb.Helper()
			server.Tx(ctx, func(tx server.PgTx) {
				if !AddIndexerRestartedInTx(ctx, tx, team.networkId, incarnation, restart) {
					tb.Fatal("nobody to tell")
				}
			})
		}
		told := func() (addresses []string) {
			tb.Helper()
			server.Db(ctx, func(conn server.PgConn) {
				rows, err := conn.Query(ctx, "SELECT user_auth, template_json FROM account_message_outbox WHERE network_id = $1 AND template_name = $2 ORDER BY user_auth", team.networkId, IndexerRestartedTemplateName)
				server.WithPgResult(rows, err, func() {
					for rows.Next() {
						var address, templateJson string
						server.Raise(rows.Scan(&address, &templateJson))
						addresses = append(addresses, address)
						notice := map[string]string{}
						if err := json.Unmarshal([]byte(templateJson), &notice); err != nil || len(notice) != 3 || notice["start_time"] != "2026-12-27T03:04:05Z" ||
							notice["enclave_id"] != restart.EnclaveId.String() || notice["sidecar_id"] != restart.SidecarId.String() {
							tb.Fatalf("the notice holds %s", templateJson)
						}
					}
				})
			})
			return
		}
		want := sortedNoticeEmails(slices.Concat(owner.emails, admin.emails))
		tell(2)
		if got := sortedNoticeEmails(told()); !slices.Equal(got, want) {
			tb.Fatalf("told %s, want %s", strings.Join(got, ", "), strings.Join(want, ", "))
		}
		tell(3)
		if got := told(); len(got) != 2*len(want) {
			tb.Fatalf("two starts told %d times, want %d", len(got), 2*len(want))
		}
		var eventCount int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `
				SELECT count(*) FROM network_admin_event
				WHERE network_id = $1 AND action = 'compute.indexer_restart' AND actor_kind = $2 AND actor_id = $3 AND target_kind = 'enclave' AND target_id = $4 AND result = $5
			`, team.networkId, AdminEventActorSidecar, restart.SidecarId, restart.EnclaveId, AdminEventResultOk).Scan(&eventCount))
		})
		if eventCount != 2 {
			tb.Fatalf("%d events for two starts", eventCount)
		}

		// a network whose owner has no address is not told, and the caller learns it
		server.Tx(ctx, func(tx server.PgTx) {
			if AddIndexerRestartedInTx(ctx, tx, server.NewId(), 2, restart) {
				tb.Fatal("told somebody of a network without an address")
			}
		})
	})
}
