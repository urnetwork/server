//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// Keeps gkm from Cleo's phone alone, as when the keys of what she may read since a moment ago are still on their way.
func (self *userMail5Team) withholdKeys(t testing.TB, cleo *userMail5Person) *sidecart3.T3ApiFaultRun {
	t.Helper()
	away, err := self.World.T3().Api().AddFault(sidecart3.T3ApiFault{
		Service: WorldBlockGkm, Status: http.StatusServiceUnavailable, Match: userAskedBy(cleo.Phone.app.Core().Identity().ClientId),
	})
	if err != nil {
		t.Fatal(err)
	}
	return away
}

// Cleo owns the studio beside Ana now, and the keys of the admin inbox and of the studio's record, both of which she reads
// as an Owner, have not reached her phone. Its app holds the change that would make Ana a member until Cleo says to lose
// them, signs nothing and names the two and nothing else, since Ana's devices may be the only ones that can hand their
// keys on (DESIGN.md §7.5). Once gkm answers the phone again nothing holds the same change.
func (self *userMail5Team) holdForAdminKeys(ctx context.Context, t testing.TB, cleo *userMail5Person, away *sidecart3.T3ApiFaultRun, adminInboxId sidecar.Id) {
	t.Helper()
	core, anaId := cleo.Phone.app.Core(), self.team.Owner.MemberId
	// Cleo signs in to the app, which reads the studio's people as her
	space := newUserStart5EntryPhoneSpace(t, self.World)
	defer space.Close()
	space.GetApi().SetByJwt(strings.TrimPrefix(cleo.Member.Root, "Bearer "))
	cleo.Phone.app.Team().SetApi(space.GetApi())
	defer cleo.Phone.app.Team().SetApi(nil)
	page := openUserTeam1RolePage(cleo.screen(), cleo.Phone.app, space.GetApi(), anaId)
	defer page.Close()
	held, shown := page.plan(ctx, t, "member")
	waiting := map[string]string{adminInboxId.String(): sdk.SidecarInboxKindAdmin, self.team.RecordId().String(): sdk.SidecarInboxKindRecord}
	if held.FromRoleId != "owner" || !held.AsksLoseKeys || held.LosesKeys || held.CanConfirm || held.InboxKeys.Len() != len(waiting) {
		t.Fatalf("Cleo's app does not hold Ana's change to a member for the admin inbox %s and the record %s: %s", adminInboxId, self.team.RecordId(), shown)
	}
	for i := range held.InboxKeys.Len() {
		inbox := held.InboxKeys.Get(i)
		if kind, ok := waiting[inbox.RepoId]; !ok || inbox.KindId != kind || inbox.KeysId != sdk.SidecarInboxKeysWaiting || !inbox.Holds {
			t.Errorf("Ana's change to a member is held for %+v, not for the admin inbox %s and the record %s, whose keys are on their way",
				inbox, adminInboxId, self.team.RecordId())
		}
		delete(waiting, inbox.RepoId)
	}
	self.closing.Screens().Showed(cleo.screen(), "role change held", shown)
	self.closing.Screens().Says(cleo.screen(), "role change held", "the admin inbox", "the Team's record", "its keys have not reached this device yet")
	// the page signs nothing without that yes, and neither does the core under it
	page.ConfirmRoleChange(held.Id)
	plan, err := core.PlanRoleChange(anaId, bridge.MemberRole_MEMBER_ROLE_MEMBER, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.SignRoleChange(ctx, anaId, bridge.MemberRole_MEMBER_ROLE_MEMBER, "", plan.Digest, sidecar.SidecarActConfirmed, nil); !errors.Is(err, sidecar.ErrInboxKeysLost) {
		t.Fatalf("Cleo's app signs a change that would lose the keys of two inboxes: %v", err)
	}
	if still := page.GetSnapshot().RoleChange; still == nil || still.StateId != sdk.SidecarTeamStepConfirm || still.CanConfirm {
		t.Fatalf("Cleo's app went on with the held change: %+v", still)
	}
	config := self.Ana.Computer.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if role := config.State().Member(anaId).GetRole(); role != bridge.MemberRole_MEMBER_ROLE_OWNER {
		t.Fatalf("a held change made Ana %v", role)
	}
	if role := cleo.Phone.app.Core().ConfigFollower().Client().State().Member(anaId).GetRole(); role != bridge.MemberRole_MEMBER_ROLE_OWNER {
		t.Errorf("a held change left Ana %v on Cleo's phone", role)
	}

	if away.Stop() == 0 {
		t.Fatal("Cleo's phone asked gkm for no key")
	}
	userRecoveryWait(ctx, t, "the keys of the admin inbox and of the record to reach Cleo's phone", func() (bool, error) {
		plan, err := core.PlanRoleChangeWithKeys(ctx, anaId, bridge.MemberRole_MEMBER_ROLE_MEMBER, "")
		if err != nil {
			return false, err
		}
		words, err := json.Marshal(plan.Inboxes)
		return len(plan.Inboxes) == 0, errors.Join(err, fmt.Errorf("the change is held for %s", words))
	})
	if free, shown := page.plan(ctx, t, "member"); free.InboxKeys.Len() != 0 || free.AsksLoseKeys || !free.CanConfirm {
		t.Errorf("Cleo's app still holds Ana's change to a member: %s", shown)
	}
}
