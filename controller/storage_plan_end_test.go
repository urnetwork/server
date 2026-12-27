package controller

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The mail about a network's files after its plan's end (storage_plan_end.go), as it renders. Pure.

func storagePlanEndSample(leadDays int, language string, teamName string) *StoragePlanEndTemplate {
	template := &StoragePlanEndTemplate{
		LeadDays: leadDays,
		language: language,
		notice: &model.NetworkPlanEndNotice{
			LeadDays:   leadDays,
			EndTime:    time.Date(2026, 10, 5, 17, 0, 0, 0, time.UTC),
			DeleteTime: time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC),
			ByteCount:  int64(3*model.Gib + 200*model.Mib),
		},
	}
	if teamName != "" {
		template.nameBillingMailNetwork(teamName, true)
	}
	return template
}

// Each mail names the size, the exact day in UTC and the three ways out, and a first one that the plan ended.
func TestStoragePlanEndMailNamesTheDayAndTheWays(t *testing.T) {
	for _, leadDays := range []int{90, 30, 14, 7, 1} {
		subject, html, text, err := RenderEmailTemplate(storagePlanEndSample(leadDays, "en", ""))
		if err != nil {
			t.Fatal(err)
		}
		if first := strings.Contains(subject, "Your plan ended"); first != (leadDays == 90) || !strings.Contains(subject, "Jan 4, 2027") {
			t.Errorf("%d days before: subject %q", leadDays, subject)
		}
		for _, body := range []string{html, text} {
			for _, phrase := range []string{
				"3.2 GiB", "Jan 4, 2027 at 00:00 UTC", "Oct 5, 2026",
				"Pay again", "Bring your storage home", "Take everything out", "Account, then Storage",
				"Your account, your devices and your settings stay",
				// everything that goes, by its kinds (model.PlanEndContentKind)
				"your files and mail", "sessions and notes", "saved passwords and keys",
			} {
				if !strings.Contains(body, phrase) {
					t.Errorf("%d days before: no %q", leadDays, phrase)
				}
			}
		}
	}
	_, _, text, err := RenderEmailTemplate(storagePlanEndSample(1, "en", "acme"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "The plan of your Team acme ended on") {
		t.Error("a Team's mail doesn't name the Team")
	}
}

// Every locale renders, and a translation has the English text's placeholders.
func TestStoragePlanEndStrings(t *testing.T) {
	placeholder := regexp.MustCompile(`\{[a-z_]+\}`)
	for key, translations := range storagePlanEndStrings {
		english := sortedStrings(placeholder.FindAllString(translations["en"], -1))
		if translations["en"] == "" {
			t.Errorf("%s has no English", key)
		}
		for locale, text := range translations {
			if !slices.Contains(trialMailLocales, locale) {
				t.Errorf("%s has an unknown locale %s", key, locale)
			}
			if got := sortedStrings(placeholder.FindAllString(text, -1)); !slices.Equal(got, english) {
				t.Errorf("%s/%s: placeholders %v, English has %v", key, locale, got, english)
			}
		}
	}
	for _, locale := range trialMailLocales {
		subject, html, text, err := RenderEmailTemplate(storagePlanEndSample(14, locale, "acme"))
		if err != nil {
			t.Fatalf("%s: %v", locale, err)
		}
		if placeholder.MatchString(subject) || placeholder.MatchString(text) || strings.Contains(html, "{date}") {
			t.Errorf("%s: a placeholder was left", locale)
		}
	}
}

// What the outbox keeps of a mail is what the mail reads itself by, and never the day or the size.
func TestStoragePlanEndMessageKeepsNoDay(t *testing.T) {
	notice := storagePlanEndSample(30, "en", "").notice
	notice.NetworkId, notice.UnpaidTime = server.NewId(), time.Date(2026, 10, 6, 1, 2, 3, 456000, time.UTC)
	message := StoragePlanEndMessage(notice, "jo@example.com")
	template, err := decodeAccountMessageTemplate(message.TemplateName, message.TemplateJson)
	if err != nil {
		t.Fatal(err)
	}
	kept := template.(*StoragePlanEndTemplate)
	connect.AssertEqual(t, kept.NetworkId, notice.NetworkId)
	connect.AssertEqual(t, kept.UnpaidTime.Equal(notice.UnpaidTime), true)
	connect.AssertEqual(t, kept.LeadDays, 30)
	connect.AssertEqual(t, kept.UserAuth, "jo@example.com")
	fields := map[string]any{}
	if err := json.Unmarshal([]byte(message.TemplateJson), &fields); err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, len(fields), 4)
}

func TestStorageMailSize(t *testing.T) {
	for byteCount, want := range map[int64]string{
		0: "1 MiB", 1: "1 MiB", int64(model.Mib): "1 MiB", int64(300 * model.Mib): "300 MiB",
		int64(3 * model.Gib): "3 GiB", int64(3*model.Gib + 512*model.Mib): "3.5 GiB", int64(2 * model.Tib): "2 TiB",
	} {
		if got := storageMailSize(byteCount); got != want {
			t.Errorf("%d reads %q, want %q", byteCount, got, want)
		}
	}
}
