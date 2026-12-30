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
	"github.com/urnetwork/server/controller"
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
		MemberId       string `json:"member_id"`
		Email          string `json:"email"`
		WaitingForSeat bool   `json:"waiting_for_seat"`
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
	Ok      bool   `json:"ok"`
	Code    string `json:"code"`
	Message string `json:"message"`
	// the whole link, with its half after the #
	Invite      string `json:"invite"`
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
	return openUserDecPhoneIn(ctx, t, space, root)
}

// openUserDecTeamPhone for a phone that buys: its space keeps its state in a folder, as an app's does, since the app
// writes a payment down there before it sends it, and sends none that it can't.
func openUserDecBuyerPhone(ctx context.Context, t testing.TB, world *World, root string) (*userSdkPhone, func()) {
	t.Helper()
	space := newUserStart5EntryPhoneSpace(t, world)
	sdk.SignSpaceInForTest(t, space, t.TempDir(), root)
	return openUserDecPhoneIn(ctx, t, space, root)
}

// openUserDecTeamPhone in space, which closes with the phone.
func openUserDecPhoneIn(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root string) (*userSdkPhone, func()) {
	t.Helper()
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
// "Seats on GitHub's model"): a live subscription pays for the included ones whoever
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

// Waits until the app's plan page shows what the step waits for.
func awaitUserDecPlan(ctx context.Context, t testing.TB, page *sdk.SidecarTeamPlanViewController, what string,
	shows func(plan *sdk.SidecarTeamPlanSnapshot) bool,
) *sdk.SidecarTeamPlanSnapshot {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for {
		plan := page.GetSnapshot()
		if shows(plan) {
			return plan
		}
		select {
		case <-wait.Done():
			t.Fatalf("the plan page never showed %s: read %+v, seats %+v, change %+v", what, plan.Read, plan.Seats, plan.Change)
		case <-poll.C:
		}
	}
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
		BaseUsd: userPay6MonthlyCents / 100, SeatUsd: userPay6MonthlyCents / 100, IncludedSeats: userPay6IncludedSeats, SeatQuotas: []string{"data"},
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
	ana, closeAna := openUserDecBuyerPhone(ctx, t, world.World, strings.TrimPrefix(team.Owner.Root, "Bearer "))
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
	benPhone, closeBen := openUserDecTeamPhone(ctx, t, world.World, strings.TrimPrefix(ben.Root, "Bearer "))
	defer closeBen()
	// his phone is in before the role, since no device lets in an admin's first one
	admitUserTeam1Phone(ctx, t, team, ben, benInvite, received, benPhone)
	if _, err := team.SetAdmins(ctx, desktop, []*WorldTeamMember{ben}); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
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
	cleoInvite := keepUserTeam1Invite(t, cleoPerson, bridge.MemberRole_MEMBER_ROLE_MEMBER, invited.Invite)
	// his phone made the link, so it alone can check what Cleo's laptop proves, and his yes there signs her and the laptop
	cleoInvite.Admit = func(ctx context.Context, joining *sidecar.Sidecar) error {
		number, err := joining.SafetyNumber()
		if err != nil {
			return err
		}
		// as his Team page does when he opens it
		if _, err := benPhone.app.Core().ReadMemberJoins(ctx); err != nil {
			return err
		}
		approveUserTeam1InTheApp(ctx, t, closing, "Ben", benPhone.app, number, cleoInvite.Role)
		return nil
	}
	cleo, err := team.Accept(ctx, cleoPerson, cleoInvite)
	if err != nil {
		t.Fatalf("Cleo accepts Ben's invitation: %v", err)
	}
	if _, err := team.AddMemberDevices(ctx, cleo, cleoInvite, 1); err != nil {
		t.Fatal(err)
	}
	dee := addUserDec3SeatBuyer(ctx, world, closing, team, ben, ana, benPhone)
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
				"member_admit by Ana's desktop", "sidecar_admit by Ana's desktop", "admin_set by Ana's desktop",
				// Cleo, by the link that Ben's phone made, and Dee, by Ana's
				"member_admit by Ben's phone", "sidecar_admit by Ben's phone",
				"member_admit by Ana's desktop", "sidecar_admit by Ana's desktop",
			},
		},
	)
	closing.finish(ctx, t)
}

