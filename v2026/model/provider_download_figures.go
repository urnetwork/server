// The downloads of a provider's last full tests (FP2-PROTOCOL.md §15), as the
// score export reads them: how fast it carried an ordinary file, from which
// site, and when. They are the only figures of a provider's speed that come
// from a real download through it.
//
// The last ones are kept in redis beside the schedule's state, one from each of
// the last sites. Each turn draws its site at random, so a provider far from
// one site has the others to show its speed. A download the provider's path did
// not carry is a figure of 0. One its site refused, or that no fault of the
// provider ended, is none.
package model

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
)

// client id to its last downloads, newest first (providerDownloads)
const providerFullTestDownloadsKey = "{provider_full_test}downloads"

// The downloads kept for a provider, each from another site.
const providerDownloadMaxCount = 3

// One download through a provider.
type providerDownload struct {
	At   time.Time
	Host string
	// 0 for one the provider's path did not carry
	BytesPerSecond ByteCount
	// the prober's way of carrying it (UrlProbeDownloadEvidence.DownloadMethod)
	Method int
	// the time the whole part takes at this speed, also when the read was cut
	// off (UrlProbeDownloadEvidence.PartMillis); 0 for none
	PartMillis int
	// a round trip in the same turn (UrlProbeEvidence.RoundTripMillis), 0 for
	// none
	RoundTripMillis int
}

// The download a stored turn's full test made, false for a turn that has none
// to tell the provider's speed by.
func providerDownloadOf(health *ProviderEgressHealth, result providerFullTestResult) (providerDownload, bool) {
	if result != providerFullTestMeasured && result != providerFullTestFailed {
		return providerDownload{}, false
	}
	evidence := health.UrlProbeEvidence.FullTest.Download
	host := strings.ToLower(evidence.Host)
	if host == "" || strings.ContainsAny(host, " ;") {
		return providerDownload{}, false
	}
	roundTripMillis, _ := health.UrlProbeEvidence.RoundTripMillis()
	download := providerDownload{
		At:              health.MeasuredAt,
		Host:            host,
		Method:          evidence.DownloadMethod(),
		RoundTripMillis: int(roundTripMillis),
	}
	if result == providerFullTestMeasured {
		if evidence.BodyMillis <= 0 {
			return providerDownload{}, false
		}
		// the whole part over its time, whatever part of it the evidence's own
		// figure counts
		download.BytesPerSecond = ByteCount(float64(evidence.ByteCount) * 1000 / evidence.BodyMillis)
		download.PartMillis = int(evidence.PartMillis())
	}
	return download, true
}

// Adds a download in front of the provider's kept ones, in place of an older
// one from the same site.
const providerDownloadRecordScript = `
local entry = ARGV[2] .. ' ' .. ARGV[3] .. ' ' .. ARGV[4]
for i = 6, #ARGV do
	entry = entry .. ' ' .. ARGV[i]
end
local count = 1
for kept in string.gmatch(redis.call('HGET', KEYS[1], ARGV[1]) or '', '[^;]+') do
	local host = string.match(kept, '^%S+ (%S+) ')
	if host ~= ARGV[3] and count < tonumber(ARGV[5]) then
		entry = entry .. ';' .. kept
		count = count + 1
	end
end
redis.call('HSET', KEYS[1], ARGV[1], entry)
return count
`

func recordProviderDownload(ctx context.Context, clientId server.Id, download providerDownload, settings *ProviderFullTestSettings) error {
	redisCtx, cancel := context.WithTimeout(ctx, settings.RedisTimeout)
	defer cancel()
	return server.RedisWithDeadline(redisCtx, func(r server.RedisClient) error {
		return r.Eval(redisCtx, providerDownloadRecordScript, []string{providerFullTestDownloadsKey},
			clientId.String(), download.At.Unix(), download.Host, int64(download.BytesPerSecond), providerDownloadMaxCount,
			download.Method, download.PartMillis, download.RoundTripMillis).Err()
	})
}

// The kept downloads of an entry, and how many of it cannot be read, which cost
// the provider nothing but themselves. A later writer may add fields.
func parseProviderDownloads(value string) (downloads []providerDownload, malformedCount int) {
	for _, entry := range strings.Split(value, ";") {
		download, err := parseProviderDownload(strings.Fields(entry))
		if err != nil {
			malformedCount += 1
			continue
		}
		downloads = append(downloads, download)
	}
	return
}

func parseProviderDownload(fields []string) (download providerDownload, returnErr error) {
	if len(fields) < 6 {
		return providerDownload{}, fmt.Errorf("a provider's download has %d fields", len(fields))
	}
	// all but the site
	values := []int64{}
	for _, field := range slices.Concat(fields[:1], fields[2:6]) {
		value, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			return providerDownload{}, err
		}
		values = append(values, value)
	}
	return providerDownload{
		At:              time.Unix(values[0], 0).UTC(),
		Host:            fields[1],
		BytesPerSecond:  ByteCount(values[1]),
		Method:          int(values[2]),
		PartMillis:      int(values[3]),
		RoundTripMillis: int(values[4]),
	}, nil
}

// Every provider's kept downloads no older than maxAge, read in pages, and how
// many kept ones cannot be read. A provider whose newest is past the
// schedule's retention is dropped from redis.
func readProviderDownloads(ctx context.Context, r server.RedisClient, now time.Time, maxAge time.Duration, settings *ProviderFullTestSettings) (clientIdDownloads map[server.Id][]providerDownload, malformedCount int, returnErr error) {
	clientIdDownloads = map[server.Id][]providerDownload{}
	forgotten := []string{}
	for cursor := uint64(0); ; {
		// each client id and its downloads
		page, nextCursor, err := r.HScan(ctx, providerFullTestDownloadsKey, cursor, "", int64(settings.PageCount)).Result()
		if err != nil {
			return nil, 0, err
		}
		for i := 0; i+1 < len(page); i += 2 {
			clientId, err := server.ParseId(page[i])
			if err != nil {
				malformedCount += 1
				continue
			}
			downloads, count := parseProviderDownloads(page[i+1])
			malformedCount += count
			if len(downloads) == 0 {
				continue
			}
			if settings.Retention < now.Sub(downloads[0].At) {
				forgotten = append(forgotten, page[i])
				continue
			}
			current := downloads[:0]
			for _, download := range downloads {
				if now.Sub(download.At) <= maxAge {
					current = append(current, download)
				}
			}
			if 0 < len(current) {
				clientIdDownloads[clientId] = current
			}
		}
		if nextCursor == 0 {
			break
		}
		cursor = nextCursor
	}
	for 0 < len(forgotten) {
		count := min(settings.PageCount, len(forgotten))
		if err := r.HDel(ctx, providerFullTestDownloadsKey, forgotten[:count]...).Err(); err != nil {
			return nil, 0, err
		}
		forgotten = forgotten[count:]
	}
	return
}
