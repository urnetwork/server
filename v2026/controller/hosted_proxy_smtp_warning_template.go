package controller

import (
	"github.com/urnetwork/server/v2026/model"
)

// HostedProxySmtpWarningTemplate is the warning a network's admin gets the
// first time a hosted proxy of the network sends to SMTP's port 25 (owner
// 2026-12-20: "Warn first, ban on repeat"): the attempt was blocked, the
// network is not suspended, and a repeat from the end of the fix window to
// the end of the warning suspends it. model.RecordNetworkSmtpAttempt adds it
// to the account message outbox, to the admin's sign-in email addresses, in
// the warning's transaction (model/network_ban_warning_model.go). Email only,
// in English. Nothing of the traffic is in it, and it words the warning as the
// port rule hosted proxies enforce, not as a report on the network's traffic
// (owner 2026-12-21): the block checks only the port, and only the warning's
// time is kept.
type HostedProxySmtpWarningTemplate struct {
	model.NetworkSmtpWarning
	BaseTemplate
}

func (self *HostedProxySmtpWarningTemplate) Name() string {
	return model.NetworkSmtpWarningTemplateName
}

// When the attempt was recorded, in UTC.
func (self *HostedProxySmtpWarningTemplate) WarnWhen() string {
	return securityNoticeTime(self.WarnTime)
}

// From when a repeat suspends the network, in UTC.
func (self *HostedProxySmtpWarningTemplate) RepeatBanStart() string {
	return securityNoticeTime(self.RepeatBanStartTime)
}

// When the warning ends, in UTC: a repeat from then gets a new warning.
func (self *HostedProxySmtpWarningTemplate) RepeatBanEnd() string {
	return securityNoticeTime(self.RepeatBanEndTime)
}
