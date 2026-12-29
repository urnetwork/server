//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NOTICE-10 (QD-1725, QD-1762): what a person accepts about support is the whole text the policy's signers published, at
// its version. The first version names the company that sorts the messages. The second replaces it whole, with the company
// named in the same policy's list and in its line alone, and stops the next message until accepted.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// the company the first version names
	notice10Company = "Anthropic"

	notice10First  = "The tide table opens on last week's page."
	notice10Second = "It does the same after a restart."
	notice10Third  = "The tide table opens on today's page now, one hour off."

	notice10Phone = "Cleo's phone"
	notice10Line  = "the line above the composer"
)

// The three things the second version says of who reads: a person runs and reviews support, gets a copy of every message,
// and has an AI agent's help.
var notice10Readers = []string{"a person runs and reviews support every day", "is copied on every message", "an AI agent helping sort and answer"}

// A first version from the time when a company read for support, which it names as the signed list does, and the second in
// QD-1762's words, both over the one company. The text authored today names none, since support runs on URnetwork's own
// models (owner decision 1420), so the first is written here. It opens with the sentence agents' readers are approved
// with, the one summary a recorded route takes.
func readNotice10Routes(t *testing.T) (first *userFlSupportRoute, second *userFlSupportRoute) {
	t.Helper()
	disclosures := readSafetyDisclosures(t)
	i := slices.IndexFunc(disclosures, func(disclosure *sidecar.ComputePolicyDisclosure) bool {
		return disclosure.Id == sidecar.SupportDisclosureId
	})
	if i < 0 {
		t.Fatal("no support notice is authored")
	}
	words := disclosures[i].English()
	if strings.Contains(strings.Join(append([]string{words.Summary}, words.Exposed...), "\n"), notice10Company) {
		t.Fatalf("the authored support notice names %s, which reads nothing for support: %+v", notice10Company, words)
	}
	first = &userFlSupportRoute{
		version: 1, company: notice10Company, summary: userFlTriageReads,
		exposed: []string{
			"Not end-to-end encrypted: URnetwork, and " + notice10Company + " for it, read everything you and your agents send to support, and nothing else of yours.",
			"What you send to support, and each reply, stays readable there.",
		},
		private: words.Private,
	}
	_, second = userDec7Notices()
	second.company = notice10Company
	return first, second
}

// The version of the signed policy the phone's notices come from.
func readNotice10PolicyVersion(t testing.TB, cleo *userFlSupporter) uint64 {
	t.Helper()
	raw, err := cleo.phone.app.Disclosures()
	if err != nil {
		t.Fatal(err)
	}
	list := &sidecar.ComputeDisclosureList{}
	if err := json.Unmarshal([]byte(raw), list); err != nil {
		t.Fatal(err)
	}
	if list.Unavailable != "" {
		t.Fatalf("the phone shows no policy: %s", list.Unavailable)
	}
	return list.PolicyVersion
}

// The policy the notice came from also lists who else reads: the one company, by its name.
func requireNotice10Company(t testing.TB, cleo *userFlSupporter) {
	t.Helper()
	if shown := readNotice10PolicyVersion(t, cleo); shown != cleo.policy.version {
		t.Errorf("the phone's notice is from policy %d, not from the installed %d", shown, cleo.policy.version)
	}
	line, err := cleo.policy.store.SupportLine()
	if err != nil || len(line.Subprocessors) != 1 || line.Subprocessors[0].Name != notice10Company {
		t.Errorf("the signed list beside the notice does not name %s alone: %+v, %v", notice10Company, line, err)
	}
}

