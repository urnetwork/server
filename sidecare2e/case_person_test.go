//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A person who reads, approves and declines (INTEGRATION.md 10.8 item 3; README.md, "People"). They act on a device's
// own surface alone: the approval cards the sdk gives an app, which carry the only id its Decide takes. No call here
// takes a core, a request or an id a test holds, so no helper code can approve in the person's place. The command
// line's prompt, which only a terminal answers, is Says (case_person_terminal_test.go).

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

type casePersonSettings struct {
	// How long a card, a view or an answer may take to show, and how often a view, which raises no event, is read.
	ShowTimeout  time.Duration
	ShowInterval time.Duration
}

func defaultCasePersonSettings() *casePersonSettings {
	return &casePersonSettings{ShowTimeout: time.Minute, ShowInterval: 50 * time.Millisecond}
}

// The card a person expects, and what they read on it before they answer.
type casePersonCard struct {
	// One of sdk.SidecarApprovalKind…, and for a request what its agent asks to do.
	Kind   string
	Action string
	// Each must be on the card: the safety number the other device shows, the recipient, the amount. A person who
	// reads nothing approves anything, so a card with none is refused.
	Reads []string
}

type casePerson struct {
	name     string
	settings *casePersonSettings
	log      *sidecartest.CaseLog
	// nil outside a case with a close
	screens *sidecartest.CaseScreens

	stateLock sync.Mutex
	// what a device told them beside a done, such as that nobody answered yet and their yes goes again
	told []string
}

// What the person's devices told them beside a done, in the order they did.
func (self *casePerson) heard() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.told)
}

// closing nil keeps the person's log to itself; settings nil takes the defaults.
func newCasePerson(closing *caseClose, name string, settings *casePersonSettings) *casePerson {
	if settings == nil {
		settings = defaultCasePersonSettings()
	}
	self := &casePerson{name: name, settings: settings, log: sidecartest.NewCaseLog()}
	if closing != nil {
		self.log, self.screens = closing.Log(), closing.Screens()
	}
	return self
}

// Everything an app has to show of item: its words as the core built them, then every field.
func casePersonCardText(item *sdk.SidecarApprovalItem) (string, error) {
	fields, err := json.Marshal(item)
	if err != nil {
		return "", err
	}
	return strings.Join([]string{item.Kind, item.Action, item.SafetyNumber, item.Text, item.Refused, string(fields)}, "\n"), nil
}

// The one card on app that is card, once it shows. The person finds theirs by what they read, so a card of the kind that
// says something else is another's, and they wait for their own beside it. Two that both say it they cannot tell apart.
// One that says something else, and alone to the end, is what the device shows for theirs: decide reads it, and does not
// answer it.
func (self *casePerson) awaitCard(ctx context.Context, app *sdk.Sidecar, card *casePersonCard) (*sdk.SidecarApprovalItem, error) {
	wait, cancel := context.WithTimeout(ctx, self.settings.ShowTimeout)
	defer cancel()
	poll := time.NewTicker(self.settings.ShowInterval)
	defer poll.Stop()
	for {
		matches, shown := []*sdk.SidecarApprovalItem{}, []string{}
		if approvals := app.GetApprovals(); approvals != nil {
			if pending := approvals.GetPending(); pending != nil {
				for index := range pending.Len() {
					item := pending.Get(index)
					shown = append(shown, strings.TrimSpace(item.Kind+" "+item.Action))
					if item.Kind == card.Kind && item.Action == card.Action {
						matches = append(matches, item)
					}
				}
			}
		}
		theirs := slices.DeleteFunc(slices.Clone(matches), func(item *sdk.SidecarApprovalItem) bool {
			text, err := casePersonCardText(item)
			return err != nil || !casePersonReads(text, card.Reads)
		})
		if len(theirs) == 1 {
			return theirs[0], nil
		}
		if 1 < len(theirs) {
			cards := []string{}
			for _, item := range theirs {
				text, _ := casePersonCardText(item)
				cards = append(cards, fmt.Sprintf("%v: %s", item.ApprovalId, text))
			}
			return nil, fmt.Errorf("%d cards of %s say %q, so the person cannot tell which is theirs: %q", len(theirs), card.Kind, card.Reads, cards)
		}
		select {
		case <-poll.C:
		case <-wait.Done():
			if len(matches) == 1 {
				return matches[0], nil
			}
			if 1 < len(matches) {
				return nil, fmt.Errorf("none of %d cards of %s says %q, so the person cannot tell which is theirs", len(matches), card.Kind, card.Reads)
			}
			return nil, fmt.Errorf("the device never showed a %s %s card, only %q: %w", card.Kind, card.Action, shown, wait.Err())
		}
	}
}

