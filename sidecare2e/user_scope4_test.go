//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCOPE-4: what each provider of a machine can prove decides what Dana's desk
// asks of it (DESIGN-COMPUTE §5.4). Her own cloud needs a policy in force and
// no ticket, and no evidence at each session. Cathedral needs a ticket too, and
// its room is known by the host key in the configuration and in the desk's own
// record of the create, until its rooms can give a report. No other provider
// is sold yet.
//
// Two states here are fixtures, since no release makes them: a room of
// Cathedral's that gives reports, and a saved record of a machine in her own
// cloud. Each is a change of the desk's record, which every check then reads.

package sidecare2e

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/fault"
)

// The policy host as Dana's desk reaches it: while held it serves no ticket.
type userScope4Source struct {
	sidecar.ComputePolicySource
	held atomic.Bool
}

// Gives out no ticket while it is held.
func (self *userScope4Source) Ticket(ctx context.Context, day time.Time) ([]byte, error) {
	if self.held.Load() {
		return nil, sidecar.ErrComputePolicySourceAbsent
	}
	return self.ComputePolicySource.Ticket(ctx, day)
}

// A room's machine, which counts the reports it was asked for and may give
// none.
type userScope4Quoter struct {
	sidecar.EnclaveGuestQuoter
	asked  atomic.Int64
	silent atomic.Bool
}

// Counts the question, and gives no report while it is silent.
func (self *userScope4Quoter) Quote(ctx context.Context, reportData [64]byte) (*sidecar.EnclaveGuestQuote, error) {
	self.asked.Add(1)
	if self.silent.Load() {
		return nil, errors.New("the machine gives no report")
	}
	return self.EnclaveGuestQuoter.Quote(ctx, reportData)
}

// SCOPE-4's enclaves, each reached over a relay whose next dial the case can lose.
type userScope4 struct {
	*userEncWorld
	// The desk's way to each room, by the room's device.
	relays map[sidecar.Id]*userTeeRelay
	// Whether the next dial of a room is lost.
	lose atomic.Bool
}

// See sidecar.SshDeviceDial.
func (self *userScope4) dial(ctx context.Context, networkId sidecar.Id, deviceId sidecar.Id) (net.Conn, error) {
	relay := self.relays[deviceId]
	if relay == nil || self.lose.Swap(false) {
		return nil, sidecar.ErrRemoteHarnessUnavailable
	}
	return relay.dial(ctx, networkId, deviceId)
}

// Dana's command in the enclave, which she confirms where answers has her do so.
func (self *userScope4) run(ctx context.Context, name string, answers ...userFlAnswer) *userFlTerminal {
	return self.desk.cli.converse(ctx, answers, "ssh", name, "echo visit >>visits; echo orchid-$((40+2))")
}

// Why Dana's terminal says a session was refused, after the enclave's name.
const (
	userScope4AnotherKey = ": its host key is not the one registered for it"
	userScope4NoEvidence = ": it gave no valid evidence for this session"
)

// The question whether to connect, answered with yes.
func userScope4Connect() userFlAnswer {
	return userFlAnswer{question: "Connect as agent to", reply: "y"}
}

// Holds that the connection opens and reads what is behind it.
func (self *userScope4) requireOpens(ctx context.Context, t testing.TB, what string, name string) {
	t.Helper()
	if ended := self.run(ctx, name, userScope4Connect()); ended.err != nil || !strings.Contains(ended.output, "orchid-42") {
		t.Errorf("%s: %v\n%s", what, ended.err, ended.output)
	}
}

// Fails unless the command was refused, for a reason that says why.
func (self *userScope4) requireRefuses(ctx context.Context, t testing.TB, what string, name string, why string, answers ...userFlAnswer) {
	t.Helper()
	ended := self.run(ctx, name, answers...)
	if ended.err == nil || strings.Contains(ended.output, "orchid-42") || !strings.Contains(ended.output, name) || !strings.Contains(ended.output, why) {
		t.Errorf("%s, wanted a refusal that names %s and says %q: %v\n%s", what, name, why, ended.err, ended.output)
	}
}

