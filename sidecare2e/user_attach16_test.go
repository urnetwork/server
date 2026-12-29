//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-16 (QD-1698, QD-1703, QD-1704): a room takes its machine from the signed policy, its bootstrap from the broker
// and its way out from the first rule that names it. Dana sponsors a room in the Harbour's network, where Owen is the
// network admin. While the newest policy pins no room, or another machine, chip or image than the broker's settings
// allow, her create makes nothing and says so. The room that then comes up was launched with three fields and learned
// its bootstrap from the broker's first reply, and a room whose reply names another enclave or broker never joins. Then
// Dana, the network and the room's own device each have an egress rule, and Owen takes the last two away in turn.
//
// No command and no screen of a release files a rule for tag:enclave or for another device, so Owen's rules are filed
// with the filer those screens would call, each approved on his other device.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	attach16Room     = "harbour-night-bench"
	attach16Mismatch = "harbour-spare-bench"
	// the exits by the names Dana gives them
	attach16DanaExit = "kitchen"
	attach16Desk     = "Dana's desk"
	// how long the broker waits for a room to prove itself, which a room that refuses its bootstrap never does
	attach16AttestingTimeout = 30 * time.Second
	attach16NoMachine        = "the provider has no machine open to a new enclave, so nothing started"
	attach16NoMachineNext    = "try again later or choose another provider"
	attach16Unproven         = "the new machine did not prove that it runs this enclave, so it was destroyed and nothing is running"
	attach16UnprovenNext     = "start the enclave again"
	// what ur says of a machine that did come up; a refusal's own words say that nothing started
	attach16Started = ", incarnation 1 started"
)

// See the file's comment.
func TestE2eUserAttach16(t *testing.T) {
	run := qualifyUserReview(t, "ATTACH-16", 1)
	closing := newCaseClose(t, "ATTACH-16", nil)
	settings := newUserEncSettings("harbour")
	settings.Timeout = 9 * time.Minute
	disclosure := userDec9Text(t)
	disclosure.GraceDays, disclosure.SinceMs = 14, time.Now().Add(-time.Hour).UnixMilli()
	settings.Disclosures = []*sidecar.ComputePolicyDisclosure{disclosure}
	settings.Broker = func(broker *computeservice.EnclaveOrchestratorSettings) {
		broker.Enclave.AttestingTimeout = attach16AttestingTimeout
	}
	settings.ConfigureWorld = func(world *WorldSettings) {
		closing.join(world)
		world.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	}
	var admin *attach16Admin
	settings.Person = func(ctx context.Context, t testing.TB, world *computeLedgerWorld, configure func(string, *sidecar.SidecarSettings)) (*WorldNetwork, string) {
		opened, network, root := openAttach16Harbour(ctx, t, world, configure)
		admin = opened
		return network, root
	}
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		closing.Plant(world.T3().Net().Capture(), "enclave's name", attach16Room)
		world.public.expectWindowEnds(closing, 100)
		wire := &attach16Wire{}
		world.enclaves.extension.client = wire.over(world.enclaves.extension.client)
		// the broker follows the newest signed policy, as Dana's devices do
		parFollowPolicy(world.compute)
		if err := world.Restart(worldBlockComputeLedger); err != nil {
			t.Fatal(err)
		}
		world.compute.awaitBroker(ctx)
		world.compute.awaitCaller(ctx, world.desk.device)

		// 1.
		room := attach16Pins(ctx, t, world, closing, disclosure)
		world.expectRoomEnds(closing, room)
		// 2.
		attach16Launch(ctx, t, world, wire, room)
		refused := attach16Mismatches(ctx, t, world, closing, wire)
		// 3.
		attach16Egress(ctx, t, world, closing, admin, room, run)

		world.finishClose(ctx, t, closing, append(refused, room)...)
		run.finish(t)
	})
}

