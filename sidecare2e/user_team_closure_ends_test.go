//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What TEAM-9's deletion of a Team ends beside its files, addresses and balance: its enclaves, the mail sent to it and
// its programs' schedules. LIFE-4 ends a Team's publishes, private listeners and certificates.
package sidecare2e

import (
	"context"
	"errors"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/taskworker/work"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The Owner's confirmed deletion, as the app posts it, at the next point of the case. Where a chaos run loses api's answer
// the Team is deleted all the same, and her role in it with it: asked again, api refuses her and deletes nothing more.
func deleteUserTeam9ByApi(ctx context.Context, t testing.TB, world *World, team *WorldTeam, qualification *userTeamQualification) {
	t.Helper()
	stands := &merge6World{computeLedgerWorld: &computeLedgerWorld{World: world}}
	deleted := &merge6Team{WorldTeam: team}
	if status, body, lost := qualification.loseAnswer(t, world, "/network/team-delete", func() (int, []byte, error) {
		defer stands.answerNoSubscription(t, deleted)()
		return world.T3().Api().Call(ctx, http.MethodPost, "/network/team-delete", team.Owner.Root, &model.DeleteNetworkTeamArgs{
			NetworkId: team.NetworkId, NetworkName: team.networkName, MemberId: server.Id(team.Owner.MemberId),
		})
	}); lost {
		if status != http.StatusForbidden || !model.IsNetworkDeleted(ctx, team.NetworkId) {
			t.Fatalf("delete the Team again: HTTP %d %s, deleted %t", status, body, model.IsNetworkDeleted(ctx, team.NetworkId))
		}
		return
	}
	status, result := stands.deleteTeam(ctx, t, deleted)
	if status != http.StatusOK || result == nil || result.Error != nil || !model.IsNetworkDeleted(ctx, team.NetworkId) {
		t.Fatalf("delete the Team: HTTP %d, %+v", status, result)
	}
}

// A Team of the enclave world with credit, whose Owner Ben launches enclaves from his laptop and approves on his phone.
func addUserTeam9Sponsor(ctx context.Context, t testing.TB, world *computeEnclaveWorld) (*WorldTeam, *enclaveSponsor) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "team-9-studio", 2, nil
	settings.OwnerDeviceSettings = world.configureEnclaveDevice
	settings.SidecarLimits["config_bases_per_min"] = 6000
	// a Team's members create enclaves once its policy says so
	settings.Grants = []string{
		`{"src": ["autogroup:member", "autogroup:untagged"], "dst": ["*"], "allow": ["*"]}`,
		`{"src": ["autogroup:member"], "dst": ["compute:enclave"], "allow": ["create"]}`,
	}
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	last := team.Clients[len(team.Clients)-1]
	world.awaitApiProjection(ctx, last)
	world.paidLot(ctx, sidecar.Id(team.NetworkId), 20*computeLedgerCredit)
	world.brokerLock.Lock()
	callers, standings := world.callers, world.standings
	world.brokerLock.Unlock()
	world.awaitProjection(ctx, "broker", callers, last)
	world.awaitStanding(ctx, standings, sidecar.Id(team.NetworkId))
	approval := newComputeBudgetApproval(ctx, world.computeLedgerWorld, team.WorldNetwork)
	return team, world.newSponsor(ctx, approval.requester, approval.approver, approval.records[0], approval.records[1], approval.gate)
}

