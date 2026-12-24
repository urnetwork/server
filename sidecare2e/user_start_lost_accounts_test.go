//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// START-4, step 3: what the stolen phone could sign in with elsewhere. Dana's app lists the services she connected and
// the calendar whose app password the phone held. She signs in to each service again, which ends the old grant at its
// provider, and gives the calendar a new password. The providers are the fixture's, beyond the exits.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// With chaos evs takes one of the two replaced connections and its answer is lost.
func TestE2eUserStart4ReplacesWhatThePhoneHeld(t *testing.T) {
	run := newUserVariantRun(t, "START-4", userVariantHosted)
	closing := newCaseClose(t, "START-4", nil)
	closing.leaveOut("the case buys and sends nothing", sidecartest.CaseCheckMoney)
	closing.leaveOut("the connections and the calendar's link are Dana's own sealed records, which the case reads on both devices she kept, and TestE2eUserStart4 checks the log around a removal", sidecartest.CaseCheckRecord)
	settings := userTool3Settings("dana-start4")
	settings.ConfigureWorld = closing.join
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		world.public.expectWindowEnds(closing, 8)
		services := openUserTool4(ctx, t, world)
		calendar := keepUserTool3(ctx, t, world, services)
		desk, app := world.desk, world.phone.app
		stolen := openUserToolTablet(ctx, t, world)
		defer stolen.close(t)
		userFindAdmitPhone(ctx, t, desk.device, stolen.app)
		services.install(ctx, stolen.app.Core())

		// Dana connects two services and links a calendar by its app password, and the phone holds all three
		browser := services.browser(&computetest.FakeOauthConsent{User: "dana"})
		issuers := map[string]*computetest.FakeOauthIssuer{"google": services.google, "microsoft": services.microsoft}
		views := map[string]*sidecar.ConnectionView{}
		for label, issuer := range issuers {
			signedIn := services.connectInApp(ctx, app, browser, fmt.Sprintf(`{"service":%q,"features":["notes"]}`, label), "connect:"+label)
			if signedIn.Refusal != nil || signedIn.Connection == nil {
				t.Fatalf("connecting %s in the app ended as %+v", label, signedIn)
			}
			if ended, standing := userStart4Grants(issuer); ended != 0 || standing != 1 {
				t.Fatalf("%s has %d of Dana's grants ended and %d standing before the theft", label, ended, standing)
			}
			views[label] = services.awaitConnection(ctx, stolen.app.Core(), label, nil)
		}
		calendar.saveOnPhone(userTool3Label, userCalendarPassword, "Personal")
		calendar.awaitLink(ctx, stolen.app.Core(), userTool3Label)
		calendar.awaitLink(ctx, desk.core, userTool3Label)

		// she removes it, and her app lists what to replace
		lost := stolen.app.Core().Identity().SidecarId
		heard := make(chan string, 16)
		subscription := app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
			if event.Kind == string(sidecar.SidecarEventConnectionReplace) && event.RepoId != nil {
				select {
				case heard <- event.RepoId.String():
				default:
				}
			}
		}))
		defer subscription.Close()
		userLifeRevokePhone(ctx, t, app, lost)
		removed := time.Now()
		for offered := map[string]bool{}; !offered[views["google"].RepoId.String()] || !offered[views["microsoft"].RepoId.String()]; {
			select {
			case repoId := <-heard:
				offered[repoId] = true
			case <-ctx.Done():
				t.Fatalf("the app told Dana of %d connections to replace: %v", len(offered), ctx.Err())
			}
		}
		requireUserStart4Connections(ctx, t, closing, app, lost, views, "google", "microsoft")
		if labels := listUserStart4Links(t, closing, app, lost, removed); !slices.Equal(labels, []string{userTool3Label}) {
			t.Errorf("the app lists the calendars %q to change the password of", labels)
		}

		// each service in turn: the new sign-in ends the grant whose token the phone held. Google ends it when asked;
		// Microsoft ends no single token, so the app sends her to its page to remove the app first (DESIGN 25.3)
		left := []string{"google", "microsoft"}
		for i, label := range slices.Clone(left) {
			over := run.Disturb(t, world.World, uint64(i), 2, userLostPush(1, views[label].RepoId))
			replaced := services.signInApp(ctx, app, browser, func(connections *sdk.SidecarConnections, listener sdk.SidecarConnectListener) error {
				return connections.Replace(label, listener)
			})
			if replaced.Refusal != nil || replaced.Connection == nil || replaced.Connection.RepoId != views[label].RepoId || replaced.Connection.Account != views[label].Account {
				t.Fatalf("replacing %s in the app ended as %+v", label, replaced)
			}
			if ended, standing := userStart4Grants(issuers[label]); ended != 1 || standing != 1 {
				t.Errorf("replacing %s ended %d of Dana's grants at its provider and left %d", label, ended, standing)
			}
			if sentTo := browser.removedAt; (label == "google" && len(sentTo) != 0) || (label == "microsoft" && !slices.Equal(sentTo, []string{userStart4MicrosoftPage})) {
				t.Errorf("replacing %s sent Dana to %q first", label, sentTo)
			}
			over()
			left = left[1:]
			requireUserStart4Connections(ctx, t, closing, app, lost, views, left...)
		}

		// and the calendar: a new password at its provider, saved in the app
		if err := services.calendar.SetPassword(userTool3Account, userCalendarNewPassword); err != nil {
			t.Fatal(err)
		}
		calendar.saveOnPhone(userTool3Label, userCalendarNewPassword, "Personal")
		if labels := listUserStart4Links(t, closing, app, lost, removed); len(labels) != 0 {
			t.Errorf("the app still lists the calendars %q once their password is changed", labels)
		}

		closing.Screens().Says("phone", "connections to replace", "google", "microsoft")
		closing.Screens().Says("phone", "calendars to replace", userTool3Label)
		services.requireNoSecret()
		private := services.secrets()
		private["the calendar's password"], private["the calendar's new password"] = userCalendarPassword, userCalendarNewPassword
		world.requirePrivate(t, private)
		capture := world.T3().Net().Capture()
		for name, text := range private {
			closing.Plant(capture, name, text)
			closing.settings.Privacy.UnshownKindReasons[name] = "it signs in at a provider, and no view shows it"
		}
		closing.Plant(capture, "her account", "dana@oauth.example")
		closing.Effects().Did("grant ended at its provider", "google")
		closing.Effects().Did("grant ended at its provider", "microsoft")
		closing.Effects().Read("grant ended at its provider", func(context.Context) ([]string, error) {
			keys := []string{}
			for label, issuer := range issuers {
				ended, _ := userStart4Grants(issuer)
				keys = append(keys, slices.Repeat([]string{label}, ended)...)
			}
			return keys, nil
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Where Dana removes the app at Microsoft, which ends no single token.
const userStart4MicrosoftPage = "https://" + computetest.FakeMicrosoftLoginHost + "/consent/manage"

// Dana's grants at a provider: those that ended, whoever ended them, and those that still open something.
func userStart4Grants(issuer *computetest.FakeOauthIssuer) (ended int, standing int) {
	for _, grant := range issuer.Grants() {
		switch {
		case grant.User != "dana":
		case grant.Ended:
			ended += 1
		default:
			standing += 1
		}
	}
	return ended, standing
}

// Waits until the app's list of connections to replace holds labels, each as the stolen device's.
func requireUserStart4Connections(ctx context.Context, t testing.TB, closing *caseClose, app *sdk.Sidecar, lost sidecar.Id, views map[string]*sidecar.ConnectionView, labels ...string) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, fmt.Sprintf("the app to list %q to replace", labels), func(context.Context) (bool, error) {
		text, err := app.Connections().ToReplace()
		if err != nil {
			return false, err
		}
		offers := []*sidecar.ConnectionReplaceOffer{}
		if err := json.Unmarshal([]byte(text), &offers); err != nil {
			return false, err
		}
		listed := []string{}
		for _, offer := range offers {
			view := views[offer.Label]
			if view == nil || offer.RepoId != view.RepoId || offer.SidecarId != lost || offer.Service != view.Service || offer.Account != view.Account {
				return false, fmt.Errorf("the offer for %s names %s, %s and %s", offer.Label, offer.RepoId, offer.SidecarId, offer.Account)
			}
			if sends := slices.ContainsFunc(offer.Pages, func(page *sidecar.ServiceRevocationPage) bool { return page.Url == userStart4MicrosoftPage }); sends != (offer.Label == "microsoft") {
				return false, fmt.Errorf("the offer for %s sends Dana to %d pages", offer.Label, len(offer.Pages))
			}
			listed = append(listed, offer.Label)
		}
		slices.Sort(listed)
		if !slices.Equal(listed, labels) {
			return false, nil
		}
		if 0 < len(labels) {
			closing.Screens().Showed("phone", "connections to replace", text)
		}
		return true, nil
	})
}

// The labels of the calendars whose app password the stolen device could read, as the app lists them.
func listUserStart4Links(t testing.TB, closing *caseClose, app *sdk.Sidecar, lost sidecar.Id, removed time.Time) []string {
	t.Helper()
	shown, err := app.Calendar().LinksToReplace(fmt.Sprintf(`{"revoked_sidecar_id":%q,"revoked_at_ms":%d}`, lost, removed.UnixMilli()))
	if err != nil {
		t.Fatalf("list the calendars to replace: %v", err)
	}
	offers := []*sidecar.CalendarLinkToReplace{}
	if err := json.Unmarshal([]byte(shown), &offers); err != nil {
		t.Fatalf("the calendars to replace read %s: %v", shown, err)
	}
	labels := []string{}
	for _, offer := range offers {
		labels = append(labels, offer.Link.Label)
	}
	if 0 < len(labels) {
		closing.Screens().Showed("phone", "calendars to replace", shown)
	}
	return labels
}
