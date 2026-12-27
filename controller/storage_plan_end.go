package controller

// The mail that tells when our copy of a network's files goes after its plan's end (owner decision 1504), written by the
// model's pass (model.RunNetworkPlanEndNotices) to the network's Owners and Billing admins on the day the plan ended and
// 30, 14, 7 and 1 days before the day. It names the size and the day, never a file or a repo. What it says is read when
// it is sent, which moves the day out for a mail that is late (model.LoadNetworkPlanEndNotice), and it is in the
// reader's language, as the trial mails are.

import (
	"context"
	"encoding/json"
	"errors"
	htmltemplate "html/template"
	"strconv"
	"strings"
	texttemplate "text/template"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

type StoragePlanEndTemplate struct {
	NetworkId server.Id `json:"network_id"`
	// network_plan_end's unpaid_time, which names the round, and the lead
	UnpaidTime time.Time `json:"unpaid_time"`
	LeadDays   int       `json:"lead_days"`
	// whose language it is in, the address the outbox sends to
	UserAuth string `json:"user_auth"`

	// read when it is sent, never kept
	notice   *model.NetworkPlanEndNotice
	language string
	billingMailNetwork
	BaseTemplate
}

// The message of a notice to userAuth, whose key the pass sets.
func StoragePlanEndMessage(notice *model.NetworkPlanEndNotice, userAuth string) *model.AccountMessageArgs {
	// ids, a time, a count and an address: the marshal cannot fail
	templateJson, _ := json.Marshal(&StoragePlanEndTemplate{
		NetworkId: notice.NetworkId, UnpaidTime: notice.UnpaidTime, LeadDays: notice.LeadDays, UserAuth: userAuth,
	})
	return &model.AccountMessageArgs{TemplateName: model.StoragePlanEndTemplateName, TemplateJson: string(templateJson)}
}

func (self *StoragePlanEndTemplate) Name() string {
	return model.StoragePlanEndTemplateName
}

// Reads the day and the size as the mail goes out, and the reader's language: their own network's, since a Team's
// members each have one, else the network's that the mail is about. A mail that is owed no longer is withdrawn.
func (self *StoragePlanEndTemplate) LoadAccountMessage(ctx context.Context) error {
	notice, err := model.LoadNetworkPlanEndNotice(
		ctx, self.NetworkId, self.UnpaidTime, self.LeadDays, server.NowUtc(), server.CurrentSidecarConfig().DowngradeGraceMode(), nil,
	)
	if errors.Is(err, model.ErrNetworkPlanEndNoticeNotOwed) {
		return errAccountMessageWithdrawn
	}
	if err != nil {
		return err
	}
	self.notice = notice
	readerId := self.NetworkId
	if ownId := model.GetNetworkIdOfSignInAddress(ctx, self.UserAuth); ownId != nil {
		readerId = *ownId
	}
	self.language, _, _ = trialMailReader(ctx, readerId)
	return nil
}

func (self *StoragePlanEndTemplate) Language() string {
	return trialMailLocale(self.language)
}

func (self *StoragePlanEndTemplate) Funcs(funcs texttemplate.FuncMap) {
	trialMailFuncs(funcs, &self.BaseTemplate, self.Language())
	funcs["P"] = self.text
}

// The key's text in the reader's language, English where it has none.
func (self *StoragePlanEndTemplate) text(key string, args ...string) string {
	return mailText(storagePlanEndStrings, self.Language(), key, args...)
}

func (self *StoragePlanEndTemplate) Title() string {
	// the first mail alone tells that the plan ended
	if model.NetworkPlanEndFirstLead(self.notice.LeadDays, self.notice.Chosen) {
		return self.text("title_ended", "date", self.Date())
	}
	return self.text("title", "date", self.Date())
}

// The day, in UTC as our servers go by it.
func (self *StoragePlanEndTemplate) Date() string {
	return trialMailDate(self.Language(), "UTC", self.notice.DeleteTime)
}

func (self *StoragePlanEndTemplate) EndedLine() string {
	endDate := trialMailDate(self.Language(), "UTC", self.notice.EndTime)
	if self.Team() && self.teamName != "" {
		return self.text("ended_team", "team", self.teamName, "end_date", endDate)
	}
	return self.text("ended", "end_date", endDate)
}

func (self *StoragePlanEndTemplate) DayLine() string {
	return self.text("day", "size", storageMailSize(self.notice.ByteCount), "date", self.Date())
}

func (self *StoragePlanEndTemplate) PlansUrl() string {
	return StripeUpdatePaymentMethodUrl
}

func (self *StoragePlanEndTemplate) QuestionsHtml() htmltemplate.HTML {
	return trialMailQuestionsHtml(self.Language())
}

// An amount of storage as a mail says it: "3.2 GiB", "512 MiB", "1 MiB" for less.
func storageMailSize(byteCount int64) string {
	count, unit := float64(max(byteCount, 0))/float64(model.Mib), " MiB"
	if 1024 <= count {
		count, unit = count/1024, " GiB"
	}
	if 1024 <= count {
		count, unit = count/1024, " TiB"
	}
	if count < 1 {
		return "1 MiB"
	}
	return strings.TrimSuffix(strconv.FormatFloat(count, 'f', 1, 64), ".0") + unit
}
