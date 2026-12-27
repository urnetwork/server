package controller

// The downgrade grace's warning (storage-grace-pass; DESIGN.md §19.4's downgrade grace, §20.7; owner decision 816):
// written by the model's grace pass (model.RunDowngradeGracePass) to securityNoticeBillingRecipientsInTx at each lead,
// email only. A grace stands only for a network that brought its storage home, so what goes is the copies that stayed
// with us, and the mail says that and no more (storage_plan_end.go's mail is of a network whose only copy we have). It
// carries the hosted count and the deletion day, never a repo name: the server knows no names of what a network stores,
// and the warning must not ask for any.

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

// The lead as the warning says it.
func (self *StorageGraceWarningTemplate) LeadText() string {
	if self.LeadDays == 1 {
		return "tomorrow"
	}
	return fmt.Sprintf("in %d days", self.LeadDays)
}

// The hosted count as the warning says it.
func (self *StorageGraceWarningTemplate) HostedSize() string {
	return model.ByteCountHumanReadable(model.ByteCount(max(self.HostedByteCount, 0)))
}

// The subject line.
func (self *StorageGraceWarningTemplate) Subject() string {
	return fmt.Sprintf("Old copies of your storage are deleted %s", self.LeadText())
}
