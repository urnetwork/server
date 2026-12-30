//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// A Team's invite between two people who have nothing but the real `ur` (DESIGN.md §7.5, §8.5; gate T10): the Owner makes
// the link in a terminal, the other person joins with it on a computer of their own, and the Owner lets that computer in
// after comparing its safety number. Each sign-in is `ur`'s own by a code, which the test approves on the consent page's
// routes as that person.
//
//	the Owner's computer  is off while the other person signs in and asks
//	the other computer    is restarted while it waits
//	an inviter            who was removed after they made the link lets nobody in: api refuses the accept
//
// Not covered here: the consent page itself, the mail that carries the link, and a person who waits for a paid seat.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

const (
	userTerminalInvitePath = "/network/member-invite"
	userTerminalAcceptPath = "/network/member-invite-accept"
)

var userTerminalInviteLink = regexp.MustCompile(`ur-invite-[^\s']+`)

// What a Team needs of the server, for the test's life.
func installUserTerminalTeam(t testing.TB, world *World) {
	t.Helper()
	t.Cleanup(installSite1DeviceGrant(t))
	t.Cleanup(worldInstallTeamLimits(DefaultWorldTeamSidecarLimits()))
	t.Cleanup(worldInstallTeamData(DefaultWorldTeamSettings().GrantDataByteCount))
	userVariantCleanup(t, worldRunConfigLogEffects(world.T3().Context()))
}

// A Team whose Owner's one computer founded it with ur alone, and the Owner's credential for it.
func newUserTerminalTeam(t testing.TB, ctx context.Context, binary string, password string) (owner *userTerminal, credential string) {
	t.Helper()
	world, client, listener := newUserTerminalWorld(t, &userTerminalSettings{})
	installUserTerminalTeam(t, world)
	person, err := world.NewPerson(ctx, "dana")
	if err != nil {
		t.Fatal(err)
	}
	created := &model.CreateNetworkTeamResult{}
	site1LoginCall(t, ctx, world.T3().Api(), http.MethodPost, "/network/team-create", person.PersonalRoot,
		&model.CreateNetworkTeamArgs{NetworkName: worldTeamNetworkName("terminal")}, created)
	if created.Error != nil || created.NetworkId == nil || created.MemberId == nil {
		t.Fatalf("the team wasn't made: %+v", created.Error)
	}
	if err := worldGrantTeamTier(ctx, *created.NetworkId, DefaultWorldTeamSettings().GrantPeriod); err != nil {
		t.Fatal(err)
	}
	credential = worldTeamCredential(*created.NetworkId, created.NetworkName, person.UserId, *created.MemberId)
	team, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
		Name: "terminal", NetworkId: *created.NetworkId, OwnerUserId: person.UserId, OwnerMemberId: sidecar.Id(*created.MemberId), Root: credential,
	})
	if err != nil {
		t.Fatal(err)
	}
	network := &WorldNetwork{T3Network: team}
	ur := startS5NativeUrDaemon(t, ctx, binary, world, client, listener, nil)
	userVariantCleanup(t, ur.close)
	owner = newUserTerminalOn(t, ctx, world, network, ur, password)
	connectS5NativeUr(t, ctx, ur, world, network, credential)
	// base 1 is what the first device writes to found its network
	if err := s5Wait(ctx, func() error { return ur.status(ctx, 1) }); err != nil {
		t.Fatalf("ur did not found the team: %v", err)
	}
	return owner, credential
}

// A person's computer whose daemon runs, and whose ur signs in under the test's CA.
func newUserTerminalOn(t testing.TB, ctx context.Context, world *World, network *WorldNetwork, ur *s5NativeUr, password string) *userTerminal {
	t.Helper()
	ur.env = append(ur.env, "SSL_CERT_FILE="+ur.caPath)
	if err := ur.waitReady(ctx); err != nil {
		t.Fatalf("ur daemon did not start: %v", err)
	}
	return &userTerminal{world: world, network: network, ur: ur, password: password}
}