// Signs and serves the next policy with this world's own pins, which adjust changes, and has Dana's devices read it.
// The broker's own settings stay as they are.
func attach16Publish(ctx context.Context, t testing.TB, world *userEncWorld, adjust func(policy *sidecar.ComputePolicy, pins *sidecar.EnclaveCathedralPins)) {
	t.Helper()
	policy := *world.compute.policy.Policy
	world.enclaves.pinRooms(&policy)
	if adjust != nil {
		line := &sidecar.EnclavePolicyLine{}
		if err := json.Unmarshal(policy.Enclaves, line); err != nil {
			t.Fatal(err)
		}
		adjust(&policy, line.Cathedral)
		if policy.Enclaves != nil {
			var err error
			if policy.Enclaves, err = json.Marshal(line); err != nil {
				t.Fatal(err)
			}
		}
	}
	policy.Version++
	signed, err := world.compute.fakePolicy.Sign(&policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	world.compute.policy, world.enclaves.signed = signed, signed
	world.compute.tickets.Publish(signed)
	world.readPolicy(ctx, t)
}

// Dana asks for her room under each policy that does not name the machine the broker's settings would give her, and
// then under one that does. Answers the room that came up.
func attach16Pins(ctx context.Context, t testing.TB, world *userEncWorld, closing *caseClose, disclosure *sidecar.ComputePolicyDisclosure) *userImportRoom {
	t.Helper()
	desk, rooms := world.desk, world.enclaves.rooms
	other := strings.Repeat("5b", 32)
	policies := []struct {
		name   string
		adjust func(policy *sidecar.ComputePolicy, pins *sidecar.EnclaveCathedralPins)
	}{
		{name: "no enclaves line", adjust: func(policy *sidecar.ComputePolicy, _ *sidecar.EnclaveCathedralPins) { policy.Enclaves = nil }},
		{name: "no chip", adjust: func(_ *sidecar.ComputePolicy, pins *sidecar.EnclaveCathedralPins) { pins.AmdChipId = "" }},
		{name: "another host", adjust: func(_ *sidecar.ComputePolicy, pins *sidecar.EnclaveCathedralPins) { pins.DedicatedHost = "hotel-other" }},
		{name: "another chip", adjust: func(_ *sidecar.ComputePolicy, pins *sidecar.EnclaveCathedralPins) {
			pins.AmdChipId = strings.Repeat("0c", len(pins.AmdChipId)/2)
		}},
		{name: "another image", adjust: func(_ *sidecar.ComputePolicy, pins *sidecar.EnclaveCathedralPins) { pins.RoomImages[0].Sha256 = other }},
		{name: "another image version", adjust: func(_ *sidecar.ComputePolicy, pins *sidecar.EnclaveCathedralPins) {
			pins.RoomImages[0].Version += "-next"
		}},
	}
	if cathedral := world.enclaves.cathedral; cathedral.DedicatedHotel != enclaveWorldHotel || cathedral.ChipId != enclaveWorldChip || cathedral.RoomImages[enclaveWorldImage] == "" {
		t.Fatalf("the broker's own settings do not permit the room: %+v", cathedral)
	}
	create := []string{"enclave", "create", attach16Room, "--shape=" + enclaveWorldShape, "--provider=" + sidecar.EnclaveProviderCathedral, "--egress=auto"}
	for index, policy := range policies {
		attach16Publish(ctx, t, world, policy.adjust)
		answers := []userFlAnswer{{question: "Request approval for this launch?", reply: "y"}}
		if index == 0 {
			answers = slices.Insert(answers, 0, userEncDisclosed())
		}
		var refused *userFlTerminal
		world.makeOwn(func() { refused = desk.cli.converse(ctx, answers, create...) })
		if refused.err == nil || strings.Contains(refused.output, attach16Started) {
			t.Errorf("under a policy with %s the create ended with %v\n%s", policy.name, refused.err, refused.output)
		}
		if made := len(rooms.all()); made != 0 {
			t.Fatalf("under a policy with %s the provider made %d rooms\n%s", policy.name, made, refused.output)
		}
		// a start that the seller refused is in her list for ten minutes as one that failed (DESIGN-UI, New enclave)
		cards := userEncCards(t, desk.app)
		if card := cards[attach16Room]; len(cards) != 1 || card == nil || card.State != sidecar.EnclaveStartFailed || card.SidecarId != nil {
			t.Errorf("under a policy with %s her app lists %d enclaves, the room as %+v, want only a start that failed", policy.name, len(cards), card)
		}
		screen := "the create under a policy with " + policy.name
		closing.Screens().Showed(attach16Desk, screen, refused.output)
		closing.Screens().SaysError(attach16Desk, screen, attach16NoMachine, attach16NoMachineNext)
		if index == 0 {
			attach16SharedMachine(t, "the terminal", refused.output, disclosure)
		}
	}
	world.takeCards(t, slices.Repeat([]string{userImportCreateCard}, len(policies))...)

	attach16Publish(ctx, t, world, nil)
	room, shown := world.create(ctx, t, attach16Room, true, "--egress=auto")
	card := world.takeCards(t, userImportCreateCard)[0]
	closing.Screens().Showed(attach16Desk, "the create", shown)
	closing.Screens().Says(attach16Desk, "the create", attach16Room, sidecar.EnclaveCathedralBadge, "incarnation 1 started")
	closing.Screens().Showed("Dana's phone", "the create's card", card.Text)
	closing.Screens().Says("Dana's phone", "the create's card", attach16Room, sidecar.EnclaveCathedralBadge)
	listed, err := world.phone.app.Disclosures()
	if err != nil {
		t.Fatalf("the phone's notices: %v", err)
	}
	attach16SharedMachine(t, "the phone", listed, disclosure)
	if made := len(rooms.all()); made != 1 {
		t.Errorf("the provider made %d rooms, want the one under the right policy", made)
	}
	return room
}

// The notice a person reads before their first room says that rooms on the dedicated machine share one VM.
func attach16SharedMachine(t testing.TB, where string, shown string, disclosure *sidecar.ComputePolicyDisclosure) {
	t.Helper()
	text := disclosure.English()
	index := slices.IndexFunc(text.Exposed, func(line string) bool { return strings.Contains(line, "run in the same virtual machine") })
	if index < 0 {
		t.Fatal("the as-offered notice no longer says that rooms share a virtual machine")
	}
	// the app's list is JSON, whose encoder may escape a quote
	plain := strings.NewReplacer(`\u0026`, "&", `\u0027`, "'", `\"`, `"`).Replace(shown)
	if read := strings.Join(strings.Fields(plain), " "); !strings.Contains(read, strings.Join(strings.Fields(text.Exposed[index]), " ")) {
		t.Errorf("%s does not say that rooms on the machine share a virtual machine:\n%s", where, shown)
	}
}

// One post of a room's guest and what the broker answered.
type attach16Exchange struct {
	path string
	post *protocol.EnclaveVmEvidencePost
	poll *protocol.EnclaveVmEvidencePoll
}

// The way from the rooms' guests to the broker, which a case may have carry another bootstrap than the broker sent.
type attach16Wire struct {
	stateLock sync.Mutex
	exchanges []*attach16Exchange
	// Changes the bootstrap of each reply that carries one; nil leaves every reply as the broker wrote it.
	change func(*protocol.EnclaveBootstrap)
}

// What client answers, with its evidence posts over this wire.
func (self *attach16Wire) over(client func() *http.Client) func() *http.Client {
	return func() *http.Client {
		wrapped := *client()
		wrapped.Transport = &attach16Transport{wire: self, next: wrapped.Transport}
		return &wrapped
	}
}

func (self *attach16Wire) set(change func(*protocol.EnclaveBootstrap)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.change = change
}

// The posts for one enclave, oldest first.
func (self *attach16Wire) of(enclaveId sidecar.Id) []*attach16Exchange {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.DeleteFunc(slices.Clone(self.exchanges), func(exchange *attach16Exchange) bool {
		return !strings.Contains(exchange.path, hex.EncodeToString(enclaveId.Bytes()))
	})
}

// The answer to post, whose bootstrap this wire may have changed.
func (self *attach16Wire) carry(path string, post []byte, answer []byte) ([]byte, error) {
	exchange := &attach16Exchange{path: path, post: &protocol.EnclaveVmEvidencePost{}, poll: &protocol.EnclaveVmEvidencePoll{}}
	if err := errors.Join(proto.Unmarshal(post, exchange.post), proto.Unmarshal(answer, exchange.poll)); err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.change != nil && 0 < len(exchange.poll.GetBootstrap()) {
		bootstrap := &protocol.EnclaveBootstrap{}
		if err := proto.Unmarshal(exchange.poll.GetBootstrap(), bootstrap); err != nil {
			return nil, err
		}
		self.change(bootstrap)
		encode := proto.MarshalOptions{Deterministic: true}
		changed, err := encode.Marshal(bootstrap)
		if err != nil {
			return nil, err
		}
		exchange.poll.Bootstrap = changed
		if answer, err = encode.Marshal(exchange.poll); err != nil {
			return nil, err
		}
	}
	self.exchanges = append(self.exchanges, exchange)
	return answer, nil
}

type attach16Transport struct {
	wire *attach16Wire
	next http.RoundTripper
}

func (self *attach16Transport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method != http.MethodPost || !strings.HasSuffix(request.URL.Path, "/evidence") {
		return self.next.RoundTrip(request)
	}
	post, err := io.ReadAll(request.Body)
	request.Body.Close()
	if err != nil {
		return nil, err
	}
	sent := request.Clone(request.Context())
	sent.Body, sent.ContentLength = io.NopCloser(bytes.NewReader(post)), int64(len(post))
	response, err := self.next.RoundTrip(sent)
	if err != nil || response.StatusCode != http.StatusOK {
		return response, err
	}
	answer, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		return nil, err
	}
	if answer, err = self.wire.carry(request.URL.Path, post, answer); err != nil {
		return nil, err
	}
	response.Body, response.ContentLength = io.NopCloser(bytes.NewReader(answer)), int64(len(answer))
	response.Header.Del("Content-Length")
	return response, nil
}

