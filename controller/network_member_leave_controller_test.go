//go:build sidecar_pending

package controller

// POST /network/member-leave (network_member_leave_controller.go; owner decision 1431), which needs MG6: what a leaving
// ends and keeps, every refusal, whose credential it takes, the one use of an admin token, two people who leave at once,
// and that a leaving that stops in the middle left nothing.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A team and its people, each signed in to it as the sign-in route signs them in.
type memberLeaveFixture struct {
	*memberRemoveFixture
	teamName string
	leavings *networkMemberLeavings
	// what the team's log asks, nil for a log api doesn't keep
	signatures *model.NetworkAdminSignatures
}

func newMemberLeaveFixture(t testing.TB, ctx context.Context, label string) (*memberLeaveFixture, *lastOwnerRoutePerson) {
	t.Helper()
	_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
	t.Cleanup(restore)
	owner := newLastOwnerRoutePerson(t, ctx, label+"-owner")
	teamNetworkId, teamName := owner.createTeam(t, label+"-team")
	self := &memberLeaveFixture{
		memberRemoveFixture: &memberRemoveFixture{ctx: ctx, teamNetworkId: teamNetworkId, now: server.NowUtc()},
		teamName:            teamName,
	}
	self.leavings = &networkMemberLeavings{
		now: func() time.Time { return self.now },
		adminSignatures: func(ctx context.Context, networkId server.Id) (*model.NetworkAdminSignatures, error) {
			return self.signatures, nil
		},
	}
	self.signIn(t, owner)
	return self, owner
}

// The person's real sign-in to the team.
func (self *memberLeaveFixture) signIn(t testing.TB, person *lastOwnerRoutePerson) {
	t.Helper()
	signIn := model.ResolveNetworkSignIn(self.ctx, person.userId, self.teamNetworkId, server.NowUtc())
	if signIn == nil || signIn.MemberId == nil {
		t.Fatal("no sign-in to the team")
	}
	person.teamSession = session.Testing_CreateClientSession(self.ctx, model.NewNetworkSignInByJwt(signIn, false))
	t.Cleanup(person.teamSession.Cancel)
}

// A person with a network of their own who joined the team with role.
func (self *memberLeaveFixture) person(t testing.TB, label string, role model.NetworkMemberRole) *lastOwnerRoutePerson {
	t.Helper()
	person := newLastOwnerRoutePerson(t, self.ctx, label)
	person.join(t, self.ctx, self.teamNetworkId, self.teamName, role)
	self.signIn(t, person)
	return person
}

func (self *memberLeaveFixture) args(person *lastOwnerRoutePerson) *LeaveNetworkTeamArgs {
	return &LeaveNetworkTeamArgs{NetworkId: self.teamNetworkId, NetworkName: self.teamName, MemberId: person.member.MemberId}
}

func (self *memberLeaveFixture) in(person *lastOwnerRoutePerson) bool {
	return model.GetNetworkMember(self.ctx, person.member.MemberId) != nil
}

// The log's Owners and Admins, needed of whom sign a change of the admins.
func (self *memberLeaveFixture) signedBy(needed int, people ...*lastOwnerRoutePerson) {
	self.signatures = &model.NetworkAdminSignatures{Needed: needed}
	for _, person := range people {
		self.signatures.MemberIds = append(self.signatures.MemberIds, person.member.MemberId)
	}
}

// The leaving is refused with code and changed nothing.
func (self *memberLeaveFixture) refused(t testing.TB, person *lastOwnerRoutePerson, code string) {
	t.Helper()
	eventCount := len(self.eventActions())
	result, err := self.leavings.leave(self.args(person), person.teamSession)
	if err != nil || result == nil || result.Left || result.Error == nil || result.Error.Code != code || result.Error.Message == "" {
		t.Fatalf("the leaving answered %+v %v, want %s", result, err, code)
	}
	if !self.in(person) || len(self.eventActions()) != eventCount {
		t.Errorf("a leaving refused with %s changed the team", code)
	}
}

