package controller

// The downgrade grace's warning (storage-grace-pass; DESIGN.md §19.4's downgrade grace, §20.7; owner decision 816):
// written by the model's grace pass (model.RunDowngradeGracePass) to securityNoticeBillingRecipientsInTx at each lead,
// email only. A grace stands only for a network whose own store has proven that it holds everything, and its files here go
// as soon as that is so. What goes at the grace's end is the rest, the log and what hangs on it, and the mail says that
// and no more (storage_plan_end.go's mail is of a network whose only copy we have). It carries the deletion day, never a
// repo name: the server knows no names of what a network stores, and the warning must not ask for any. Nor a size, which
// by then only something kept from deletion could have.

import (
	"fmt"

	"github.com/urnetwork/server/model"
)

type StorageGraceWarningTemplate struct {
	model.StorageGraceWarning
	BaseTemplate
}

func (self *StorageGraceWarningTemplate) Name() string {
	return model.StorageGraceWarningTemplateName
}

// The deletion day, in UTC.
func (self *StorageGraceWarningTemplate) DeletionDay() string {
	return self.DeletionTime.UTC().Format("January 2, 2006")
}

// The time left as the warning says it: the lead, or the days a late warning has left.
func (self *StorageGraceWarningTemplate) LeadText() string {
	days := self.LeadDays
	if 0 < self.DaysLeft {
		days = self.DaysLeft
	}
	if days == 1 {
		return "tomorrow"
	}
	return fmt.Sprintf("in %d days", days)
}

// The plan the network fell from.
func (self *StorageGraceWarningTemplate) FromPlan() string {
	if self.FromTier == string(model.NetworkTierTeam) {
		return "Team"
	}
	return "Pro"
}

// The subject line.
func (self *StorageGraceWarningTemplate) Subject() string {
	return fmt.Sprintf("The rest of your old storage is deleted %s", self.LeadText())
}