// What the provider was handed to launch the room, and where the room had its bootstrap from.
func attach16Launch(ctx context.Context, t testing.TB, world *userEncWorld, wire *attach16Wire, room *userImportRoom) {
	t.Helper()
	target := room.at()
	asked := &struct {
		Image          string            `json:"image"`
		DedicatedHotel string            `json:"dedicated_hotel"`
		RequireChipId  string            `json:"require_chip_id"`
		EnvVars        map[string]string `json:"env_vars"`
	}{}
	if err := json.Unmarshal(room.room.body, asked); err != nil {
		t.Fatal(err)
	}
	line, err := sidecar.ParseEnclavePolicyLine(world.compute.policy.Policy.Enclaves, nil)
	if err != nil {
		t.Fatal(err)
	}
	pins := line.Cathedral
	if asked.DedicatedHotel != pins.DedicatedHost || asked.RequireChipId != pins.AmdChipId || !strings.HasSuffix(asked.Image, "@sha256:"+pins.ImageSha256(enclaveWorldImage)) {
		t.Errorf("the room was asked for on %s, chip %s, image %s; the policy pins %+v", asked.DedicatedHotel, asked.RequireChipId, asked.Image, pins)
	}
	bootstrap := world.file(ctx, t, attach16Room).Incarnations[0].Bootstrap
	named, err := sidecar.ParseEnclaveBootstrap(bootstrap, sidecar.DefaultEnclaveFormatSettings())
	if err != nil {
		t.Fatal(err)
	}

	// the launch environment: the room's token, its enclave and its broker, and nothing else
	fields := []string{}
	for name := range asked.EnvVars {
		fields = append(fields, name)
	}
	slices.Sort(fields)
	permitted := []string{sidecar.EnclaveLaunchVmTokenVariable, sidecar.EnclaveLaunchEnclaveIdVariable, sidecar.EnclaveLaunchBrokerUrlVariable}
	slices.Sort(permitted)
	if !slices.Equal(fields, permitted) {
		t.Errorf("the room was launched with %v, want %v alone", fields, permitted)
	}
	if asked.EnvVars[sidecar.EnclaveLaunchVmTokenVariable] == "" || asked.EnvVars[sidecar.EnclaveLaunchEnclaveIdVariable] != hex.EncodeToString(target.EnclaveId.Bytes()) ||
		asked.EnvVars[sidecar.EnclaveLaunchBrokerUrlVariable] != named.GetBrokerUrl() {
		t.Errorf("the room was launched for enclave %s at %s, want %x at %s", asked.EnvVars[sidecar.EnclaveLaunchEnclaveIdVariable],
			asked.EnvVars[sidecar.EnclaveLaunchBrokerUrlVariable], target.EnclaveId.Bytes(), named.GetBrokerUrl())
	}
	for form, encoded := range map[string]string{
		"hex": hex.EncodeToString(bootstrap), "base64": base64.RawStdEncoding.EncodeToString(bootstrap), "base64url": base64.RawURLEncoding.EncodeToString(bootstrap),
	} {
		if bytes.Contains(room.room.body, []byte(encoded)) {
			t.Errorf("the provider was handed the bootstrap in %s", form)
		}
	}

	// the bootstrap: the broker's reply to the first post, which was empty
	exchanges := wire.of(target.EnclaveId)
	if len(exchanges) == 0 {
		t.Fatal("the room never asked the broker for its bootstrap")
	}
	if first := exchanges[0]; len(first.post.GetNonce()) != 0 || len(first.post.GetAnswer()) != 0 || !bytes.Equal(first.poll.GetBootstrap(), bootstrap) {
		t.Errorf("the room's first post held a nonce of %d bytes and an answer of %d, and its reply %d bytes of the %d of the bootstrap",
			len(first.post.GetNonce()), len(first.post.GetAnswer()), len(first.poll.GetBootstrap()), len(bootstrap))
	}

	// a room handed one field more does not start
	environ := []string{sidecar.EnclaveLaunchVariablePrefix + "BOOTSTRAP=" + base64.StdEncoding.EncodeToString(bootstrap)}
	for name, value := range asked.EnvVars {
		environ = append(environ, name+"="+value)
	}
	guest := sidecar.DefaultEnclaveGuestSettings()
	extra, err := sidecar.NewEnclaveGuest(&sidecar.EnclaveGuestArgs{
		Settings: guest, Launch: &sidecar.EnclaveLaunchEnvironment{Environ: environ, Settings: guest}, Quoter: sidecar.EnclaveGuestUnattested{},
		Broker: func(*sidecar.EnclaveGuestBrokerTarget, []byte) (sidecar.EnclaveGuestBroker, error) {
			return nil, errors.New("a room with a field too many reached for the broker")
		},
		Firewall: sidecar.NewEnclaveHostFirewall(&sidecar.EnclaveHostFirewallArgs{System: &enclaveRoomFirewall{}}), TunInterface: enclaveWorldTun,
		Enroll: func(context.Context, *sidecar.SidecarEnrollCredential) error { return errors.New("it enrolled") },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := extra.Boot(ctx); !errors.Is(err, sidecar.ErrEnclaveBootRefused) {
		t.Errorf("a room handed its bootstrap in the launch environment too: %v", err)
	}
}

// Dana creates a room whose first reply names another enclave, and starts it again with a reply that names another
// broker. Neither machine joins, and each is destroyed. Answers the two rooms.
func attach16Mismatches(ctx context.Context, t testing.TB, world *userEncWorld, closing *caseClose, wire *attach16Wire) []*userImportRoom {
	t.Helper()
	desk, rooms := world.desk, world.enclaves.rooms
	defer wire.set(nil)
	refused := []*userImportRoom{}
	shown := ""
	defer func() {
		if t.Failed() {
			t.Logf("the last launch's terminal:\n%s", shown)
		}
	}()
	for index, c := range []struct {
		names  string
		change func(*protocol.EnclaveBootstrap)
		args   []string
	}{
		{names: "another enclave", change: func(bootstrap *protocol.EnclaveBootstrap) { bootstrap.EnclaveId = sidecar.NewEnclaveId().Bytes() },
			args: []string{"create", attach16Mismatch, "--shape=" + enclaveWorldShape, "--provider=" + sidecar.EnclaveProviderCathedral, "--egress=auto"}},
		{names: "another broker", change: func(bootstrap *protocol.EnclaveBootstrap) { bootstrap.BrokerUrl = "https://broker.attach16.example" },
			args: []string{"start", attach16Mismatch}},
	} {
		wire.set(c.change)
		before := len(rooms.all())
		var failed *userFlTerminal
		world.makeOwn(func() {
			failed = desk.cli.converse(ctx, []userFlAnswer{{question: "Request approval for this launch?", reply: "y"}}, append([]string{"enclave"}, c.args...)...)
		})
		shown = failed.output
		if failed.err == nil || strings.Contains(failed.output, fmt.Sprintf(", incarnation %d started", index+1)) {
			t.Fatalf("a room whose bootstrap names %s came up: %v\n%s", c.names, failed.err, failed.output)
		}
		if made := len(rooms.all()); made != before+1 {
			t.Fatalf("a bootstrap that names %s took %d rooms\n%s", c.names, made-before, failed.output)
		}
		screen := "the room whose bootstrap names " + c.names
		closing.Screens().Showed(attach16Desk, screen, failed.output)
		closing.Screens().SaysError(attach16Desk, screen, fmt.Sprintf("%s (try %d of ", attach16Unproven, index+1), attach16UnprovenNext)

		made := rooms.all()[before]
		select {
		case <-made.done:
		case <-ctx.Done():
			t.Fatalf("the room whose bootstrap names %s still runs", c.names)
		}
		if !errors.Is(made.bootErr, sidecar.ErrEnclaveBootRefused) || !strings.Contains(made.bootErr.Error(), "B names another enclave or broker") {
			t.Errorf("the room whose bootstrap names %s ended with %v", c.names, made.bootErr)
		}
		if identity := made.guest.Sidecar().Identity(); identity != nil {
			t.Errorf("the room whose bootstrap names %s enrolled as %s", c.names, identity.SidecarId)
		}
		target := sidecar.EnclaveLifecycleTarget{EnclaveId: world.file(ctx, t, attach16Mismatch).EnclaveId, Incarnation: uint64(index + 1)}
		awaitPassiveVaultWithinT3(t, ctx, time.Minute, "the refused machine to be destroyed", func(step context.Context) (bool, error) {
			return made.state() == "deleted", step.Err()
		})
		if record := world.enclaves.record(ctx, desk.core.Identity().NetworkId, target); record == nil || !record.VmGone {
			t.Errorf("the room whose bootstrap names %s at the broker: %+v", c.names, record)
		}
		world.awaitShown(ctx, t, attach16Mismatch, "failed")
		room := world.roomOf(made)
		func() {
			room.stateLock.Lock()
			defer room.stateLock.Unlock()
			room.target = target
		}()
		refused = append(refused, room)
	}
	world.takeCards(t, userImportCreateCard, userImportCreateCard)
	return refused
}

// Owen, the network's admin, with his laptop, which files, and his phone, which approves.
type attach16Admin struct {
	team          *WorldTeam
	laptop, phone *sidecart3.T3Device
	filer         *sidecar.BridgeFiler
	// api's answer to the next rule is lost
	unheard bool
}

// The Harbour's network: Owen, who owns it, and Dana, whose computer is the world's desk. Answers her computer's network
// and her credential.
func openAttach16Harbour(ctx context.Context, t testing.TB, world *computeLedgerWorld, configure func(string, *sidecar.SidecarSettings)) (*attach16Admin, *WorldNetwork, string) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.Tags = "harbour", nil
	settings.OwnerDeviceSettings = configure
	settings.Grants = []string{
		`{"src": ["autogroup:member", "autogroup:untagged"], "dst": ["*"], "allow": ["*"]}`,
		`{"src": ["autogroup:member"], "dst": ["model:*"], "allow": ["infer"]}`,
		`{"src": ["autogroup:member"], "dst": ["compute:search"], "allow": ["query"]}`,
		`{"src": ["autogroup:member"], "dst": ["compute:enclave"], "allow": ["create"]}`,
	}
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		world.FailProgress(t, "create the Harbour's network", err, nil)
	}
	self := &attach16Admin{team: team, laptop: team.Owner.Devices()[0], phone: team.Owner.Devices()[1]}
	person, err := world.NewPerson(ctx, "dana")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, self.laptop, person.Email, bridge.MemberRole_MEMBER_ROLE_ADMIN)
	if err != nil {
		t.Fatal(err)
	}
	defer invite.invite.Erase()
	dana, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, self.laptop, dana); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Root: dana.Root, MemberId: dana.MemberId, Count: 1, Settings: configure})
	if err != nil {
		t.Fatal(err)
	}
	if err := team.AdmitMemberDevices(ctx, dana, invite, devices); err != nil {
		t.Fatal(err)
	}
	// an enclave is admitted by an approving device, which a member's is only as an admin
	if _, err := team.SetAdmins(ctx, self.laptop, []*WorldTeamMember{dana}); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, dana, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
	for _, device := range []*sidecart3.T3Device{self.laptop, self.phone} {
		world.T3().OnClose(device.Sidecar().InstallConfigKeys(&itBridgeConfigKeys{follower: device.Follower()}))
	}
	if _, err := world.InstallApprovalGate(ctx, self.laptop); err != nil {
		t.Fatal(err)
	}
	follower := self.laptop.Follower()
	if self.filer, err = sidecar.NewBridgeFiler(&sidecar.BridgeFilerArgs{Sidecar: self.laptop.Sidecar(), Config: follower.Client(), Heads: follower.Heads(),
		AclLocal: follower.AclLocal}); err != nil {
		t.Fatal(err)
	}
	world.T3().OnClose(self.filer.Register())
	world.awaitApiProjection(ctx, devices[0])
	return self, &WorldNetwork{T3Network: team.T3Network, Clients: devices}, strings.TrimPrefix(dana.Root, "Bearer ")
}