// Changes the desk's record of an enclave's running incarnation, and answers
// what puts the record back.
func (self *userScope4) edit(ctx context.Context, t testing.TB, room *userImportRoom, change func(file *sidecar.EnclaveSettingsFile, state *sidecar.EnclaveProvisionState)) func() {
	t.Helper()
	store, err := self.desk.core.EnclaveSettingsStore()
	if err != nil {
		t.Fatal(err)
	}
	target := room.at()
	write := func(set func(file *sidecar.EnclaveSettingsFile, state *sidecar.EnclaveProvisionState)) (was sidecar.EnclaveSettingsFile) {
		t.Helper()
		read, err := store.Read(ctx, target.EnclaveId)
		if err != nil || read.File == nil {
			t.Fatalf("read the enclave's settings: %+v, %v", read, err)
		}
		file := *read.File
		file.Incarnations = slices.Clone(read.File.Incarnations)
		index := slices.IndexFunc(file.Incarnations, func(state *sidecar.EnclaveProvisionState) bool { return state.Incarnation == target.Incarnation })
		if index < 0 {
			t.Fatalf("the settings hold no incarnation %d", target.Incarnation)
		}
		state := *file.Incarnations[index]
		file.Incarnations[index] = &state
		set(&file, &state)
		if _, err := store.Write(ctx, read, &file); err != nil {
			t.Fatalf("write the enclave's settings: %v", err)
		}
		return *read.File
	}
	was := write(change)
	return func() {
		t.Helper()
		write(func(file *sidecar.EnclaveSettingsFile, state *sidecar.EnclaveProvisionState) {
			file.Provider, file.Label = was.Provider, was.Label
			*state = *was.Incarnation(target.Incarnation)
		})
	}
}

// Writes result as the record's attestation.
func userScope4Attest(t testing.TB, state *sidecar.EnclaveProvisionState, result *protocol.AttestationResult) {
	t.Helper()
	attestation, err := proto.MarshalOptions{Deterministic: true}.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	state.Attestation = attestation
}

// The next policy takes the reports of Cathedral's rooms for a session: its
// entry for them is the measured provider's own, under other profile ids.
func (self *userScope4) takeReports(ctx context.Context, t testing.TB) {
	t.Helper()
	self.enclaves.publishPolicy(func(policy *sidecar.ComputePolicy) {
		version := policy.Version
		*policy = *self.enclaves.signed.Policy
		policy.Version = version
		measured := policy.Provider(strings.TrimPrefix(par15RoomDisclosure, "enclave:"))
		if measured == nil {
			t.Fatal("the policy lists no measured provider")
		}
		entry := *measured
		entry.Id, entry.Profiles = sidecar.EnclaveProviderCathedral, nil
		for _, listed := range measured.Profiles {
			profile := *listed
			profile.Id = userScope4Profile(listed.Id)
			entry.Profiles = append(entry.Profiles, &profile)
		}
		policy.Providers = append(slices.Clone(policy.Providers), &entry)
	})
	for _, device := range self.policies {
		if err := device.Fetcher.Fetch(ctx); err != nil {
			t.Fatalf("fetch the policy that takes Cathedral's reports: %v", err)
		}
	}
}

// The id of a profile once it is Cathedral's.
func userScope4Profile(id string) string { return "cathedral-" + id }

// Moves the room to a machine that gives reports, with the desk's record as a
// create that verified one there would leave it. No Cathedral room gives one
// yet, so the desk removes none by such a record: the answer has it back as the
// room's own create left it.
func (self *userScope4) report(ctx context.Context, t testing.TB, room *userImportRoom) (*userScope4Quoter, func()) {
	t.Helper()
	restore := self.edit(ctx, t, room, func(*sidecar.EnclaveSettingsFile, *sidecar.EnclaveProvisionState) {})
	measured := self.settings.Measured
	measured.measure(ctx, t, self.userImportRoomWorld, room)
	self.edit(ctx, t, room, func(file *sidecar.EnclaveSettingsFile, state *sidecar.EnclaveProvisionState) {
		result, err := state.AttestationResult()
		if err != nil || result == nil {
			t.Fatalf("the measured room's attestation: %v, %v", result, err)
		}
		result.Provider, result.ProfileId = sidecar.EnclaveProviderCathedral, userScope4Profile(result.GetProfileId())
		file.Provider = sidecar.EnclaveProviderCathedral
		userScope4Attest(t, state, result)
	})
	made := ""
	for _, call := range measured.provider.Calls() {
		if call.Method == "create" && call.EnclaveId == room.at().EnclaveId {
			made = call.VmId
		}
	}
	machine, err := measured.provider.Guest(made)
	if err != nil {
		t.Fatal(err)
	}
	quoter := &userScope4Quoter{EnclaveGuestQuoter: userTeeEnclaveQuoter{machine: machine}}
	room.room.booted.UseQuoterForTest(quoter)
	return quoter, restore
}

