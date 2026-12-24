package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/net/publicsuffix"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
)

// The budget of the verification, password reset and email change codes sent
// to the addresses of one email domain (SES probation, 2026-12-08; the codes
// of an email change since 2026-12-09).
//
// A sign-up farm made password sign-ups at a few throwaway domains, about
// 6,500 codes an hour, nine in ten to one catch-all domain whose mail server
// deferred most of them. Every code was within the address budget
// (auth_code_send_limit.go): each address was new and was sent two codes. The
// soft bounces put the SES account on probation, and an SES shutdown stops
// every account email, sign-in codes included. What the flood shared was the
// addresses' domain, so the codes sent to one domain are counted:
//   - a domain may be sent DomainLimit codes per Window;
//   - a large mailbox provider's domain (ProviderDomains), whose addresses
//     belong to many unrelated people, may be sent ProviderDomainLimit.
//
// The limits against the 14 days of email sign-ups to 2026-12-09 (EMAIL1.md,
// section 4, has the method): each sign-up was sent one code, and a resend
// made it two for the farm, against 1.1 to 1.4 for everyone else. The busiest
// hour at any domain in ProviderDomains had 311 sign-ups (about 622 codes).
// Every other domain with more than 15 sign-ups in an hour (about 30 codes)
// was a farm's or a throwaway domain like it: no sign-ups before the farm,
// bursts of a few hours, or the subdomains of one catch-all. The busiest
// privacy relay had 7 verified sign-ups in an hour. The farm's catch-all
// domain had 20,237 sign-ups in its busiest hour and about 2,900 in a typical
// one. So neither limit was reached by anyone but the farm and domains like
// it, and the farm's domain would have been sent 60 codes an hour instead of
// about 6,000: of about 1.8 million codes in the 14 days, the budget would
// have sent about 180,000.
//
// A domain is the registrable domain of the address (the public suffix list),
// so every subdomain of a catch-all shares its budget. A code is counted only
// when the address's own budget admits it, and a refusal by either budget
// spends neither, so asking again and again for one address whose budget is
// spent never spends its domain's budget. The two codes of an email change
// spend their domains' budgets together, both or neither
// (spendUserAuthCodeDomainBudgets). Phone numbers have the SMS send caps
// instead (aws_sms_send_cap.go).
//
// Counting: the windows are fixed, aligned to the unix epoch, in Redis, one
// counter per domain and window, named by a hash of the domain. The check and
// the count are one script, so concurrent requests never count past the
// limit. Only an admitted code is counted. A Redis failure admits the code:
// the budget fails open, as the seed-phrase source network budget does, and
// the address budget still applies.
type UserAuthCodeDomainLimitSettings struct {
	// The fixed window the codes sent to one domain are counted in.
	Window time.Duration
	// Codes the addresses of one domain not in ProviderDomains may be sent per
	// window. Non-positive disables the budget for those domains. 60: twice
	// the busiest hour of any domain outside ProviderDomains that was not
	// plainly a farm's in the 14 days to 2026-12-09 (15 sign-ups, about 30
	// codes), and about a hundredth of the farm's catch-all domain's typical
	// hour (about 5,800 codes).
	DomainLimit int
	// Codes the addresses of one domain in ProviderDomains may be sent per
	// window. Non-positive disables the budget for those domains. 1,000: above
	// the busiest hour at any provider's domain in the 14 days to 2026-12-09
	// (311 sign-ups, about 622 codes, at a time farms used provider addresses
	// too; the busiest provider's domain was sent at most 58 codes an hour
	// once the farm's domains were blocked): it stops a flood of made-up
	// addresses at a provider without refusing the provider's real users.
	ProviderDomainLimit int
	// The registrable domains of the large mailbox providers, lowercase.
	ProviderDomains []string
}

// The production budget. Each call returns a new instance.
func DefaultUserAuthCodeDomainLimitSettings() *UserAuthCodeDomainLimitSettings {
	return &UserAuthCodeDomainLimitSettings{
		Window:              time.Hour,
		DomainLimit:         60,
		ProviderDomainLimit: 1000,
		ProviderDomains: []string{
			"126.com",
			"163.com",
			"aol.com",
			"foxmail.com",
			"gmail.com",
			"gmx.com",
			"gmx.de",
			"googlemail.com",
			"hotmail.com",
			"icloud.com",
			"live.com",
			"mail.ru",
			"me.com",
			"msn.com",
			"naver.com",
			"outlook.com",
			"proton.me",
			"protonmail.com",
			"qq.com",
			"yahoo.com",
			"yandex.ru",
		},
	}
}

// The limit of one domain's budget: ProviderDomainLimit for a provider's
// domain, DomainLimit for any other. Non-positive is no budget.
func (self *UserAuthCodeDomainLimitSettings) limit(domain string) int {
	if slices.Contains(self.ProviderDomains, domain) {
		return self.ProviderDomainLimit
	}
	return self.DomainLimit
}