// Files the egress rule of a subject, auto to remove it, once Owen approved it on his phone.
func (self *attach16Admin) rule(ctx context.Context, t testing.TB, subject sidecar.Id, mode bridge.BridgeEgressMode, exits ...sidecar.Id) {
	t.Helper()
	request := &sidecar.BridgeEgressRequest{Subject: subject, Mode: mode, ExitSidecarIds: exits}
	origin := &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActConfirmed}
	_, err := self.filer.SetEgress(ctx, origin, request)
	var pending *sidecar.ApprovalPendingError
	if errors.As(err, &pending) {
		approvals := &ItBridgeWorld{network: self.team.WorldNetwork}
		stored, storedErr := approvals.storedRequest(&itBridgeDevice{t3: self.laptop, name: "Owen's laptop"}, pending.ApprovalId)
		if storedErr != nil {
			t.Fatal(storedErr)
		}
		if _, err := self.phone.Follower().Client().WaitFor(ctx, self.laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("Owen's phone follows his laptop: %v", err)
		}
		if origin.Decision, err = approvals.approve(&itBridgeDevice{t3: self.phone, name: "Owen's phone"}, stored); err != nil {
			t.Fatalf("Owen approves the rule on his phone: %v", err)
		}
		_, err = self.filer.SetEgress(ctx, origin, request)
	}
	if self.unheard {
		// he is told that the rule is signed and waits for api, never that it stands, and it is posted again
		if !errors.Is(err, sidecar.ErrSidecarActPending) {
			t.Fatalf("Owen's rule whose answer was lost: %v", err)
		}
		userPostAgain(ctx, t, self.laptop.Sidecar())
		err = self.laptop.Follower().Client().CatchUp(ctx)
	}
	if err != nil {
		t.Fatalf("Owen's rule %s for %s: %v", mode, subject, err)
	}
}