// Dee is the fourth person. Her join waits, on both admins' Team screens and on
// Ana's plan page, until Ana reads the price on her phone and buys the seat. An
// Admin has no plan page, and Ben's sign-in is quoted and sold nothing. The seat
// is charged once and Dee is let in.
func addUserDec3SeatBuyer(ctx context.Context, world *computeLedgerStripeFixture, closing *caseClose, team *WorldTeam, ben *WorldTeamMember,
	anaPhone *userSdkPhone, benPhone *userSdkPhone,
) *WorldTeamMember {
	t := world.t
	t.Helper()
	const seats = userPay6IncludedSeats + 1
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
	for device, app := range map[string]*sdk.Sidecar{"Ana's phone": anaPhone.app, "Ben's phone": benPhone.app} {
		const waits = `"waiting_for_seat":true`
		shown := ""
		awaitUserDecTeam(ctx, t, app, device+"'s waiting join", func(screen *userDecTeam) bool {
			waiting := []string{}
			for _, member := range screen.Members {
				if member.WaitingForSeat {
					waiting = append(waiting, member.Email)
				}
			}
			var err error
			shown, err = app.Team().State()
			return err == nil && strings.Contains(shown, waits) && slices.Equal(waiting, []string{person.Email}) &&
				screen.Seats != nil && screen.Seats.Paid == userPay6IncludedSeats && screen.Seats.Used == userPay6IncludedSeats
		})
		closing.Screens().Showed(device, "waiting join", shown)
		closing.Screens().Says(device, "waiting join", waits)
	}

	benPlan := benPhone.space.GetApi().OpenSidecarTeamPlanViewController()
	defer benPlan.Close()
	benPlan.Start()
	if refused := awaitUserDecPlan(ctx, t, benPlan, "Ben why he has none", func(plan *sdk.SidecarTeamPlanSnapshot) bool {
		return plan.Read.State != sdk.SidecarReadLoading
	}); refused.Read.State != sdk.SidecarReadNotAllowed || refused.Seats != nil {
		t.Fatalf("an Admin's plan page is %s, with the seats %+v", refused.Read.State, refused.Seats)
	}
	quoted, _ := callUserPay6Seats[controller.TeamSeatsQuoteResult](ctx, t, world.World, ben.Root, http.MethodPost, "/network/team-seats-quote",
		&controller.TeamSeatsQuoteArgs{Seats: seats})
	sold, _ := callUserPay6Seats[controller.TeamSeatsResult](ctx, t, world.World, ben.Root, http.MethodPost, "/network/team-seats",
		&controller.TeamSeatsArgs{Seats: seats, FromSeats: userPay6IncludedSeats, FromNextSeats: userPay6IncludedSeats, Currency: "usd"})
	if quoted != http.StatusForbidden || sold != http.StatusForbidden || len(store.charged()) != 0 {
		t.Fatalf("an Admin asked for a seat's price and for the seat with HTTP %d and %d, and %d charges", quoted, sold, len(store.charged()))
	}

	anaPlan := anaPhone.space.GetApi().OpenSidecarTeamPlanViewController()
	defer anaPlan.Close()
	anaPlan.Start()
	plan := awaitUserDecPlan(ctx, t, anaPlan, "Ana her plan", func(plan *sdk.SidecarTeamPlanSnapshot) bool {
		return plan.Read.State != sdk.SidecarReadLoading
	})
	if held := plan.Seats; plan.Read.State != sdk.SidecarReadContent || !plan.PlanOn || plan.PaymentDue || held == nil ||
		held.Paid != userPay6IncludedSeats || held.Used != userPay6IncludedSeats || held.Next != userPay6IncludedSeats || held.AddReasonId != "" ||
		held.NeededSeats != seats || held.WaitingCount != 1 || held.Waiting.Len() != 1 || held.Waiting.Get(0).Email != person.Email {
		t.Fatalf("Ana's plan page is %s, with the seats %+v", plan.Read.State, held)
	}
	anaPlan.AskSeats(plan.Seats.NeededSeats)
	quote := awaitUserDecPlan(ctx, t, anaPlan, "the price of Dee's seat", func(plan *sdk.SidecarTeamPlanSnapshot) bool {
		return plan.Change.StateId == sdk.SidecarTeamStepConfirm || plan.Change.StateId == sdk.SidecarTeamStepFailed
	}).Change
	if quote.StateId != sdk.SidecarTeamStepConfirm || quote.QuoteId == "" || quote.FromSeats != userPay6IncludedSeats || quote.Seats != seats ||
		quote.AmountNow <= 0 || userPay6MonthlyCents < quote.AmountNow || quote.Currency != "usd" || quote.TermId != sdk.SidecarTeamTermMonth ||
		quote.RenewMillis != store.subscription.AnchorTime.UnixMilli() || len(store.charged()) != 0 {
		t.Fatalf("Ana's quote of a seat is %+v, with %d charges", quote, len(store.charged()))
	}
	// she presses twice
	anaPlan.ConfirmSeats(quote.QuoteId)
	anaPlan.ConfirmSeats(quote.QuoteId)
	bought := awaitUserDecPlan(ctx, t, anaPlan, "the seat bought", func(plan *sdk.SidecarTeamPlanSnapshot) bool {
		return plan.Change.StateId == sdk.SidecarTeamStepFailed ||
			plan.Change.StateId == sdk.SidecarTeamStepDone && plan.Seats != nil && plan.Seats.Paid == seats
	})
	if held := bought.Seats; bought.Change.StateId != sdk.SidecarTeamStepDone || held.Next != seats || held.Used != seats || held.WaitingCount != 0 || held.Waiting.Len() != 0 {
		t.Fatalf("after Ana's purchase the change is %+v and the seats %+v", bought.Change, held)
	}
	charges := store.charged()
	if len(charges) != 1 || charges[0].cents != quote.AmountNow {
		t.Fatalf("one seat was charged %d times", len(charges))
	}
	// the same purchase sent again, as after an answer that was lost
	if again := changeUserPay6Seats(ctx, t, world.World, team.Owner.Root, &controller.TeamSeatsQuote{
		Seats: seats, FromSeats: userPay6IncludedSeats, FromNextSeats: userPay6IncludedSeats,
		AmountNow: quote.AmountNow, Currency: quote.Currency, ProrationTime: charges[0].at.Unix(),
	}); again.Error == nil || again.Error.Code != controller.TeamSeatsErrorCodeChanged || len(store.charged()) != 1 {
		t.Fatalf("the same purchase again answered %+v, with %d charges", again, len(store.charged()))
	}
	store.deliver(ctx, world, charges[0])
	store.requireSeatGrants(ctx, t)
	if _, waits := userPay6WaitingRow(ctx, t, server.Id(dee.MemberId)); waits {
		t.Fatal("Dee still waits after her seat was bought")
	}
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