// The registrable domain of a normalized email address, lowercase: the domain
// whose subdomains share one budget. ok is false for anything that is not an
// email address, such as a phone number. A domain the public suffix list
// cannot shorten (a public suffix itself) is its own registrable domain.
func userAuthCodeDomain(normalUserAuth string) (domain string, ok bool) {
	at := strings.LastIndexByte(normalUserAuth, '@')
	if at <= 0 || at == len(normalUserAuth)-1 {
		return "", false
	}
	host := strings.TrimSuffix(strings.ToLower(normalUserAuth[at+1:]), ".")
	if host == "" {
		return "", false
	}
	if registrable, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil {
		return registrable, true
	}
	return host, true
}

// The counter of a domain's codes in the window `now` falls in, and the
// window's end. The key names a hash of the domain and the window's length and
// index, so a changed window length never reads another length's counter.
func userAuthCodeDomainKey(
	domain string,
	now time.Time,
	settings *UserAuthCodeDomainLimitSettings,
) (key string, end time.Time) {
	domainHash := sha256.Sum256([]byte("auth-code-domain\x00" + domain))
	index, end := networkCreateSourceWindow(now, settings.Window)
	key = fmt.Sprintf(
		"{acdom_%s}w%d_%d",
		hex.EncodeToString(domainHash[:16]),
		settings.Window.Milliseconds(),
		index,
	)
	return
}

// Checks the counter in KEYS[1] against the limit and counts one code only
// when it is under it. Returns {status, count}: status 0 admitted (the count
// includes this code), 1 refused.
//
// ARGV[1] limit, ARGV[2] ttl ms
var userAuthCodeDomainLimitScript = redis.NewScript(`
local count = tonumber(redis.call('GET', KEYS[1]) or '0')
if tonumber(ARGV[1]) <= count then
	return {1, count}
end
count = redis.call('INCR', KEYS[1])
redis.call('PEXPIRE', KEYS[1], ARGV[2])
return {0, count}
`)

// Gives back one code counted in KEYS[1], never below zero. Returns the count
// after.
var userAuthCodeDomainRefundScript = redis.NewScript(`
local count = tonumber(redis.call('GET', KEYS[1]) or '0')
if count <= 0 then
	return 0
end
return redis.call('DECR', KEYS[1])
`)

// Spends one code from the budget of the domain of userAuth, a normalized email
// or phone, at `now`. A phone number has no domain budget, and a domain with
// no limit is always admitted. Returns the refusal when the domain's budget is
// spent; a Redis failure admits the code (fail open).
func spendUserAuthCodeDomainBudget(
	ctx context.Context,
	userAuth string,
	now time.Time,
	settings *UserAuthCodeDomainLimitSettings,
) error {
	return spendUserAuthCodeDomainBudgets(ctx, []string{userAuth}, now, settings)
}

// Spends one code from the domain budget of each of userAuths, normalized
// emails or phones, at `now`, for one request that sends a code to each:
// all of them or none. When a domain's budget is spent, the codes this call
// already counted are given back and the refusal is returned, so a refused
// request leaves every domain's budget as it was. Two addresses at one domain
// spend two of its codes. A Redis failure admits the code (fail open), and a
// give-back that fails leaves its code counted until the window ends.
func spendUserAuthCodeDomainBudgets(
	ctx context.Context,
	userAuths []string,
	now time.Time,
	settings *UserAuthCodeDomainLimitSettings,
) error {
	if settings.Window < time.Millisecond {
		return nil
	}
	countedKeys := []string{}
	for _, userAuth := range userAuths {
		domain, ok := userAuthCodeDomain(userAuth)
		if !ok {
			continue
		}
		limit := settings.limit(domain)
		if limit <= 0 {
			continue
		}
		key, end := userAuthCodeDomainKey(domain, now, settings)

		var values []int64
		var err error
		server.Redis(ctx, func(r server.RedisClient) {
			values, err = userAuthCodeDomainLimitScript.Run(
				ctx,
				r,
				[]string{key},
				limit,
				settings.Window.Milliseconds(),
			).Int64Slice()
		})
		if err == nil && len(values) != 2 {
			err = fmt.Errorf("the budget returned %d values", len(values))
		}
		if err != nil {
			// fail open; the address budget still applies
			glog.Warningf("[auth]code domain budget not counted; the code goes ahead: %s\n", err)
			continue
		}
		if values[0] == 0 {
			countedKeys = append(countedKeys, key)
			continue
		}
		for _, countedKey := range countedKeys {
			var refundErr error
			server.Redis(ctx, func(r server.RedisClient) {
				refundErr = userAuthCodeDomainRefundScript.Run(ctx, r, []string{countedKey}).Err()
			})
			if refundErr != nil {
				glog.Warningf("[auth]code domain budget not given back; it stays counted for the window: %s\n", refundErr)
			}
		}
		return maxUserAuthCodeDomainSendsError(networkCreateSourceRetryAfterSeconds(now, end))
	}
	return nil
}

// The refusal of a code whose address's domain has been sent its window's
// codes. It says the budget is the domain's, so a person refused for what
// others did at their domain is not told it was their own doing. The clients
// read the retry hint (`retry_after_seconds` and Retry-After).
func maxUserAuthCodeDomainSendsError(retryAfterSeconds int) error {
	return &rateLimitError{
		message: "429 Too many codes have been sent to email addresses at this domain recently. " +
			"This limit is shared by everyone with an address at the domain, so this may not be your own activity. " +
			"Please try again later or use another sign-in method.",
		retryAfterSeconds: retryAfterSeconds,
	}
}