// What an enclave's egress is while one of its rules is the first that names it.
type attach16Selected struct {
	mode sidecar.EnclaveEgressMode
	// the exit as the desk's review names it, empty without one
	exit string
	// the enclave's own reading of the rules
	bridge bridge.BridgeEgressMode
	routed bool
	// why Dana's own setting is refused now, and what to do about it; empty where it decides
	overridden, next string
	// a rule of the network's holds the room, which its device's own row does not lift, so not even direct is offered
	barred bool
}

// Dana, the network and the room's device each hold another rule for the room's egress. The device's comes first, then
// the network's, and Dana's own decides once Owen removed both.
func attach16Egress(ctx context.Context, t testing.TB, world *userEncWorld, closing *caseClose, admin *attach16Admin, room *userImportRoom, run *userReviewQualification) {
	t.Helper()
	desk, target := world.desk, room.at()
	edge := world.openEdge(ctx, t, room)
	kitchen, office := world.phone.app.Core().Identity().SidecarId, admin.laptop.Sidecar().Identity().SidecarId
	exit := func(id sidecar.Id) string { return "sidecar:" + hex.EncodeToString(id.Bytes()) }
	exits, none, auto := bridge.BridgeEgressMode_BRIDGE_EGRESS_MODE_EXITS, bridge.BridgeEgressMode_BRIDGE_EGRESS_MODE_NONE, bridge.BridgeEgressMode_BRIDGE_EGRESS_MODE_AUTO
	own := &attach16Selected{mode: sidecar.EnclaveEgressExits, exit: exit(kitchen), bridge: exits, routed: true}
	networkRule, networkNext := "the network's egress rule for all its enclaves overrides this enclave's own", "ask a network admin to remove that rule first"
	network := &attach16Selected{mode: sidecar.EnclaveEgressNone, bridge: none, overridden: networkRule, next: networkNext, barred: true}
	device := &attach16Selected{mode: sidecar.EnclaveEgressExits, exit: exit(office), bridge: exits, routed: true,
		overridden: "an egress rule for this enclave's device overrides the enclave's own", next: "ask who set it, or a network admin, to remove that rule first", barred: true}

	world.source.nameExit(attach16DanaExit, kitchen)
	_, set := world.approved(ctx, t, userEncEgressCard, sdk.SidecarDecisionApprove, "Change egress from auto to "+attach16DanaExit,
		"enclave", "egress", attach16Room, attach16DanaExit)
	if set.err != nil {
		t.Fatalf("Dana sends her room out through her %s: %v\n%s", attach16DanaExit, set.err, set.output)
	}
	steps := []struct {
		name string
		act  func()
		want *attach16Selected
	}{
		{name: "her own rule alone", act: func() {}, want: own},
		{name: "the network's rule beside hers", act: func() {
			admin.unheard = run.falls()
			lost := func() {}
			if admin.unheard {
				lost = run.put(t, world.World, userLostStatement(admin.laptop.Sidecar().Identity().ClientId))
			}
			admin.rule(ctx, t, sidecar.EnclaveTagAtom(), none)
			lost()
			admin.unheard = false
		}, want: network},
		{name: "the device's rule beside both", act: func() { admin.rule(ctx, t, target.SidecarId, exits, office) }, want: device},
		{name: "the device's rule removed", act: func() { admin.rule(ctx, t, target.SidecarId, auto) }, want: network},
		{name: "the network's rule removed too", act: func() { admin.rule(ctx, t, sidecar.EnclaveTagAtom(), auto) }, want: own},
	}
	for index, step := range steps {
		step.act()
		state := attach16DeskReads(ctx, t, world, step.name, target, step.want, networkRule)
		attach16GuestReads(ctx, t, step.name, room, step.want)
		if err := edge.plan.Apply(ctx, state); err != nil {
			t.Fatalf("with %s the room applies %s: %v", step.name, state.Mode, err)
		}
		if routed, open := edge.passes(t); routed != step.want.routed || open {
			t.Errorf("with %s the room's default route is the overlay's %t and its host open %t", step.name, routed, open)
		}

		// her terminal names the egress in force before it changes anything
		screen := fmt.Sprintf("the room's egress, step %d", index+1)
		answers := []userFlAnswer{{question: fmt.Sprintf("Change egress from %s to direct", step.want.mode), reply: "n"}}
		if step.want.barred {
			answers = nil
		}
		shown := desk.cli.converse(ctx, answers, "enclave", "egress", attach16Room, "direct")
		if (shown.err != nil) != step.want.barred {
			t.Errorf("with %s the terminal answers direct beside %s with %v\n%s", step.name, step.want.mode, shown.err, shown.output)
		}
		closing.Screens().Showed(attach16Desk, screen, shown.output)
		if step.want.barred {
			closing.Screens().SaysError(attach16Desk, screen, networkRule, networkNext)
		} else {
			closing.Screens().Says(attach16Desk, screen, "Change egress from "+string(step.want.mode)+" to direct", "egress unchanged")
		}
		if step.want.overridden != "" {
			refused := desk.cli.converse(ctx, nil, "enclave", "egress", attach16Room, attach16DanaExit)
			if refused.err == nil {
				t.Errorf("with %s Dana still chose an exit\n%s", step.name, refused.output)
			}
			closing.Screens().Showed(attach16Desk, screen+", refused", refused.output)
			closing.Screens().SaysError(attach16Desk, screen+", refused", step.want.overridden, step.want.next)
		}
	}
	closing.Effects().Did("egress rule", "Dana's for her room")
	closing.Effects().Read("egress rule", func(ctx context.Context) ([]string, error) {
		specs, err := admin.filer.EgressSpecs(ctx)
		if err != nil {
			return nil, err
		}
		left := []string{}
		for _, spec := range specs {
			if spec.Subject == sidecar.EnclaveIdTagAtom(target.EnclaveId) {
				left = append(left, "Dana's for her room")
				continue
			}
			left = append(left, "one for "+spec.Subject.String())
		}
		return left, nil
	})
}

