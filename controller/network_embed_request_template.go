package controller

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/urnetwork/server/model"
)

// EmbedRequestTemplate is support's notification of a network's request for
// an Embed starter pack: model.RequestNetworkEmbed adds it to the account
// message outbox, to support@ur.io, in the request's transaction, and the
// support loop files it for the owner (EMBED1.md §7). Email only.
type EmbedRequestTemplate struct {
	model.EmbedRequestNotice
	BaseTemplate
}

func (self *EmbedRequestTemplate) Name() string {
	return model.EmbedRequestTemplateName
}

// A requester's text on one line: every control character a space, so a
// subject stays one header line.
func embedRequestLine(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
}

// The network's name on one line, for the subject.
func (self *EmbedRequestTemplate) NetworkNameLine() string {
	return embedRequestLine(self.NetworkName)
}

// The requester's login on one line, or what stands for none.
func (self *EmbedRequestTemplate) AccountLine() string {
	if self.AccountUserAuth == "" {
		return "no email login"
	}
	return embedRequestLine(self.AccountUserAuth)
}

// The requester's country, "Germany (DE)", or what stands for none.
func (self *EmbedRequestTemplate) Country() string {
	return model.EmbedRequestCountryText(self.CountryCode)
}

// The contact email on one line, or what stands for none.
func (self *EmbedRequestTemplate) ContactLine() string {
	if self.ContactEmail == "" {
		return "not given"
	}
	return embedRequestLine(self.ContactEmail)
}

// The expected monthly data in decimal units, with the exact count.
func (self *EmbedRequestTemplate) ExpectedMonthlyData() string {
	return fmt.Sprintf("%s (%d bytes)", model.FormatDecimalByteCount(self.ExpectedMonthlyBytes), self.ExpectedMonthlyBytes)
}

// When the network first asked, in UTC.
func (self *EmbedRequestTemplate) RequestDate() string {
	if self.RequestTime.IsZero() {
		return ""
	}
	return self.RequestTime.UTC().Format("2006-01-02 15:04 UTC")
}
