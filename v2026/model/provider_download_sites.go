// This file keeps the full tests' downloads (qualityprobe.yml downloads) polite
// to the sites that serve them, and a bad site from reading as a bad provider:
// a site that turns many downloads away, or fails far more of them than the
// others do, is left alone for a day, and none carries more than a day's bytes.
// A resting site leaves the served pool, so the next turns draw from the others.
//
// A network counts once at a site in a window, with the first of its downloads:
// what a site did to twenty networks is about the site, while twenty downloads
// may all be one network's, and then say as much about it. A provider whose
// network is not known counts for nothing but its bytes.
package model

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe/download"
)

type ProviderDownloadSiteSettings struct {
	// The time the networks of a site are counted over.
	WindowDuration time.Duration
	// A site rests for RestDuration once at least MinAnswerCount networks of a
	// window got its answer and it refused RefusedShare of them. One refusal
	// says little: a site may turn away a single provider's address.
	MinAnswerCount int64
	RefusedShare   float64
	RestDuration   time.Duration
	// A site that drops connections without a word fails downloads as a bad
	// provider does. It rests for RestDuration once at least MinTryCount
	// networks of a window asked it and FailedShare of them failed, while the
	// other sites, over as many, failed less than OthersFailedShare: when all
	// fail alike, the fault is not the site's.
	MinTryCount       int64
	FailedShare       float64
	OthersFailedShare float64
	// A site rests until the next day (UTC) once this many bytes of its files
	// were read in one.
	MaxDayByteCount int64
	// How long Redis may take.
	Timeout time.Duration
}

func DefaultProviderDownloadSiteSettings() *ProviderDownloadSiteSettings {
	return &ProviderDownloadSiteSettings{
		WindowDuration:    4 * time.Hour,
		MinAnswerCount:    20,
		RefusedShare:      0.25,
		RestDuration:      24 * time.Hour,
		MinTryCount:       20,
		FailedShare:       0.5,
		OthersFailedShare: 0.25,
		MaxDayByteCount:   6_000_000_000,
		Timeout:           2 * time.Second,
	}
}

// Why a site rests.
const (
	ProviderDownloadSiteRefused  = "refused"
	ProviderDownloadSiteFailed   = "failed"
	ProviderDownloadSiteDayBytes = "day_bytes"
)

// host -> the unix time its rest ends
const providerDownloadSiteRestKey = "{provider_download_sites}rest"

// host -> bytes read of its files in the day
func providerDownloadSiteDayKey(now time.Time) string {
	return "{provider_download_sites}day:" + now.UTC().Format("20060102")
}

// host + outcome -> networks of the window; without a host, those of all sites
func (self *ProviderDownloadSiteSettings) windowKey(now time.Time) string {
	return "{provider_download_sites}window:" + strconv.FormatInt(self.windowStart(now).Unix(), 10)
}

// host + network -> the outcome it counts with in the window
func (self *ProviderDownloadSiteSettings) windowNetworksKey(now time.Time) string {
	return "{provider_download_sites}networks:" + strconv.FormatInt(self.windowStart(now).Unix(), 10)
}

func (self *ProviderDownloadSiteSettings) windowStart(now time.Time) time.Time {
	return now.UTC().Truncate(self.WindowDuration)
}

// Whether a stored outcome says how a site served a download.
func providerDownloadTested(health *ProviderEgressHealth, stored ProviderEgressHealthStored) bool {
	if !stored.Stored || !health.UrlProbeEvidence.HasFullTest() {
		return false
	}
	result := health.UrlProbeEvidence.FullTest.Download
	return result.Host != "" && result.Outcome != download.OutcomeNotTested
}

// The network of the provider that a stored outcome's download was made
// through; nil without a tested download, and when it is not known.
func providerFullTestNetworkId(ctx context.Context, health *ProviderEgressHealth, stored ProviderEgressHealthStored) (networkId *server.Id) {
	if providerDownloadTested(health, stored) {
		server.HandleError(func() {
			networkId = GetNetworkClientNetwork(ctx, health.ClientId)
		})
	}
	return
}

// After a stored outcome: counts its download at its site, for the provider's
// network. It may not fail the ingest, whose outcome is already committed.
func recordProviderEgressHealthDownloadSite(ctx context.Context, now time.Time, networkId *server.Id, health *ProviderEgressHealth, stored ProviderEgressHealthStored) {
	if !providerDownloadTested(health, stored) {
		return
	}
	result := health.UrlProbeEvidence.FullTest.Download
	server.HandleError(func() {
		if err := recordProviderDownloadSite(ctx, now, networkId, result.Host, result.Outcome, result.ByteCount, DefaultProviderDownloadSiteSettings()); err != nil {
			glog.Warningf("[egress]a download was not counted at its site: %s\n", err)
		}
	})
}

