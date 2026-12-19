// Parse and compare DMARC policies while preserving the order of retained tags.
package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/server"
)

// A customer's TXT record stays in tag order, including extensions and the
// customer's reporting addresses. Ambiguous input cannot authorize a change.
type mailDmarcPolicy struct {
	order []string
	tags  map[string]string
}

var errMailDmarcPolicy = errors.New("invalid or ambiguous DMARC policy")

// Keep the first position of each tag when replacing its value.
func (self *mailDmarcPolicy) set(tag, value string) {
	if _, ok := self.tags[tag]; !ok {
		self.order = append(self.order, tag)
	}
	self.tags[tag] = value
}

// Emit nonempty tags in their original order.
func (self *mailDmarcPolicy) String() string {
	parts := []string{}
	for _, tag := range self.order {
		if value := self.tags[tag]; value != "" {
			parts = append(parts, tag+"="+value)
		}
	}
	return strings.Join(parts, "; ")
}

// Rank enforcement from monitoring to rejection and mark unknown policies invalid.
func mailDmarcLevel(value string) int {
	switch value {
	case "none":
		return 0
	case "quarantine":
		return 1
	case "reject":
		return 2
	}
	return -1
}

// Resolve inherited policy tags, including the fallback from nonexistent domains to subdomains.
func (self *mailDmarcPolicy) effective(tag string) string {
	if value := self.tags[tag]; value != "" {
		return value
	}
	if tag == "np" {
		return self.effective("sp")
	}
	return self.tags["p"]
}

// Supply a monitoring policy for an empty value and validate each supplied tag.
func parseMailDmarcPolicy(value string) (*mailDmarcPolicy, error) {
	if value == "" {
		value = "v=DMARC1; p=none"
	}
	if len(value) > DefaultMailDnsSettings().DmarcMaxBytes || strings.ContainsAny(value, "\x00\r\n\x22\\") {
		return nil, errMailDmarcPolicy
	}
	policy := &mailDmarcPolicy{tags: map[string]string{}}
	for _, part := range strings.Split(value, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		tag, v, ok := strings.Cut(part, "=")
		tag = strings.ToLower(strings.TrimSpace(tag))
		v = strings.TrimSpace(v)
		if !ok || tag == "" || v == "" || policy.tags[tag] != "" {
			return nil, errMailDmarcPolicy
		}
		switch tag {
		case "p", "sp", "np":
			v = strings.ToLower(v)
			if mailDmarcLevel(v) < 0 {
				return nil, errMailDmarcPolicy
			}
		case "pct":
			if pct, err := strconv.Atoi(v); err != nil || pct < 0 || pct > 100 {
				return nil, errMailDmarcPolicy
			}
		}
		policy.set(tag, v)
	}
	if len(policy.order) < 2 || policy.order[0] != "v" || policy.tags["v"] != "DMARC1" || policy.tags["p"] == "" {
		return nil, errMailDmarcPolicy
	}
	return policy, nil
}

// Apply the strictest observed p, sp and np independently. Inherited policies
// must be read before changing p or sp.
func (self *mailDmarcPolicy) raiseFloor(floor *mailDmarcPolicy) bool {
	changed := false
	before := []string{self.effective("p"), self.effective("sp"), self.effective("np")}
	for i, tag := range []string{"p", "sp", "np"} {
		minimum := floor.effective(tag)
		if mailDmarcLevel(before[i]) < mailDmarcLevel(minimum) {
			self.set(tag, minimum)
			changed = true
		}
	}
	return changed
}

