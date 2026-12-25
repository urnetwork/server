//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// What the app answers PlanChangeRole and ChangeRole with, as far as the case reads it.
type userMail5RoleAnswer struct {
	Ok      bool   `json:"ok"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Plan    struct {
		Role    string `json:"role"`
		NewRole string `json:"new_role"`
		Inboxes []struct {
			RepoId sidecar.Id `json:"repo_id"`
			Inbox  string     `json:"inbox"`
			Keys   string     `json:"keys"`
			Notice string     `json:"notice"`
			Holds  bool       `json:"holds"`
		} `json:"inboxes"`
	} `json:"plan"`
}

func readUserMail5RoleAnswer(t testing.TB, answer string, err error) *userMail5RoleAnswer {
	t.Helper()
	read := &userMail5RoleAnswer{}
	if err != nil || json.Unmarshal([]byte(answer), read) != nil {
		t.Fatalf("Cleo's app answered a change of Ana's role with %q: %v", answer, err)
	}
	return read
}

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

// Cleo owns the studio beside Ana now, and the admin inbox's keys have not reached her phone. Its app holds the change
// that would make Ana a member, signs nothing and names that inbox, since Ana's devices may be the only ones that can
// hand its keys on (DESIGN.md §7.5). Once gkm answers the phone again nothing holds the same change.
func (self *userMail5Team) holdForAdminKeys(ctx context.Context, t testing.TB, cleo *userMail5Person, away *sidecart3.T3ApiFaultRun, adminInboxId sidecar.Id) {
	t.Helper()
	team, anaId := cleo.Phone.app.Team(), self.team.Owner.MemberId
	request := `{"member_id":"` + anaId.String() + `","role":"member"}`
	answer, err := team.ChangeRole(request)
	held := readUserMail5RoleAnswer(t, answer, err)
	if held.Ok || held.Code != "inbox_keys" || held.Plan.Role != "owner" || held.Plan.NewRole != "member" || len(held.Plan.Inboxes) != 1 {
		t.Fatalf("Cleo's app does not hold Ana's change to a member for the admin inbox: %s", answer)
	}
	if inbox := held.Plan.Inboxes[0]; inbox.RepoId != adminInboxId || inbox.Inbox != "admin" || inbox.Keys != sidecar.InboxKeysWaiting || !inbox.Holds {
		t.Errorf("Ana's change to a member is held for %+v, not for the admin inbox %s, whose keys are on their way", inbox, adminInboxId)
	}
	self.closing.Screens().Showed(cleo.screen(), "role change held", held.Message)
	self.closing.Screens().Says(cleo.screen(), "role change held", "the admin inbox", "its keys have not reached this device yet")
	config := self.Ana.Computer.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if role := config.State().Member(anaId).GetRole(); role != bridge.MemberRole_MEMBER_ROLE_OWNER {
		t.Fatalf("a held change made Ana %v", role)
	}

	if away.Stop() == 0 {
		t.Fatal("Cleo's phone asked gkm for no key")
	}
	userRecoveryWait(ctx, t, "the admin inbox's keys to reach Cleo's phone", func() (bool, error) {
		answer, err := team.PlanChangeRole(request)
		if err != nil {
			return false, err
		}
		plan := readUserMail5RoleAnswer(t, answer, nil)
		if !plan.Ok {
			return false, errors.New(plan.Message)
		}
		return len(plan.Plan.Inboxes) == 0, fmt.Errorf("the change is held for %+v", plan.Plan.Inboxes)
	})
}
