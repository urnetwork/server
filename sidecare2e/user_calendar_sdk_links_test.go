//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The laptop seeds calendar settings in real EVS. The independently enrolled phone reads the user's public
// calendar settings view, which requires neither the provider nor the app's not-yet-built SetLink discovery.
func TestE2eUserTool3SdkCalendarLinks(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "sam-calendar-links", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		owner := network.Owner()
		userFindAdmitPhone(ctx, t, owner, phone.app)
		if got, err := phone.app.Calendar().Links(); err != nil || got != `[]` {
			t.Fatalf("the admitted phone did not read its empty calendar settings: %v", err)
		}
		reader := phone.app.Core()
		awaitPassiveVaultT3(t, ctx, "both devices' format-2 admission", func(context.Context) (bool, error) {
			return owner.Sidecar().EvsClient().Format2Admitted() && reader.EvsClient().Format2Admitted(), nil
		})
		store, err := owner.Sidecar().CalendarLinkStore()
		if err != nil {
			t.Fatal(err)
		}
		caldav, err := store.Save(ctx, &sidecar.CalendarLinkSaveArgs{
			Confirmed: true, Label: "personal", Form: sidecar.CalendarLinkFormCaldav,
			Url: "https://cal.invalid/dav/private-collection/", Account: "https://cal.invalid/dav/private-principal/",
			Username: "sam-private-account", Secret: []byte(userCalendarPassword),
			Calendar: &sidecar.CalendarLinkCalendar{Name: "Personal"}, TimeZone: userCalendarZone, Writable: true, Default: true,
		})
		if err != nil {
			t.Fatalf("save the fixture CalDAV link in EVS: %v", err)
		}
		feed, err := store.Save(ctx, &sidecar.CalendarLinkSaveArgs{
			Confirmed: true, Label: "holidays", Form: sidecar.CalendarLinkFormIcs,
			Secret:   []byte("webcal://feeds.invalid/private-feed/calendar.ics?key=private-feed-key"),
			Calendar: &sidecar.CalendarLinkCalendar{Name: "Holidays"}, TimeZone: "UTC",
		})
		if err != nil {
			t.Fatalf("save the fixture read-only feed in EVS: %v", err)
		}
		if err := reader.ConfigFollower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		for _, saved := range []*sidecar.CalendarLinkEntry{caldav, feed} {
			awaitPassiveVaultT3(t, ctx, "the calendar link's signed versionless EVS record", func(ctx context.Context) (bool, error) {
				info, err := reader.EvsClient().Repo(saved.RepoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "link.json", Fresh: true}, io.Discard)
				if errors.Is(err, sidecar.ErrGkmKeyMissing) || errors.Is(err, sidecar.ErrEvsKeyMissing) || errors.Is(err, sidecar.ErrEvsPathAbsent) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
				if info == nil || info.SignerSidecarId != owner.Sidecar().Identity().SidecarId || info.Version != saved.Version ||
					info.Versioning != sidecar.ConfigVersioningVersionless {
					return false, errors.New("the phone did not verify the laptop's signed versionless link")
				}
				return true, nil
			})
		}
		want := fmt.Sprintf(`[{"repo_id":"%s","label":"holidays","form":"ics","host":"feeds.invalid","calendar":"Holidays","writable":false,"default":false,"egress":"auto","time_zone":"UTC"},`+
			`{"repo_id":"%s","label":"personal","form":"caldav","host":"cal.invalid","calendar":"Personal","writable":true,"default":true,"egress":"auto","time_zone":"America/New_York"}]`, feed.RepoId, caldav.RepoId)
		got, err := phone.app.Calendar().Links()
		if err != nil || got != want {
			t.Fatalf("the phone did not show exactly the two signed links' display fields, only %s: %v", got, err)
		}
		userCalendarAssertNoPassword(t, []byte(got))
		t.Log("the enrolled phone listed both independently signed settings links, detected the read-only feed and default, and returned only display fields")
	})
}