func casePersonReads(text string, reads []string) bool {
	return !slices.ContainsFunc(reads, func(read string) bool { return !strings.Contains(text, read) })
}

// Reads card on device's app and answers it there, then waits until the device shows it no longer.
func (self *casePerson) decide(ctx context.Context, device string, app *sdk.Sidecar, card *casePersonCard, decision string) (*sdk.SidecarApprovalItem, error) {
	item, err := func() (*sdk.SidecarApprovalItem, error) {
		if len(card.Reads) == 0 || slices.Contains(card.Reads, "") {
			return nil, &sidecartest.CaseUnscriptedError{Piece: self.name, Call: decision, Why: "the case does not say what the person reads first"}
		}
		item, err := self.awaitCard(ctx, app, card)
		if err != nil {
			return nil, err
		}
		text, err := casePersonCardText(item)
		if err != nil {
			return nil, err
		}
		if self.screens != nil {
			self.screens.Showed(device, "approval", text)
		}
		for _, read := range card.Reads {
			if !strings.Contains(text, read) {
				return nil, fmt.Errorf("the %s card does not say %q, so the person does not answer it: %s", card.Kind, read, text)
			}
		}
		if item.ApprovalId == nil || item.Decisions == nil || !item.Decisions.Contains(decision) {
			return nil, fmt.Errorf("the %s card offers no %s: %s", card.Kind, decision, text)
		}
		answers := make(chan error, 1)
		decideShownApproval(app.GetApprovals(), item, decision, s12SdkCallback(func(result *sdk.SidecarResult, err error) {
			if err == nil && result == nil {
				err = errors.New("the device answered nothing")
			}
			if err == nil && !result.Ok {
				err = fmt.Errorf("the device said %s: %s", result.Code, result.Message)
			}
			if err == nil && result.Message != "" {
				self.stateLock.Lock()
				self.told = append(self.told, result.Message)
				self.stateLock.Unlock()
			}
			answers <- err
		}))
		wait, cancel := context.WithTimeout(ctx, self.settings.ShowTimeout)
		defer cancel()
		select {
		case err := <-answers:
			if err != nil {
				return nil, err
			}
		case <-wait.Done():
			return nil, fmt.Errorf("the device never answered the person's %s: %w", decision, wait.Err())
		}
		return item, self.awaitGone(wait, app, item.ApprovalId.String())
	}()
	self.log.Add(self.name, decision+" on "+device, strings.TrimSpace(card.Kind+" "+card.Action), err)
	if err != nil {
		return nil, err
	}
	return item, nil
}

func (self *casePerson) awaitGone(ctx context.Context, app *sdk.Sidecar, approvalId string) error {
	poll := time.NewTicker(self.settings.ShowInterval)
	defer poll.Stop()
	for {
		// a list that did not read says nothing of the card
		if pending := app.GetApprovals().GetPending(); pending != nil {
			shown := false
			for index := range pending.Len() {
				id := pending.Get(index).ApprovalId
				shown = shown || id != nil && id.String() == approvalId
			}
			if !shown {
				return nil
			}
		}
		select {
		case <-poll.C:
		case <-ctx.Done():
			return fmt.Errorf("the device still shows the card it answered: %w", ctx.Err())
		}
	}
}

// The person reads card on device and approves it there.
func (self *casePerson) approve(ctx context.Context, t testing.TB, device string, app *sdk.Sidecar, card *casePersonCard) *sdk.SidecarApprovalItem {
	t.Helper()
	item, err := self.decide(ctx, device, app, card, sdk.SidecarDecisionApprove)
	if err != nil {
		t.Fatalf("%s approves on the %s: %v", self.name, device, err)
	}
	return item
}