func (self *memberLeaveFixture) left(t testing.TB, person *lastOwnerRoutePerson) {
	t.Helper()
	result, err := self.leavings.leave(self.args(person), person.teamSession)
	if err != nil || result == nil || result.Error != nil || !result.Left || !result.SignatureOwed {
		t.Fatalf("the leaving answered %+v %v", result, err)
	}
	if self.in(person) {
		t.Fatal("the person is still in the team")
	}
}

// A Member leaves: their membership, their own device, their auth keys and every sign-in of theirs to the team end at
// once; the team's tagged agent, their own network and the team's other people stay; the member's rev/ object is owed,
// and the log says that they left, by themselves.
func TestLeaveTeamEndsOnlyTheirOwnPlace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self, owner := newMemberLeaveFixture(t, context.Background(), "leave")
		self.pay(t)
		person := self.person(t, "leave-person", model.NetworkMemberRoleMember)
		other := self.person(t, "leave-other", model.NetworkMemberRoleMember)
		own := self.addClient(t, person.member, false)
		agent := self.addClient(t, person.member, true)
		others := self.addClient(t, other.member, false)
		created, err := model.CreateAuthKey(&model.CreateAuthKeyArgs{DurationSeconds: 3600, MaxUses: 1}, person.teamSession)
		if err != nil || created.Error != nil {
			t.Fatalf("the person's auth key: %v %+v", err, created)
		}

		self.left(t, person)

		connect.AssertEqual(t, self.clientActive(t, own), false)
		connect.AssertEqual(t, self.clientActive(t, agent), true)
		connect.AssertEqual(t, self.clientActive(t, others), true)
		connect.AssertEqual(t, lastOwnerRouteCount(self.ctx, `SELECT COUNT(*) FROM network_auth_key WHERE network_id = $1 AND creator_user_id = $2`, self.teamNetworkId, person.userId), 0)
		connect.AssertEqual(t, self.revOwed(t, person.member.MemberId), true)
		connect.AssertEqual(t, self.in(owner) && self.in(other), true)
		if session.ValidateByJwtState(self.ctx, person.teamSession.ByJwt, false) == nil {
			t.Error("the sign-in to the team outlived the membership")
		}
		if err := session.ValidateByJwtState(self.ctx, person.session.ByJwt, false); err != nil {
			t.Errorf("the person's own network: %v", err)
		}
		if model.ResolveNetworkSignIn(self.ctx, person.userId, self.teamNetworkId, server.NowUtc()) != nil {
			t.Error("the person can still sign in to the team")
		}
		events := model.GetNetworkAdminEvents(self.ctx, self.teamNetworkId, 0, 100)
		last := events[len(events)-1]
		if last.Action != model.AdminEventActionMemberLeave || last.ActorId == nil || *last.ActorId != person.userId ||
			last.TargetId == nil || *last.TargetId != person.member.MemberId {
			t.Errorf("the team's log ends with %+v", last)
		}

		// the same request again finds no place to end, and an earlier one none
		// that began later
		again, err := self.leavings.leave(self.args(person), person.teamSession)
		if err != nil || again.Error == nil || again.Error.Code != LeaveNetworkTeamChangedCode {
			t.Errorf("a second leaving answered %+v %v", again, err)
		}
		earlier := self.args(person)
		person.join(t, self.ctx, self.teamNetworkId, self.teamName, model.NetworkMemberRoleMember)
		self.signIn(t, person)
		stale, err := self.leavings.leave(earlier, person.teamSession)
		if err != nil || stale.Error == nil || stale.Error.Code != LeaveNetworkTeamChangedCode || !self.in(person) {
			t.Errorf("an earlier request answered %+v %v for a new place", stale, err)
		}
	})
}

// The person whose own network became the team leaves it once there is another Owner, and has a network of their own
// after it, where they sign in.
func TestLeaveTeamThatWasTheirOwnNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self, owner := newMemberLeaveFixture(t, context.Background(), "leave-own")
		self.refused(t, owner, LeaveNetworkTeamLastOwnerCode)
		self.person(t, "leave-own-second", model.NetworkMemberRoleOwner)
		self.left(t, owner)
		networks := lastOwnerRouteCount(self.ctx, `SELECT COUNT(*) FROM network WHERE admin_user_id = $1 AND network_id <> $2`, owner.userId, self.teamNetworkId)
		if networks < 1 {
			t.Error("the person has no network of their own")
		}
	})
}

