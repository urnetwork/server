//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DAY-4's faults of single devices, beside the services' own: a participant's link parts and comes back on another
// network, a participant loses a device and goes on from a new one, and the enclave of the one who leaves works through
// the outage and ends with them. Each is refused while its cause lasts, and the rest of the Team works on.

package sidecare2e

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

const (
	// the link parts before the earliest service cut, and the device is lost between the last one and the removal
	userDay4PartedAt = 5 * time.Minute
	userDay4JoinedAt = 8 * time.Minute
	userDay4LostAt   = 48*time.Minute + 45*time.Second
)

// Enrolls a participant's device on a link of its own, which the case cuts.
func enrollUserDay4Linked(ctx context.Context, team *WorldTeam, member *WorldTeamMember, invite *WorldTeamInvite) ([]*sidecart3.T3Device, *sidecart3.T3DeviceLink, error) {
	link, err := sidecart3.NewT3DeviceLink(nil, member.Name, nil)
	if err != nil {
		return nil, nil, err
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
		Root: member.Root, MemberId: member.MemberId, Count: 1,
		Settings: func(_ string, settings *sidecar.SidecarSettings) { link.Attach(settings) },
	})
	if err != nil {
		return nil, nil, err
	}
	return devices, link, team.AdmitMemberDevices(ctx, member, invite, devices)
}

// The parted participant reads nothing while their link is gone and another participant reads on. On another network
// their device reads the same signed file again, by itself.
func partUserDay4Link(ctx context.Context, t testing.TB, churn *churnLoadCase, parted, other *userDay4Person, baseline []*evsConcurrencyCommit,
	joined func()) {
	t.Helper()
	readOther := openUserDay4EvsProbe(t, churn, other.device, baseline)
	readParted := openUserDay4EvsProbe(t, churn, parted.device, baseline)
	if err := readParted(ctx, true); err != nil {
		t.Fatalf("%s reads before the link parts: %v", parted.member.Name, err)
	}
	if ended, err := parted.link.Down(); err != nil || ended == 0 {
		t.Fatalf("%s's parted link ended %d connections: %v", parted.member.Name, ended, err)
	}
	evs, err := parted.device.device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	apart, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var content bytes.Buffer
	file, err := evs.Repo(churn.team.evs.repoId).ReadHead(apart, &sidecar.EvsReadArgs{Path: churn.evsPath(parted.device), Fresh: true}, &content)
	if err == nil || file != nil || content.Len() != 0 {
		t.Fatalf("%s read %d bytes over a parted link: %v", parted.member.Name, content.Len(), err)
	}
	if refusal, ok := sidecar.EvsErrorOf(err); ok && !refusal.RefusesNothing() {
		t.Errorf("%s's parted link reads as a refusal of the service: %v", parted.member.Name, refusal)
	}
	t.Logf("DAY-4: %s's read over the parted link says %v", parted.member.Name, err)
	if err := readOther(ctx, true); err != nil {
		t.Fatalf("%s does not read while another's link is parted: %v", other.member.Name, err)
	}
	joined()
	if _, err := parted.link.Move("cellular"); err != nil {
		t.Fatal(err)
	}
	if err := readParted(ctx, true); err != nil {
		t.Fatalf("%s does not read again from another network: %v", parted.member.Name, err)
	}
}

// Reads path as the device does and requires a refusal that carries no byte of it.
func refuseUserDay4Read(ctx context.Context, t testing.TB, device *sidecart3.T3Device, repoId sidecar.Id, path, who string) {
	t.Helper()
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	userTeam1RefusedRead(ctx, t, evs.Repo(repoId), path, who)
}