// The person reads card on device and declines it there.
func (self *casePerson) decline(ctx context.Context, t testing.TB, device string, app *sdk.Sidecar, card *casePersonCard) *sdk.SidecarApprovalItem {
	t.Helper()
	item, err := self.decide(ctx, device, app, card, sdk.SidecarDecisionDeny)
	if err != nil {
		t.Fatalf("%s declines on the %s: %v", self.name, device, err)
	}
	return item
}

// The person looks at what device shows as what until it says every part, which view reads from the surface the app
// binds. It returns the text they saw.
func (self *casePerson) sees(ctx context.Context, t testing.TB, device string, what string, view func() (string, error), parts ...string) string {
	t.Helper()
	text, err := self.look(ctx, device, what, view, parts)
	if err != nil {
		t.Fatalf("%s looks at the %s: %v", self.name, device, err)
	}
	return text
}

func (self *casePerson) look(ctx context.Context, device string, what string, view func() (string, error), parts []string) (string, error) {
	text, err := func() (string, error) {
		if len(parts) == 0 || slices.Contains(parts, "") {
			return "", &sidecartest.CaseUnscriptedError{Piece: self.name, Call: "sees " + what, Why: "the case does not say what they look for"}
		}
		wait, cancel := context.WithTimeout(ctx, self.settings.ShowTimeout)
		defer cancel()
		poll := time.NewTicker(self.settings.ShowInterval)
		defer poll.Stop()
		for {
			text, err := view()
			if err == nil && casePersonReads(text, parts) {
				return text, nil
			}
			select {
			case <-poll.C:
			case <-wait.Done():
				return "", fmt.Errorf("its %s never said %q, but %q (%v): %w", what, parts, text, err, wait.Err())
			}
		}
	}()
	self.log.Add(self.name, "sees "+what+" on "+device, fmt.Sprintf("%q", parts), err)
	if err == nil && self.screens != nil {
		self.screens.Showed(device, what, text)
		self.screens.Says(device, what, parts...)
	}
	return text, err
}

// The person's devices as app lists them, one a line: its id, its state and whether it is this one.
func casePersonDevices(app *sdk.Sidecar) func() (string, error) {
	return func() (string, error) {
		approvals := app.GetApprovals()
		if approvals == nil {
			return "", errors.New("the app shows no approvals")
		}
		devices := approvals.GetDevices()
		if devices == nil {
			return "", errors.New("the app shows no devices")
		}
		lines := []string{}
		for index := range devices.Len() {
			device := devices.Get(index)
			lines = append(lines, casePersonDeviceLine(device.SidecarId.String(), device.State, device.This))
		}
		return strings.Join(lines, "\n"), nil
	}
}

func casePersonDeviceLine(sidecarId string, state string, this bool) string {
	line := sidecarId + " is " + state
	if this {
		line += ", this device"
	}
	return line
}

