package feedback

// The service's limits (FEEDBACK-SYSTEM.md section 11, DESIGN-COMPUTE §28.14), each a FeedbackSettings field: 429
// with retry_after, the time the window frees, and never a queue past it. Messages count from the store, so every host
// of the service counts alike:
//
//	a person        new items and follow-ups in the member's thread: 10 an hour and 50 a day
//	an agent        by its registered name in the network: 5 an hour and 20 a day; every agent of the network
//	                together 50 a day
//	the auto tier   new fingerprints a day, 5 per agent and 20 per network; a repeat coalesces and counts nothing
//	a bundle        one a network every 5 minutes
//
// Three live in Redis, never on an item:
//
//	{fbsrc_<bucket>}   new items and follow-ups from one salted bucket of source addresses (a /24 or /48), the one place
//	                   the address is read (FB section 10.4, support-3): the bucket is an HMAC under {fbsalt}, a random
//	                   salt that lives as long as a counter does, 24 hours, so no counter outlives its salt's day and
//	                   no address is kept anywhere
//	{fbread_<client>}  a token's reads in a minute from its first: 60
//	{fbstream_<sc>}    the one event stream a sidecar holds: a lease, released when the stream ends
//
// A limit whose count cannot be read refuses, unavailable, rather than allows.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// Redis key families: identifiers.
const (
	feedbackSaltKey         = "{fbsalt}"
	feedbackSourceKeyPrefix = "{fbsrc_"
	feedbackReadKeyPrefix   = "{fbread_"
	feedbackStreamKeyPrefix = "{fbstream_"
)

// A refusal over a limit: 429, with when to try again.
type feedbackRateLimited struct {
	RetryAfter time.Duration
}

func (self *feedbackRateLimited) Error() string {
	return fmt.Sprintf("feedback: rate limited for %s", self.RetryAfter)
}

// A limit whose count could not be read: 503.
var errFeedbackLimitUnknown = errors.New("feedback: a limit's count is unavailable")

// The limits over the store and Redis. Safe for concurrent use.
type feedbackLimits struct {
	settings *FeedbackSettings
	redis    sidecar.Redis
}

// The refusal for a window of length window that count fills at maxCount, freeing when its oldest leaves it; nil while the
// window has room.
func feedbackWindowRefusal(count *feedbackCount, maxCount int, window time.Duration, now time.Time) error {
	if count.Count < maxCount {
		return nil
	}
	retryAfter := window
	if count.Oldest != nil {
		retryAfter = count.Oldest.Add(window).Sub(now)
	}
	return &feedbackRateLimited{RetryAfter: max(retryAfter, time.Second)}
}

// A message's limits: a person's in its member's thread, an agent's by name and its network's agents' together.
func (self *feedbackLimits) checkMessageInTx(ctx context.Context, tx server.PgTx, caller *FeedbackCaller, person bool, agent string, now time.Time) error {
	if err := feedbackPauseInTx(ctx, tx, caller.NetworkId, agent); err != nil {
		return err
	}
	type window struct {
		length   time.Duration
		maxCount int
	}
	if person {
		for _, window := range []window{{length: self.settings.HourWindow, maxCount: self.settings.PersonHourMaxCount}, {length: self.settings.DayWindow, maxCount: self.settings.PersonDayMaxCount}} {
			count := feedbackCountMessagesInTx(ctx, tx, caller.NetworkId, caller.MemberId, true, "", now.Add(-window.length))
			if refusal := feedbackWindowRefusal(count, window.maxCount, window.length, now); refusal != nil {
				return refusal
			}
		}
		return nil
	}
	for _, window := range []window{{length: self.settings.HourWindow, maxCount: self.settings.AgentHourMaxCount}, {length: self.settings.DayWindow, maxCount: self.settings.AgentDayMaxCount}} {
		count := feedbackCountMessagesInTx(ctx, tx, caller.NetworkId, nil, false, agent, now.Add(-window.length))
		if refusal := feedbackWindowRefusal(count, window.maxCount, window.length, now); refusal != nil {
			return refusal
		}
	}
	count := feedbackCountMessagesInTx(ctx, tx, caller.NetworkId, nil, false, "", now.Add(-self.settings.DayWindow))
	return feedbackWindowRefusal(count, self.settings.NetworkAgentDayMaxCount, self.settings.DayWindow, now)
}

// Only a new fingerprint counts. The caller has already checked for a coalesced report.
func (self *feedbackLimits) checkNewReportInTx(ctx context.Context, tx server.PgTx, caller *FeedbackCaller, agent string, now time.Time) error {
	since := now.Add(-self.settings.DayWindow)
	if agent != "" {
		count := feedbackCountFingerprintsInTx(ctx, tx, caller.NetworkId, agent, since)
		if refusal := feedbackWindowRefusal(count, self.settings.AutoAgentDayMaxFingerprintCount, self.settings.DayWindow, now); refusal != nil {
			return refusal
		}
	}
	count := feedbackCountFingerprintsInTx(ctx, tx, caller.NetworkId, "", since)
	return feedbackWindowRefusal(count, self.settings.AutoNetworkDayMaxFingerprintCount, self.settings.DayWindow, now)
}

