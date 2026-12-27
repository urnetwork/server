package controller

// The mails about a network's name (model/network_name_notice_model.go; sidecar DESIGN-NAMES.md S8), one template for
// all of them, in the reader's language at delivery: the network's, or that of the form a person without an account sent.
// Email only. The prompt to the network's devices goes beside each (hintNetworkName).
//
// What the team wrote stands in the language it was written in. The one link is to a case: for somebody without an
// account it carries the case's key after the #, which a browser sends to no server.

import (
	"context"
	"net/url"
	"slices"
	"strings"
	texttemplate "text/template"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/pushservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func init() {
	accountMessageTemplates[model.NetworkNameNoticeTemplateName] = func() Template {
		return &NetworkNameNoticeTemplate{}
	}
	registerAccountEmailStreams(accountEmailClassSecurity, "", model.NetworkNameNoticeTemplateName)
	model.SetNetworkNameHint(hintNetworkName)
}

const networkNameCaseUrl = "https://ur.io/names/case"

type NetworkNameNoticeTemplate struct {
	model.NetworkNameNotice
	BaseTemplate

	// read at delivery
	lang     string
	timeZone string
}

func (self *NetworkNameNoticeTemplate) Name() string {
	return model.NetworkNameNoticeTemplateName
}

func (self *NetworkNameNoticeTemplate) LoadAccountMessage(ctx context.Context) error {
	if self.NetworkId != nil {
		self.lang, self.timeZone, _ = trialMailReader(ctx, *self.NetworkId)
	} else {
		self.lang = mailTemplateLocale(self.Locale, model.Onboarding().EffectiveMailLanguageSettings())
	}
	return nil
}

func (self *NetworkNameNoticeTemplate) Language() string {
	return trialMailLocale(self.lang)
}

func (self *NetworkNameNoticeTemplate) Funcs(funcs texttemplate.FuncMap) {
	trialMailFuncs(funcs, &self.BaseTemplate, self.Language())
}

func (self *NetworkNameNoticeTemplate) text(key string, args ...string) string {
	return networkNameMailText(self.Language(), key, append([]string{
		"name", self.NetworkNameNotice.Name, "next", self.NextName, "date", self.date(self.DateMs), "host", self.host(),
		"mark", self.Mark, "office", self.MarkOffice, "number", self.MarkNumber, "text", self.Text,
	}, args...)...)
}

func (self *NetworkNameNoticeTemplate) date(ms int64) string {
	if ms == 0 {
		return ""
	}
	return trialMailDate(self.Language(), self.timeZone, time.UnixMilli(ms))
}

func (self *NetworkNameNoticeTemplate) host() string {
	return self.NetworkNameNotice.Name + "." + strings.TrimSuffix(model.DnsUserRoot(), ".")
}

func (self *NetworkNameNoticeTemplate) role() string {
	if self.Role == model.NetworkNameCaseRoleClaimant {
		return "claimant"
	}
	return "holder"
}

func (self *NetworkNameNoticeTemplate) Subject() string {
	switch self.Kind {
	case model.NetworkNameNoticeClaimed, model.NetworkNameNoticeClaimedPerson:
		return self.text("claimed.title")
	case model.NetworkNameNoticeMovedFrom, model.NetworkNameNoticeRenamed:
		return self.text("moved_from.title")
	case model.NetworkNameNoticeUpheld, model.NetworkNameNoticeRefused, model.NetworkNameNoticeReversed, model.NetworkNameNoticeKept:
		return self.text(self.Kind + ".title." + self.role())
	case model.NetworkNameNoticeReportDecided:
		return self.text("report.title")
	}
	return self.text(self.Kind + ".title")
}

func (self *NetworkNameNoticeTemplate) Headline() string {
	return self.Subject()
}

func (self *NetworkNameNoticeTemplate) TextHeadline() string {
	return strings.ToUpper(self.Headline())
}

func (self *NetworkNameNoticeTemplate) Eyebrow() string {
	return self.text("eyebrow")
}

// Why the reader gets the mail.
func (self *NetworkNameNoticeTemplate) Reader() string {
	switch {
	case self.Kind == model.NetworkNameNoticeReportDecided:
		return self.text("why.reporter")
	case self.Keyed:
		return self.text("why.claimant")
	}
	return self.text("why.network")
}

// What the mail says, each paragraph as plain text.
func (self *NetworkNameNoticeTemplate) Paragraphs() []string {
	paragraphs := []string{}
	say := func(keys ...string) {
		for _, key := range keys {
			paragraphs = append(paragraphs, self.text(key))
		}
	}
	reason := func() {
		if self.Text != "" {
			say("reason")
		}
	}
	appeal := func() {
		if self.AppealMs != 0 {
			paragraphs = append(paragraphs, self.text("appeal", "date", self.date(self.AppealMs)))
		}
	}
	switch self.Kind {
	case model.NetworkNameNoticeClaimed:
		say("claimed.what", "claimed.stays", "claimed.pick", "claimed.object", "claimed.mail")
	case model.NetworkNameNoticeClaimedPerson:
		say("claimed_person.what", "claimed_person.answer", "claimed.stays")
	case model.NetworkNameNoticeRemind:
		say("remind.what", "claimed.stays", "claimed.pick", "claimed.object")
	case model.NetworkNameNoticeMovedFrom:
		say("moved_from.what", "moved_from.free")
		if self.DateMs != 0 {
			say("moved_from.mail")
		}
		if self.CaseId != "" && self.role() == "holder" {
			say("moved_from.appeal")
		}
	case model.NetworkNameNoticeCaseNotice:
		say("case_notice."+self.Ground, "case_notice.checked", "case_notice.answer", "claimed.stays")
	case model.NetworkNameNoticeRename:
		say("rename.what")
		reason()
		say("rename.pick")
		appeal()
	case model.NetworkNameNoticeRenamed:
		say("renamed.what", "claimed.stays")
	case model.NetworkNameNoticeMovedTo:
		say("moved_to.what")
		if self.DateMs != 0 {
			say("moved_to.later")
		}
	case model.NetworkNameNoticeLapsed:
		key := "lapsed." + self.Reason
		if _, ok := networkNameMailStrings[key]; !ok {
			key = "lapsed.other"
		}
		say(key, "lapsed.again")
	case model.NetworkNameNoticeCaseOpened:
		say("case_opened.what")
		if self.Text != "" {
			say("case_opened.token")
		}
		if self.Keyed {
			say("case_opened.keep")
		}
	case model.NetworkNameNoticeActed:
		say("acted."+self.Reason, "acted.not_you")
	case model.NetworkNameNoticeAsk:
		paragraphs = append(paragraphs, self.Text)
		say("ask.until")
	case model.NetworkNameNoticeMessage:
		paragraphs = append(paragraphs, self.Text)
	case model.NetworkNameNoticeIncomplete:
		say("incomplete.what")
		appeal()
	case model.NetworkNameNoticeUpheld, model.NetworkNameNoticeRefused, model.NetworkNameNoticeReversed, model.NetworkNameNoticeKept:
		say(self.Kind + ".what." + self.role())
		reason()
		appeal()
	case model.NetworkNameNoticeReportDecided:
		if self.Reason == model.NetworkNameDecisionRename {
			say("report.rename")
		} else {
			say("report.dismissed")
		}
		say("report.deleted")
	default:
		// claim_ended, moved_address, hidden, case_person, case_again, take, appealed
		say(self.Kind + ".what")
	}
	if self.CaseId != "" {
		say("people")
	}
	return paragraphs
}

// The case's page, "" for a mail that leads to none.
func (self *NetworkNameNoticeTemplate) CaseUrl() string {
	if self.CaseId == "" || slices.Contains([]string{
		model.NetworkNameNoticeReportDecided, model.NetworkNameNoticeClaimEnded, model.NetworkNameNoticeRenamed, model.NetworkNameNoticeMovedTo,
	}, self.Kind) {
		return ""
	}
	values := url.Values{"case": []string{self.CaseId}}
	if self.Keyed {
		caseId, err := server.ParseId(self.CaseId)
		if err != nil {
			return ""
		}
		values.Set("key", model.NetworkNameCaseKey(caseId))
		if self.Kind == model.NetworkNameNoticeTake {
			values.Set("take", model.NetworkNameTakeKey(caseId, self.DateMs))
		}
	}
	return networkNameCaseUrl + "#" + values.Encode()
}

func (self *NetworkNameNoticeTemplate) CaseButton() string {
	return self.text("button.case")
}

// Wakes the network's devices to read its name again: the forced core hint that a member's own summons writes
// (sidecar_wake_controller.go). A hint is lossy, and the mail and the app's own reads don't wait for it.
func hintNetworkName(networkId server.Id) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	server.HandleError(func() {
		clientIds := computeNoticeNetworkClientIds(ctx, networkId, nil)
		if len(clientIds) == 0 {
			return
		}
		connectClientIds := make([]connect.Id, len(clientIds))
		for index, clientId := range clientIds {
			connectClientIds[index] = connect.Id(clientId)
		}
		writer, err := networkNameHintWriter()
		if err == nil {
			err = writer.Hint(ctx, connectClientIds, &sidecar.ClientHint{
				Topic: sidecar.PushTopicCore, Version: uint64(server.NowUtc().UnixMicro()), Forced: true,
			})
		}
		if err != nil {
			glog.Infof("[nname]a network's devices were not prompted: %s\n", err)
		}
	})
}

func networkNameHintWriter() (*pushservice.HintWriter, error) {
	return pushservice.NewHintWriter(model.NewSidecarPushRedis(nil), pushservice.DefaultHintWriterSettings(), nil, nil)
}
