//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Two parts of TOOL-3 below the calendar tools, each in a world of its own: a
// sealed link in EVS whose access changes hands, and a revision Google moved,
// each written under a signed approval by local fixture code.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// An approval cannot supply provider privileges or refresh credentials. After
// replacing the sealed password, Sam can file a fresh write and undo its event.
func TestE2eUserTool3CalendarAccessAndUndo(t *testing.T) {
	qualification := qualifyUserReview(t, "TOOL-3 access and undo", 2)
	closing := newCaseClose(t, "TOOL-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		const seed = userCalendarSeed + "-access"
		t.Logf("calendar fixture seed %s", seed)
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "sam-calendar-access", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		requester, approver := network.Owner(), network.Clients[1]
		approvals := newUserCalendarApprovals(ctx, t, world, network, requester, approver)
		approvals.carded = func(text string) { closing.Screens().Showed(userToolPhone, userToolCardShown, text) }
		running := requester.Sidecar()
		links, err := running.CalendarLinkStore()
		if err != nil {
			t.Fatal(err)
		}
		runs, err := running.Runs()
		if err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, time.March, 1, 12, 0, 0, 0, time.UTC)
		clock := sidecartest.NewFakeClock(now)
		calendarSettings := sidecar.DefaultCalendarSettings()
		const account = "sam"
		const personal = "personal"
		const shared = "shared"
		providerWithPassword := func(password string) *computetest.FakeCalendarServer {
			t.Helper()
			provider, err := computetest.NewFakeCalendarServer(&computetest.FakeCalendarServerArgs{Clock: clock, Seed: seed})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(provider.Close)
			if err := provider.AddAccount(&computetest.FakeCalendarAccountArgs{
				Protocol: computetest.FakeCalendarCaldav, Name: account, Password: password,
			}); err != nil {
				t.Fatal(err)
			}
			for _, calendar := range []*computetest.FakeCalendarArgs{
				{Id: personal, Name: "Personal", TimeZone: userCalendarZone},
				{Id: shared, Name: "Shared", TimeZone: userCalendarZone, ReadOnly: true},
			} {
				if _, err := provider.AddCalendar(account, calendar); err != nil {
					t.Fatal(err)
				}
			}
			return provider
		}
		saveLink := func(label string, name string, password string, writable bool) *sidecar.CalendarLinkEntry {
			t.Helper()
			principal := "https://" + computetest.FakeCalendarCaldavHost + "/dav/" + account + "/"
			link, err := links.Save(ctx, &sidecar.CalendarLinkSaveArgs{
				Confirmed: true, Label: label, Form: sidecar.CalendarLinkFormCaldav, Url: principal + "calendars/" + label + "/",
				Username: account, Account: principal, Secret: []byte(password), Calendar: &sidecar.CalendarLinkCalendar{Name: name},
				Writable: writable, TimeZone: userCalendarZone, Default: writable,
			})
			if err != nil || link.Link.Writable != writable {
				t.Fatalf("save the confirmed %s calendar link: %v", label, err)
			}
			return link
		}
		spend := func(provider *computetest.FakeCalendarServer, link *sidecar.CalendarLinkEntry, eventAction *protocol.CalendarEventAction) *sidecar.SidecarOutcome {
			t.Helper()
			runId := sidecar.NewId()
			if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "calendar-access"}); err != nil {
				t.Fatal(err)
			}
			canonical := userCalendarWriteAction(t, requester, link, []*protocol.CalendarEventAction{eventAction})
			action, err := sidecar.NewSidecarAction(canonical, sidecar.SidecarRiskNormal, sidecar.SidecarRiskNormal, &runId, nil)
			if err != nil {
				t.Fatal(err)
			}
			action.Summary = "Change my calendar"
			client := provider.HttpClient()
			// the effect keys of the removals already sent
			sent := map[string]bool{}
			openApproved := func(ctx context.Context, actionBytes []byte) (*protocol.CalendarEventAction, *sidecar.CalendarLinkOpened, error) {
				approved, err := userCalendarApprovedEvent(ctx, canonical, actionBytes)
				if err != nil {
					return nil, nil, err
				}
				opened, err := links.Open(ctx, link.RepoId)
				if err != nil {
					return nil, nil, err
				}
				target, err := sidecar.CalendarLinkTarget(opened.Link, nil)
				if err != nil || !bytes.Equal(target, canonical.Action.GetCalendarTarget()) {
					opened.Clear()
					return nil, nil, fmt.Errorf("the approved target changed: %w", sidecar.ErrSidecarEffectNotDone)
				}
				return approved, opened, nil
			}
			action.Effect = userCalendarEffect(func(ctx context.Context, effectKey []byte) ([]byte, error) {
				approved, opened, err := openApproved(ctx, canonical.Bytes)
				if err != nil {
					return nil, err
				}
				defer opened.Clear()
				if approved.GetOperation() == userCalendarRemoveOperation {
					if sent[string(effectKey)] {
						return nil, errors.New("the removal was sent and not answered, and an absent event does not say who removed it")
					}
					sent[string(effectKey)] = true
					return userCalendarUndo(ctx, client, opened, approved)
				}
				event, err := userCalendarEventOf(approved)
				if err != nil {
					return nil, err
				}
				return userCalendarCreate(ctx, client, opened, event, now, calendarSettings)
			})
			removeLookup := running.RegisterEffectLookup(sidecar.SidecarActionCalendarWrite,
				func(ctx context.Context, actionBytes []byte, _ []byte) (*sidecar.SidecarOutcome, error) {
					approved, opened, err := openApproved(ctx, actionBytes)
					if err != nil {
						return nil, err
					}
					defer opened.Clear()
					if approved.GetOperation() == userCalendarRemoveOperation {
						// An absent event alone gives no proof of which request removed it.
						return &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeUncertain}, nil
					}
					event, err := userCalendarEventOf(approved)
					if err != nil {
						return nil, err
					}
					effectRef, err := userCalendarReadBack(ctx, client, opened, event, calendarSettings)
					if err != nil {
						return nil, err
					}
					return &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeDone, EffectRef: effectRef}, nil
				})
			defer removeLookup()
			requestCount := len(provider.Requests())
			approvals.approve(ctx, t, action, 0, func(*sidecar.StoredApprovalRequest) {
				if len(provider.Requests()) != requestCount {
					t.Fatal("a write reached CalDAV before Sam approved")
				}
			})
			// Her second call for the same act stands on the first: nothing is written once more.
			var first *sidecar.SidecarOutcome
			for range 2 {
				if err := running.Authorize(ctx, action, nil); err != nil || action.Outcome == nil {
					t.Fatalf("spend the approved calendar action: %v", err)
				}
				if first == nil {
					first = action.Outcome
				} else if action.Outcome.State != first.State || !bytes.Equal(action.Outcome.EffectRef, first.EffectRef) {
					t.Fatalf("the act came to %+v, and to %+v when asked for again", first, action.Outcome)
				}
			}
			return first
		}
		// The next point of the case, where a chaos run loses the provider's answer to a write of method it has made.
		losesWrite := func(provider *computetest.FakeCalendarServer, method string) (over func()) {
			if !qualification.falls() {
				return func() {}
			}
			stop := provider.StopAfterApplying(&computetest.FakeCalendarStopMatch{Method: method})
			lost := make(chan bool, 1)
			go func() {
				select {
				case <-stop.Reached():
					stop.Drop()
					lost <- true
				case <-ctx.Done():
					lost <- false
				}
			}()
			return func() {
				t.Helper()
				if !<-lost {
					t.Fatalf("no %s reached the calendar", method)
				}
				qualification.faults++
			}
		}
		assertRefused := func(provider *computetest.FakeCalendarServer, outcome *sidecar.SidecarOutcome, statusCode int) {
			t.Helper()
			var refusal *userCalendarWriteError
			requests := provider.Requests()
			if outcome.State != sidecar.ApprovalOutcomeNotDone || !errors.As(outcome.Err, &refusal) || refusal.statusCode != statusCode ||
				len(outcome.EffectRef) != 0 || len(requests) == 0 || requests[len(requests)-1].Status != statusCode {
				t.Fatalf("the provider's refusal %d did not settle the attempted action without a write: %+v", statusCode, outcome)
			}
			userCalendarAssertNoPassword(t, []byte(outcome.Err.Error()))
		}

		original := providerWithPassword(userCalendarPassword)
		sharedLink := saveLink(shared, "Shared", userCalendarPassword, false)
		personalLink := saveLink(personal, "Personal", userCalendarPassword, true)
		addition := &protocol.CalendarEventAction{
			Operation: userCalendarAddOperation, Uid: "calendar-access-event@studio.example", Title: "Studio booking",
			Start: "2026-03-10T09:00:00-04:00", End: "2026-03-10T10:00:00-04:00", Zone: userCalendarZone,
		}
		assertRefused(original, spend(original, sharedLink, addition), http.StatusForbidden)
		originalWrites := original.Writes()
		if len(originalWrites) != 1 || originalWrites[0].Applied || originalWrites[0].Calendar != shared || originalWrites[0].Status != http.StatusForbidden {
			t.Fatal("the read-only collection did not refuse the approved create")
		}

		// The same CalDAV authority now serves with a replacement app password.
		rotated := providerWithPassword(userCalendarNewPassword)
		assertRefused(rotated, spend(rotated, personalLink, addition), http.StatusUnauthorized)
		if len(rotated.Writes()) != 0 {
			t.Fatal("the expired app password reached the calendar's write store")
		}
		updatedLink := saveLink(personal, "Personal", userCalendarNewPassword, true)
		oldTarget, oldErr := sidecar.CalendarLinkTarget(personalLink.Link, nil)
		newTarget, newErr := sidecar.CalendarLinkTarget(updatedLink.Link, nil)
		if err := errors.Join(oldErr, newErr); err != nil || updatedLink.RepoId != personalLink.RepoId ||
			updatedLink.Version <= personalLink.Version || !bytes.Equal(newTarget, oldTarget) {
			t.Fatalf("password replacement did not preserve the link and its calendar target: %v", err)
		}
		added := func() *sidecar.SidecarOutcome {
			over := losesWrite(rotated, http.MethodPut)
			defer over()
			return spend(rotated, updatedLink, addition)
		}()
		if added.State != sidecar.ApprovalOutcomeDone || len(added.EffectRef) == 0 {
			t.Fatalf("the new password did not allow the freshly approved write: %+v", added)
		}
		revision := string(added.EffectRef)
		undo := &protocol.CalendarEventAction{
			Operation: userCalendarRemoveOperation, Uid: addition.GetUid(), Title: addition.GetTitle(),
			Start: addition.GetStart(), End: addition.GetEnd(), Zone: addition.GetZone(), Expected: revision,
		}
		// An Undo whose answer is lost did its work, and nothing proves it: it stays uncertain and is not sent again.
		unheard, undoneState := qualification.faults, sidecar.ApprovalOutcomeDone
		over := losesWrite(rotated, http.MethodDelete)
		undone := spend(rotated, updatedLink, undo)
		over()
		if qualification.faults != unheard {
			undoneState = sidecar.ApprovalOutcomeUncertain
		}
		if undone.State != undoneState {
			t.Fatalf("the approved Undo ended %+v, want %s", undone, undoneState)
		}
		writes := rotated.Writes()
		objects, err := rotated.CaldavObjects(account, personal)
		if err != nil || len(objects) != 0 || len(writes) != 2 || !writes[0].Applied || writes[0].Method != http.MethodPut ||
			writes[0].RevisionAfter != revision || !writes[1].Applied || writes[1].Method != http.MethodDelete ||
			writes[1].IfMatch != revision || writes[0].Resource != writes[1].Resource || len(rotated.Notices()) != 0 {
			t.Fatalf("Undo did not remove exactly the revision the approved add created: %v", err)
		}
		for _, device := range network.Clients {
			userCalendarAssertNoPassword(t, []byte(strings.Join(world.SidecarLogLines(device.Name), "\n")))
		}
		t.Log("CalDAV refused read-only and stale-password writes, then accepted the new password and the revision-conditional Undo")
		userCalendarClose(ctx, t, closing, world, network, addition.GetTitle(), []string{
			"repo_create(vault) by " + userToolLaptop, "repo_create(secret) by " + userToolLaptop, "repo_create(secret) by " + userToolLaptop,
		})
		closing.Effects().Did("calendar write", http.MethodPut+" 1")
		closing.Effects().Did("calendar write", http.MethodDelete+" 1")
		closing.Effects().Read("calendar write", func(context.Context) ([]string, error) { return userCalendarApplied(original, rotated), nil })
		qualification.finish(t)
		closing.finish(ctx, t)
	})
}