// A person who saw version 1 before the support wording changed.
func TestE2eUserNotice10(t *testing.T) {
	qualification := qualifyUserReview(t, "NOTICE-10", 2)
	closing := newCaseClose(t, "NOTICE-10", nil)
	first, second := readNotice10Routes(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "cleo-tides", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		laptop, phone := network.Owner(), network.Clients[1]
		policy := newUserFlSupportPolicy(t, "user-notice-10", first)
		cleo := openUserFlSupporter(t, ctx, world, policy, laptop, phone)
		screens := closing.Screens()
		// Neither her own message nor her agent's goes, and support gets nothing.
		refuse := func(when, entry, text string) {
			t.Helper()
			if answer := cleo.userDec7Compose(ctx, t, entry, text, nil); answer.Result != nil || answer.Refusal != sidecar.SupportRefusalDisclosureRequired {
				t.Fatalf("%s her message answered %+v", when, answer)
			}
			cleo.requireRefused(t, ctx, cleo.laptop, when, sidecar.SupportRefusalDisclosureRequired)
		}
		// What the app keeps above the composer.
		requireLine := func(when string, route *userFlSupportRoute) {
			t.Helper()
			line := safetySupportView(t, cleo.phone.app).Summary
			if line != route.summary {
				t.Errorf("%s the line above the composer reads %q, want %q", when, line, route.summary)
			}
			screens.Showed(notice10Phone, notice10Line, line)
		}

		// 1. A tap before the app has shown any text, and one that cannot say which text it was for, accept nothing.
		if err := cleo.phone.app.AckDisclosure(sidecar.SupportDisclosureId); err == nil {
			t.Error("a tap was taken before the notice was shown")
		}
		if err := cleo.phone.app.AckDisclosureShown(sidecar.SupportDisclosureId, int64(first.version), int64(first.revision), ""); !errors.Is(err, sidecar.ErrDisclosureChanged) {
			t.Errorf("a tap that names no text answered %v, want ErrDisclosureChanged", err)
		}
		// The line above the composer is the summary. Reading it is not accepting the notice.
		requireLine("before she accepted anything", first)
		refuse("with the line above the composer read", "", notice10First)
		if err := cleo.laptop.check.Require(ctx, sidecar.SupportDisclosureId, "en"); err == nil {
			t.Error("reading the line on the phone accepted the notice for her laptop")
		}
		whole := cleo.requireUserDec7Notice(t, first, 0, false)
		screens.Showed(notice10Phone, "the first notice", whole)
		screens.Says(notice10Phone, "the first notice", slices.Concat([]string{notice10Company}, first.exposed, first.private)...)
		requireNotice10Company(t, cleo)

		cleo.acknowledge(t, ctx, first.summary)
		// support took her first message and its answer is lost: her phone sends it again, and support holds it once
		lost := qualification.loseOutsideAnswer(t, cleo.service.Party())
		messages := []*sidecartest.FakeSupportMessage{
			cleo.awaitUserDec7(ctx, t, cleo.userDec7Compose(ctx, t, "", notice10First, nil), notice10First, first.version),
		}
		lost()
		// A newer policy with the same notice asks nothing again and moves no word of it.
		policy.publish(t, first)
		cleo.requireUserDec7Notice(t, first, first.version, true)
		requireLine("under a newer policy with the same notice", first)
		requireNotice10Company(t, cleo)
		messages = append(messages, cleo.awaitUserDec7(ctx, t, cleo.userDec7Compose(ctx, t, userHelpEntry, notice10Second, nil), notice10Second, first.version))
		t.Log("Cleo's tap counted for the first version's whole text alone, and its wording stayed above the composer.")

		// 2. The second version is published while her phone still shows the first.
		policy.publish(t, second)
		refuse("before her phone showed the second version", userHelpEntry, notice10Third)
		if err := cleo.phone.app.AckDisclosure(sidecar.SupportDisclosureId); !errors.Is(err, sidecar.ErrDisclosureChanged) {
			t.Errorf("a tap on the first version's text answered %v, want ErrDisclosureChanged", err)
		}
		requireLine("once the phone read the new policy", second)
		refuse("with the second version's line read", userHelpEntry, notice10Third)
		replaced := cleo.requireUserDec7Notice(t, second, first.version, false)
		for _, old := range slices.Concat([]string{first.summary}, first.exposed, first.private) {
			if strings.Contains(replaced, old) {
				t.Errorf("the second notice keeps the first version's %q", old)
			}
		}
		for _, words := range notice10Readers {
			if !strings.Contains(strings.ToLower(replaced), strings.ToLower(words)) {
				t.Errorf("the second notice does not say that %s: %q", words, replaced)
			}
		}
		// the words are generic about the model's provider, which the policy's own line for a company alone names
		if !strings.Contains(second.summary, dec7ModelReads) || strings.Count(replaced, notice10Company) != 1 ||
			!strings.Contains(replaced, second.companyLine()) {
			t.Errorf("the second notice is not generic about the model's provider: %q", replaced)
		}
		requireNotice10Company(t, cleo)
		screens.Showed(notice10Phone, "the second notice", replaced)
		screens.Says(notice10Phone, "the second notice", dec7DailyReview, dec7ModelReads)

		// her yes to it is one entry of her vault, which her laptop reads though the answer to the push of it is lost
		accepted := qualification.disturb(t, world, userLostPushBy(phone.Sidecar().Identity().ClientId, cleo.vault))
		cleo.acknowledge(t, ctx, second.summary)
		accepted()
		cleo.requireUserDec7Notice(t, second, second.version, true)
		requireLine("after she accepted the second version", second)
		if view := safetySupportView(t, cleo.laptop.app); view.Version != second.version || view.Acknowledged != second.version || view.Summary != second.summary {
			t.Errorf("her laptop shows version %d accepted at %d: %q", view.Version, view.Acknowledged, view.Summary)
		}
		messages = append(messages, cleo.awaitUserDec7(ctx, t, cleo.userDec7Compose(ctx, t, userHelpEntry, notice10Third, nil), notice10Third, second.version))
		for i, version := range []uint32{first.version, first.version, second.version} {
			if held := cleo.service.Message(messages[i].ClientRef); held == nil || held.Body.Disclosure != version {
				t.Errorf("message %d is not held under version %d: %+v", i, version, held)
			}
		}
		cleo.requireDelivered(t, "at the end")
		t.Log("The second version stopped every message until its whole text was accepted. It says who reads, and its policy names the company.")

		conversation, err := cleo.phone.app.Support().Conversation("")
		if err != nil {
			t.Fatal(err)
		}
		screens.Showed(notice10Phone, "the conversation", conversation)
		screens.Says(notice10Phone, "the conversation", notice10First, notice10Second, notice10Third)
		if err := cleo.service.Party().Check(); err != nil {
			t.Error(err)
		}
		capture := world.T3().Net().Capture()
		for kind, text := range map[string]string{"first message": notice10First, "second message": notice10Second, "third message": notice10Third} {
			closing.Plant(capture, kind, text)
		}
		effects := closing.Effects()
		for _, message := range messages {
			effects.Did(dec7MessageEffect, message.ClientRef)
		}
		effects.Read(dec7MessageEffect, func(context.Context) ([]string, error) {
			refs := []string{}
			for _, message := range cleo.service.Messages() {
				refs = append(refs, message.ClientRef)
			}
			return refs, nil
		})
		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: "Cleo's laptop", phone.Sidecar().Identity().SidecarId: notice10Phone},
			draws:       map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements:  []string{"sidecar_admit by Cleo's laptop", "repo_create(vault) by Cleo's laptop"},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}