// Runs one command that signs the person in by a code, approves on their consent page the one request for path that the
// terminal shows, and answers what ur printed, how it ended, and the request's body.
func (self *userTerminal) signIn(t testing.TB, ctx context.Context, credential string, path string, args ...string) (printed string, body string, ended error) {
	t.Helper()
	name := "ur " + strings.Join(args[:2], " ")
	command := self.startSignIn(t, ctx, args...)
	defer command.stop()
	prompt := command.prompt
	api, request := self.world.T3().Api(), &oauth.DeviceConsentRequest{UserCode: prompt[2]}
	consent := &oauth.DeviceConsentResult{}
	site1LoginCall(t, ctx, api, http.MethodPost, "/oauth/device_consent", credential, request, consent)
	if consent.ReauthenticationRequired || consent.AdminCommand == nil || consent.AdminCommand.Path != path || consent.AdminCommand.ConsentCode != prompt[3] {
		t.Fatalf("%s asks for another request than POST %s, or the page shows another code", name, path)
	}
	request.ConsentReceipt, request.Approve = consent.AdminCommand.Receipt, true
	decision := &struct {
		Approved bool `json:"approved"`
	}{}
	site1LoginCall(t, ctx, api, http.MethodPost, "/oauth/device_approve", credential, request, decision)
	if !decision.Approved {
		t.Fatalf("%s: the consent page didn't take the yes", name)
	}
	printed, ended = command.end(t)
	return printed, string(consent.AdminCommand.Body), ended
}

// A command of ur that shows a code and waits for the person's answer to it.
type userTerminalSignIn struct {
	// site1LoginPrompt's match: the page's address, the code to type there, and the code that the page shows
	prompt []string
	output string
	kill   func()
	done   chan struct{}
	ended  error
	// how often it offered the person their 12 words
	wordsOffered atomic.Int32
}

// Starts one command that signs the person in by a code, and answers once the terminal shows it.
func (self *userTerminal) startSignIn(t testing.TB, ctx context.Context, args ...string) *userTerminalSignIn {
	t.Helper()
	output, err := os.CreateTemp(self.ur.dir, "sign-in-")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	command := self.ur.command(ctx, args...)
	command.Stdout, command.Stderr = output, output
	screen, err := pty.Start(command)
	if err != nil {
		t.Fatal(err)
	}
	signIn := &userTerminalSignIn{output: output.Name(), kill: func() { command.Process.Kill() }, done: make(chan struct{})}
	go signIn.answer(screen)
	go func() {
		signIn.ended = command.Wait()
		screen.Close()
		close(signIn.done)
	}()
	if signIn.prompt, err = awaitSite1LoginPrompt(ctx, signIn.output, signIn.done); err != nil {
		signIn.stop()
		t.Fatalf("ur %s showed no code: %v", strings.Join(args[:2], " "), err)
	}
	return signIn
}

// The person at the terminal joins the team that the invitation is for, and wants nothing of what a login offers at its
// end: they get their 12 words another time. Any other question stays without an answer.
func (self *userTerminalSignIn) answer(screen *os.File) {
	questionAnswers := map[string]string{"Join this team with your URnetwork sign-in?": "y\n"}
	for _, offer := range userOffLoginOffers {
		// the 12 words are answered below, where they are counted
		if offer != userOffWordsOffer {
			questionAnswers[offer] = "n\n"
		}
	}
	shown, buffer := "", make([]byte, 1024)
	for {
		n, err := screen.Read(buffer)
		shown += string(buffer[:n])
		for question, answer := range questionAnswers {
			if _, rest, asked := strings.Cut(shown, question+userOffNoQuestion); asked {
				io.WriteString(screen, answer)
				shown = rest
			}
		}
		if _, rest, asked := strings.Cut(shown, userOffWordsOffer+userOffNoQuestion); asked {
			self.wordsOffered.Add(1)
			io.WriteString(screen, "n\n")
			shown = rest
		}
		if err != nil {
			return
		}
	}
}

// What the command printed beside its code, and how it ended, once it has.
func (self *userTerminalSignIn) end(t testing.TB) (printed string, ended error) {
	t.Helper()
	<-self.done
	text, err := os.ReadFile(self.output)
	if err != nil {
		t.Fatal(err)
	}
	return site1LoginPrompt.ReplaceAllString(string(text), ""), self.ended
}

// Ends the command if it still runs.
func (self *userTerminalSignIn) stop() {
	self.kill()
	<-self.done
}

// The safety number that text shows after mark, its digits alone.
func userTerminalSafetyNumber(t testing.TB, text string, mark string) string {
	t.Helper()
	_, shown, found := strings.Cut(text, mark)
	if !found {
		t.Fatalf("no safety number after %q: %q", mark, text)
	}
	digits := strings.Builder{}
	for _, r := range shown {
		if strings.ContainsRune(" \n", r) {
			continue
		}
		if r < '0' || '9' < r {
			break
		}
		digits.WriteRune(r)
	}
	if digits.Len() != 60 {
		t.Fatalf("the safety number has %d digits: %q", digits.Len(), text)
	}
	return digits.String()
}

