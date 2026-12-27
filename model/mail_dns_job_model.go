// Check due mail records in batches and bound repairs across the networks in a pass.
package model

import (
	"context"
	"maps"
	"slices"
	"strconv"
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
	Before  time.Time       `json:"before"`
	Repair  bool            `json:"repair"`
	Allowed map[string]bool `json:"allowed,omitempty"`
	// The networks whose part of the pass failed and has not gone through since. No other network waits for one.
	Failures []*MailDnsFailure `json:"failures,omitempty"`
}

// How often in a row one network's part of a pass has failed.
type MailDnsFailure struct {
	NetworkId server.Id `json:"network_id"`
	Count     int       `json:"count"`
}

// Collect the reader, timing policy and notifications used by one worker.
type MailDnsJob struct {
	Settings *MailDnsSettings
	Reader   MailDnsReader
	Alarm    func(reason string, page bool)
	KeyHint  func(context.Context, server.Id, time.Time) error
	// Only the worker supplies the platform's inventory: public addresses for
	// strict custom domains, and which address families the routers have.
	Interfaces func(int) []server.ServicesMailInterface
	// what routerFamilies read, nil before
	families *mailDnsRouterFamilies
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

// Backfill missing networks first, then select due checks or repairs from the current pass. A network the pass has
// left is none of them. One that failed and is still tried comes first, as what was before it is done.
func (self *MailDnsJob) candidates(ctx context.Context, root string, pass *MailDnsPass) ([]server.Id, bool) {
	var ids []server.Id
	backfill := false
	left := pass.left(self.Settings)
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
				AND NOT network_id = ANY($3)
			ORDER BY network_id LIMIT $2
		`, root, self.Settings.BatchSize, left)
		if len(ids) > 0 {
			backfill = true
			return
		}
		if pass.Repair {
			read(`
				SELECT DISTINCT network_id FROM mail_dns_check
				WHERE repair_pass = $1 AND repair_kind IS NOT NULL AND NOT network_id = ANY($3)
				ORDER BY network_id LIMIT $2
			`, pass.Before, self.Settings.BatchSize, left)
		} else {
			read(`
				SELECT network_id FROM network_dns_zone WHERE root = $1 AND mail_records_due <= $2
					AND NOT network_id = ANY($4)
				ORDER BY mail_records_due, network_id LIMIT $3
			`, root, pass.Before, self.Settings.BatchSize, left)
		}
	})
	return ids, backfill
}

// Count distinct affected networks by repair kind before allowing a batch of writes. A blocked kind pages with its
// record and count, unless an operator released it. A network the pass left without a check may need any of the repairs,
// so each kind is held to its limit with those counted in.
func (self *MailDnsJob) approvals(ctx context.Context, root string, pass *MailDnsPass) {
	pass.Allowed = map[string]bool{}
	blocked := map[string]int{}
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
				pass.Allowed[kind] = !mailDnsRepairBlocked(self.Settings, count+len(pass.Failures), networks)
				if !pass.Allowed[kind] {
					blocked[kind] = count
				}
			}
		})
	})
	for _, kind := range slices.Sorted(maps.Keys(blocked)) {
		if takeMailDnsRelease(ctx, root, kind, blocked[kind]) {
			pass.Allowed[kind] = true
			continue
		}
		// the record and the count alone, never a network
		self.Alarm("repair_breaker "+kind+" "+strconv.Itoa(blocked[kind]), true)
	}
}

// The scanner and repair writer use separate transactions. The latter
// rebuilds the source set under the lock, so a concurrent disable wins. A
// write the database fails is this network's failed repair, as a refused one
// is, so the pass counts it and tries it again.
func (self *MailDnsJob) write(ctx context.Context, networkId server.Id, root string, pass *MailDnsPass, backfill bool, now time.Time) error {
	var err error
	server.HandleError(func() {
		err = self.writeNetwork(ctx, networkId, root, pass, backfill, now)
	}, func(raised error) {
		err = raised
	})
	return err
}

// One network's write and its bookkeeping, in one transaction.
func (self *MailDnsJob) writeNetwork(ctx context.Context, networkId server.Id, root string, pass *MailDnsPass, backfill bool, now time.Time) error {
	return dnsCatchRefusal(func() {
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
}

// A departure is complete only when every source confirms absence or
// the same complete replacement, without any old value left in the set.
func mailDnsRemoved(want string, evidence MailDnsEvidence) bool {
	if want == "" || len(evidence.Authorities) == 0 {
		return false
	}
	first := evidence.Authorities[0]
	switch first.State {
	case "missing":
		if first.Reason != "no_record" || first.Have != "" {
			return false
		}
	case "wrong":
		lines := strings.Split(first.Have, "\n")
		if first.Reason != "unexpected_value" || first.Have == "" ||
			slices.Contains(lines, "") || mailDnsCanonicalValues(lines) != first.Have {
			return false
		}
		for _, old := range strings.Split(want, "\n") {
			if old == "" || slices.Contains(lines, old) {
				return false
			}
		}
	default:
		return false
	}
	for _, answers := range [][]MailDnsObservation{evidence.Authorities, evidence.Validators[:]} {
		for _, answer := range answers {
			if answer.State != first.State || answer.Reason != first.Reason || answer.Have != first.Have {
				return false
			}
		}
	}
	return true
}

// Query public DNS only, without a live domain grant or any sender probe.
// Keep the original token and cutoff for managed withdrawal on day 90.
func (self *MailDnsJob) watchDepartures(ctx context.Context, snapshot *mailDnsSnapshot, reader MailDnsReader, now time.Time) {
	if reader == nil {
		return
	}
	for _, row := range snapshot.checks {
		if ctx.Err() != nil || !row.departure(self.Settings, now) {
			continue
		}
		var reverified bool
		server.Db(ctx, func(conn server.PgConn) {
			reverified = mailDnsReverified(ctx, conn, row.domain)
		})
		if reverified {
			continue
		}
		evidence := reader.ReadMailRecord(ctx, MailDnsQuestion{
			Kind: "custom", Domain: row.domain, Owner: row.Owner,
			Type: row.Type, Want: row.Want, Departed: true,
		})
		if ctx.Err() != nil || !mailDnsRemoved(row.Want, evidence) {
			continue
		}
		server.Tx(ctx, func(tx server.PgTx) {
			lockNetworkDomainInTx(ctx, tx, row.domain)
			if mailDnsReverified(ctx, tx, row.domain) {
				return
			}
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE mail_dns_check SET reason='delegation_removed', have='', last_check_time=$7
				WHERE network_id=$1 AND domain=$2 AND owner=$3 AND rrtype=$4
					AND kind='custom' AND depart_time=$5 AND want=$6 AND reason='remove_delegation'
			`, snapshot.networkId, row.domain, row.Owner, row.Type, row.departTime, row.Want, now))
		}, server.TxReadCommitted)
	}
}