// The network reporting address is added to a separate served copy. Stopping
// management returns the step with the customer's own addresses alone.
func managedMailDmarcPolicy(current, floor, report string) (step, served string, err error) {
	policy, err := parseMailDmarcPolicy(current)
	if err != nil {
		return "", "", err
	}
	minimum, err := parseMailDmarcPolicy(floor)
	if err != nil {
		return "", "", err
	}
	policy.raiseFloor(minimum)
	policy.set("adkim", "s")
	if pct := policy.tags["pct"]; pct != "" {
		if value, _ := strconv.Atoi(pct); value < 100 {
			policy.set("t", "y")
		}
		policy.set("pct", "")
	}
	step = policy.String()
	if report == "" {
		return "", "", errMailDmarcPolicy
	}
	addresses := policy.tags["rua"]
	if addresses == "" {
		policy.set("rua", report)
	} else if !slices.ContainsFunc(strings.Split(addresses, ","), func(address string) bool {
		return strings.EqualFold(strings.TrimSpace(address), report)
	}) {
		policy.set("rua", addresses+","+report)
	}
	served = policy.String()
	if len(served) > DefaultMailDnsSettings().DmarcMaxBytes {
		return "", "", errMailDmarcPolicy
	}
	return step, served, nil
}

// Track the report coverage and failures used to decide whether enforcement can advance.
type mailDmarcWindow struct {
	limits        *MailDnsSettings
	days          int
	reporters     int
	messages      int64
	failingCount  int64
	failingPrefix string
}

// Read the previous 30 complete UTC days. Exclude forwarded and mailing-list
// failures from the numerator only.
func mailDmarcWindowInTx(ctx context.Context, tx server.PgTx, networkId server.Id, domain string, now time.Time) mailDmarcWindow {
	var window mailDmarcWindow
	server.Raise(tx.QueryRow(ctx, `
		WITH reports AS (
			SELECT day, reporter, source_prefix, message_count, dmarc_pass, dkim_pass, spf_pass, override_reason
			FROM smtp_dmarc_source
			WHERE network_id = $1 AND domain = $2 AND day >= $3::date - $4::int AND day < $3::date
		), failing AS (
			SELECT source_prefix, sum(message_count) AS failures FROM reports
			WHERE NOT (dmarc_pass OR dkim_pass OR spf_pass) AND override_reason NOT IN ('forwarded', 'mailing_list')
			GROUP BY source_prefix ORDER BY failures DESC, source_prefix LIMIT 1
		)
		SELECT count(DISTINCT day), count(DISTINCT reporter), LEAST(coalesce(sum(message_count), 0), 9223372036854775807)::bigint,
			LEAST(coalesce((SELECT failures FROM failing), 0), 9223372036854775807)::bigint,
			coalesce((SELECT source_prefix::text FROM failing), '')
		FROM reports
	`, networkId, domain, smtpUtcDay(now), DefaultMailDnsSettings().ReportWindowDays).Scan(&window.days, &window.reporters, &window.messages, &window.failingCount, &window.failingPrefix))
	return window
}

// A step never moves backwards. A source must meet both thresholds. Divide
// the denominator with a round up so a large message count cannot overflow.
func (self mailDmarcWindow) next(step string, since, now time.Time) (string, string, error) {
	limits := self.limits.effective()
	// Classify incoming reports every day, including just after a step.
	// Before the first sample there is no new hold to report.
	early := now.Before(since.AddDate(0, 0, limits.PolicyStepDays))
	if early && self.days == 0 {
		return step, "", nil
	}
	if limits.ReportFailureDenominator <= 0 || self.days < limits.ReportMinDays || self.reporters < limits.ReportMinSources || self.messages < limits.ReportMinMessages {
		return step, "waiting_for_reports", nil
	}
	if self.failingCount >= limits.ReportMinFailures && self.failingCount >= 1+(self.messages-1)/limits.ReportFailureDenominator {
		return step, fmt.Sprintf("unsigned %d %s", self.failingCount, self.failingPrefix), nil
	}
	if early {
		return step, "", nil
	}
	policy, err := parseMailDmarcPolicy(step)
	if err != nil {
		return step, "", err
	}
	if policy.tags["t"] == "y" {
		policy.set("t", "")
	} else {
		switch policy.tags["p"] {
		case "none":
			policy.set("p", "quarantine")
		case "quarantine":
			policy.set("p", "reject")
		}
		for _, tag := range []string{"sp", "np"} {
			if mailDmarcLevel(policy.effective(tag)) < mailDmarcLevel(policy.tags["p"]) {
				policy.set(tag, policy.tags["p"])
			}
		}
	}
	return policy.String(), "", nil
}