// Has the desk's record say the room is a machine in Dana's Google Cloud, as
// her desk verified it at its create.
func (self *userScope4) ownCloud(ctx context.Context, t testing.TB, room *userImportRoom) func() {
	t.Helper()
	return self.edit(ctx, t, room, func(file *sidecar.EnclaveSettingsFile, state *sidecar.EnclaveProvisionState) {
		formats := sidecar.DefaultEnclaveFormatSettings()
		sent, err := sidecar.ParseEnclaveBootstrap(state.Bootstrap, formats)
		if err != nil {
			t.Fatal(err)
		}
		target, identity := room.at(), self.desk.core.Identity()
		if state.Bootstrap, err = sidecar.NewEnclaveBootstrap(&sidecar.EnclaveBootstrapArgs{
			EnclaveId: target.EnclaveId, Incarnation: target.Incarnation, NetworkId: identity.NetworkId, SidecarId: identity.SidecarId,
			Role: sent.GetRole(), ImageVersion: sent.GetImageVersion(), PayloadRootSha256: sent.GetPayloadRootSha256(), Cloud: sidecar.EnclaveProviderGcp,
		}, formats); err != nil {
			t.Fatal(err)
		}
		bootstrap, err := sidecar.ParseEnclaveBootstrap(state.Bootstrap, formats)
		if err != nil {
			t.Fatal(err)
		}
		keys, err := state.PublicKeys()
		if err != nil {
			t.Fatal(err)
		}
		hash, err := sidecar.EnclavePublicKeysSha256(keys)
		if err != nil {
			t.Fatal(err)
		}
		file.Provider, file.Label = sidecar.EnclaveProviderGcp, string(sidecar.ComputeLabelAp)
		userScope4Attest(t, state, &protocol.AttestationResult{
			Provider: file.Provider, Label: file.Label, Scheme: string(sidecar.AttestSchemeEnclave), Cpu: sidecar.ComputePolicyCpuTdx,
			KeySha256: hash[:], InstanceId: sidecar.EnclaveIncarnationInstanceId(bootstrap),
		})
	})
}

// Fails unless shown says each line, all of them before the question.
func requireUserScope4Reads(t testing.TB, what string, shown string, question string, lines ...string) {
	t.Helper()
	read, _, asked := strings.Cut(strings.Join(strings.Fields(shown), " "), question)
	if !asked {
		t.Errorf("%s asks no %q:\n%s", what, question, shown)
	}
	for _, line := range lines {
		if !strings.Contains(read, strings.Join(strings.Fields(line), " ")) {
			t.Errorf("%s does not say %q first:\n%s", what, line, shown)
		}
	}
}

