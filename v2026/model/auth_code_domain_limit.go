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

// The budget of the verification and password reset codes sent to the
// addresses of one email domain (SES probation, 2026-12-08).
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
// A domain is the registrable domain of the address (the public suffix list),
// so every subdomain of a catch-all shares its budget. A code is counted only
// when the address's own budget admits it, and a refusal by either budget
// spends neither, so asking again and again for one address whose budget is
// spent never spends its domain's budget. Phone numbers have the SMS send caps
// instead (aws_sms_send_cap.go).
//
// Counting: the windows are fixed, aligned to the unix epoch, in Redis, one
// counter per domain and window, named by a hash of the domain. Only an
// admitted code is counted. A Redis failure admits the code: the budget fails
// open, as the seed-phrase source network budget does, and the address budget
// still applies.
type UserAuthCodeDomainLimitSettings struct {
	// The fixed window the codes sent to one domain are counted in.
	Window time.Duration
	// Codes the addresses of one domain not in ProviderDomains may be sent per
	// window. Non-positive disables the budget for those domains. 60: before
	// the farm, the api sent at most about 100 account emails an hour to all
	// domains together.
	DomainLimit int
	// Codes the addresses of one domain in ProviderDomains may be sent per
	// window. Non-positive disables the budget for those domains. 1,000, ten
	// times the api's whole hourly account email volume before the farm (on
	// 2026-12-08 the busiest provider's domain was sent at most 89 codes in
	// an hour): it stops a flood of made-up addresses at a provider without
	// refusing the provider's real users.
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
	domain, ok := userAuthCodeDomain(userAuth)
	if !ok {
		return nil
	}
	limit := settings.limit(domain)
	if limit <= 0 || settings.Window < time.Millisecond {
		return nil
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
		return nil
	}
	if values[0] == 0 {
		return nil
	}
	return maxUserAuthCodeDomainSendsError(networkCreateSourceRetryAfterSeconds(now, end))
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