// A nil networkId is a network that is not known.
func recordProviderDownloadSite(ctx context.Context, now time.Time, networkId *server.Id, host string, outcome download.Outcome, byteCount int64, settings *ProviderDownloadSiteSettings) error {
	redisCtx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	return server.RedisWithDeadline(redisCtx, func(r server.RedisClient) error {
		dayKey, networksKey := providerDownloadSiteDayKey(now), settings.windowNetworksKey(now)
		var dayBytes *redis.IntCmd
		var counted *redis.BoolCmd
		if _, err := r.TxPipelined(redisCtx, func(pipe redis.Pipeliner) error {
			dayBytes = pipe.HIncrBy(redisCtx, dayKey, host, byteCount)
			pipe.Expire(redisCtx, dayKey, 48*time.Hour)
			if networkId != nil {
				counted = pipe.HSetNX(redisCtx, networksKey, host+" "+networkId.String(), string(outcome))
				pipe.Expire(redisCtx, networksKey, 2*settings.WindowDuration)
			}
			return nil
		}); err != nil {
			return err
		}
		var site, all providerDownloadSiteCounts
		if counted != nil && counted.Val() {
			var err error
			if site, all, err = countProviderDownloadSite(redisCtx, r, settings.windowKey(now), host, outcome, 2*settings.WindowDuration); err != nil {
				return err
			}
		}
		// the counts of a network that counted before were judged then
		reason, until := settings.rest(now, dayBytes.Val(), site, all)
		if reason == "" {
			return nil
		}
		// a rest is only ever made longer
		changed, err := r.ZAddArgs(redisCtx, providerDownloadSiteRestKey, redis.ZAddArgs{
			GT: true, Ch: true, Members: []redis.Z{{Score: float64(until.Unix()), Member: host}},
		}).Result()
		if err != nil {
			return err
		}
		if 0 < changed {
			glog.Infof("[egress]download site %s rests until %s: %s\n", host, until.Format(time.RFC3339), reason)
		}
		return nil
	})
}

// Counts one more network at the host, and returns the window's counts of the
// host and of all sites.
func countProviderDownloadSite(ctx context.Context, r server.RedisClient, windowKey string, host string, outcome download.Outcome, ttl time.Duration) (site providerDownloadSiteCounts, all providerDownloadSiteCounts, returnErr error) {
	siteFields, allFields := []string{}, []string{}
	for _, counted := range []download.Outcome{download.OutcomeMeasured, download.OutcomeFailed, download.OutcomeRefusedBySite} {
		siteFields, allFields = append(siteFields, host+" "+string(counted)), append(allFields, " "+string(counted))
	}
	var siteCounts, allCounts *redis.SliceCmd
	if _, returnErr = r.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.HIncrBy(ctx, windowKey, host+" "+string(outcome), 1)
		pipe.HIncrBy(ctx, windowKey, " "+string(outcome), 1)
		pipe.Expire(ctx, windowKey, ttl)
		siteCounts = pipe.HMGet(ctx, windowKey, siteFields...)
		allCounts = pipe.HMGet(ctx, windowKey, allFields...)
		return nil
	}); returnErr != nil {
		return
	}
	return providerDownloadSiteCountsOf(siteCounts.Val()), providerDownloadSiteCountsOf(allCounts.Val()), nil
}

// The networks of a window, by how the download they count with ended.
type providerDownloadSiteCounts struct {
	Measured int64
	Failed   int64
	Refused  int64
}

// The counts of a read of measured, failed and refused_by_site, in this order;
// a missing one is 0.
func providerDownloadSiteCountsOf(values []any) (counts providerDownloadSiteCounts) {
	for i, count := range []*int64{&counts.Measured, &counts.Failed, &counts.Refused} {
		if value, ok := values[i].(string); ok {
			*count, _ = strconv.ParseInt(value, 10, 64)
		}
	}
	return
}

func (self providerDownloadSiteCounts) tries() int64 {
	return self.Measured + self.Failed + self.Refused
}

// Whether a site with these counts, among those of all sites, rests, and until
// when; "" for not.
func (self *ProviderDownloadSiteSettings) rest(now time.Time, dayByteCount int64, site providerDownloadSiteCounts, all providerDownloadSiteCounts) (reason string, until time.Time) {
	// from the window's end, so its later downloads do not each start a rest
	restEnd := self.windowStart(now).Add(self.WindowDuration + self.RestDuration)
	if answered := site.Measured + site.Refused; self.MinAnswerCount <= answered && self.RefusedShare*float64(answered) <= float64(site.Refused) {
		return ProviderDownloadSiteRefused, restEnd
	}
	othersTries, othersFailed := all.tries()-site.tries(), all.Failed-site.Failed
	if self.MinTryCount <= site.tries() && self.FailedShare*float64(site.tries()) <= float64(site.Failed) &&
		self.MinTryCount <= othersTries && float64(othersFailed) < self.OthersFailedShare*float64(othersTries) {
		return ProviderDownloadSiteFailed, restEnd
	}
	if self.MaxDayByteCount <= dayByteCount {
		return ProviderDownloadSiteDayBytes, now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	}
	return "", time.Time{}
}

// The hosts that rest at now.
func GetProviderDownloadSitesAtRest(ctx context.Context, now time.Time) (hosts map[string]bool, returnErr error) {
	settings := DefaultProviderDownloadSiteSettings()
	redisCtx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	hosts = map[string]bool{}
	returnErr = server.RedisWithDeadline(redisCtx, func(r server.RedisClient) error {
		resting, err := r.ZRangeByScore(redisCtx, providerDownloadSiteRestKey, &redis.ZRangeBy{Min: fmt.Sprintf("(%d", now.Unix()), Max: "+inf"}).Result()
		for _, host := range resting {
			hosts[host] = true
		}
		return err
	})
	return
}
