//go:build sidecar_pending

package model

// §7.5's roles at the server (TEAM-M6-03), on Postgres with MG6: the role read
// is network_member's mirror, and only a landed log entry changes it.

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// MemberRole reads the mirrored role of a live membership, and nothing for a
// pending one, another network's or none.
func TestMemberRoleReadsTheMirror(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		teamId, _ := newTestSignInTeam(t, ctx, false)
		auditor := addTestSignInMember(t, ctx, teamId, server.NewId(), NetworkMemberRoleAuditor, false)
		pending := addTestSignInMember(t, ctx, teamId, server.NewId(), NetworkMemberRoleMember, true)

		access, ok := MemberRole(ctx, teamId, auditor.MemberId)
		connect.AssertEqual(t, ok, true)
		connect.AssertEqual(t, access, NetworkMemberAccess{Role: NetworkMemberRoleAuditor})
		_, ok = MemberRole(ctx, teamId, pending.MemberId)
		connect.AssertEqual(t, ok, false)
		_, ok = MemberRole(ctx, server.NewId(), auditor.MemberId)
		connect.AssertEqual(t, ok, false)
		connect.AssertEqual(t, NetworkIsTeam(ctx, teamId), true)
		connect.AssertEqual(t, NetworkIsTeam(ctx, server.NewId()), false)
	})
}

// A role changes only from a landed entry: the effects step mirrors a role the
// log set (an AdminSet's or MemberAdmit's), a role the log did not set is
// untouched, and no other code writes network_member's role after the row is
// made.
func TestARoleChangesOnlyFromALandedEntry(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		teamId, _ := newTestSignInTeam(t, ctx, false)
		member := addTestSignInMember(t, ctx, teamId, server.NewId(), NetworkMemberRoleMember, false)
		other := addTestSignInMember(t, ctx, teamId, server.NewId(), NetworkMemberRoleAuditor, false)

		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(mirrorConfigMemberAccessesInTx(ctx, tx, teamId, map[server.Id]configMemberAccess{
				member.MemberId: {role: bridge.MemberRole_MEMBER_ROLE_ADMIN, roleSet: true},
				// a role this build cannot read mirrors nothing
				other.MemberId: {role: bridge.MemberRole(99), rights: sidecar.MemberRightsKnown, roleSet: true},
			}))
		})
		access, ok := MemberRole(ctx, teamId, member.MemberId)
		connect.AssertEqual(t, ok && access == NetworkMemberAccess{Role: NetworkMemberRoleAdmin}, true)
		access, ok = MemberRole(ctx, teamId, other.MemberId)
		connect.AssertEqual(t, ok && access == NetworkMemberAccess{Role: NetworkMemberRoleAuditor}, true)
	})

	// the source: only the effects step updates a role or a right. What a
	// statement sets counts, not whom its WHERE picks, and not a column set to
	// itself, which gives its rows a new version alone
	update := regexp.MustCompile(`(?is)UPDATE\s+network_member\s+SET\b([^;` + "`" + `]*)`)
	where := regexp.MustCompile(`(?i)\bWHERE\b`)
	itself := regexp.MustCompile(`(?i)\brole\s*=\s*role\b|\brights\s*=\s*rights\b`)
	named := regexp.MustCompile(`(?i)\b(role|rights)\b`)
	writes := func(src []byte) bool {
		for _, match := range update.FindAllSubmatch(src, -1) {
			if named.MatchString(itself.ReplaceAllString(where.Split(string(match[1]), 2)[0], "")) {
				return true
			}
		}
		return false
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	writers := []string{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if writes(src) {
			writers = append(writers, file)
		}
	}
	connect.AssertEqual(t, strings.Join(writers, ","), "config_log_effects.go")
}

// A person whom the team's IdP signed in waits as a pending member until the log holds them, by whatever role; one the
// log doesn't hold waits on.
func TestAPendingMemberTheLogAdmitsWaitsNoLonger(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		teamId, _ := newTestSignInTeam(t, ctx, false)
		admitted := addTestSignInMember(t, ctx, teamId, server.NewId(), NetworkMemberRoleMember, true)
		waits := addTestSignInMember(t, ctx, teamId, server.NewId(), NetworkMemberRoleMember, true)
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(mirrorConfigMemberAccessesInTx(ctx, tx, teamId, map[server.Id]configMemberAccess{
				admitted.MemberId: {role: bridge.MemberRole_MEMBER_ROLE_MEMBER, roleSet: true},
			}))
		})
		if signIn := ResolveNetworkSignIn(ctx, admitted.UserId, teamId, server.NowUtc()); signIn == nil || signIn.MemberId == nil || *signIn.MemberId != admitted.MemberId {
			t.Errorf("the admitted person's sign-in: %+v", signIn)
		}
		if signIn := ResolveNetworkSignIn(ctx, waits.UserId, teamId, server.NowUtc()); signIn != nil {
			t.Errorf("a person nobody let in signs in: %+v", signIn)
		}
	})
}