// The team's last Owner stays, whatever other roles there are; an Admin who is no Owner leaves.
func TestLeaveTeamOfTheLastOwner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self, owner := newMemberLeaveFixture(t, context.Background(), "leave-last")
		admin := self.person(t, "leave-last-admin", model.NetworkMemberRoleAdmin)
		self.refused(t, owner, LeaveNetworkTeamLastOwnerCode)
		self.left(t, admin)
		self.refused(t, owner, LeaveNetworkTeamLastOwnerCode)
	})
}

// Of three who sign, two of whom sign a change of the admins: the first may leave and the second may not, before the
// others confirmed the first; with two in all who both must sign, neither may; once too few are left by an account's
// deletion, nobody is held. A Member and one the log doesn't have as an admin are never held, and an unread log holds
// an Admin with 503 and no Member.
func TestLeaveTeamKeepsTheSignaturesItNeeds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self, owner := newMemberLeaveFixture(t, context.Background(), "leave-sign")
		first := self.person(t, "leave-sign-first", model.NetworkMemberRoleAdmin)
		second := self.person(t, "leave-sign-second", model.NetworkMemberRoleAdmin)
		member := self.person(t, "leave-sign-member", model.NetworkMemberRoleMember)

		self.signedBy(2, owner, first, second)
		self.left(t, first)
		self.refused(t, second, LeaveNetworkTeamAdminsUnsignedCode)
		self.left(t, member)

		// the others confirmed the first
		self.signedBy(2, owner, second)
		self.refused(t, second, LeaveNetworkTeamAdminsTooFewCode)
		self.signedBy(1, owner, second)
		self.leavings.adminSignatures = func(ctx context.Context, networkId server.Id) (*model.NetworkAdminSignatures, error) {
			return nil, errors.New("synthetic")
		}
		if result, err := self.leavings.leave(self.args(second), second.teamSession); err == nil || !strings.HasPrefix(err.Error(), "503 ") || result != nil || !self.in(second) {
			t.Errorf("an unread log answered %+v %v", result, err)
		}
		// the last Owner hears it whatever the log
		self.refused(t, owner, LeaveNetworkTeamLastOwnerCode)
		later := self.person(t, "leave-sign-later", model.NetworkMemberRoleMember)
		self.left(t, later)

		self.leavings.adminSignatures = func(ctx context.Context, networkId server.Id) (*model.NetworkAdminSignatures, error) {
			return self.signatures, nil
		}
		// already below what is needed: three asked, two left
		self.signedBy(3, owner, first, second)
		self.left(t, second)
		unlisted := self.person(t, "leave-sign-unlisted", model.NetworkMemberRoleAdmin)
		self.signedBy(1, owner)
		self.left(t, unlisted)
	})
}