// Ben deletes the Team while one of its enclaves runs and another is stopped. The provider destroys the running one's
// room and the broker keeps neither, while an enclave of another network runs on.
func TestE2eUserTeam9EnclavesEnd(t *testing.T) {
	qualification := qualifyUserTeam(t, "TEAM-9", 1, computeBudgetChildEnv)
	// the child has the world, and the parent nothing to close
	if os.Getenv(computeBudgetChildEnv) == strconv.Itoa(os.Getppid()) {
		closing := newCaseClose(t, "TEAM-9", nil)
		closing.settings.Privacy.NoCanaryReason = "nobody writes anything: no agent runs in either enclave"
		closing.leaveOut("TestE2eUserTeam9 reads what a deleted Team's credit comes to", sidecartest.CaseCheckMoney)
		closing.leaveOut("the Team's own log ends with the Team", sidecartest.CaseCheckRecord)
		closing.leaveOut("a deleted Team has no device left to show its enclaves on", sidecartest.CaseCheckScreen)
	}
	runComputeEnclaveTest(t, nil, func(ctx context.Context, world *computeEnclaveWorld) {
		t := world.t
		team, ben := addUserTeam9Sponsor(ctx, t, world)
		bea, _ := world.addSponsor(ctx, "team-9-bystander")
		for _, sponsor := range []*enclaveSponsor{ben, bea} {
			sponsor.acknowledge(ctx)
		}
		running := ben.mustLaunch(ctx, ben.newSpec("studio-builds"))
		stopped := ben.mustLaunch(ctx, ben.newSpec("studio-archive"))
		// a guest that has ended no longer says whose room it was
		runningRoom, stoppedRoom := world.rooms.of(running.SidecarId), world.rooms.of(stopped.SidecarId)
		if runningRoom == nil || stoppedRoom == nil {
			t.Fatal("the provider holds no room of the Team's enclaves")
		}
		ben.change(ctx, stopped, false)
		ben.awaitState(ctx, stopped.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		other := bea.mustLaunch(ctx, bea.newSpec("bea-builds"))

		networkId := ben.networkId()
		deleteUserTeam9ByApi(ctx, t, world.World, team, qualification)
		for _, ended := range []struct {
			name   string
			target sidecar.EnclaveLifecycleTarget
			room   *enclaveRoom
		}{{name: "running", target: running, room: runningRoom}, {name: "stopped", target: stopped, room: stoppedRoom}} {
			name, room := ended.name, ended.room
			userRecoveryWait(ctx, t, "the deleted Team's "+name+" enclave to be removed", func() (bool, error) {
				record := world.record(ctx, networkId, ended.target)
				return record.State == protocol.EnclaveState_ENCLAVE_STATE_DELETED && record.VmGone && !record.RemovedTime.IsZero(), nil
			})
			if state := room.state(); state != "deleted" {
				t.Fatalf("the provider holds the room of the deleted Team's %s enclave as %s", name, state)
			}
			select {
			case <-room.done:
			case <-ctx.Done():
				t.Fatalf("the guest of the %s enclave outlived its room: %v", name, ctx.Err())
			}
		}
		if again := bea.requireRunning(ctx, other.EnclaveId, other.Incarnation); again != other || world.rooms.of(other.SidecarId).state() == "deleted" {
			t.Fatal("the Team's deletion ended another network's enclave")
		}
		t.Log("the Team's deletion destroyed its running room and removed both its enclaves, and Bea's runs on")
		closing := caseCloseRunning.Load()
		const destroyed = "room the provider destroyed"
		closing.Effects().Did(destroyed, running.SidecarId.String())
		closing.Effects().Did(destroyed, stopped.SidecarId.String())
		closing.Effects().Refused(destroyed, other.SidecarId.String())
		closing.Effects().Read(destroyed, func(context.Context) ([]string, error) {
			ended := []string{}
			for sidecarId, room := range map[sidecar.Id]*enclaveRoom{
				running.SidecarId: runningRoom, stopped.SidecarId: stoppedRoom, other.SidecarId: world.rooms.of(other.SidecarId),
			} {
				if room.state() == "deleted" {
					ended = append(ended, sidecarId.String())
				}
			}
			return ended, nil
		})
		// each enclave enrolled by a key api made for it, which stands in the answer that made it and the request that spent
		// it, and which the close holds to a spent one where api keeps the answer
		capture := world.T3().Net().Capture()
		if err := errors.Join(
			capture.ExpectCredential("enclave_auth_key", sidecartest.PrivacyClassHandler, "api response body"),
			capture.ExpectCredential("enclave_auth_key", sidecartest.PrivacyClassHandler, "api request body"),
		); err != nil {
			t.Fatal(err)
		}
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// One run of the taskworker's mail route job, which it makes every 15 seconds and a World does not, from where the last
// one stood. Answers where the next one starts.
func projectUserTeam9MailRoutes(ctx context.Context, t testing.TB, cursor *model.MailRouteCursor) *model.MailRouteCursor {
	t.Helper()
	result, err := work.MailRouteProjection(&work.MailRouteProjectionArgs{Cursor: cursor}, session.NewLocalClientSession(ctx, "", nil))
	if err != nil || result.Failed || result.Pass == nil || result.Pass.Cursor == nil {
		t.Fatalf("the mail route job did not run: %+v, %v", result, err)
	}
	return result.Pass.Cursor
}

// A sender on the internet reached a member of the Team. Once the Team is deleted its mail domain is gone from DNS, and
// a sender that still holds the old answer is refused before it sends the message.
func TestE2eUserTeam9MailEnds(t *testing.T) {
	qualification := qualifyUserTeam(t, "TEAM-9", 2, "")
	closing := newCaseClose(t, "TEAM-9", nil)
	closing.leaveOut("the mail that reached the Team before is a few bytes, and TestE2eUserTeam9 reads what its credit comes to", sidecartest.CaseCheckMoney)
	closing.leaveOut("the refused message is on no device and in no store to count: the privacy check looks for its words", sidecartest.CaseCheckOnce)
	closing.leaveOut("the Team's own log ends with the Team", sidecartest.CaseCheckRecord)
	closing.leaveOut("a deleted Team has no device left to show its mail on", sidecartest.CaseCheckScreen)
	settings := defaultWorldSmokeSettings()
	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		worldSettings.CaseClose = closing
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags = "studio-mail", 2, nil
		teamSettings.Grants = settings.Mail.AclGrants
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}
		mailbox := worldSmokeMailInbound(t, world, settings, team.WorldNetwork)
		_, domain, _ := strings.Cut(mailbox.Address, "@")
		key, err := team.Clients[1].Sidecar().TlsDeviceKey()
		if err != nil {
			t.Fatal(err)
		}
		spkiSha256 := key.SpkiSha256()
		route, err := world.AwaitMailDns(ctx, domain, [][]byte{spkiSha256[:]}, nil)
		if err != nil {
			t.Fatal(err)
		}
		routes := projectUserTeam9MailRoutes(ctx, t, nil)
		deleteUserTeam9ByApi(ctx, t, world, team, qualification)
		projectUserTeam9MailRoutes(ctx, t, routes)
		// State: the deleted Team's mail host in the zone, which an edge that starts again reads from the store and must not
		// serve once more
		qualification.checkpoint(t, world, WorldBlockDnsedge)
		if _, err := world.AwaitDnsAnswer(ctx, domain, dns.TypeMX, func(answer *dns.Msg) bool {
			return !slices.ContainsFunc(answer.Answer, func(rr dns.RR) bool { return rr.Header().Rrtype == dns.TypeMX })
		}, nil); err != nil {
			t.Fatalf("the deleted Team's domain still answers a mail host: %v", err)
		}
		const sender, words, kind = "late@sender.example", "Nobody reads this any more.", "the refused message"
		closing.settings.Privacy.UnshownKindReasons[kind] = "its sender is refused before the message is sent"
		closing.Plant(world.T3().Net().Capture(), kind, words)
		late := &WorldMailDelivery{Dns: route, From: sender, To: []string{mailbox.Address},
			Message: worldMailMessageBytes(sender, mailbox.Address, "After the Team", "late.team9@sender.example", words)}
		userRecoveryWait(ctx, t, "the refusal of mail to the deleted Team", func() (bool, error) {
			// the mail edge no longer knows the domain, so it ends the sender's TLS before the envelope
			err := world.DeliverMail(ctx, late, settings.Mail.Mail)
			if err == nil {
				return false, nil
			}
			t.Logf("the late sender was refused: %v", err)
			return strings.Contains(err.Error(), "remote error: tls: unrecognized name"), nil
		})
		if ctx.Err() != nil {
			t.Fatalf("the late delivery ended with the case: %v", ctx.Err())
		}
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// A program of the Team's runs at its time on Dana's computer. The Team is deleted before the next one is due, and its
// time passes with no run and nothing sent.
func TestE2eUserTeam9SchedulesEnd(t *testing.T) {
	qualification := qualifyUserTeam(t, "TEAM-9", 1, "")
	closing := newCaseClose(t, "TEAM-9", nil)
	closing.leaveOut("TestE2eUserTeam9 reads what a deleted Team's credit comes to", sidecartest.CaseCheckMoney)
	closing.leaveOut("the Team's own log ends with the Team", sidecartest.CaseCheckRecord)
	setup := &userReviewSetup{member: "team-9-cleo"}
	withProgramWorldOf(t, setup, func(t testing.TB, ctx context.Context, world *programWorld) {
		scope := &sidecar.ProgramStandingScope{MailRecipients: []string{world.mailbox.Address}}
		program, _ := world.save(ctx, t, "studio-note", []string{"mail_send"}, "Send the studio's note to the approved list.")
		const words = "The studio opens at noon."
		closing.Plant(world.world.T3().Net().Capture(), "the studio's note", words)
		noteTurn := &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{world.send(t, "note", world.mailbox.Address, "Studio note", words)}}
		world.turns(t, noteTurn,
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "note"}, Text: []string{"The note is out."}},
		)
		first, _ := world.scheduleOnce(ctx, t, program, "", scope)
		world.awaitDelivered(ctx, t, world.mailbox.Address, "Studio note")
		note, err := awaitUserMailGroupMessage(ctx, world.mailbox.Mail, world.mailbox.MailboxId, world.mailbox.Address, "Studio note", DefaultWorldMailSettings())
		if err != nil {
			t.Fatalf("read the studio's note: %v", err)
		}
		sayUserReview("cleo's computer", "her mail", note.Read.Text, words)
		world.outcome(ctx, t, first, sidecar.ProgramScheduleCompleted)

		next, _ := world.save(ctx, t, "studio-reminder", []string{"mail_send"}, "Send the studio's reminder to the approved list.")
		// The computer learns that its network is gone at its connection's next authorization check, up to 60 s after the
		// deletion (server/session/AUTH.md), so the reminder comes due at least that and the deletion's own time later.
		schedule, due := world.scheduleOnceWithin(ctx, t, next, "", scope, 3*time.Minute)
		if row := world.scheduleRow(ctx, t, schedule); row.State != "active" || row.Paused || !row.NextRun.Equal(due) {
			t.Fatalf("the reminder is not scheduled for %s: %+v", due, row)
		}
		callCount := len(world.model.Calls())
		reminderTurn := &computetest.ScriptedTurn{Text: []string{"A run of a deleted Team."}}
		world.turns(t, reminderTurn)

		deleteUserTeam9ByApi(ctx, t, world.world, setup.team, qualification)
		if err := world.mailbox.Reader.AwaitState(ctx, sidecar.SidecarStateUnenrolled); err != nil {
			t.Fatalf("the computer still holds its place in the deleted Team: %v", err)
		}
		if !world.calendar.Now().Before(due) {
			t.Fatal("the computer learned of the deletion after the reminder was due")
		}
		select {
		case <-world.calendar.After(due.Add(time.Minute).Sub(world.calendar.Now())):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if calls := len(world.model.Calls()); calls != callCount || world.model.Remaining() != 1 {
			t.Fatalf("the deleted Team's reminder ran: %d model calls, %d before", calls, callCount)
		}
		t.Log("the reminder's time passed on the computer of a deleted Team, and nothing ran")
		const ran = "program run at its time"
		closing.Effects().Did(ran, "studio-note")
		closing.Effects().Refused(ran, "studio-reminder")
		closing.Effects().Read(ran, func(context.Context) ([]string, error) {
			names := []string{}
			for name, turn := range map[string]*computetest.ScriptedTurn{"studio-note": noteTurn, "studio-reminder": reminderTurn} {
				if world.model.Took(turn) != nil {
					names = append(names, name)
				}
			}
			return names, nil
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}
