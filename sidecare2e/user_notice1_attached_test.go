//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NOTICE-1's two tracks of attached sessions, harn-m11-21 (the SDK) and harn-m13-05 (ur.io's page). CO-145 and QD-1697 put
// both off, and the owner has since asked for the final features in every build at the first launch (DESIGN.md owner
// decisions 1588 and 1593). So this holds the opposite of what user_notice1_test.go holds of the other tracks: each build
// offers them, as version 0's BOT-6 asks. Readiness still sends nothing by itself, for the person reads the harness's
// notice first. ur.io's half is in user_notice1_attached_page_test.go.
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// The case of version 0 that asks for attached sessions on the phone.
const noticeAttachedCase = "BOT-6"

// Dana's phone offers the session open on her laptop, and takes a task to it from the app and from ur run.
func TestE2eUserNotice1AttachedSessions(t *testing.T) {
	plan := readNoticeSurfaces(t)[noticePlanPath]
	if asks := readNoticeVersionZero(t, plan)[noticeAttachedCase]; !strings.Contains(asks, "their own open session, from any device") {
		t.Errorf("version 0's %s asks for no attached session: %q", noticeAttachedCase, asks)
	}
	withUserAttachDesk(t, &userAttachDeskSettings{CaseId: "NOTICE-1", Installed: []string{userFlClaude}}, func(ctx context.Context, t testing.TB, desk *userAttachDesk) {
		phone, laptop, closing := desk.phone, desk.laptop, desk.closing
		if offers := phone.offers(t); len(offers) != 0 {
			t.Errorf("the phone offers %+v before any session is open", offers)
		}

		// a session is open, and Dana has not read what its vendor sees
		claude := laptop.open(t, ctx, userFlClaude, userFlClaudeSession, "claude")
		offer := userFlOfferOf(t, phone.awaitOffers(t, ctx, userFlClaudeSession), userFlClaudeSession)
		if offer.Disclosure == nil || offer.Disclosure.Acknowledged {
			t.Fatalf("the session is offered with the notice %+v", offer.Disclosure)
		}
		capture := closing.currentCapture()
		task := func(kind string) string {
			text := userFlFixText + " " + capture.CanaryText(kind)
			closing.Plant(capture, kind, text)
			return text
		}
		unread := string(userProgramJson(t, map[string]any{"offer": offer.Id, "task": task(userFlRefusedKind)}))
		if answer, err := phone.app.HarnessRuns().Start(unread); err == nil || !strings.Contains(err.Error(), "disclosure_required") {
			t.Errorf("the phone sent a task before Dana read the notice: %s, %v", answer, err)
		}

		// she reads it as she sends a task from the app, and sends the next from her terminal
		claude.prompt(t, "Look at the build output.")
		fromApp := task("a task from the app")
		first := phone.followInSession(t, ctx, claude, phone.start(t, phone.awaitBusy(t, ctx, claude.sessionId), fromApp), fromApp)
		fromTerminal := task("a task from the terminal")
		second := phone.runInSession(t, ctx, claude, "opus 5.5", fromTerminal, userFlAnswer{question: "Send a task to ", reply: "y"})

		listed := []string{}
		for _, card := range phone.cards(t) {
			listed = append(listed, card.Id)
		}
		slices.Sort(listed)
		if want := slices.Sorted(slices.Values([]string{first.Id, second.Id})); !slices.Equal(listed, want) {
			t.Errorf("the phone lists the runs %v, want %v", listed, want)
		}
		desk.took(first.Id)
		desk.took(second.Id)
		claude.close(t)
		claude.show(t, closing, fromApp, fromTerminal)
	})
}