// See INTEGRATION.md, SCOPE-4, steps 2 and 3, and step 1's session.
func TestE2eUserScope4(t *testing.T) {
	qualification := newUserVariantRun(t, "SCOPE-4", "default")
	closing := newCaseClose(t, "SCOPE-4", nil)
	settings, source := newUserEncSettings("dana-scope4"), &userScope4Source{}
	settings.ConfigureWorld = closing.join
	source.held.Store(true)
	settings.DeskPolicySource = func(host sidecar.ComputePolicySource) sidecar.ComputePolicySource {
		source.ComputePolicySource = host
		return source
	}
	settings.Measured, settings.Timeout = newUserTeeEnclaves(t), 9*time.Minute
	settings.ChargeInterval, settings.ProviderHourNanoUsd = time.Second, 30_000_000_000
	disclosure := userDec9Text(t)
	disclosure.SinceMs = time.Now().Add(-time.Hour).UnixMilli()
	settings.Disclosures = append(settings.Disclosures, disclosure)
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const name, second, held, ask = "harbor-bench", "tide-bench", "night-bench", "Request approval for this launch?"
		self := &userScope4{userEncWorld: world, relays: map[sidecar.Id]*userTeeRelay{}}
		desk, rooms, meter := world.desk, world.enclaves.rooms, newUserImportMeter(t, world.userImportRoomWorld)
		world.public.expectImportWindows(closing)
		create := func(name, provider string) []string {
			return []string{"enclave", "create", name, "--shape=" + enclaveWorldShape, "--provider=" + provider}
		}

		// With no ticket her desk starts no room, though the policy is in force, she read who runs the room and she
		// approved it. The text she reads first says who shares the host, and that password-reset mail is among what
		// an indexer there holds.
		gate := world.policies[0].Gate
		if _, err := gate.PolicyCurrent(); err != nil {
			t.Fatalf("the desk's policy: %v", err)
		}
		var refused *userFlTerminal
		world.makeOwn(func() {
			refused = desk.cli.converse(ctx, []userFlAnswer{userEncDisclosed(), {question: ask, reply: "y"}}, create(name, sidecar.EnclaveProviderCathedral)...)
		})
		var lapsed *sidecar.ComputeRemoteLapsedError
		if err := gate.RemoteWork(ctx, sidecar.ComputeRemoteEnclaveCreate); !errors.As(err, &lapsed) || lapsed.Reason != sidecar.ComputeRemoteLapseTicketUnavailable {
			t.Fatalf("the desk without a ticket: %v", err)
		}
		if refused.err == nil || strings.Contains(refused.output, " started") || len(rooms.all()) != 0 || !strings.Contains(refused.output, "ticket") {
			t.Errorf("a create without a ticket ended with %v and %d rooms\n%s", refused.err, len(rooms.all()), refused.output)
		}
		if printed := desk.mustRun(ctx, "enclave", "ls"); !strings.Contains(printed, "no saved enclaves") {
			t.Errorf("a create without a ticket left\n%s", printed)
		}
		text := disclosure.English()
		if !strings.Contains(strings.Join(text.Exposed, " "), "password-reset mail") {
			t.Errorf("the text of Cathedral's rooms does not name password-reset mail: %v", text.Exposed)
		}
		requireUserScope4Reads(t, "the first create", refused.output, ask, slices.Concat([]string{text.Summary, sidecar.EnclaveCathedralBadge}, text.Exposed, text.Private)...)
		world.takeCards(t, userImportCreateCard)

		// The indexer's own question says it again before she picks it, and she doesn't. One that has no mail to receive is
		// refused before its question, so her network's mail is on.
		turnWorldMailOn(ctx, t, desk.core.Identity().NetworkId)
		world.source.offerIndexerIn("cpu-1", 2)
		indexer := desk.cli.converse(ctx, []userFlAnswer{{question: ask, reply: "n"}}, "enclave", "create", "post-bench", "--role=indexer", "--shape=cpu-1",
			"--provider="+sidecar.EnclaveProviderCathedral)
		if indexer.err != nil || !strings.Contains(indexer.output, "nothing was started") || len(rooms.all()) != 0 {
			t.Errorf("an indexer Dana left ended with %v and %d rooms\n%s", indexer.err, len(rooms.all()), indexer.output)
		}
		requireUserScope4Reads(t, "the indexer's launch", indexer.output, ask, userDec9Badge, userDec9Mail)

		// With one it starts.
		source.held.Store(false)
		if err := world.policies[0].Fetcher.Fetch(ctx); err != nil {
			t.Fatalf("the desk fetches its ticket: %v", err)
		}
		first, _ := world.create(ctx, t, name, true)
		other, _ := world.create(ctx, t, second, true)
		world.expectRoomEnds(closing, first, other)
		cards := world.takeCards(t, userImportCreateCard, userImportCreateCard)
		userEncShowed(closing, "phone", "the creates' cards", cards[0].Text+"\n"+cards[1].Text, map[string]string{"first enclave's name": name, "second enclave's name": second})
		par15RegisterSsh(t, ctx, desk.core)
		for _, room := range []*userImportRoom{first, other} {
			world.requireHostKey(ctx, t, room)
			device := room.at().SidecarId
			self.relays[device] = &userTeeRelay{ctx: ctx, binding: room.binding, phoneId: desk.core.Identity().SidecarId, enclave: device}
		}
		desk.core.UseEnclaveSshDialForTest(t, self.dial)
		target, visits := first.at(), 0

		// The rooms give no report: asked for one they answer none and the session ends. So a session that opens was
		// asked for none, and rests on the host key her question names.
		if qualification.Chaos {
			self.lose.Store(true)
			if ended := self.run(ctx, name, userScope4Connect()); ended.err == nil || strings.Contains(ended.output, "orchid-42") {
				t.Errorf("a command over a lost link: %v\n%s", ended.err, ended.output)
			}
			qualification.AddFaults(1)
		}
		hostKey, err := first.room.hostKey(ctx)
		if err != nil {
			t.Fatal(err)
		}
		public, err := ssh.NewPublicKey(ed25519.PublicKey(hostKey))
		if err != nil {
			t.Fatal(err)
		}
		opened := self.run(ctx, name, userScope4Connect())
		if opened.err != nil || !strings.Contains(opened.output, "orchid-42") || !strings.Contains(opened.output, ssh.FingerprintSHA256(public)) {
			t.Errorf("Dana's command in a room that gives no report: %v, its host key %s\n%s", opened.err, ssh.FingerprintSHA256(public), opened.output)
		}
		userEncShowed(closing, "laptop", "ur ssh", opened.output, map[string]string{"command Dana confirmed": "echo visit", "command's answer": "orchid-42"})
		visits += 1

		// Another key in the desk's own record than in the configuration, and a room that proves another than both. The desk's
		// commands share the connection whose room proved its key (DESIGN-COMPUTE 53.6), so the link is lost before one that has
		// to ask again.
		relay := self.relays[target.SidecarId]
		restore := self.edit(ctx, t, first, func(_ *sidecar.EnclaveSettingsFile, state *sidecar.EnclaveProvisionState) {
			keys, err := state.PublicKeys()
			if err != nil {
				t.Fatal(err)
			}
			if keys.SshHostPublicKey, _, err = ed25519.GenerateKey(rand.Reader); err != nil {
				t.Fatal(err)
			}
			if state.Keys, err = (proto.MarshalOptions{Deterministic: true}).Marshal(keys); err != nil {
				t.Fatal(err)
			}
		})
		self.requireRefuses(ctx, t, "a record with another host key", name, userScope4AnotherKey)
		restore()
		relay.drop()
		relay.binding = other.binding
		self.requireRefuses(ctx, t, "a room that proves another host key", name, userScope4AnotherKey, userScope4Connect())
		relay.binding = first.binding
		self.requireOpens(ctx, t, "Dana's command in her room again", name)
		visits += 1

		// Once the policy takes the rooms' reports, a room that proves nothing opens no session, though a connection from before
		// that policy stands. One with a report opens each connection on a fresh one, which serves the commands on it, and one
		// that stops giving them opens none.
		self.takeReports(ctx, t)
		self.requireRefuses(ctx, t, "a room made before reports", name, userScope4NoEvidence, userScope4Connect())
		quoter, unreport := self.report(ctx, t, first)
		for opened := range int64(2) {
			for range 2 {
				self.requireOpens(ctx, t, "Dana's command in a room that reports", name)
				visits += 1
			}
			if asked := quoter.asked.Load(); asked != opened+1 {
				t.Errorf("after %d connections the room was asked for %d reports", opened+1, asked)
			}
			relay.drop()
		}
		quoter.silent.Store(true)
		self.requireRefuses(ctx, t, "a room that stopped reporting", name, userScope4NoEvidence, userScope4Connect())
		if asked := quoter.asked.Load(); asked != 3 {
			t.Errorf("the room that stopped reporting was asked %d times in all, wanted 3", asked)
		}
		unreport()

		// A machine in her own cloud is asked for none under that same policy: this one has none to give.
		self.requireRefuses(ctx, t, "the second room before reports", second, userScope4NoEvidence, userScope4Connect())
		restore = self.ownCloud(ctx, t, other)
		self.requireOpens(ctx, t, "Dana's command on a machine in her own cloud", second)
		restore()
		for room, count := range map[*userImportRoom]int{first: visits, other: 1} {
			if text, err := os.ReadFile(room.path("visits")); err != nil || strings.Count(string(text), "visit\n") != count {
				t.Errorf("%s ran %q, %v, wanted %d commands", room.room.id, text, err, count)
			}
		}

		// Every other provider is held: her desk offers none, and the broker takes no request for one, though it names an
		// approved create.
		made := userImportCreates(t, closing.currentCapture())[other.at().EnclaveId]
		if made == nil {
			t.Fatal("the recorder holds no create of the second room")
		}
		client, err := desk.core.ComputeServiceClient()
		if err != nil {
			t.Fatal(err)
		}
		for provider, code := range map[string]string{"lium": "invalid", "hippius": "invalid", "chutes": "invalid", "reference": "invalid", sidecar.EnclaveProviderCathedral: "scope"} {
			request, key := proto.CloneOf(made.request), sha256.Sum256([]byte(held+provider))
			request.ProviderPreference = []string{provider}
			var answered *sidecar.ComputeServiceError
			if err := client.PostIdempotent(ctx, "/v1/enclaves", base64.RawURLEncoding.EncodeToString(key[:]), request, &protocol.EnclaveView{}, 0); !errors.As(err, &answered) || answered.Code != code {
				t.Errorf("a create at %s outside its approval was answered %v, wanted %s", provider, err, code)
			}
			if provider == sidecar.EnclaveProviderCathedral {
				continue
			}
			if ended := desk.cli.converse(ctx, nil, create(held, provider)...); ended.err == nil || strings.Contains(ended.output, ask) {
				t.Errorf("a create at %s: %v\n%s", provider, ended.err, ended.output)
			}
		}
		if len(rooms.all()) != 2 || slices.ContainsFunc(world.pending(t), func(item *sdk.SidecarApprovalItem) bool { return strings.Contains(item.Text, held) }) {
			t.Errorf("the held providers left %d rooms and %d cards", len(rooms.all()), len(world.pending(t)))
		}

		// She removes both, and pays for what those two ran and nothing else.
		for room, called := range map[*userImportRoom]string{first: name, other: second} {
			if removed := desk.cli.converse(ctx, []userFlAnswer{{question: "Request approval to remove " + called, reply: "y"}}, "enclave", "rm", called); removed.err != nil {
				t.Fatalf("remove %s: %v\n%s", called, removed.err, removed.output)
			}
			world.takeCards(t, userImportDeleteCard)
			world.requireGone(ctx, t, room)
		}
		at := world.computeLedgerWorld.clock.Now()
		bills := []*userImportBill{{enclaveId: target.EnclaveId, name: name}, {enclaveId: other.at().EnclaveId, name: second}}
		ran := map[*userImportBill]*computeservice.EnclaveRunWindow{bills[0]: meter.window(ctx, t, target), bills[1]: meter.window(ctx, t, other.at())}
		for _, window := range ran {
			if window.RunningUntil.IsZero() {
				t.Fatalf("the broker has no end of a removed machine's time: %+v", window)
			}
			if at.Before(window.RunningUntil) {
				at = window.RunningUntil
			}
		}
		for _, later := range []time.Duration{time.Second, 10 * time.Second} {
			reading := at.Add(later)
			meter.run(ctx, t, reading)
			for bill, window := range ran {
				bill.seconds = userImportSeconds(window, reading)
			}
			meter.requireBills(ctx, t, bills...)
		}
		world.requirePrivate(t, map[string]string{"SCOPE-4 command": "echo visit", "SCOPE-4 enclave name": name, "SCOPE-4 second name": second, "SCOPE-4 held name": held})
		world.finishClose(ctx, t, closing, first, other)
		qualification.Complete()
	})
}

