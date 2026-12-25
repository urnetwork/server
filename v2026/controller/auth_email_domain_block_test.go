package controller

import (
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

const emailDomainBlockTestMessage = "We can't send codes to email addresses at this domain."

func createCodeEmailDomainBlocked(model.AuthVerifyCreateCodeArgs, *session.ClientSession) (*model.AuthVerifyCreateCodeResult, error) {
	return nil, &model.EmailDomainBlockedError{Message: emailDomainBlockTestMessage}
}

func resetCreateCodeEmailDomainBlocked(model.AuthPasswordResetCreateCodeArgs, *session.ClientSession) (*model.AuthPasswordResetCreateCodeResult, error) {
	return nil, &model.EmailDomainBlockedError{Message: emailDomainBlockTestMessage}
}

// A code refused for its address's blocked domain (model/email_domain_block.go)
// is sent to no one and reported in the result with its own code and the
// model's message, for /auth/verify-send and /auth/password-reset alike; an
// older client gets a 400 with the message, not the 502 of a failed send.
func TestCodeRefusedForABlockedEmailDomainIsReportedWithItsCode(t *testing.T) {
	sender := &fakeVerifySendMessageSender{}
	verifyResult, err := authVerifySend(
		AuthVerifySendArgs{UserAuth: verifySendTestUserAuth},
		verifySendTestSession(),
		createCodeEmailDomainBlocked,
		sender,
	)
	if err != nil || verifyResult.Error == nil {
		t.Fatalf("verify send: result = %+v, err = %v", verifyResult, err)
	}
	resetResult, err := authPasswordReset(
		AuthPasswordResetArgs{UserAuth: verifySendTestUserAuth},
		verifySendTestSession(),
		resetCreateCodeEmailDomainBlocked,
		sender,
	)
	if err != nil || resetResult.Error == nil {
		t.Fatalf("password reset: result = %+v, err = %v", resetResult, err)
	}
	if sender.sendCount != 0 {
		t.Fatalf("send count = %d, want 0", sender.sendCount)
	}
	for _, sendError := range []*AuthVerifySendError{verifyResult.Error, resetResult.Error} {
		if sendError.Code != model.AuthVerifySendErrorCodeEmailDomainBlocked || sendError.Message != emailDomainBlockTestMessage {
			t.Fatalf("error = %+v, want %q with the model's message", sendError, model.AuthVerifySendErrorCodeEmailDomainBlocked)
		}
		legacyErr := legacyAuthVerifySendError(sendError)
		if legacyErr.Error() != "400 "+emailDomainBlockTestMessage {
			t.Fatalf("legacy status = %q, want the 400 refusal", legacyErr)
		}
	}
	if !strings.HasPrefix(model.EmailDomainBlockedCodeMessage(nil), "We can't send codes") {
		t.Fatalf("the English code refusal changed: %q", model.EmailDomainBlockedCodeMessage(nil))
	}
}
