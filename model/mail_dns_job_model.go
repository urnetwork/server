// Check due mail records in batches and bound repairs across the networks in a pass.
package model

import (
	"context"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
)

// A pass freezes the upper bound on due work. All networks in that pass
// contribute to the breaker before any repair is admitted.
type MailDnsPass struct {
	Before      time.Time       `json:"before"`
	Repair      bool            `json:"repair"`
	Allowed     map[string]bool `json:"allowed,omitempty"`
	LastFailure *server.Id      `json:"last_failure,omitempty"`
	Warned      bool            `json:"warned,omitempty"`
}

// Collect the reader, timing policy and notifications used by one worker.
type MailDnsJob struct {
	Settings *MailDnsSettings
	Reader   MailDnsReader
	Alarm    func(reason string, page bool)
	KeyHint  func(context.Context, server.Id, time.Time) error
}

// Wire the supplied DNS reader to the default policy and notification hooks.
func NewMailDnsJob(reader MailDnsReader) *MailDnsJob {
	return &MailDnsJob{
		Settings: DefaultMailDnsSettings(), Reader: reader, KeyHint: HintMailRecords,
		Alarm: func(reason string, page bool) {
			if page {
				glog.Errorf("[maildns] %s\n", reason)
			} else {
				glog.Warningf("[maildns] %s\n", reason)
			}
		},
	}
}

// The hint carries no domain, selector or key. Each recipient checks its own.
func HintMailRecords(ctx context.Context, networkId server.Id, now time.Time) error {
	clientIds := getNetworkSidecarClientIds(ctx, networkId)
	if len(clientIds) == 0 {
		return nil
	}
	writer, err := sidecarHintWriter()
	if err != nil {
		return err
	}
	body, err := proto.Marshal(&protocol.MailHint{Kind: protocol.MailHintKind_MAIL_HINT_RECORDS})
	if err != nil {
		return err
	}
	ids := make([]connect.Id, len(clientIds))
	for index, id := range clientIds {
		ids[index] = connect.Id(id)
	}
	return writer.Hint(ctx, ids, &sidecar.ClientHint{
		Topic: sidecar.PushTopicMail, Version: uint64(now.UnixMilli()), Kind: uint32(protocol.MessageType_MAIL_HINT), Body: body,
	})
}

// Backfill missing networks first, then select due checks or repairs from the current pass.
func (self *MailDnsJob) candidates(ctx context.Context, root string, pass *MailDnsPass) ([]server.Id, bool) {
	var ids []server.Id
	backfill := false
	server.Db(ctx, func(conn server.PgConn) {
		read := func(sql string, args ...any) {
			result, err := conn.Query(ctx, sql, args...)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var id server.Id
					server.Raise(result.Scan(&id))
					ids = append(ids, id)
				}
			})
		}
		read(`
			SELECT network_id FROM network_dns_zone WHERE root = $1 AND mail_records_backfilled IS NULL
			ORDER BY network_id LIMIT $2
		`, root, self.Settings.BatchSize)
		if len(ids) > 0 {
			backfill = true
			return
		}
		if pass.Repair {
			read(`
				SELECT DISTINCT network_id FROM mail_dns_check
				WHERE repair_pass = $1 AND repair_kind IS NOT NULL
				ORDER BY network_id LIMIT $2
			`, pass.Before, self.Settings.BatchSize)
		} else {
			read(`
				SELECT network_id FROM network_dns_zone WHERE root = $1 AND mail_records_due <= $2
				ORDER BY mail_records_due, network_id LIMIT $3
			`, root, pass.Before, self.Settings.BatchSize)
		}
	})
	return ids, backfill
}