// An external change to a recurring Google event wins over Sam's approved edit
// at the older revision. A fixture supplies the connection's account and token.
func TestE2eUserTool3GoogleRevision(t *testing.T) {
	qualification := qualifyUserReview(t, "TOOL-3 changed meanwhile", 2)
	closing := newCaseClose(t, "TOOL-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		const seed = "tool-3-sam-google"
		t.Logf("calendar fixture seed %s", seed)
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "sam-calendar-google", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		requester := network.Owner()
		approvals := newUserCalendarApprovals(ctx, t, world, network, requester, network.Clients[1])
		approvals.carded = func(text string) { closing.Screens().Showed(userToolPhone, userToolCardShown, text) }
		connection, err := requester.Sidecar().EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
			Kind: protocol.RepoKind_REPO_KIND_SECRET, OwnerMemberId: &requester.MemberId, Confirmed: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		connectionId := connection.RepoId()
		connectionAccount := &sidecar.CalendarConnectionAccount{Issuer: "https://issuer.calendar.example", Subject: "sam-calendar-fixture"}
		links, err := requester.Sidecar().CalendarLinkStore()
		if err != nil {
			t.Fatal(err)
		}
		const account = "sam"
		const calendarId = "personal"
		link, err := links.Save(ctx, &sidecar.CalendarLinkSaveArgs{
			Confirmed: true, Label: "google-fixture", Form: sidecar.CalendarLinkFormGoogle, Connection: &connectionId,
			Calendar: &sidecar.CalendarLinkCalendar{Id: calendarId, Name: "Personal", Account: "sam@calendar.example"},
			Writable: true, TimeZone: userCalendarZone,
		})
		if err != nil {
			t.Fatal(err)
		}
		clock := sidecartest.NewFakeClock(time.Date(2026, time.March, 1, 12, 0, 0, 0, time.UTC))
		provider, err := computetest.NewFakeCalendarServer(&computetest.FakeCalendarServerArgs{Clock: clock, Seed: seed})
		if err != nil {
			t.Fatal(err)
		}
		defer provider.Close()
		if err := provider.AddAccount(&computetest.FakeCalendarAccountArgs{Protocol: computetest.FakeCalendarGoogle, Name: account}); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.AddCalendar(account, &computetest.FakeCalendarArgs{Id: calendarId, Name: "Personal", TimeZone: userCalendarZone}); err != nil {
			t.Fatal(err)
		}
		if err := provider.AddToken(account, userCalendarGoogleToken, nil); err != nil {
			t.Fatal(err)
		}
		const start = "2026-03-03T09:00:00-05:00"
		const end = "2026-03-03T10:00:00-05:00"
		const recurrence = "RRULE:FREQ=WEEKLY;COUNT=2"
		const eventId = "studio"
		fixtureEvent := func(title string) string {
			t.Helper()
			event, err := json.Marshal(map[string]any{
				"id": eventId, "summary": title,
				"start": map[string]string{"dateTime": start, "timeZone": userCalendarZone},
				"end":   map[string]string{"dateTime": end, "timeZone": userCalendarZone}, "recurrence": []string{recurrence},
			})
			if err != nil {
				t.Fatal(err)
			}
			_, etag, err := provider.PutGoogleEvent(account, calendarId, event)
			if err != nil {
				t.Fatal(err)
			}
			return etag
		}
		const originalTitle = "Weekly studio rehearsal"
		const outsideTitle = "Rehearsal renamed by the calendar owner"
		fixtureEvent(originalTitle)
		apiBase, err := url.Parse(provider.GoogleApiBase())
		if err != nil {
			t.Fatal(err)
		}
		target, err := sidecar.CalendarLinkTarget(link.Link, connectionAccount)
		if err != nil {
			t.Fatal(err)
		}
		client := provider.HttpClient()
		type googleEvent struct {
			Summary    string   `json:"summary"`
			Etag       string   `json:"etag"`
			Recurrence []string `json:"recurrence"`
		}
		request := func(ctx context.Context, method string, uid string, expected string, body io.Reader) (*googleEvent, error) {
			opened, err := links.Open(ctx, link.RepoId)
			if err != nil {
				return nil, err
			}
			defer opened.Clear()
			if opened.Link.Form != sidecar.CalendarLinkFormGoogle || opened.Link.Connection == nil || *opened.Link.Connection != connectionId || len(opened.Secret()) != 0 {
				return nil, errors.New("the EVS link did not resolve to the fixture Google connection")
			}
			currentTarget, err := sidecar.CalendarLinkTarget(opened.Link, connectionAccount)
			if err != nil || !bytes.Equal(currentTarget, target) {
				return nil, fmt.Errorf("the approved Google target changed: %w", sidecar.ErrSidecarEffectNotDone)
			}
			address, err := url.JoinPath(apiBase.String(), "calendars", opened.Link.Calendar.Id, "events", uid)
			if err != nil {
				return nil, err
			}
			call, err := http.NewRequestWithContext(ctx, method, address, body)
			if err != nil {
				return nil, err
			}
			call.Header.Set("Authorization", "Bearer "+userCalendarGoogleToken)
			if expected != "" {
				call.Header.Set("If-Match", expected)
				call.Header.Set("Content-Type", "application/json")
			}
			response, err := client.Do(call)
			if err != nil {
				return nil, err
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusOK {
				return nil, &userCalendarWriteError{statusCode: response.StatusCode}
			}
			var event googleEvent
			if err := json.NewDecoder(io.LimitReader(response.Body, 16*1024)).Decode(&event); err != nil {
				return nil, err
			}
			return &event, nil
		}
		observed, err := request(ctx, http.MethodGet, eventId, "", nil)
		if err != nil || observed.Summary != originalTitle || observed.Etag == "" || !slices.Equal(observed.Recurrence, []string{recurrence}) {
			t.Fatalf("read the original recurring event: %v", err)
		}
		canonical := userCalendarWriteActionFor(t, requester, link, apiBase.Hostname(), connectionAccount, []*protocol.CalendarEventAction{
			{
				Operation: userCalendarChangeOperation, Uid: eventId, Title: "Sam's revised rehearsal", Expected: observed.Etag,
				Start: start, End: end, Zone: userCalendarZone, Recurrence: recurrence,
				Before: &protocol.CalendarEventFields{Title: observed.Summary, Start: start, End: end, Zone: userCalendarZone, Recurrence: recurrence},
			},
		})
		action, err := sidecar.NewSidecarAction(canonical, sidecar.SidecarRiskNormal, sidecar.SidecarRiskNormal, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		action.Summary = "Rename my weekly rehearsal"
		action.Effect = userCalendarEffect(func(ctx context.Context, _ []byte) ([]byte, error) {
			approved, err := userCalendarApprovedEvent(ctx, canonical, canonical.Bytes)
			if err != nil {
				return nil, err
			}
			body, err := json.Marshal(map[string]string{"summary": approved.GetTitle()})
			if err != nil {
				return nil, err
			}
			event, err := request(ctx, http.MethodPatch, approved.GetUid(), approved.GetExpected(), bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			return []byte(event.Etag), nil
		})
		removeLookup := requester.Sidecar().RegisterEffectLookup(sidecar.SidecarActionCalendarWrite,
			func(ctx context.Context, actionBytes []byte, _ []byte) (*sidecar.SidecarOutcome, error) {
				approved, err := userCalendarApprovedEvent(ctx, canonical, actionBytes)
				if err != nil {
					return nil, err
				}
				event, err := request(ctx, http.MethodGet, approved.GetUid(), "", nil)
				if err != nil {
					return nil, err
				}
				if event.Summary == approved.GetTitle() && event.Etag != approved.GetExpected() {
					return &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeDone, EffectRef: []byte(event.Etag)}, nil
				}
				return &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeUncertain}, nil
			})
		defer removeLookup()
		var changedEtag string
		// evs keeps the yes from Sam's phone, whose answer is lost, so the phone sends it again: it is one yes for one edit
		agreed := qualification.disturb(t, world, userLostPushOf(network.Clients[1].Sidecar().Identity().ClientId, sidecar.Id{}, nil))
		approvals.approve(ctx, t, action, 0, func(*sidecar.StoredApprovalRequest) {
			if len(provider.Writes()) != 0 {
				t.Fatal("the Google update reached the provider before Sam approved")
			}
			changedEtag = fixtureEvent(outsideTitle)
		})
		agreed()
		edits := 1
		if qualification.falls() {
			// Or Google's refusal is lost, and nothing says whether the edit was made. It is sent again as it was, on the event
			// it was approved for, and is refused as before.
			edits = 2
			lost := &userLostCalendarReply{next: client.Transport, method: http.MethodPatch}
			heard := client
			client = &http.Client{Transport: lost, Timeout: heard.Timeout}
			if err := requester.Sidecar().Authorize(ctx, action, nil); err != nil || action.Outcome == nil ||
				action.Outcome.State != sidecar.ApprovalOutcomeUncertain || lost.status != http.StatusPreconditionFailed {
				t.Fatalf("an edit whose answer was lost, Google's %d, came to %+v, %v", lost.status, action.Outcome, err)
			}
			client = heard
			qualification.faults++
		}
		if err := requester.Sidecar().Authorize(ctx, action, nil); err != nil || action.Outcome == nil {
			t.Fatalf("spend the approved Google calendar edit: %v", err)
		}
		var refusal *userCalendarWriteError
		writes := provider.Writes()
		if action.Outcome.State != sidecar.ApprovalOutcomeNotDone || !errors.As(action.Outcome.Err, &refusal) ||
			refusal.statusCode != http.StatusPreconditionFailed || len(writes) != edits ||
			slices.ContainsFunc(writes, func(write *computetest.FakeCalendarWrite) bool {
				return write.Applied || write.IfMatch != observed.Etag || write.RevisionBefore != changedEtag
			}) {
			t.Fatalf("the stale ETag did not settle as a refused Google update: %+v", action.Outcome)
		}
		current, err := request(ctx, http.MethodGet, eventId, "", nil)
		if err != nil || current.Summary != outsideTitle || current.Etag != changedEtag || !slices.Equal(current.Recurrence, []string{recurrence}) {
			t.Fatalf("the outside edit and recurrence did not survive: %v", err)
		}
		t.Log("Google kept the outside edit and recurring series after rejecting the approved stale ETag")
		userCalendarClose(ctx, t, closing, world, network, "Sam's revised rehearsal", []string{
			"repo_create(vault) by " + userToolLaptop, "repo_create(secret) by " + userToolLaptop, "repo_create(secret) by " + userToolLaptop,
		})
		closing.Effects().Refused("calendar write", http.MethodPatch+" 1")
		closing.Effects().Read("calendar write", func(context.Context) ([]string, error) { return userCalendarApplied(provider), nil })
		qualification.finish(t)
		closing.finish(ctx, t)
	})
}