// What ur login and ur status say of a computer that waits for its person's own yes: the line over the safety number's
// three, and where the person gives that yes (cli/cmd_status_standing.go).
const (
	userTerminalWaits    = "  waiting:  this device waits to be let in. Its safety number:\n"
	userTerminalWaitsWay = "Let it in on another of your devices, if that one shows the same number: in the app, or with ur devices and ur approve device\n"
)

// Whether a line of said says that this device's first generation is in the network, by the network's id and by the name
// it signed in with (cli/cmd_connect.go).
func userTerminalEnrolled(said string, networkId sidecar.Id) bool {
	return slices.ContainsFunc(strings.Split(strings.ReplaceAll(said, "\r", ""), "\n"), func(line string) bool {
		name, end, named := strings.Cut(strings.TrimPrefix(line, "enrolled in network "), " (")
		_, err := strconv.Unquote(name)
		return strings.HasPrefix(line, "enrolled in network ") && named && err == nil && end == networkId.String()+"): generation 1"
	})
}

// The number the computer shows while it waits to be let in.
func (self *userTerminal) awaitWaiting(t testing.TB, ctx context.Context) string {
	t.Helper()
	shown := ""
	if err := s5Wait(ctx, func() error {
		shown = self.run(t, ctx, "status")
		if !strings.Contains(shown, userTerminalWaits) {
			return fmt.Errorf("ur status shows no number to compare: %q", shown)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return userTerminalSafetyNumber(t, shown, userTerminalWaits)
}

// The approval that ur approve lists for a person's device, once it lists one.
func (self *userTerminal) awaitApproval(t testing.TB, ctx context.Context) string {
	t.Helper()
	approvalId := ""
	if err := s5Wait(ctx, func() error {
		listed := self.run(t, ctx, "approve")
		for _, line := range strings.Split(listed, "\n") {
			id, rest, _ := strings.Cut(line, "  ")
			if _, err := sidecar.ParseId(id); err == nil && strings.HasPrefix(rest, sidecar.SidecarApprovalAdmission+" of sidecar ") {
				approvalId = id
				return nil
			}
		}
		return fmt.Errorf("ur approve lists nobody's device: %q", listed)
	}); err != nil {
		t.Fatal(err)
	}
	return approvalId
}

func TestE2eTerminalInviteLetsAPersonIn(t *testing.T) {
	binary, password := requireUserTerminal(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
		defer cancel()
		owner, credential := newUserTerminalTeam(t, ctx, binary, password)
		invited, err := owner.world.NewPerson(ctx, "bo")
		if err != nil {
			t.Fatal(err)
		}

		link := ""
		if !owner.step(t, ctx, "make the link", func(t testing.TB, ctx context.Context) {
			printed, _, err := owner.signIn(t, ctx, credential, userTerminalInvitePath, "admin", "members", "invite", invited.Email, "--device")
			link = userTerminalInviteLink.FindString(printed)
			if err != nil || link == "" || !strings.Contains(printed, invited.Email+" is invited as member") {
				t.Fatalf("ur admin members invite: %v: %q", err, printed)
			}
		}) {
			return
		}
		// the Owner's computer is off while the person joins
		owner.ur.close()

		ur := startS5NativeUrBeside(t, ctx, owner.ur)
		userVariantCleanup(t, func() { ur.close() })
		person := newUserTerminalOn(t, ctx, owner.world, owner.network, ur, password)
		number := ""
		if !person.step(t, ctx, "join by the link", func(t testing.TB, ctx context.Context) {
			printed, body, err := person.signIn(t, ctx, invited.PersonalRoot, userTerminalAcceptPath, "login", "--device", "--invite="+link)
			if err != nil || !strings.Contains(printed, "an invitation to the team ") || !strings.Contains(printed, "The person who invited you lets this device in") {
				t.Fatalf("ur login --invite: %v: %q", err, printed)
			}
			bearer, fragment, _ := strings.Cut(link, "#")
			for _, secret := range []string{bearer, fragment} {
				if secret == "" || strings.Contains(body, secret) || strings.Contains(printed, secret) {
					t.Fatal("the consent page or ur login shows a part of the link")
				}
			}
			number = person.awaitWaiting(t, ctx)
		}) {
			return
		}
		if !person.step(t, ctx, "wait through a restart", func(t testing.TB, ctx context.Context) {
			person.ur.close()
			person.ur.start(t, person.world.T3().Context())
			if err := person.ur.waitReady(ctx); err != nil {
				t.Fatalf("ur daemon did not start again: %v", err)
			}
			if again := person.awaitWaiting(t, ctx); again != number {
				t.Fatalf("another safety number after the restart: %s, not %s", again, number)
			}
		}) {
			return
		}
		if !owner.step(t, ctx, "let the device in", func(t testing.TB, ctx context.Context) {
			owner.ur.start(t, owner.world.T3().Context())
			if err := owner.ur.waitReady(ctx); err != nil {
				t.Fatalf("the Owner's ur daemon did not start again: %v", err)
			}
			approvalId := owner.awaitApproval(t, ctx)
			_, shown := owner.enter(t, ctx, []userTerminalAnswer{
				{prompt: userTerminalConfirm, answer: "y"}, {prompt: userTerminalUnlock, answer: password, optional: true},
			}, "approve", approvalId)
			if want := "It is the first device of " + invited.Email + ", whom you invited. Approving also lets them into the network as member."; !strings.Contains(shown, want) {
				t.Fatalf("ur approve doesn't say whose device it is and as what: %q", shown)
			}
			if compared := userTerminalSafetyNumber(t, shown, "every digit matches:\n"); compared != number {
				t.Fatalf("ur approve shows %s, and the device %s", compared, number)
			}
		}) {
			return
		}
		person.step(t, ctx, "be in", func(t testing.TB, ctx context.Context) {
			// base 1 is the Owner's; the admission comes after it
			if err := s5Wait(ctx, func() error { return person.ur.status(ctx, 2) }); err != nil {
				t.Fatalf("the person's ur did not follow the team: %v", err)
			}
			if shown := person.run(t, ctx, "status"); strings.Contains(shown, "waits to be let in") {
				t.Fatalf("ur status still says that the device waits: %q", shown)
			}
			if listed := person.run(t, ctx, "devices"); !strings.Contains(listed, "this device") {
				t.Fatalf("ur devices doesn't list the device: %q", listed)
			}
		})
	})
}

// Whoever made the link is out of the team before the person takes it: api refuses, and the computer enrolls nowhere.
func TestE2eTerminalInviteEndsWithItsInviter(t *testing.T) {
	binary, password := requireUserTerminal(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
		defer cancel()
		world, client, listener := newUserTerminalWorld(t, &userTerminalSettings{})
		t.Cleanup(installSite1DeviceGrant(t))
		settings := DefaultWorldTeamSettings()
		settings.OwnerDeviceCount, settings.Tags = 1, nil
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		ownerDevice := team.Owner.Devices()[0]
		people := []*WorldPerson{}
		for _, name := range []string{"ben", "cleo"} {
			person, err := world.NewPerson(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			people = append(people, person)
		}
		invite, err := team.Invite(ctx, team.Owner, ownerDevice, people[0].Email, bridge.MemberRole_MEMBER_ROLE_ADMIN)
		if err != nil {
			t.Fatal(err)
		}
		admin, err := team.Accept(ctx, people[0], invite)
		if err != nil {
			t.Fatal(err)
		}
		devices, err := team.AddMemberDevices(ctx, admin, invite, 1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.SetAdmins(ctx, ownerDevice, []*WorldTeamMember{admin}); err != nil {
			t.Fatal(err)
		}
		if err := team.AwaitServerRole(ctx, admin, model.NetworkMemberRoleAdmin); err != nil {
			t.Fatal(err)
		}
		link, err := team.Invite(ctx, admin, devices[0], people[1].Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.SetAdmins(ctx, ownerDevice, nil); err != nil {
			t.Fatal(err)
		}
		if err := team.AwaitServerRole(ctx, admin, model.NetworkMemberRoleMember); err != nil {
			t.Fatal(err)
		}
		if _, err := team.RemoveMember(ctx, team.Owner, ownerDevice, admin); err != nil {
			t.Fatal(err)
		}

		ur := startS5NativeUrDaemon(t, ctx, binary, world, client, listener, nil)
		userVariantCleanup(t, ur.close)
		person := newUserTerminalOn(t, ctx, world, team.WorldNetwork, ur, password)
		// before the person's sign-in is asked for
		printed, ended := ur.run(ctx, "login", "--device", "--invite="+link.Link)
		if ended == nil || !strings.Contains(printed, "this invitation ") && !strings.Contains(printed, "the person who invited you has to sign in again") || site1LoginPrompt.MatchString(printed) {
			t.Fatalf("ur login --invite with a removed person's link: %v: %q", ended, printed)
		}
		t.Logf("ur says: %q", printed)
		if shown := person.run(t, ctx, "status"); strings.Contains(shown, "network:") {
			t.Fatalf("the refused computer is in a network: %q", shown)
		}
	})
}
