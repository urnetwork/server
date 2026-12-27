package controller

// The downgrade grace's warning (storage-grace-pass; DESIGN.md §19.4's downgrade grace, §20.7; owner decision 816):
// written by the model's grace pass (model.RunDowngradeGracePass) to securityNoticeBillingRecipientsInTx at each lead,
// email only. It carries the hosted count and the deletion day, never a repo name: the server knows no names of what
// a network stores, and the warning must not ask for any.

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

// Whether the fall was the customer's own cancellation.
func (self *StorageGraceWarningTemplate) Chosen() bool {
	return self.Kind == model.NetworkDowngradeGraceKindChosen
}

// Pro now keeps its data locally and the customer can move their existing copies with the migration wizard.
func (self *StorageGraceWarningTemplate) PlanChange() bool {
	return self.Kind == model.NetworkDowngradeGraceKindChange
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

// The hosted count as the warning says it.
func (self *StorageGraceWarningTemplate) HostedSize() string {
	return model.ByteCountHumanReadable(model.ByteCount(max(self.HostedByteCount, 0)))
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
	return fmt.Sprintf("Your hosted storage will be deleted %s", self.LeadText())
}