// An unavailable check cannot replace an existing failure with a pass,
// change its retry history or renew a previously successful observation.
func (self *mailDnsCheck) recordFinding(settings *MailDnsSettings, now time.Time, finding MailDnsObservation) time.Time {
	if finding.State == "unreachable" {
		if self.firstFail != nil && self.State != "unreachable" {
			// Keep the failure clock, but never reuse an earlier missing
			// or misaligned policy as permission after a failed check.
			if self.kind == "custom" && strings.HasPrefix(self.Owner, "_dmarc.") && self.currentDmarc(self.lastCheck) {
				self.Reason = "dmarc_unavailable"
			}
			return now.Add(settings.FirstRetry)
		}
		if finding.Reason == "checks_unconfigured" || finding.Reason == "addresses_unavailable" {
			if self.firstFail == nil {
				self.State, self.Reason, self.lastCheck = finding.State, finding.Reason, now
				self.Have = ""
			}
			return now.Add(settings.FirstRetry)
		}
	}
	self.observe(settings, now, finding)
	return self.nextCheck(settings)
}

// Do not infer recovery from a partial lookup, even during cache grace.
// A single differing validator still cannot establish a new fault.
func (self *mailDnsCheck) checkEvidence(settings *MailDnsSettings, now time.Time, evidence MailDnsEvidence) MailDnsObservation {
	if self.firstFail != nil {
		// With no receiver online, a mail host or policy that failed before
		// was not tried again, so its failure stands.
		if len(evidence.Authorities) > 0 && evidence.Authorities[0].Reason == mailDnsNoReceiver && self.State == "wrong" &&
			(strings.HasPrefix(self.Reason, "mx_") || strings.HasPrefix(self.Reason, "policy_")) {
			return MailDnsObservation{State: "unreachable", Reason: "transport"}
		}
		for _, set := range [][]MailDnsObservation{evidence.Authorities, evidence.Validators[:]} {
			for _, observation := range set {
				if observation.State == "" || observation.State == "unreachable" {
					return MailDnsObservation{State: "unreachable", Reason: "transport"}
				}
			}
		}
	}
	self.cacheGrace(settings, now, evidence)
	return self.finding(now, evidence)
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
	snapshot.addCustomDomains(ctx, self)
	reader := self.readerForCheck()
	self.watchDepartures(ctx, snapshot, reader, now)
	due := now.Add(self.Settings.Daily)
	observed := map[mailDnsKey]*mailDnsCheck{}
	var outcomes mailDnsOutcomes
	before, after := map[string]bool{}, map[string]bool{}
	notify := false
	for _, check := range snapshot.checks {
		if check.departTime == nil && check.persistent(self.Settings) {
			before[check.domain] = true
		}
	}
	for _, target := range snapshot.targets {
		if _, done := observed[target.id()]; done || self.unrouted(target) {
			continue
		}
		check := snapshot.checks[target.id()]
		if check == nil || check.departTime != nil {
			check = snapshot.firstCheck(self.Settings, target, now)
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
		case target.absent != "":
			finding = MailDnsObservation{State: "by_design", Reason: target.absent}
		case target.Type == "TLSA" && target.Want == "":
			finding = MailDnsObservation{State: "by_design", Reason: "no_receiver"}
		case target.Kind == "custom" && target.Type == "TXT" && target.Want == "":
			finding = MailDnsObservation{State: "note", Reason: "customer_spf"}
		case target.Kind == "custom" && (target.Type == "A" || target.Type == "AAAA") && target.Want == "":
			finding = MailDnsObservation{State: "unreachable", Reason: "addresses_unavailable"}
		case reader == nil:
			finding = MailDnsObservation{State: "unreachable", Reason: "checks_unconfigured"}
		default:
			evidence := reader.ReadMailRecord(ctx, target.MailDnsQuestion)
			finding = check.checkEvidence(self.Settings, now, evidence)
			if target.Kind == "custom" && strings.HasPrefix(target.Owner, "_dmarc.") {
				self.checkDmarcObservation(ctx, reader, target, check, evidence, &finding)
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
		outcomes.add(check, finding)
		next := check.recordFinding(self.Settings, now, finding)
		if check.persistent(self.Settings) {
			after[check.domain] = true
		}
		if next.Before(due) {
			due = next
		}
		observed[target.id()] = check
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if snapshot.addresses != snapshot.publicAddresses(self) {
		return ErrMailDnsPending
	}
	written := false
	server.Tx(ctx, func(tx server.PgTx) {
		written = false
		if !slices.EqualFunc(snapshot.domains, snapshot.customScopes(ctx, tx, true), sameMailDnsScope) {
			return
		}
		if !outcomes.current(ctx, tx, networkId, now) {
			return
		}
		tag := server.RaisePgResult(tx.Exec(ctx, `
			UPDATE network_dns_zone SET mail_records_due = CASE WHEN EXISTS (
				SELECT 1 FROM network_domain d WHERE d.network_id = $1 AND d.mail_poll_until > $5
			) THEN $6::timestamp ELSE $4::timestamp END WHERE network_id = $1 AND root = $2 AND version = $3
		`, networkId, root, snapshot.version, due, now, now.Add(self.Settings.PollInterval)))
		if tag.RowsAffected() == 0 {
			return
		}
		delegated := map[string]bool{}
		for _, domain := range snapshot.domains {
			if !domain.invalid && domain.mode == "cname" && len(snapshot.selectors[domain.domain]) == 0 {
				// The other policy records cannot vouch for a missing selector.
				delegated[domain.domain] = false
			}
		}
		for _, check := range observed {
			if check.kind == "custom" {
				if check.applyGroup() == "delegate" {
					all, found := delegated[check.domain]
					delegated[check.domain] = (!found || all) && check.State == "ok"
				}
			}
			check.store(ctx, tx, networkId)
		}
		outcomes.store(ctx, tx, networkId, now)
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
			if !after[domain] && !slices.ContainsFunc(snapshot.domains, func(row mailDnsScope) bool {
				return row.domain == domain && row.invalid
			}) {
				mailDnsEvent(ctx, tx, networkId, "clear", nil)
			}
		}
		written = true
	}, server.TxReadCommitted)
	if written {
		for _, row := range observed {
			if row.kind == "custom" && row.State != "unreachable" && row.lastCheck.Equal(now) && row.Owner == "_dmarc."+row.domain+"." {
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
	if finding.State != "wrong" && finding.State != "ok" || finding.Have == "" ||
		finding.Reason != "" && finding.Reason != "unexpected_value" {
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
		if weaker {
			finding.Reason = "dmarc_weakened"
		}
	} else if current.tags["p"] == "none" {
		finding.State, finding.Reason = "note", "monitor_policy"
	} else {
		finding.State, finding.Reason = "ok", ""
	}
	check.Want = current.String()
}

// Counts a failure of the network's part and answers whether it is the second in a row, the one a repair warns at:
// once, however often the same pass tries it again.
func (self *MailDnsPass) failedRepair(networkId server.Id) bool {
	return self.failed(networkId) == 2
}

// Counts a failure of the network's part: how many in a row it has now.
func (self *MailDnsPass) failed(networkId server.Id) int {
	for _, failure := range self.Failures {
		if failure.NetworkId == networkId {
			failure.Count++
			return failure.Count
		}
	}
	self.Failures = append(self.Failures, &MailDnsFailure{NetworkId: networkId, Count: 1})
	return 1
}

// Whether the pass counts a failure of the network's part.
func (self *MailDnsPass) counts(networkId server.Id) bool {
	return slices.ContainsFunc(self.Failures, func(failure *MailDnsFailure) bool { return failure.NetworkId == networkId })
}

// The network's part went through.
func (self *MailDnsPass) passed(networkId server.Id) {
	self.Failures = slices.DeleteFunc(self.Failures, func(failure *MailDnsFailure) bool { return failure.NetworkId == networkId })
}

// The networks that have failed as often as a pass tries one.
func (self *MailDnsPass) left(settings *MailDnsSettings) []server.Id {
	ids := []server.Id{}
	for _, failure := range self.Failures {
		if settings.NetworkTries <= failure.Count {
			ids = append(ids, failure.NetworkId)
		}
	}
	return ids
}

// Ends the checks: only the networks the pass left without one still count, since every other is no longer due.
func (self *MailDnsPass) endChecks(settings *MailDnsSettings) {
	self.Failures = slices.DeleteFunc(self.Failures, func(failure *MailDnsFailure) bool { return failure.Count < settings.NetworkTries })
}

// One network's part of the pass. What the database raises in it is that network's failure, as in write.
func (self *MailDnsJob) advance(ctx context.Context, networkId server.Id, root string, pass *MailDnsPass, backfill bool, now time.Time) error {
	var err error
	server.HandleError(func() {
		if !pass.Repair {
			if err = syncMailPolicies(ctx, networkId, root, now); err != nil {
				return
			}
		}
		if backfill || pass.Repair {
			err = self.write(ctx, networkId, root, pass, backfill, now)
		} else {
			err = self.check(ctx, networkId, root, pass, now)
		}
	}, func(raised error) {
		err = raised
	})
	return err
}

// Has the network the pass left checked again within the first retry's wait. A check that is still due waits as long, so
// that the passes until then do not begin with it. Where the zone's row takes no write, which may be what failed the
// check itself, the next pass begins with it: raised out of the run, the error would lose the pass's count of the
// network's failures, and every other would wait for it.
func (self *MailDnsJob) leave(ctx context.Context, networkId server.Id, root string, pass *MailDnsPass, now time.Time) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_dns_zone SET mail_records_due = CASE
					WHEN mail_records_due <= $3 THEN $4::timestamp ELSE least(mail_records_due, $4::timestamp) END
				WHERE network_id = $1 AND root = $2 AND mail_records_due IS NOT NULL
			`, networkId, root, pass.Before, now.Add(self.Settings.FirstRetry)))
		}, server.TxReadCommitted)
	})
}

// Advance one bounded batch only when the schema and a DNS root are available.
//
// A network whose part fails holds back no other: the batch goes on, and the failure is answered at its end, for the
// worker to wait before the next. The pass tries that network again NetworkTries times in all, then goes on without it,
// and its next check asks for the same repair. Past FailedNetworks at once the fault is not one network's, and the pass
// keeps its place until it ends, so that it never counts a fleet it has not checked.
func (self *MailDnsJob) Run(ctx context.Context, root string, pass *MailDnsPass, now time.Time) (*MailDnsPass, error) {
	if !server.SidecarMailDnsLinked() || root == "" {
		return nil, nil
	}
	root = dnsLabelRoot(root)
	if pass == nil {
		if err := purgeMailPolicies(ctx, root, now, self.Settings.BatchSize); err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			// one former domain's, which the next pass takes up again: neither the others nor any network waits for it
			glog.Errorf("[maildns] the policy host of a departed domain is not removed: %v\n", err)
		}
		if err := removeDepartedMailDomains(ctx, root, now, self.Settings.BatchSize); err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			// one former domain's, which the next pass takes up again: the networks' own records do not wait for it
			glog.Errorf("[maildns] the managed policy of a departed domain is not withdrawn: %v\n", err)
		}
		self.removeOldObservations(ctx, now)
		pass = &MailDnsPass{Before: now.UTC().Truncate(time.Microsecond)}
	}
	ids, backfill := self.candidates(ctx, root, pass)
	if len(ids) == 0 {
		if pass.Repair {
			return nil, nil
		}
		pass.endChecks(self.Settings)
		self.approvals(ctx, root, pass)
		pass.Repair = true
		return pass, nil
	}
	var returnErr error
	for _, networkId := range ids {
		if err := ctx.Err(); err != nil {
			return pass, err
		}
		err := self.advance(ctx, networkId, root, pass, backfill, now)
		if err == nil {
			pass.passed(networkId)
			continue
		}
		// a worker that is stopping has failed no repair
		if ctx.Err() != nil {
			return pass, err
		}
		if !pass.counts(networkId) && self.Settings.FailedNetworks <= len(pass.Failures) {
			return pass, err
		}
		if returnErr == nil {
			returnErr = err
		}
		warn := pass.failedRepair(networkId)
		if warn && (backfill || pass.Repair) {
			self.Alarm("network_repair_failed", false)
		}
		if slices.Contains(pass.left(self.Settings), networkId) {
			self.leave(ctx, networkId, root, pass, now)
		}
	}
	return pass, returnErr
}