// Count distinct affected networks by repair kind before allowing a batch of writes.
func (self *MailDnsJob) approvals(ctx context.Context, root string, pass *MailDnsPass) {
	pass.Allowed = map[string]bool{}
	server.Db(ctx, func(conn server.PgConn) {
		var networks int
		server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM network_dns_zone WHERE root = $1 AND mail`, root).Scan(&networks))
		result, err := conn.Query(ctx, `
			SELECT repair_kind, count(DISTINCT network_id) FROM mail_dns_check
			WHERE repair_pass = $1 AND repair_kind IS NOT NULL GROUP BY repair_kind
		`, pass.Before)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var kind string
				var count int
				server.Raise(result.Scan(&kind, &count))
				pass.Allowed[kind] = !mailDnsRepairBlocked(self.Settings, count, networks)
			}
		})
	})
	for _, allowed := range pass.Allowed {
		if !allowed {
			self.Alarm("repair_breaker", true)
		}
	}
}

// The scanner and repair writer use separate transactions. The latter
// rebuilds the source set under the lock, so a concurrent disable wins.
func (self *MailDnsJob) write(ctx context.Context, networkId server.Id, root string, pass *MailDnsPass, backfill bool, now time.Time) error {
	err := dnsCatchRefusal(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			snapshot, err := mailDnsSnapshotInTx(ctx, tx, networkId, root)
			if err != nil {
				panic(dnsWriteRefusal{err: err})
			}
			if snapshot != nil {
				if !backfill {
					for _, check := range snapshot.checks {
						if check.repairPass == nil || !check.repairPass.Equal(pass.Before) {
							check.repairKind = ""
						}
					}
				}
				if _, err = snapshot.repairInTx(ctx, tx, pass.Allowed, backfill, now); err != nil {
					panic(dnsWriteRefusal{err: err})
				}
			}
			if backfill {
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE network_dns_zone SET mail_records_backfilled = $3,
						mail_records_due = coalesce(mail_records_due, $3::timestamp + (abs(hashtext(network_id::text)::bigint) % 86400) * interval '1 second')
					WHERE network_id = $1 AND root = $2
				`, networkId, root, now))
			} else {
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE mail_dns_check SET repair_kind = NULL, repair_pass = NULL WHERE network_id = $1 AND repair_pass = $2
				`, networkId, pass.Before))
			}
		}, server.TxReadCommitted)
	})
	return err
}

// Snapshot one network's targets before reading DNS and reconciling the answers.
func (self *MailDnsJob) check(ctx context.Context, networkId server.Id, root string, pass *MailDnsPass, now time.Time) error {
	var snapshot *mailDnsSnapshot
	var err error
	server.Tx(ctx, func(tx server.PgTx) {
		snapshot, err = mailDnsSnapshotInTx(ctx, tx, networkId, root)
	}, server.TxReadCommitted)
	if err != nil {
		return err
	}
	if snapshot == nil {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_dns_zone SET mail_records_due = $3 WHERE network_id = $1 AND root = $2 AND mail_records_due <= $4
			`, networkId, root, now.Add(self.Settings.Daily), pass.Before))
		})
		return nil
	}
	snapshot.addCustomDomains(ctx)
	reader := self.readerForCheck()
	due := now.Add(self.Settings.Daily)
	observed := map[mailDnsKey]*mailDnsCheck{}
	before, after := map[string]bool{}, map[string]bool{}
	notify := false
	for _, check := range snapshot.checks {
		if check.persistent(self.Settings) {
			before[check.domain] = true
		}
	}
	for _, target := range snapshot.targets {
		if _, done := observed[target.id()]; done {
			continue
		}
		check := snapshot.checks[target.id()]
		if check == nil {
			check = &mailDnsCheck{domain: target.Domain, kind: target.Kind}
		} else if check.kind == "custom" && target.Type == "TXT" && strings.HasPrefix(target.Owner, "_dmarc.") && check.Want != "" {
			target.Want = check.Want
		}
		check.Owner, check.Type, check.Want = target.Owner, target.Type, target.Want
		check.repairKind, check.repairPass = "", nil
		var finding MailDnsObservation
		switch {
		case target.repairKind != "":
			check.repairKind, check.repairPass = target.repairKind, &pass.Before
			finding = MailDnsObservation{Have: mailDnsValues(target.stored), State: "wrong", Reason: "hosted_drift"}
			if target.stored == nil {
				finding.State = "missing"
			}
		case target.Type == "TLSA" && target.Want == "":
			finding = MailDnsObservation{State: "by_design", Reason: "no_receiver"}
		case target.Kind == "custom" && target.Type == "TXT" && target.Want == "":
			finding = MailDnsObservation{State: "note", Reason: "customer_spf"}
		case reader == nil:
			// No configured authority or validator is never a passing answer.
			finding = MailDnsObservation{State: "by_design", Reason: "checks_unconfigured"}
		default:
			evidence := reader.ReadMailRecord(ctx, target.MailDnsQuestion)
			check.cacheGrace(self.Settings, now, evidence)
			finding = check.finding(now, evidence)
			if target.Kind == "custom" && target.Type == "TXT" && strings.HasPrefix(target.Owner, "_dmarc.") {
				judgeMailDmarc(check, &finding)
			}
			if finding.State == "bogus" && target.Kind != "custom" {
				self.Alarm("hosted_dnssec", true)
			}
			if finding.State == "missing" || finding.State == "wrong" {
				if check.key() {
					notify = true
				} else if target.Kind != "custom" {
					self.Alarm("edge_disagreement", false)
				}
			}
		}
		check.observe(self.Settings, now, finding)
		if check.persistent(self.Settings) {
			after[check.domain] = true
		}
		if next := check.nextCheck(self.Settings); next.Before(due) {
			due = next
		}
		observed[target.id()] = check
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	written := false
	server.Tx(ctx, func(tx server.PgTx) {
		written = false
		lockDnsZoneInTx(ctx, tx, root, networkId)
		tag := server.RaisePgResult(tx.Exec(ctx, `
			UPDATE network_dns_zone SET mail_records_due = CASE WHEN EXISTS (
				SELECT 1 FROM network_domain d WHERE d.network_id = $1 AND d.mail_poll_until > $5
			) THEN $6::timestamp ELSE $4::timestamp END WHERE network_id = $1 AND root = $2 AND version = $3
		`, networkId, root, snapshot.version, due, now, now.Add(self.Settings.PollInterval)))
		if tag.RowsAffected() == 0 {
			return
		}
		delegated := map[string]bool{}
		for _, check := range observed {
			if check.kind == "custom" {
				var verified bool
				server.Raise(tx.QueryRow(ctx, `
					SELECT EXISTS(SELECT 1 FROM network_domain WHERE network_id = $1 AND domain = $2 AND verify_time IS NOT NULL)
				`, networkId, check.domain).Scan(&verified))
				if !verified {
					continue
				}
				if check.applyGroup() == "delegate" {
					all, found := delegated[check.domain]
					delegated[check.domain] = (!found || all) && check.State == "ok"
				}
			}
			check.store(ctx, tx, networkId)
		}
		for domain, ok := range delegated {
			if ok {
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE network_domain SET mail_delegation_time=$3
					WHERE network_id=$1 AND domain=$2 AND verify_time IS NOT NULL
						AND mail_delegation IS NOT NULL AND mail_delegation_time IS NULL
				`, networkId, domain, now))
			}
		}
		for id, old := range snapshot.checks {
			_, active := delegated[old.domain]
			if observed[id] == nil && old.departTime == nil && (old.kind != "custom" || active) {
				server.RaisePgResult(tx.Exec(ctx, `
					DELETE FROM mail_dns_check WHERE network_id = $1 AND domain = $2 AND owner = $3 AND rrtype = $4
				`, networkId, id.domain, id.owner, id.rrtype))
			}
		}
		for domain := range after {
			if !before[domain] {
				mailDnsEvent(ctx, tx, networkId, "fault", nil)
			}
		}
		for domain := range before {
			if !after[domain] {
				mailDnsEvent(ctx, tx, networkId, "clear", nil)
			}
		}
		written = true
	}, server.TxReadCommitted)
	if written {
		for _, row := range observed {
			if row.kind == "custom" && row.Owner == "_dmarc."+row.domain+"." {
				if err := self.settleMailDmarc(ctx, networkId, root, row, now); err != nil {
					return err
				}
			}
		}
	}
	if written && notify {
		if err := self.KeyHint(ctx, networkId, now); err != nil {
			return err
		}
	}
	return nil
}

// Check strict DKIM alignment and the minimum enforcement level before accepting a policy.
func judgeMailDmarc(check *mailDnsCheck, finding *MailDnsObservation) {
	if finding.State != "wrong" && finding.State != "ok" || finding.Have == "" {
		return
	}
	current, err := parseMailDmarcPolicy(finding.Have)
	if err != nil {
		finding.State, finding.Reason = "wrong", "invalid_dmarc"
		return
	}
	minimum, err := parseMailDmarcPolicy(check.Want)
	if err != nil {
		return
	}
	weaker := current.raiseFloor(minimum)
	if current.tags["adkim"] != "s" || weaker {
		current.set("adkim", "s")
		finding.State, finding.Reason = "wrong", "strict_alignment"
	} else if current.tags["p"] == "none" {
		finding.State, finding.Reason = "note", "monitor_policy"
	} else {
		finding.State, finding.Reason = "ok", ""
	}
	check.Want = current.String()
}

// Retries retain the same cutoff. Two consecutive repair failures for a
// network warn once. Advancing to a different network begins a fresh count.
func (self *MailDnsPass) failedRepair(networkId server.Id) bool {
	if self.LastFailure == nil || *self.LastFailure != networkId {
		self.LastFailure = &networkId
		self.Warned = false
		return false
	}
	if self.Warned {
		return false
	}
	self.Warned = true
	return true
}

// Advance one bounded batch only when the schema and a DNS root are available.
func (self *MailDnsJob) Run(ctx context.Context, root string, pass *MailDnsPass, now time.Time) (*MailDnsPass, error) {
	if !server.SidecarMailDnsLinked() || root == "" {
		return nil, nil
	}
	root = dnsLabelRoot(root)
	if pass == nil {
		purgeMailPolicies(ctx, root, now, self.Settings.BatchSize)
		if err := removeDepartedMailDomains(ctx, root, now, self.Settings.BatchSize); err != nil {
			return nil, err
		}
		pass = &MailDnsPass{Before: now.UTC().Truncate(time.Microsecond)}
	}
	ids, backfill := self.candidates(ctx, root, pass)
	if len(ids) == 0 {
		if pass.Repair {
			return nil, nil
		}
		self.approvals(ctx, root, pass)
		pass.Repair = true
		return pass, nil
	}
	for _, networkId := range ids {
		if err := ctx.Err(); err != nil {
			return pass, err
		}
		if !pass.Repair {
			if err := syncMailPolicies(ctx, networkId, root, now); err != nil {
				return pass, err
			}
		}
		var err error
		if backfill || pass.Repair {
			err = self.write(ctx, networkId, root, pass, backfill, now)
		} else {
			err = self.check(ctx, networkId, root, pass, now)
		}
		if err != nil {
			if (backfill || pass.Repair) && pass.failedRepair(networkId) {
				self.Alarm("network_repair_failed", false)
			}
			return pass, err
		}
		pass.LastFailure = nil
		pass.Warned = false
	}
	return pass, nil
}