// A bundle's limit: one a network every BundleNetworkInterval.
func (self *feedbackLimits) checkBundle(ctx context.Context, networkId server.Id, now time.Time) error {
	var refusal error
	if err := feedbackTx(ctx, func(tx server.PgTx) {
		refusal = self.checkBundleInTx(ctx, tx, networkId, now)
	}); err != nil {
		return fmt.Errorf("%w: %w", errFeedbackLimitUnknown, err)
	}
	return refusal
}

// Recheck the allowance at commit since two uploads can pass the preflight together.
func (self *feedbackLimits) checkBundleInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) error {
	last := feedbackBundleSinceInTx(ctx, tx, networkId, now.Add(-self.settings.BundleNetworkInterval))
	if last == nil {
		return nil
	}
	return &feedbackRateLimited{RetryAfter: max(last.Add(self.settings.BundleNetworkInterval).Sub(now), time.Second)}
}

// The salt the source buckets are keyed under now: {fbsalt}, made once a day by whichever host first needs it.
func (self *feedbackLimits) salt(ctx context.Context) ([]byte, error) {
	salt, found, err := self.redis.Get(ctx, feedbackSaltKey)
	if err != nil {
		return nil, err
	}
	if found && len(salt) == sha256.Size {
		return salt, nil
	}
	fresh := make([]byte, sha256.Size)
	if _, err := rand.Read(fresh); err != nil {
		return nil, err
	}
	if _, err := self.redis.SetIfAbsent(ctx, feedbackSaltKey, fresh, self.settings.SourceBucketTtl); err != nil {
		return nil, err
	}
	salt, found, err = self.redis.Get(ctx, feedbackSaltKey)
	if err != nil {
		return nil, err
	}
	if !found || len(salt) != sha256.Size {
		return nil, errors.New("feedback: no salt")
	}
	return salt, nil
}

// The bucket of an address: its /24 or /48, as bytes.
func (self *feedbackLimits) bucket(address netip.Addr) []byte {
	address = address.Unmap()
	bits := self.settings.SourceIpv6PrefixBitCount
	if address.Is4() {
		bits = self.settings.SourceIpv4PrefixBitCount
	}
	prefix, err := address.Prefix(bits)
	if err != nil {
		return address.AsSlice()
	}
	return prefix.Addr().AsSlice()
}

// Counts a new item or follow-up from address's salted bucket, refusing past SourceBucketDayMaxCount. The address
// itself is read here alone and kept nowhere. An address the service cannot read counts nowhere.
func (self *feedbackLimits) checkSource(ctx context.Context, address netip.Addr, ok bool) error {
	if !ok {
		return nil
	}
	if self.redis == nil {
		return errFeedbackLimitUnknown
	}
	salt, err := self.salt(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", errFeedbackLimitUnknown, err)
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write(self.bucket(address))
	key := feedbackSourceKeyPrefix + hex.EncodeToString(mac.Sum(nil)[:16]) + "}"
	count, err := self.redis.Increment(ctx, key, self.settings.SourceBucketTtl)
	if err != nil {
		return fmt.Errorf("%w: %w", errFeedbackLimitUnknown, err)
	}
	if int64(self.settings.SourceBucketDayMaxCount) < count {
		return &feedbackRateLimited{RetryAfter: self.settings.SourceRefusalRetryAfter}
	}
	return nil
}

// Counts a read of the caller's token, refusing past TokenReadMinuteMaxCount in a ReadWindow.
func (self *feedbackLimits) checkRead(ctx context.Context, caller *FeedbackCaller) error {
	if self.redis == nil {
		return errFeedbackLimitUnknown
	}
	// the window starts at the token's first read in it: Increment sets the ttl only on a new key
	key := feedbackReadKeyPrefix + caller.ClientId.String() + "}"
	count, err := self.redis.Increment(ctx, key, self.settings.ReadWindow)
	if err != nil {
		return fmt.Errorf("%w: %w", errFeedbackLimitUnknown, err)
	}
	if int64(self.settings.TokenReadMinuteMaxCount) < count {
		// at most the window: the key's ttl is not read
		return &feedbackRateLimited{RetryAfter: self.settings.ReadWindow}
	}
	return nil
}

// Takes the caller's sidecar's one event stream, answering its release; refused while another stream of the sidecar
// holds it.
func (self *feedbackLimits) takeStream(ctx context.Context, caller *FeedbackCaller) (func(), error) {
	if self.redis == nil {
		return nil, errFeedbackLimitUnknown
	}
	lease := make([]byte, 16)
	if _, err := rand.Read(lease); err != nil {
		return nil, err
	}
	key := feedbackStreamKeyPrefix + caller.SidecarId.String() + "}"
	set, err := self.redis.SetIfAbsent(ctx, key, lease, self.settings.StreamLeaseTtl)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errFeedbackLimitUnknown, err)
	}
	if !set {
		return nil, &feedbackRateLimited{RetryAfter: self.settings.StreamLeaseTtl}
	}
	return func() {
		// a lease another stream took after this one's lapsed is that stream's
		self.redis.CompareAndDelete(context.WithoutCancel(ctx), key, lease)
	}, nil
}