// Whose credential it takes: no client token, API key, sign-in an API key made, limited or unsigned sign-in; and what
// the request must name: this network, its name and the caller's own place, never another's.
func TestLeaveTeamTakesOnlyTheirOwnSignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self, owner := newMemberLeaveFixture(t, context.Background(), "leave-who")
		person := self.person(t, "leave-who-person", model.NetworkMemberRoleMember)
		other := self.person(t, "leave-who-other", model.NetworkMemberRoleMember)
		someId := server.NewId()
		for name, alter := range map[string]func(clientSession *session.ClientSession){
			"a client token":                 func(clientSession *session.ClientSession) { clientSession.ByJwt.ClientId = &someId },
			"a sign-in of an API key":        func(clientSession *session.ClientSession) { clientSession.ByJwt.ApiKeyId = &someId },
			"a sidecar's own token":          func(clientSession *session.ClientSession) { clientSession.ByJwt.StrictExp = true },
			"an API key":                     func(clientSession *session.ClientSession) { clientSession.ApiKeyAuthenticated = true },
			"an API key's id":                func(clientSession *session.ClientSession) { clientSession.ApiKeyId = &someId },
			"an unsigned identity":           func(clientSession *session.ClientSession) { clientSession.UnsignedIdentity = true },
			"a sign-in that names no member": func(clientSession *session.ClientSession) { clientSession.ByJwt.MemberId = nil },
			"no sign-in":                     func(clientSession *session.ClientSession) { clientSession.ByJwt = nil },
			"a token of every admin command": func(clientSession *session.ClientSession) { clientSession.AdminCommand = self.command(person, "all") },
			"a token of ur login's key": func(clientSession *session.ClientSession) {
				clientSession.AdminCommand = self.command(person, "auth_keys")
			},
			"a token of the leaving and more": func(clientSession *session.ClientSession) {
				clientSession.AdminCommand = self.command(person, model.AdminTokenScopeMemberLeave, "all")
			},
		} {
			byJwt := *person.teamSession.ByJwt
			clientSession := session.Testing_CreateClientSession(self.ctx, &byJwt)
			alter(clientSession)
			result, err := self.leavings.leave(self.args(person), clientSession)
			if err == nil || !strings.HasPrefix(err.Error(), "403 ") || result != nil {
				t.Errorf("%s answered %+v %v", name, result, err)
			}
			clientSession.Cancel()
		}
		for name, alter := range map[string]func(args *LeaveNetworkTeamArgs){
			"another's place": func(args *LeaveNetworkTeamArgs) { args.MemberId = other.member.MemberId },
			"the Owner's":     func(args *LeaveNetworkTeamArgs) { args.MemberId = owner.member.MemberId },
			"another network": func(args *LeaveNetworkTeamArgs) { args.NetworkId = person.networkId },
			"another name":    func(args *LeaveNetworkTeamArgs) { args.NetworkName = strings.ToUpper(args.NetworkName) },
			"no name":         func(args *LeaveNetworkTeamArgs) { args.NetworkName = "" },
			"no place":        func(args *LeaveNetworkTeamArgs) { args.MemberId = server.Id{} },
		} {
			args := self.args(person)
			alter(args)
			result, err := self.leavings.leave(args, person.teamSession)
			if err != nil || result.Error == nil || result.Error.Code != LeaveNetworkTeamChangedCode {
				t.Errorf("%s answered %+v %v", name, result, err)
			}
		}
		connect.AssertEqual(t, self.in(person) && self.in(other) && self.in(owner), true)
		connect.AssertEqual(t, slices.Contains(self.eventActions(), model.AdminEventActionMemberLeave), false)
	})
}

func (self *memberLeaveFixture) command(person *lastOwnerRoutePerson, scopes ...string) *session.AdminCommandUse {
	return &session.AdminCommandUse{
		NetworkId:  self.teamNetworkId,
		MemberId:   person.member.MemberId,
		Jti:        server.NewId().String(),
		Cmd:        "member-leave-test-cmd",
		Scopes:     scopes,
		ExpireTime: self.now.Add(5 * time.Minute),
	}
}

// `ur`'s one command: a refusal spends nothing, so the same token leaves once the last Owner isn't the last any more;
// then it is spent, and does nothing for the same person's later place.
func TestLeaveTeamByAdminTokenOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self, owner := newMemberLeaveFixture(t, context.Background(), "leave-token")
		memberId := owner.member.MemberId
		clientSession := session.Testing_CreateClientSession(self.ctx, &session.ByJwt{NetworkId: self.teamNetworkId, UserId: owner.userId, MemberId: &memberId})
		clientSession.UnsignedIdentity = true
		clientSession.AdminCommand = self.command(owner, model.AdminTokenScopeMemberLeave)
		uses := func() int {
			return lastOwnerRouteCount(self.ctx, `SELECT COUNT(*) FROM admin_token_use WHERE jti = $1`, clientSession.AdminCommand.Jti)
		}
		result, err := self.leavings.leave(self.args(owner), clientSession)
		if err != nil || result.Error == nil || result.Error.Code != LeaveNetworkTeamLastOwnerCode || uses() != 0 {
			t.Fatalf("the last Owner's command answered %+v %v, %d uses", result, err, uses())
		}
		self.person(t, "leave-token-second", model.NetworkMemberRoleOwner)
		result, err = self.leavings.leave(self.args(owner), clientSession)
		if err != nil || !result.Left || result.Error != nil || uses() != 1 {
			t.Fatalf("the command answered %+v %v, %d uses", result, err, uses())
		}
		eventCount := len(self.eventActions())
		again, err := self.leavings.leave(self.args(owner), clientSession)
		if err != nil || again.Left || again.Error == nil || again.Error.Code != LeaveNetworkTeamChangedCode {
			t.Errorf("the spent command answered %+v %v", again, err)
		}
		connect.AssertEqual(t, len(self.eventActions()), eventCount)
	})
}

