package controller

import (
	"time"

	"github.com/urnetwork/server/model"
)

// The mails of a Team's plan (DESIGN.md 20.9; owner decisions 922, 930, 934), which
// model/team_notice_model.go writes with the change that owes them. Email only.

const teamNoticeDayLayout = "January 2, 2006"

// To the Owners and Billing admins: somebody joined while every paid seat was taken.
type TeamSeatWaitTemplate struct {
	model.TeamSeatWait
	BaseTemplate
}

func (self *TeamSeatWaitTemplate) Name() string {
	return model.TeamSeatWaitTemplateName
}

// To the person who waited: a seat is there.
type TeamSeatReadyTemplate struct {
	model.TeamSeatReady
	BaseTemplate
}

func (self *TeamSeatReadyTemplate) Name() string {
	return model.TeamSeatReadyTemplateName
}

// To the Owners and Billing admins: the store could not renew the plan.
type TeamStoreRenewalTemplate struct {
	model.TeamStoreRenewal
	BaseTemplate
}

func (self *TeamStoreRenewalTemplate) Name() string {
	return model.TeamStoreRenewalTemplateName
}

func (self *TeamStoreRenewalTemplate) Store() string {
	if self.Market == model.SubscriptionMarketGoogle {
		return "Google Play"
	}
	return "the App Store"
}

func (self *TeamStoreRenewalTemplate) EndDay() string {
	return self.EndTime.In(time.UTC).Format(teamNoticeDayLayout)
}

// To the Owners and Billing admins: the plan has ended.
type TeamPlanEndedTemplate struct {
	model.TeamPlanEnded
	BaseTemplate
}

func (self *TeamPlanEndedTemplate) Name() string {
	return model.TeamPlanEndedTemplateName
}

func (self *TeamPlanEndedTemplate) EndDay() string {
	return self.EndTime.In(time.UTC).Format(teamNoticeDayLayout)
}

// The day until which what the Team stored stays readable; "" when it stored nothing on our
// servers.
func (self *TeamPlanEndedTemplate) StorageEndDay() string {
	if self.StorageEndTime == nil {
		return ""
	}
	return self.StorageEndTime.In(time.UTC).Format(teamNoticeDayLayout)
}