// The writes the providers applied, by their method and which one it was.
func userCalendarApplied(providers ...*computetest.FakeCalendarServer) []string {
	applied, counts := []string{}, map[string]int{}
	for _, provider := range providers {
		for _, write := range provider.Writes() {
			if write.Applied {
				counts[write.Method] += 1
				applied = append(applied, fmt.Sprintf("%s %d", write.Method, counts[write.Method]))
			}
		}
	}
	return applied
}

// What the shared close holds of a calendar case on two of Sam's devices with no app: the second one's card showed
// title, no service holds it or a password, and the network's log and transfer ledger say what the case did.
func userCalendarClose(ctx context.Context, t testing.TB, closing *caseClose, world *World, network *WorldNetwork, title string, statements []string) {
	t.Helper()
	capture := world.T3().Net().Capture()
	closing.Plant(capture, "an event's title", title)
	for _, password := range []string{userCalendarPassword, userCalendarNewPassword, userCalendarGoogleToken} {
		capture.Forbid("a calendar's credential", []byte(password))
	}
	closing.Screens().Says(userToolPhone, userToolCardShown, title)
	devices := network.Devices()
	closing.expect(&caseNetwork{
		network: network.T3Network, client: network.Owner().Follower().Client(), draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
		deviceNames: map[sidecar.Id]string{
			devices[0].Sidecar().Identity().SidecarId: userToolLaptop, devices[1].Sidecar().Identity().SidecarId: userToolPhone,
		},
		statements: append([]string{"sidecar_admit by " + userToolLaptop}, statements...),
	})
}