// The command that the consent page shows names the three things and nothing else.
func TestLeaveTeamCommandNamesWhatThePersonConfirms(t *testing.T) {
	whole := fmt.Sprintf(`{"network_id":"%s","network_name":"a-team","member_id":"%s"}`, server.NewId(), server.NewId())
	if err := session.CheckAdminCommandBody("POST", "/network/member-leave", []byte(whole)); err != nil {
		t.Errorf("the whole command: %v", err)
	}
	for name, body := range map[string]string{
		"nothing":      ``,
		"an empty one": `{}`,
		"no name":      fmt.Sprintf(`{"network_id":"%s","member_id":"%s"}`, server.NewId(), server.NewId()),
		"one more":     strings.TrimSuffix(whole, "}") + `,"note":"x"}`,
		"a list":       `[` + whole + `]`,
	} {
		if session.CheckAdminCommandBody("POST", "/network/member-leave", []byte(body)) == nil {
			t.Errorf("%s passed", name)
		}
	}
}

// Two leave at once while a third transaction holds the team's Owners: they wait one behind the other, and whoever is
// second counts without the first. Of two Owners one stays; of two Admins beside an Owner, two of whose three
// signatures a change of the admins takes, one stays.
func TestLeaveTeamOfTwoAtOnce(t *testing.T) {
	for _, c := range []struct {
		name string
		role model.NetworkMemberRole
		code string
	}{
		{"owners", model.NetworkMemberRoleOwner, LeaveNetworkTeamLastOwnerCode},
		{"admins", model.NetworkMemberRoleAdmin, LeaveNetworkTeamAdminsUnsignedCode},
	} {
		t.Run(c.name, func(t *testing.T) {
			server.DefaultTestEnv().Run(t, func(t testing.TB) {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				self, owner := newMemberLeaveFixture(t, ctx, "leave-two")
				second := self.person(t, "leave-two-second", c.role)
				people := []*lastOwnerRoutePerson{owner, second}
				if c.role == model.NetworkMemberRoleAdmin {
					third := self.person(t, "leave-two-third", c.role)
					people = []*lastOwnerRoutePerson{second, third}
					self.signedBy(2, owner, second, third)
				}

				holderPids := make(chan int32, 1)
				release := make(chan struct{})
				holderDone := runLastOwnerRouteTest(func() error {
					var returnErr error
					server.Tx(ctx, func(tx server.PgTx) {
						model.CountNetworkOwnersInTx(ctx, tx, self.teamNetworkId)
						var pid int32
						server.Raise(tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
						holderPids <- pid
						select {
						case <-release:
						case <-ctx.Done():
							returnErr = ctx.Err()
						}
					}, server.TxReadCommitted, server.OptNoRetry())
					return returnErr
				})
				var holderPid int32
				select {
				case holderPid = <-holderPids:
				case <-ctx.Done():
					t.Fatal("the holder did not lock")
				}
				answers := make([]*LeaveNetworkTeamResult, len(people))
				errs := make([]error, len(people))
				done := []<-chan error{}
				for i, person := range people {
					done = append(done, runLastOwnerRouteTest(func() error {
						answers[i], errs[i] = self.leavings.leave(self.args(person), person.teamSession)
						return nil
					}))
				}
				_, waitErr := waitForLastOwnerRouteLockWaiter(ctx, holderPid)
				close(release)
				for _, one := range append(done, holderDone) {
					if err := awaitLastOwnerRouteTest(one); err != nil {
						t.Fatal(err)
					}
				}
				if waitErr != nil {
					t.Fatal(waitErr)
				}
				leftCount := 0
				for i, person := range people {
					switch {
					case errs[i] != nil || answers[i] == nil:
						t.Fatalf("a leaving answered %+v %v", answers[i], errs[i])
					case answers[i].Left:
						leftCount += 1
						connect.AssertEqual(t, self.in(person), false)
					default:
						connect.AssertEqual(t, answers[i].Error.Code, c.code)
						connect.AssertEqual(t, self.in(person), true)
					}
				}
				connect.AssertEqual(t, leftCount, 1)
			})
		})
	}
}

// A leaving that stops before its end, as when the process does, left nothing: the person is in the team with their
// device, and the same leaving works after it.
func TestLeaveTeamThatStopsLeavesNothingBehind(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self, _ := newMemberLeaveFixture(t, context.Background(), "leave-stop")
		self.pay(t)
		person := self.person(t, "leave-stop-person", model.NetworkMemberRoleMember)
		own := self.addClient(t, person.member, false)
		eventCount := len(self.eventActions())

		stopped := errors.New("synthetic stop")
		err := <-runLastOwnerRouteTest(func() error {
			server.Tx(self.ctx, func(tx server.PgTx) {
				memberId := person.member.MemberId
				_, err := model.DenyNetworkMemberInTx(self.ctx, tx, &model.NetworkMemberDenial{
					NetworkId: self.teamNetworkId,
					MemberId:  memberId,
					Time:      self.now,
					Event:     model.NewSessionAdminEvent(person.teamSession, model.AdminEventActionMemberLeave, model.AdminEventTargetMember, &memberId),
				})
				server.Raise(err)
				panic(stopped)
			}, server.OptNoRetry())
			return nil
		})
		if err == nil {
			t.Fatal("the leaving did not stop")
		}
		connect.AssertEqual(t, self.in(person), true)
		connect.AssertEqual(t, self.clientActive(t, own), true)
		connect.AssertEqual(t, self.revOwed(t, person.member.MemberId), false)
		connect.AssertEqual(t, len(self.eventActions()), eventCount)
		self.left(t, person)
		connect.AssertEqual(t, self.clientActive(t, own), false)
	})
}