// Dana compares two joining laptops' numbers on her phone, declines the stranger's and approves her own. She answers
// no card she has not read, none whose words differ, and none she cannot tell from another.
func TestE2eCasePersonDecidesOnTheirPhone(t *testing.T) {
	closing := newCaseClose(t, "HARNESS-3", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) { settings.CaseClose = closing })
		defer world.Close()
		defer space.Close()
		network := userStoreNetwork(ctx, t, world, 1)
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, network.Owner(), phone.app)
		userStoreCatchUp(ctx, t, phone)
		devices, err := network.AddSidecars(ctx, 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		anchor, err := network.Owner().Sidecar().Anchor()
		if err != nil {
			t.Fatal(err)
		}
		numbers := []string{}
		for _, device := range devices {
			joining := device.Sidecar()
			if err := joining.TrustFirstUse(anchor.GenesisSha256); err != nil {
				t.Fatal(err)
			}
			replica, err := joining.OpenMemberReplica(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer replica.Close()
			number, err := joining.SafetyNumber()
			if err != nil {
				t.Fatal(err)
			}
			numbers = append(numbers, number)
			identity := joining.Identity()
			// the request as the joining device's own post delivers it; the answer is the person's
			if _, err := phone.app.Core().OpenAdmission(&sidecar.SidecarAdmissionRequest{
				SidecarId: identity.SidecarId, MemberId: network.MemberId(), IdentityPublicKey: identity.IdentityPublicKey,
			}); err != nil {
				t.Fatal(err)
			}
		}
		strange, own := devices[0].Sidecar(), devices[1].Sidecar()

		dana := newCasePerson(closing, "dana", nil)
		hasty := newCasePerson(nil, "dana in a hurry", &casePersonSettings{ShowTimeout: 200 * time.Millisecond, ShowInterval: 20 * time.Millisecond})
		admission := func(reads ...string) *casePersonCard {
			return &casePersonCard{Kind: sdk.SidecarApprovalKindAdmission, Reads: reads}
		}
		for _, check := range []struct {
			name string
			card *casePersonCard
			want string
		}{
			{"a card she did not read", admission(), "does not say what the person reads first"},
			{"one she cannot tell from another", admission(network.MemberId().String()), "cannot tell which is theirs"},
			{"one of several that says none of it", admission("another number"), "none of 2 cards of admission says"},
			{"a card that never shows", &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "mail_send", Reads: []string{"bob"}}, "never showed a request mail_send card"},
		} {
			if _, err := hasty.decide(ctx, "phone", phone.app, check.card, sdk.SidecarDecisionApprove); err == nil || !strings.Contains(err.Error(), check.want) {
				t.Errorf("%s: %v, want %q", check.name, err, check.want)
			}
		}
		if strange.Admitted() || own.Admitted() || phone.app.GetApprovals().GetPending().Len() != 2 {
			t.Fatal("an answer she never gave was taken")
		}

		dana.decline(ctx, t, "phone", phone.app, admission(numbers[0]))
		if _, err := hasty.decide(ctx, "phone", phone.app, admission("another number"), sdk.SidecarDecisionApprove); err == nil || !strings.Contains(err.Error(), "does not say") {
			t.Errorf("a card with other words was answered: %v", err)
		}
		dana.approve(ctx, t, "phone", phone.app, admission(numbers[1]))
		if _, err := own.ConfigFollower().WaitStanding(ctx); err != nil || !own.Admitted() {
			t.Fatalf("the laptop she approved did not join: %v", err)
		}
		if strange.Admitted() {
			t.Fatal("the laptop she declined joined")
		}
		ownId, strangeId := own.Identity().SidecarId.String(), strange.Identity().SidecarId.String()
		seen := dana.sees(ctx, t, "phone", "devices", casePersonDevices(phone.app),
			casePersonDeviceLine(ownId, sdk.SidecarDeviceLive, false), casePersonDeviceLine(phone.app.GetSidecarId().String(), sdk.SidecarDeviceLive, true))
		if strings.Contains(seen, strangeId) {
			t.Fatal("her phone lists the laptop she declined")
		}

		closing.Effects().Did("admission", ownId)
		closing.Effects().Refused("admission", strangeId)
		closing.Effects().Did("admission", phone.app.GetSidecarId().String())
		closing.Effects().Did("admission", network.Owner().Sidecar().Identity().SidecarId.String())
		closing.Effects().Read("admission", func(ctx context.Context) ([]string, error) {
			client := network.Owner().Follower().Client()
			if err := client.CatchUp(ctx); err != nil {
				return nil, err
			}
			keys := []string{}
			for _, id := range client.State().SidecarIds() {
				keys = append(keys, id.String())
			}
			return keys, nil
		})
		const none = "the piece's own test stores nothing of the person's: START-1 and STORE-1 scan and meter"
		closing.LeaveOut(sidecartest.CaseCheckPrivacy, none)
		closing.LeaveOut(sidecartest.CaseCheckMoney, none)
		closing.LeaveOut(sidecartest.CaseCheckRecord, none)
		closing.TurnOn(sidecartest.CaseCheckOnce, sidecartest.CaseCheckScreen)
		closing.turnOnWorld(t)
		closing.CheckWorld(ctx)
	})
}