// Waits until Dana's desk reads the wanted rule, and answers the egress in force. The desk offers direct beside it only
// where no rule of the network's holds the room, and says barrier where one does.
func attach16DeskReads(ctx context.Context, t testing.TB, world *userEncWorld, name string, target sidecar.EnclaveLifecycleTarget, want *attach16Selected, barrier string) *sidecar.EnclaveEgressState {
	t.Helper()
	var state *sidecar.EnclaveEgressState
	awaitPassiveVaultT3(t, ctx, fmt.Sprintf("the desk to read %s, %s %s", name, want.mode, want.exit), func(step context.Context) (bool, error) {
		current, _, err := world.source.egress.Current(step, target.EnclaveId)
		if err != nil {
			return false, err
		}
		state = current
		return state.Mode == want.mode && state.Exit == want.exit, step.Err()
	})
	choices, err := world.desk.core.EnclaveEgressChoices()
	if err != nil {
		t.Fatal(err)
	}
	review, err := choices.Plan(ctx, target.EnclaveId, string(sidecar.EnclaveEgressDirect))
	switch {
	case want.barred:
		if !errors.Is(err, sidecar.ErrEnclaveEgressRefused) || !strings.Contains(err.Error(), barrier) {
			t.Errorf("with %s the desk offers direct: %+v, %v", name, review, err)
		}
	case err != nil || review.Current != want.mode || review.BridgeMode != want.mode || review.BridgeExit != want.exit:
		t.Errorf("with %s the desk reviews %+v, %v", name, review, err)
	}
	return state
}

// Waits until the room's own device reads the wanted mode from the signed rules it follows.
func attach16GuestReads(ctx context.Context, t testing.TB, name string, room *userImportRoom, want *attach16Selected) {
	t.Helper()
	core := room.room.guest.Sidecar()
	subject := sidecar.AclSidecarSubject(core.Identity().SidecarId)
	awaitPassiveVaultT3(t, ctx, fmt.Sprintf("the room to read %s, %s", name, want.mode), func(step context.Context) (bool, error) {
		state := core.ConfigFollower().VerifiedState()
		if state == nil {
			return false, step.Err()
		}
		acl, err := state.Acl()
		if err != nil {
			return false, err
		}
		return acl.EgressMode(subject) == want.bridge, step.Err()
	})
}