// See INTEGRATION.md, SCOPE-4, step 1: Dana's machines on Google Cloud's TDX and on AWS, with no ticket.
// TestE2eUserScope4OwnCloudRestart restarts them; Google's SEV-SNP is TestE2eUserScope4GoogleSnp's.
func TestE2eUserScope4OwnCloud(t *testing.T) {
	runUserOwnCloudSchedule(t, "SCOPE-4", 3, fault.Scope4OwnCloudPolicy)
}

// Step 1 on Google Cloud's other chip, SEV-SNP: with a signed policy and no ticket her enclaves there are made and
// admitted by AMD's report, the Shielded VM's vTPM quote beside it and the release's signed measurements, and restarted as
// the next incarnation by the same. Firmware that Google did not endorse and another image are refused, and nothing is
// made or restarted once the policy expired.
func TestE2eUserScope4GoogleSnp(t *testing.T) {
	runUserOwnCloudSchedule(t, "SCOPE-4", 3, fault.Scope4GoogleSnpPolicy)
}

// Step 1's restart, with no ticket either. Each is a new incarnation whose evidence her device checks again under the
// policy in force: one that boots another image is refused and loses its machine alone, and once the policy ended
// nothing restarts and what runs is left alone.
func TestE2eUserScope4OwnCloudRestart(t *testing.T) {
	runUserOwnCloudSchedule(t, "SCOPE-4", 3, fault.Scope4OwnCloudRestart)
}
