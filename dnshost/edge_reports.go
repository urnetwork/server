package dnshost

// dnsservice.DnsEdgeReportStore on Redis (owner decisions 808, 810; QD-1458's
// sixth and seventh answers): every connect block's last report for each root,
// as {dns}edges:<root>, a hash with one field for each <host>/<block>, its
// value the entry's JSON (dnsservice.EncodeDnsEdgeReport), each field expiring
// keep after it was written (HEXPIRE). A read bounds an entry by the report time
// it holds as well, so a field the expiry has not taken yet, or one whose
// expiry was lost between its two writes, is never read past keep.
//
// Soft state, as §2.8 and owner decisions 2 and 136 hold every Redis family:
// lost, every block's entry is back within a round, since each posts every
// round. One hash tag, {dns}, for every root, beside {dns}serial:<root>, so the
// family is one slot. An entry this release does not read, a later format's
// among them, is left for the release that does, and skipped. Safe for
// concurrent use.

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/sidecar/dnsservice"
)

var _ dnsservice.DnsEdgeReportStore = (*EdgeReports)(nil)

// What the reports need of Redis: a hash whose fields expire on their own. A
// host's sidecar.Redis is one.
type EdgeReportsRedis interface {
	HashGetAll(ctx context.Context, key string) (fieldValues map[string][]byte, err error)
	HashSet(ctx context.Context, key string, fieldValues map[string][]byte) error
	HashExpire(ctx context.Context, key string, fields []string, ttl time.Duration) error
}

// root's hash.
func DnsEdgesKey(root string) string {
	return "{dns}edges:" + root
}

// The store. See the file header.
type EdgeReports struct {
	redis EdgeReportsRedis
}

// A store over redis, a host's sidecar.Redis.
func NewEdgeReports(redis EdgeReportsRedis) (*EdgeReports, error) {
	if redis == nil {
		return nil, errors.New("dns edge reports: no redis")
	}
	return &EdgeReports{redis: redis}, nil
}

// Writes the entry's field, then its expiry. A failure between the two answers
// its error, and the block's next round writes both again.
func (self *EdgeReports) RecordEdgeReport(ctx context.Context, root string, report *dnsservice.DnsEdgeReport, keep time.Duration) error {
	if report.Host == "" || report.Block == "" || strings.Contains(report.Host, "/") || strings.Contains(report.Block, "/") {
		return errors.New("dns edge reports: an entry with no host and block")
	}
	if keep <= 0 {
		return errors.New("dns edge reports: keep is not positive")
	}
	data, err := dnsservice.EncodeDnsEdgeReport(report)
	if err != nil {
		return err
	}
	key := DnsEdgesKey(root)
	field := report.Key()
	if err := self.redis.HashSet(ctx, key, map[string][]byte{field: data}); err != nil {
		return err
	}
	return self.redis.HashExpire(ctx, key, []string{field}, keep)
}

// Reads root's hash whole, a few hundred bytes a block, and keeps each entry this release reads whose report
// time is no more than keep before now. One from after now is read too: another API block took it, on a clock ahead
// of this one's, or it landed since now was read, and an entry left out is a block nobody waits for.
func (self *EdgeReports) EdgeReports(ctx context.Context, root string, now time.Time, keep time.Duration) ([]*dnsservice.DnsEdgeReport, error) {
	fieldValues, err := self.redis.HashGetAll(ctx, DnsEdgesKey(root))
	if err != nil {
		return nil, err
	}
	reports := []*dnsservice.DnsEdgeReport{}
	for field, value := range fieldValues {
		report, err := dnsservice.DecodeDnsEdgeReport(value)
		if err != nil || report.Key() != field {
			continue
		}
		if keep < now.Sub(report.ReportTime) {
			continue
		}
		reports = append(reports, report)
	}
	slices.SortFunc(reports, func(a *dnsservice.DnsEdgeReport, b *dnsservice.DnsEdgeReport) int {
		return cmp.Or(strings.Compare(a.Host, b.Host), strings.Compare(a.Block, b.Block))
	})
	return reports, nil
}
