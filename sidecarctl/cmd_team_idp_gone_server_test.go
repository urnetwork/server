//go:build sidecar_pending

// `sidecarctl team idp-gone` against the env as server reaches it, with a stand-in for DNS alone: the value the first run
// prints, published beside the standing record, lets the team out at the second, and a third finds nothing to change. The
// team tables are MG6's, so this builds under sidecar_pending, and it needs the private test stack, through
// .stack/server-test.sh.

package main

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The TXT records of the one name a test publishes.
type teamIdpGoneTestTxt struct {
	name      string
	txtValues []string
}

// See model.NetworkDomainResolver.
func (self *teamIdpGoneTestTxt) LookupTxt(ctx context.Context, name string) ([]string, error) {
	if name != self.name {
		return nil, nil
	}
	return self.txtValues, nil
}

// The runs of one case, on a team that requires an IdP whose Owner is past its deadline.
func TestTeamIdpGoneLetsTheOwnerInOnTheEnv(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const domain = "team.example"
		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "team-"+networkId.String(), server.NewId())
		model.Testing_CreateNetwork(ctx, server.NewId(), "owner-"+userId.String(), userId)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id, sso_required) VALUES ($1, true)`, networkId))
			_, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: networkId, UserId: userId, Role: model.NetworkMemberRoleOwner})
			server.Raise(err)
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET reauth_deadline = $2 WHERE network_id = $1`, networkId, server.NowUtc().Add(-time.Hour)))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_domain (network_id, domain, challenge, verify_time) VALUES ($1, $2, 'synthetic-challenge', $3)`, networkId, domain, server.NowUtc()))
		})
		txt := &teamIdpGoneTestTxt{name: model.NetworkDomainChallengeName(domain), txtValues: []string{"synthetic-challenge"}}
		model.SetNetworkDomainResolver(txt)
		defer model.SetNetworkDomainResolver(nil)

		settings := defaultTeamIdpGoneCommandSettings()
		env, err := settings.processEnv()
		if err != nil {
			t.Fatal(err)
		}
		run := func(wantCode int, says string, args ...string) string {
			t.Helper()
			code, out, errOut := runTestTeamIdpGone(settings, append([]string{env, networkId.String(), domain}, args...)...)
			if code != wantCode || !strings.Contains(out+errOut, says) {
				t.Fatalf("%q: exit %d, want %d and %q\n%s%s", args, code, wantCode, says, out, errOut)
			}
			return out
		}
		bounded := func() bool { return model.GetNetworkMemberOfUser(ctx, networkId, userId).ReauthDeadline != nil }

		run(1, "no value stands", "--verify")
		run(0, "no value was made", "--dry-run")
		run(1, "no value stands", "--verify", "--dry-run")
		printed := regexp.MustCompile(`(?m)^  value  (\S+)$`).FindStringSubmatch(run(0, "Then run this again with --verify"))
		if printed == nil {
			t.Fatal("the first run printed no value")
		}
		run(1, "do not hold the value", "--verify")
		txt.txtValues = append(txt.txtValues, printed[1])
		run(0, "nothing was changed", "--verify", "--dry-run")
		if !bounded() || model.ResolveNetworkSignIn(ctx, userId, networkId, server.NowUtc()) != nil {
			t.Fatal("the Owner is in before the change")
		}
		run(0, "Done:", "--verify")
		if bounded() || model.ResolveNetworkSignIn(ctx, userId, networkId, server.NowUtc()) == nil {
			t.Fatal("the Owner is still out")
		}
		eventCount := len(model.GetNetworkAdminEvents(ctx, networkId, 0, 0))
		run(0, "Nothing to change", "--verify")
		run(0, "Nothing to change")
		if eventCount != 2 || len(model.GetNetworkAdminEvents(ctx, networkId, 0, 0)) != eventCount {
			t.Fatalf("the runs wrote %+v", model.GetNetworkAdminEvents(ctx, networkId, 0, 0))
		}
	})
}
