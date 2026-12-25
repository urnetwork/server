//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-3 (QD-1763, QD-1766, QD-1786): only a Team invites, a name an admin gives an auth key reaches the other admin
// through the network's encrypted config and no server, and the seats the Team screen shows are the seats the invoice
// bills. Ana and Ben run one team from their phones, beside Sam, who has a personal network. The team first runs on a
// gift month with no subscription, then on the base Ana buys through Checkout, then one seat past it.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

var userDec3Checkpoints = []string{"the key is named", "the seats are billed"}

// What the app's Team screen draws from its state.
type userDecTeam struct {
	Team         bool   `json:"team"`
	Tier         string `json:"tier"`
	InviteNotice string `json:"invite_notice"`
	Members      []struct {
		MemberId string `json:"member_id"`
	} `json:"members"`
	AuthKeys []*userDecTeamKey `json:"auth_keys"`
	Seats    *struct {
		Paid int64 `json:"paid"`
		Used int64 `json:"used"`
	} `json:"seats"`
}

// An auth key as the Team screen lists it, without its secret.
type userDecTeamKey struct {
	AuthKeyId string `json:"auth_key_id"`
	Name      string `json:"name"`
}

// The listed auth keys' names by their ids.
func (self *userDecTeam) keyNames() map[string]string {
	names := map[string]string{}
	for _, key := range self.AuthKeys {
		names[key.AuthKeyId] = key.Name
	}
	return names
}

// What a Team action answers.
type userDecTeamAnswer struct {
	Ok          bool   `json:"ok"`
	Code        string `json:"code"`
	Message     string `json:"message"`
	Invite      string `json:"invite"`
	Link        string `json:"link"`
	AuthKeyId   string `json:"auth_key_id"`
	AuthKey     string `json:"auth_key"`
	NameUnsaved string `json:"name_unsaved"`
}

// Reads what a Team action answered. A refusal is an answer too, and only one that can't be read fails.
func userDecTeamAct(t testing.TB, what string, answer string, err error) *userDecTeamAnswer {
	t.Helper()
	decoded := &userDecTeamAnswer{}
	if err != nil || json.Unmarshal([]byte(answer), decoded) != nil {
		t.Fatalf("%s was answered %q: %v", what, answer, err)
	}
	return decoded
}

// Refreshes the Team screen until it shows what the step waits for.
func awaitUserDecTeam(ctx context.Context, t testing.TB, app *sdk.Sidecar, what string, shows func(team *userDecTeam) bool) *userDecTeam {
	t.Helper()
	team := &userDecTeam{}
	var last string
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	for {
		state, err := app.Team().State()
		if err != nil {
			t.Fatalf("read the Team screen for %s: %v", what, err)
		}
		last, team = state, &userDecTeam{}
		if err := json.Unmarshal([]byte(state), team); err != nil {
			t.Fatalf("the Team screen's state does not parse: %v", err)
		}
		if shows(team) {
			return team
		}
		app.Team().Refresh()
		select {
		case <-wait.Done():
			t.Fatalf("the Team screen never showed %s: %s", what, last)
		case <-poll.C:
		}
	}
}

// A person's phone in a space of its own, whose app is signed in as root for the calls a person makes.
func openUserDecTeamPhone(ctx context.Context, t testing.TB, world *World, root string) (*userSdkPhone, func()) {
	t.Helper()
	space := newUserStart5EntryPhoneSpace(t, world)
	phone := openUserSdkPhoneWithRoot(ctx, t, space, root, sdk.SidecarComponentEvs)
	// the phone's own client registered with this space; the person's sign-in is what the Team routes take
	space.GetApi().SetByJwt(root)
	phone.app.Team().SetApi(space.GetApi())
	return phone, func() {
		phone.close(t)
		space.Close()
	}
}

// The seats of a team whose people fit in the plan's own (DESIGN.md 20.9,
// "Seats as built"): a live subscription pays for the included ones whoever
// holds them, and every member at work or not holds one. Without a subscription
// nothing is paid. A person past them waits for a seat bought up front.
type userDecSeats struct {
	paid int64
	used int64
}

// The seats of a Team by its subscription and its people.
func userDecSeatsAsBilled(subscribed bool, people int64) *userDecSeats {
	seats := &userDecSeats{used: people}
	if subscribed {
		seats.paid = userPay6IncludedSeats
	}
	return seats
}

