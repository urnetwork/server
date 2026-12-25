package controller

// The recovery code notice (model/security_notice_recovery_code.go; owner decision 1377): somebody used an Owner's
// recovery code to get into a Team, and only that Owner is told. The words are the owner's. It says nothing beside them
// but the Team's name, read at delivery, and the time the new device gets in, and it has no link and no id: its reader
// may be warned of somebody else, and what they do next they do in the app they have or by calling a person they know.
// Email only, and English as every security notice is.

import (
	"strings"

	"github.com/urnetwork/server/model"
)

type SecurityRecoveryCodeUsedTemplate struct {
	model.SecurityRecoveryCodeNotice
	BaseTemplate
	securityNoticeNetwork
}

func (self *SecurityRecoveryCodeUsedTemplate) Name() string {
	return model.SecurityRecoveryCodeTemplateName
}

// The Team as the notice names it, "the Team <name>", or "your Team" when it has no name to show.
func (self *SecurityRecoveryCodeUsedTemplate) team() string {
	if self.networkName == "" {
		return "your Team"
	}
	return "the Team " + self.networkName
}

// What happened, in the subject and as the first sentence.
func (self *SecurityRecoveryCodeUsedTemplate) Subject() string {
	return "Somebody used your recovery code to get into " + self.team()
}

func (self *SecurityRecoveryCodeUsedTemplate) Headline() string {
	return "Your recovery code was used"
}

// The headline as the plain-text part sets it, in capitals.
func (self *SecurityRecoveryCodeUsedTemplate) TextHeadline() string {
	return strings.ToUpper(self.Headline())
}

// What the notice says, each paragraph as plain text, which the html part escapes. Where the code alone doesn't let the
// device in, it says so and asks for the signature: neither the date nor "you don't need to do anything" would be true,
// and starting another recovery wouldn't help without a signature either.
func (self *SecurityRecoveryCodeUsedTemplate) Paragraphs() []string {
	when := self.ActivateTime.UTC().Format("January 2, 2006, 15:04 UTC")
	if self.NeedsSignature {
		return []string{
			self.Subject() + ". The new device can get in from " + when + " on, but only if an admin or another Owner of the Team signs too.",
			"If this was you, ask one of them to sign.",
			"If it wasn't, stop it on one of your devices, or call an admin or another Owner of the Team now, so that nobody signs.",
		}
	}
	return []string{
		self.Subject() + ". The new device gets in on " + when + ".",
		"If this was you, you don't need to do anything.",
		"If it wasn't, stop it on one of your devices, or call an admin or another Owner of the Team now. " +
			"Without a device, start a recovery yourself with your code: the last one started counts.",
	}
}