// A participant's device is lost: the owner revokes it, it reads nothing more, and the same person's new device, let in
// from the other one they have (DESIGN §8.5: nobody else's device can let it in as theirs), reads the file they wrote
// and takes the lost one's place.
func loseUserDay4Device(ctx context.Context, t testing.TB, churn *churnLoadCase, team *WorldTeam, owner *sidecart3.T3Device,
	loser *userDay4Person, baseline []*evsConcurrencyCommit) *churnLoadDevice {
	t.Helper()
	others, err := team.AddMemberDevices(ctx, loser.member, nil, 1)
	if err != nil {
		t.Fatalf("%s's other device: %v", loser.member.Name, err)
	}
	join := func(device *sidecart3.T3Device) *churnLoadDevice {
		joined := &churnLoadDevice{device: device, member: loser.member, network: churn.team, restartable: true}
		churn.team.stateLock.Lock()
		defer churn.team.stateLock.Unlock()
		churn.team.devices = append(churn.team.devices, joined)
		churn.team.enrolled = append(churn.team.enrolled, joined)
		return joined
	}
	join(others[0]).watch()
	lost, path, repoId := loser.device, churn.evsPath(loser.device), churn.team.evs.repoId
	lostId := lost.device.Sidecar().Identity()
	func() {
		lost.stateLock.Lock()
		defer lost.stateLock.Unlock()
		lost.departed = true
	}()
	if _, err := team.RevokeDevice(ctx, owner, lost.device, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST); err != nil {
		t.Fatalf("the owner revokes %s's lost device: %v", loser.member.Name, err)
	}
	func() {
		churn.team.stateLock.Lock()
		defer churn.team.stateLock.Unlock()
		churn.team.revoked = append(churn.team.revoked, lost)
	}()
	if state := owner.Follower().VerifiedState(); state.Member(loser.member.MemberId) == nil || state.SidecarRow(lostId.SidecarId).GetRevokedAt() == 0 {
		t.Fatalf("%s's lost device took the person with it, or stayed", loser.member.Name)
	}
	refuseUserDay4Read(ctx, t, lost.device, repoId, path, loser.member.Name+"'s lost device")

	devices, err := team.EnrollMemberDevices(ctx, loser.member, 1, loser.member.Name+"-new")
	if err != nil {
		t.Fatal(err)
	}
	if err := team.admitBy(ctx, others[0], devices[0], loser.member.MemberId, 0); err != nil {
		t.Fatalf("%s lets their new device in: %v", loser.member.Name, err)
	}
	if err := team.Follow(ctx, devices); err != nil {
		t.Fatal(err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, devices[0], repoId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("%s's new device did not receive the shared files' key: %v", loser.member.Name, err)
	}
	fresh := join(devices[0])
	fresh.watch()
	index := slices.IndexFunc(baseline, func(commit *evsConcurrencyCommit) bool { return commit.path == path })
	evs, err := fresh.device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	var content bytes.Buffer
	if _, err := evs.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &content); err != nil || index < 0 ||
		!bytes.Equal(content.Bytes(), baseline[index].content) {
		t.Fatalf("%s's new device does not read what the lost one wrote: %v", loser.member.Name, err)
	}
	return fresh
}

// The enclave of the participant who leaves later: admitted by them as their device, it reads the Team's file.
type userDay4Room struct {
	machine *sidecart3.T3Device
	sponsor *userDay4Person
	path    string
	repoId  sidecar.Id
}

// Admits an enclave of sponsor's and waits until it holds the shared files' key.
func openUserDay4Room(ctx context.Context, t testing.TB, churn *churnLoadCase, team *WorldTeam, sponsor *userDay4Person) *userDay4Room {
	t.Helper()
	// an enclave's settings live in its sponsor's vault, and its access comes with it (DESIGN-COMPUTE §11.4)
	makeUserDayTeamVault(ctx, t, sponsor.device.device, sponsor.member.MemberId)
	builder := &merge7Team{WorldTeam: team}
	room := &userDay4Room{machine: builder.enroll(ctx, t, sponsor.member.Name+"-enclave", sponsor.member), sponsor: sponsor,
		path: churn.evsPath(sponsor.device), repoId: churn.team.evs.repoId}
	builder.admit(ctx, t, sponsor.device.device, room.machine, merge7Admission(room.machine, sponsor.member, sidecar.NewEnclaveId()))
	if _, err := worldKeysAwaitGeneration(ctx, room.machine, room.repoId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("%s's enclave did not receive the shared files' key: %v", sponsor.member.Name, err)
	}
	return room
}

// The enclave reads its sponsor's file as they signed it.
func (self *userDay4Room) read(ctx context.Context, t testing.TB, when string, baseline []*evsConcurrencyCommit) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	evs, err := self.machine.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(baseline, func(commit *evsConcurrencyCommit) bool { return commit.path == self.path })
	var content bytes.Buffer
	if _, err := evs.Repo(self.repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: self.path, Fresh: true}, &content); err != nil || index < 0 ||
		!bytes.Equal(content.Bytes(), baseline[index].content) {
		t.Fatalf("%s's enclave does not read the shared file %s: %v", self.sponsor.member.Name, when, err)
	}
}

// Its sponsor left: the enclave is revoked with their devices, api holds no client of it, and it reads nothing.
func (self *userDay4Room) requireGone(ctx context.Context, t testing.TB, team *WorldTeam, owner *sidecart3.T3Device) {
	t.Helper()
	identity := self.machine.Sidecar().Identity()
	if row := owner.Follower().VerifiedState().SidecarRow(identity.SidecarId); row == nil || row.GetRevokedAt() == 0 {
		t.Errorf("%s's enclave is still admitted after they left", self.sponsor.member.Name)
	}
	if active, err := churnLoadActiveClientIds(ctx, team.NetworkId); err != nil || active[server.Id(identity.ClientId)] {
		t.Errorf("api still holds the client of %s's enclave: %v", self.sponsor.member.Name, err)
	}
	refuseUserDay4Read(ctx, t, self.machine, self.repoId, self.path, self.sponsor.member.Name+"'s enclave")
}