// What the fixture's processor bills for a period of those seats, in cents: the base, and each seat bought past it.
func userDecSeatInvoice(seats *userDecSeats) int64 {
	return userPay6MonthlyCents * (1 + max(0, seats.paid-userPay6IncludedSeats))
}

// What the app's Team screen reads of its seats.
type userDecSeatScreen struct {
	userDecTeamAnswer
	Seats *struct {
		Paid         int64 `json:"paid"`
		Used         int64 `json:"used"`
		WaitingCount int64 `json:"waiting_count"`
		Waiting      []struct {
			MemberId string `json:"member_id"`
			Email    string `json:"email"`
			Mine     bool   `json:"mine"`
		} `json:"waiting"`
	} `json:"seats"`
	SeatUsd    float64 `json:"seat_usd"`
	Sold       bool    `json:"sold"`
	MayApprove bool    `json:"may_approve"`
	// a quote's, and an approval's
	OrderId     string `json:"order_id"`
	AmountCents int64  `json:"amount_cents"`
	LetInCount  int    `json:"let_in_count"`
}

// A quote of seats, which counts them where the screen describes them.
type userDecSeatQuote struct {
	userDecTeamAnswer
	OrderId     string `json:"order_id"`
	Seats       int64  `json:"seats"`
	AmountCents int64  `json:"amount_cents"`
}

// Reads the seat screen.
func readUserDecSeatScreen(t testing.TB, what string, answer string, err error) *userDecSeatScreen {
	t.Helper()
	screen := &userDecSeatScreen{}
	if err != nil || json.Unmarshal([]byte(answer), screen) != nil {
		t.Fatalf("%s: %s, %v", what, answer, err)
	}
	return screen
}

// Sees every request the API answers, and keeps the bodies of the auth key's own route.
type userDecApiRequests struct {
	stateLock sync.Mutex
	secret    string
	carried   []string
	authKeys  []string
}

// Notes each request that carries the key's secret, and the bodies of the key's own route, then lets it through.
func (self *userDecApiRequests) hook(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
	var body []byte
	if request.Body != nil {
		var err error
		if body, err = io.ReadAll(request.Body); err != nil {
			return nil, err
		}
		request.Body.Close()
		request.Body = io.NopCloser(bytes.NewReader(body))
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if strings.Contains(request.URL.String()+string(body), self.secret) {
			self.carried = append(self.carried, request.Method+" "+request.URL.Path)
		}
		if request.Method == http.MethodPost && request.URL.Path == "/network/auth-keys" {
			self.authKeys = append(self.authKeys, string(body))
		}
	}()
	return serve()
}

// DEC-3.
func TestE2eUserDec3(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserTierSheetQualification(t, "DEC-3", userDec3Checkpoints...)
	closing := newUserTierClose(t, "DEC-3")
	var space *sdk.NetworkSpace
	storeClock := &directFixtureClock{}
	childOutput, ranChild := runComputeLedgerStripeWithClock(t, nil, func(t testing.TB) *computeLedgerWorld {
		return userTierStoreWorld(&space)(t, closing)
	}, storeClock, func(ctx context.Context, world *computeLedgerStripeFixture) {
		runUserDec3(ctx, world, storeClock, closing, qualification)
	})
	if ranChild {
		reportUserTierClose(t, childOutput)
	}
	qualification.report(t, childOutput, ranChild)
}