// A legal hold on the team, or on the person's place in it, is told to nobody: the leaving's answer, its words and the
// team's log are the same with one and without.
func TestLeaveTeamTellsNobodyOfAHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self, _ := newMemberLeaveFixture(t, context.Background(), "leave-hold")
		plain := self.person(t, "leave-hold-plain", model.NetworkMemberRoleMember)
		held := self.person(t, "leave-hold-held", model.NetworkMemberRoleMember)
		leave := func(person *lastOwnerRoutePerson) (string, []string) {
			eventCount := len(self.eventActions())
			result, err := self.leavings.leave(self.args(person), person.teamSession)
			if err != nil {
				t.Fatal(err)
			}
			answer, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			return string(answer), self.eventActions()[eventCount:]
		}
		plainAnswer, plainActions := leave(plain)
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `
				INSERT INTO abuse_legal_hold (network_id, case_id, part, kind, scope, place_time, expire_time)
				VALUES ($1, $2, 0, 'preserve_2703f', '"network"', $3, $4)
			`, self.teamNetworkId, server.NewId(), self.now, self.now.Add(24*time.Hour)))
		})
		heldAnswer, heldActions := leave(held)
		connect.AssertEqual(t, heldAnswer, plainAnswer)
		connect.AssertEqual(t, heldActions, plainActions)
		for _, word := range []string{"hold", "legal", "case"} {
			if strings.Contains(strings.ToLower(heldAnswer), word) {
				t.Errorf("the answer says %q", word)
			}
		}
	})
}
