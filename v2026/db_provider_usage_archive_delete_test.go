package server

import (
	"fmt"
	"testing"
	"time"
)

// What the usage archive keeps of a contract, as table holds it: its outcome,
// close time and usage. Empty when it holds none.
func (self *testLegacyExport) usage(table string, contractId Id) string {
	self.t.Helper()
	return testLegacyExportQuery[string](self, fmt.Sprintf(`
		SELECT coalesce(string_agg(to_jsonb(usage)::text, ' '), '')
		FROM (SELECT outcome, close_time, provider_usage FROM %s WHERE contract_id = $1) AS usage`, quoteIdentifier(table)), contractId)
}

// A deleted contract that was billed leaves its outcome, close time and usage
// in the archive, unchanged and once, whatever its outcome and whichever
// partition it was in. Only a snapshot that credits nothing leaves no copy
// (owner 2026-12-17: "the rule for zero usage contracts can be just delete on
// close"); a missing snapshot, an expiry's and an exclusion's are kept.
func TestDeletedContractsLeaveTheirUsageInTheArchive(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestLegacyExport(t, t.Context())
		// a snapshot is immutable, and one that is missing or has a legacy exclusion
		// is from before the guard, which refuses a new one
		self.exec(`ALTER TABLE transfer_contract DISABLE TRIGGER transfer_contract_usage_guard`)
		snapshots := []struct {
			name string
			// the contract's own usage when empty
			usage    string
			archived bool
		}{
			{name: "usage", archived: true},
			{name: "one byte", usage: `{"version": 1, "byte_count": 1, "providers": []}`, archived: true},
			{name: "no snapshot", usage: "null", archived: true},
			{name: "no bytes, expired", usage: `{"version": 1, "byte_count": 0, "expiry": {"reports": 1}}`, archived: true},
			{name: "no bytes, excluded", usage: `{"version": 1, "byte_count": 0, "excluded_reason": "test"}`, archived: true},
			{name: "no bytes, excluded before", usage: `{"version": 1, "byte_count": 0, "legacy_exclusion": "test"}`, archived: true},
			{name: "no bytes", usage: `{"version": 1, "byte_count": 0, "providers": []}`, archived: false},
		}
		partitions := map[string]time.Time{
			"the legacy partition": self.fromWeek.Add(2 * time.Hour),
			"a day's partition":    self.cutover.Add(2 * time.Hour),
		}
		for partition, at := range partitions {
			for _, outcome := range []string{"settled", "dispute_resolved_to_source", "dispute_resolved_to_destination"} {
				for i, snapshot := range snapshots {
					name := fmt.Sprintf("%s, %s, in %s", outcome, snapshot.name, partition)
					id := self.one(at.Add(time.Duration(i)*time.Minute), outcome)
					if snapshot.usage != "" {
						self.exec(`UPDATE transfer_contract SET provider_usage = nullif($2::text::jsonb, 'null'::jsonb) WHERE contract_id = $1`, id, snapshot.usage)
					}
					want := self.usage("transfer_contract", id)
					if want == "" {
						t.Fatalf("%s: the fixture has no contract", name)
					}
					if archived := self.usage("st_provider_usage_archive", id); archived != "" {
						t.Fatalf("%s: archived before its delete: %s", name, archived)
					}
					testReapContract(t, self.ctx, id)
					if live := self.usage("transfer_contract", id); live != "" {
						t.Fatalf("%s: not deleted: %s", name, live)
					}
					if !snapshot.archived {
						want = ""
					}
					if archived := self.usage("st_provider_usage_archive", id); archived != want {
						t.Errorf("%s: the archive holds %q, want %q", name, archived, want)
					}
				}
			}
		}
	})
}