// Sam's own network first, which can't add people, and then his Team's people, seats and auth keys.
func runUserDec3(ctx context.Context, world *computeLedgerStripeFixture, storeClock *directFixtureClock, closing *caseClose, qualification *userTierSheetQualification) {
	t := world.t
	t.Helper()
	defer model.Testing_SetTeamPrices(model.Testing_TeamPrices{
		BaseUsd: userPay6MonthlyCents / 100, SeatUsd: userPay6MonthlyCents / 100, IncludedSeats: userPay6IncludedSeats,
	})()

	// what a person's plans and their prices are read from
	world.publishTierCatalog(ctx)

	// 1. Sam's own network: the people picker has nobody to offer, says why, and no invitation leaves it.
	samNetwork, err := world.AddNetwork(ctx, "sam", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	samRoot := session.NewByJwt(samNetwork.NetworkId, samNetwork.OwnerUserId, "sam", false, false).Testing_Sign()
	sam, closeSam := openUserDecTeamPhone(ctx, t, world.World, samRoot)
	defer closeSam()
	userFindAdmitPhone(ctx, t, samNetwork.Owner(), sam.app)
	const teamOnly = "Create a team to add people"
	personal := awaitUserDecTeam(ctx, t, sam.app, "Sam's personal network", func(team *userDecTeam) bool { return team.Tier != "" })
	if personal.Team || len(personal.Members) != 0 || personal.InviteNotice != teamOnly || personal.Seats != nil {
		t.Errorf("Sam's people picker shows %+v, not himself alone and %q", personal, teamOnly)
	}
	closing.Screens().Showed("Sam's phone", "add people", personal.InviteNotice)
	closing.Screens().Says("Sam's phone", "add people", teamOnly)
	answer, err := sam.app.Team().Invite(`{"email":"kim@people.example"}`)
	if refused := userDecTeamAct(t, "Sam's invitation", answer, err); refused.Ok || refused.Code != "upgrade" || refused.Invite != "" {
		t.Errorf("a personal network's invitation answered %+v", refused)
	}
	if invites := userDecInviteCount(ctx, samNetwork.NetworkId); invites != 0 {
		t.Errorf("Sam's personal network holds %d invitations", invites)
	}

	// Ana's team, on its gift month: her desktop made it, and she and Ben, an Admin, each carry a phone.
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "ana-team", 1, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatalf("open Ana's team: %v", err)
	}
	desktop := team.Owner.Devices()[0]
	ana, closeAna := openUserDecTeamPhone(ctx, t, world.World, strings.TrimPrefix(team.Owner.Root, "Bearer "))
	defer closeAna()
	userFindAdmitPhone(ctx, t, desktop, ana.app)
	benPerson, err := world.NewPerson(ctx, "ben")
	if err != nil {
		t.Fatal(err)
	}
	benInvite, err := team.Invite(ctx, team.Owner, desktop, benPerson.Email, bridge.MemberRole_MEMBER_ROLE_ADMIN)
	if err != nil {
		t.Fatalf("invite Ben as an Admin: %v", err)
	}
	received, err := sidecar.ParseMemberInvite(benInvite.Link, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer received.Erase()
	ben, err := team.Accept(ctx, benPerson, benInvite)
	if err != nil {
		t.Fatalf("Ben accepts: %v", err)
	}
	if _, err := team.AdmitMember(ctx, desktop, ben); err != nil {
		t.Fatal(err)
	}
	if _, err := team.SetAdmins(ctx, desktop, []*WorldTeamMember{ben}); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
	benPhone, closeBen := openUserDecTeamPhone(ctx, t, world.World, strings.TrimPrefix(ben.Root, "Bearer "))
	defer closeBen()
	admitUserTeam1Phone(ctx, t, team, ben, benInvite, received, benPhone)
	admins := map[string]*sdk.Sidecar{"Ana's phone": ana.app, "Ben's phone": benPhone.app}

	// 2. Ana names a key on her phone. Ben's phone shows the name from the config it follows.
	const keyName = "Night build runners"
	requests := &userDecApiRequests{secret: keyName}
	world.T3().Api().SetApiHook(requests.hook)
	defer world.T3().Api().SetApiHook(nil)
	answer, err = ana.app.Team().CreateAuthKey(`{"name":"` + keyName + `","duration_seconds":86400,"max_uses":5}`)
	key := userDecTeamAct(t, "Ana's new auth key", answer, err)
	if !key.Ok || key.AuthKey == "" || key.AuthKeyId == "" || key.NameUnsaved != "" {
		t.Fatalf("Ana's named auth key answered ok %t, code %q, %s, name unsaved: %q", key.Ok, key.Code, key.Message, key.NameUnsaved)
	}
	for device, app := range admins {
		awaitUserDecTeam(ctx, t, app, device+"'s name of the key", func(team *userDecTeam) bool {
			// the keys the team's computers enrolled with are listed too, and no one named those
			names := team.keyNames()
			return team.InviteNotice == "" && names[key.AuthKeyId] == keyName && !slices.ContainsFunc(team.AuthKeys, func(listed *userDecTeamKey) bool {
				return listed.AuthKeyId != key.AuthKeyId && listed.Name != ""
			})
		})
		closing.Screens().Showed(device, "auth keys", keyName)
		closing.Screens().Says(device, "auth keys", keyName)
	}
	rows := userDecAuthKeyRows(ctx, team.NetworkId)
	kept := slices.IndexFunc(rows, func(row string) bool { return strings.Contains(row, key.AuthKeyId) })
	if kept < 0 || slices.ContainsFunc(rows, func(row string) bool { return strings.Contains(row, keyName) || strings.Contains(row, `"name"`) }) {
		t.Errorf("of the team's %d keys the server keeps Ana's at %d, or one that is named", len(rows), kept)
	}
	func() {
		requests.stateLock.Lock()
		defer requests.stateLock.Unlock()
		if len(requests.authKeys) != 1 || strings.Contains(requests.authKeys[0], "name") || len(requests.carried) != 0 {
			t.Errorf("the API was sent %q for one key, and its name in %v", requests.authKeys, requests.carried)
		}
	}()
	qualification.checkpoint(ctx, world.computeLedgerWorld, userDec3Checkpoints[0], world.client(desktop), nil)

	// 3. The seats of the gift month: both admins at work, nothing bought, nothing on the meter.
	now := server.NowUtc()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	requireUserDecSeats(ctx, t, admins, userDecSeatsAsBilled(false, 2))
	if _, err := model.RollupTeamServiceUsage(ctx, day, nil, 100, day.AddDate(0, 0, 1).Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if reports := model.GetStripeMeterReports(ctx, team.NetworkId, day); len(reports) != 0 || model.GetLiveTeamSubscription(ctx, team.NetworkId) != nil {
		t.Errorf("a team that bought nothing has %d meter reports", len(reports))
	}

	// The gift ends and Ana buys the base, whose three seats she and Ben do not fill.
	if err := worldEndQuotaProBalance(ctx, team.NetworkId, server.NowUtc().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	model.UpdateProNetwork(ctx, team.NetworkId)
	model.Testing_ExpireNetworkTierCache(ctx, team.NetworkId)
	requireUserHomeDowngradeTier(ctx, t, team.NetworkId, model.NetworkTierFree)
	func() {
		// the first invoice writes a team credit, which api sells only once every draw site orders it last
		defer model.Testing_SetEscrowDrawOrder(true)()
		payUserPay6TeamInvoice(ctx, world, team.NetworkId, team.Owner.Root)
	}()
	requireUserHomeDowngradeTier(ctx, t, team.NetworkId, model.NetworkTierTeam)
	subscription := model.GetLiveTeamSubscription(ctx, team.NetworkId)
	account, err := world.stripe.OpenPaygoAccount(&computetest.FakeStripePaygoArgs{
		CustomerId: subscription.CustomerId, TeamNetworkId: team.NetworkId.String(), Seats: 1,
		TeamSubscriptionId: subscription.SubscriptionId, TeamPeriodEnd: subscription.AnchorTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	// the screens and the invoice show the same paid seats, and the day's usage the ones held
	requireBilled := func(day time.Time, seats *userDecSeats) {
		t.Helper()
		requireUserDecSeats(ctx, t, admins, seats)
		requireUserPay6SeatMeter(ctx, t, team.NetworkId, day, seats.used)
		if err := account.SetSeats(seats.paid); err != nil {
			t.Fatal(err)
		}
		storeClock.Advance(max(0, account.PeriodEnd().Sub(storeClock.Now())))
		if _, err := account.Renew(); err != nil {
			t.Fatal(err)
		}
		invoices := account.Invoices()
		if invoice := invoices[len(invoices)-1]; invoice.Seats != seats.paid || invoice.Amount != userDecSeatInvoice(seats) {
			t.Errorf("the invoice bills %d seats at %d cents where the screens show %d used of %d", invoice.Seats, invoice.Amount, seats.used, seats.paid)
		}
	}
	requireBilled(day, userDecSeatsAsBilled(true, 2))

	// 1 and 3. Ben invites Cleo from his phone, who takes the last of the three seats.
	cleoPerson, err := world.NewPerson(ctx, "cleo")
	if err != nil {
		t.Fatal(err)
	}
	answer, err = benPhone.app.Team().InviteForMember(ben.MemberId.String(), `{"email":"`+cleoPerson.Email+`","role":"member"}`)
	invited := userDecTeamAct(t, "Ben's invitation", answer, err)
	if !invited.Ok || invited.Invite == "" {
		t.Fatalf("the Admin's invitation answered code %q: %s", invited.Code, invited.Message)
	}
	parsed, err := sidecar.ParseMemberInvite(invited.Invite, nil)
	if err != nil {
		t.Fatalf("Cleo opens Ben's invitation: %v", err)
	}
	defer parsed.Erase()
	cleo, err := team.Accept(ctx, cleoPerson, &WorldTeamInvite{Email: cleoPerson.Email, Role: bridge.MemberRole_MEMBER_ROLE_MEMBER, InviteId: parsed.InviteId(), invite: parsed})
	if err != nil {
		t.Fatalf("Cleo accepts Ben's invitation: %v", err)
	}
	if _, err := team.AdmitMember(ctx, desktop, cleo); err != nil {
		t.Fatal(err)
	}
	if _, err := team.AddMemberDevices(ctx, cleo, nil, 1); err != nil {
		t.Fatal(err)
	}
	dee := addUserDec3SeatBuyer(ctx, world, closing, team, ana.app, benPhone.app)
	requireBilled(day.AddDate(0, 0, 1), &userDecSeats{paid: userPay6IncludedSeats + 1, used: userPay6IncludedSeats + 1})
	qualification.checkpoint(ctx, world.computeLedgerWorld, userDec3Checkpoints[1], world.client(desktop), nil)

	// Ben ends the key Ana named, and its name leaves the config with it.
	answer, err = benPhone.app.Team().RevokeAuthKey(`{"auth_key_id":"` + key.AuthKeyId + `"}`)
	if revoked := userDecTeamAct(t, "Ben's revocation of the key", answer, err); !revoked.Ok {
		t.Errorf("ending the key answered code %q: %s", revoked.Code, revoked.Message)
	}
	for device, app := range admins {
		awaitUserDecTeam(ctx, t, app, device+" without the key", func(team *userDecTeam) bool {
			names, ok := app.Core().AuthKeyNames()
			_, listed := team.keyNames()[key.AuthKeyId]
			return !listed && ok && len(names) == 0
		})
	}

	closing.Plant(world.T3().Net().Capture(), "auth key name", keyName)
	idOf := func(app *sdk.Sidecar) sidecar.Id { return app.Core().Identity().SidecarId }
	closing.expect(
		&caseNetwork{
			network: samNetwork.T3Network, client: samNetwork.Owner().Follower().Client(),
			deviceNames: map[sidecar.Id]string{samNetwork.Owner().Sidecar().Identity().SidecarId: "desktop", idOf(sam.app): "phone"},
			draws:       map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements:  []string{"sidecar_admit by desktop"},
		},
		&caseNetwork{
			network: team.T3Network, client: desktop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{
				desktop.Sidecar().Identity().SidecarId: "Ana's desktop", idOf(ana.app): "Ana's phone", idOf(benPhone.app): "Ben's phone",
				cleo.Devices()[0].Sidecar().Identity().SidecarId: "Cleo's laptop", dee.Devices()[0].Sidecar().Identity().SidecarId: "Dee's laptop",
			},
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements: []string{
				"repo_create(directory) by Ana's desktop", "sidecar_admit by Ana's desktop",
				"member_admit by Ana's desktop", "admin_set by Ana's desktop", "sidecar_admit by Ana's desktop",
				"member_admit by Ana's desktop", "sidecar_admit by Ana's desktop",
				"member_admit by Ana's desktop", "sidecar_admit by Ana's desktop",
			},
		},
	)
	closing.finish(ctx, t)
}

// Dee is the fourth person. Her join waits, on both admins' screens and as
// Ana's own on hers, until Ana reads the price on her phone and buys the seat,
// which Ben's phone may not. It is charged once and Dee is let in.
func addUserDec3SeatBuyer(ctx context.Context, world *computeLedgerStripeFixture, closing *caseClose, team *WorldTeam, anaApp *sdk.Sidecar, benApp *sdk.Sidecar) *WorldTeamMember {
	t := world.t
	t.Helper()
	store, closeStore := openUserPay6SeatStore(ctx, t, team.NetworkId)
	defer closeStore()
	person, err := world.NewPerson(ctx, "dee")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, team.Owner.Devices()[0], person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil || !invite.SeatsFull {
		t.Fatalf("Dee's invitation does not say that every seat is taken: %v", err)
	}
	dee, err := team.Accept(ctx, person, invite)
	if err != nil || !dee.WaitingForSeat {
		t.Fatalf("Dee joined past the paid seats: %v", err)
	}
	requireUserPay6Waiting(ctx, t, world.World, team, dee)
	for device, screen := range map[string]struct {
		app  *sdk.Sidecar
		mine bool
	}{"Ana's phone": {app: anaApp, mine: true}, "Ben's phone": {app: benApp, mine: false}} {
		answer, err := screen.app.Team().Seats()
		shown := readUserDecSeatScreen(t, device+"'s seats", answer, err)
		if !shown.Ok || shown.Seats == nil || shown.Seats.Paid != userPay6IncludedSeats || shown.Seats.WaitingCount != 1 || len(shown.Seats.Waiting) != 1 ||
			shown.Seats.Waiting[0].Email != person.Email || shown.Seats.Waiting[0].Mine != screen.mine || shown.MayApprove != screen.mine ||
			!shown.Sold || shown.SeatUsd != userPay6MonthlyCents/100 {
			t.Fatalf("%s shows the seats as %s", device, answer)
		}
		closing.Screens().Showed(device, "waiting join", answer)
		closing.Screens().Says(device, "waiting join", `"waiting_count":1`)
	}
	answer, err := benApp.Team().QuoteSeats(`{"seats":1}`)
	if refused := readUserDecSeatScreen(t, "Ben's quote", answer, err); refused.Ok || refused.OrderId != "" {
		t.Fatalf("an Admin was quoted a seat: %s", answer)
	}
	answer, err = anaApp.Team().QuoteSeats(`{"seats":1}`)
	quote := &userDecSeatQuote{}
	if err != nil || json.Unmarshal([]byte(answer), quote) != nil {
		t.Fatalf("Ana's quote: %s, %v", answer, err)
	}
	if !quote.Ok || quote.OrderId == "" || quote.AmountCents <= 0 || userPay6MonthlyCents < quote.AmountCents || len(store.charged()) != 0 {
		t.Fatalf("Ana's quote of a seat: %s, with %d charges", answer, len(store.charged()))
	}
	for attempt := range 2 {
		answer, err = anaApp.Team().ApproveSeats(`{"order_id":"` + quote.OrderId + `"}`)
		if bought := readUserDecSeatScreen(t, "Ana's approval", answer, err); !bought.Ok || bought.Seats == nil ||
			bought.Seats.Paid != userPay6IncludedSeats+1 || bought.LetInCount != 1-attempt {
			t.Fatalf("Ana's approval, try %d: %s", attempt+1, answer)
		}
	}
	charges := store.charged()
	if len(charges) != 1 || charges[0].cents != quote.AmountCents {
		t.Fatalf("one seat was charged %d times", len(charges))
	}
	store.deliver(ctx, world, charges[0])
	admitUserPay6Member(ctx, t, team, dee, invite, 1)
	return dee
}

// Both admins' screens show the seats of one moment.
func requireUserDecSeats(ctx context.Context, t testing.TB, admins map[string]*sdk.Sidecar, want *userDecSeats) {
	t.Helper()
	for device, app := range admins {
		awaitUserDecTeam(ctx, t, app, device+"'s seats", func(team *userDecTeam) bool {
			return team.Seats != nil && team.Seats.Paid == want.paid && team.Seats.Used == want.used
		})
	}
}

// How many invitations the network has.
func userDecInviteCount(ctx context.Context, networkId server.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM network_invite WHERE network_id = $1`, networkId).Scan(&count))
	})
	return
}

// Every column of the network's auth keys, as the server holds them.
func userDecAuthKeyRows(ctx context.Context, networkId server.Id) (rows []string) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT to_jsonb(network_auth_key)::text FROM network_auth_key WHERE network_id = $1`, networkId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var row string
				server.Raise(result.Scan(&row))
				rows = append(rows, row)
			}
		})
	})
	return
}
