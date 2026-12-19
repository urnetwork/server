// A program has one admission transaction per UTC day. The per-program lock
// serializes the daily cap with manual admissions. Row locks let a leave or
// account deletion in progress win without blocking the draw.
package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/urnetwork/server"
)

// Only aggregate counts and a digest leave the job. In dry_run the counts
// describe the draw that would have been made.
type EarlyAccessRun struct {
	Program  string `json:"program"`
	Date     string `json:"date"`
	Mode     string `json:"mode"`
	Paused   bool   `json:"paused"`
	Members  int    `json:"members"`
	Fifo     int    `json:"daily_fifo"`
	Random   int    `json:"daily_random"`
	Manual   int    `json:"manual"`
	Finished bool   `json:"already_finished"`
	Digest   string `json:"digest,omitempty"`
}

// A plan to change a network row. Request times bind a preview to the
// specific requests, including a later rejoin by the same network.
type earlyAccessSelection struct {
	NetworkId   server.Id
	RequestTime time.Time
	Path        string
}

// Match HasAnyAuthMethod for the personal owner or any live team Owner.
// A team's synthetic owner cannot sign in. Only MG6 builds have memberships.
// Append the deadline parameter after the caller's own SQL arguments.
func earlyAccessEligibleNetworkSql(now time.Time, args []any) (string, []any) {
	owners := `SELECT n.admin_user_id AS owner_id`
	if server.SidecarMg6Linked() {
		args = append(args, now.UTC())
		owners += fmt.Sprintf(`
            WHERE NOT EXISTS (SELECT 1 FROM network_team WHERE network_id=n.network_id)
            UNION ALL
            SELECT m.user_id FROM network_member m JOIN network_team USING(network_id)
            WHERE m.network_id=n.network_id AND m.role='owner' AND NOT m.pending
                AND (m.reauth_deadline IS NULL OR $%d<m.reauth_deadline)`, len(args))
	}
	return `NOT EXISTS (SELECT 1 FROM lag_guest WHERE network_id=n.network_id)
        AND EXISTS (SELECT 1 FROM (` + owners + `) owners
            WHERE EXISTS (SELECT 1 FROM network_user_auth_password WHERE user_id=owners.owner_id)
               OR EXISTS (SELECT 1 FROM network_user_auth_sso WHERE user_id=owners.owner_id)
               OR EXISTS (SELECT 1 FROM network_user_auth_wallet WHERE user_id=owners.owner_id)
               OR EXISTS (SELECT 1 FROM network_user_auth_seedphrase WHERE user_id=owners.owner_id)
        )`, args
}

// The deterministic digest binds the proposed change and the config used.
func earlyAccessDigest(values ...any) string {
	data, err := json.Marshal(values)
	server.Raise(err)
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

// A scheduled run uses today's date only. It never backfills earlier days.
func AdmitEarlyAccessDay(ctx context.Context, program string, now time.Time) (*EarlyAccessRun, error) {
	return runEarlyAccessDay(ctx, program, now, true, "")
}

// A manual run with no expected digest is a read-only preview. The operator
// can commit only the unchanged draw for that day.
func ReviewEarlyAccessDay(ctx context.Context, program string, now time.Time, expect string) (*EarlyAccessRun, error) {
	return runEarlyAccessDay(ctx, program, now, false, expect)
}

// An unchanged unfinished day continues with the remaining places. All
// selected requests and the finished counts commit in the same transaction.
func runEarlyAccessDay(ctx context.Context, program string, now time.Time, scheduled bool, expect string) (*EarlyAccessRun, error) {
	config := EarlyAccess().Program(program)
	if config == nil || (!scheduled && !config.Open()) {
		return nil, ErrEarlyAccessProgramClosed
	}
	now = now.UTC()
	date := now.Format(time.DateOnly)
	preview := !scheduled && expect == ""
	var options []any
	if preview {
		options = append(options, server.OptReadOnly())
	} else {
		// Read the latest pause, queue and capacity after the program lock.
		options = append(options, server.TxReadCommitted)
	}
	var result *EarlyAccessRun
	var decisionErr error
	var admissions []*NetworkEarlyAccess
	server.Tx(ctx, func(tx server.PgTx) {
		decisionErr = nil
		admissions = nil
		result = &EarlyAccessRun{Program: program, Date: date, Mode: config.Mode}
		if !preview {
			lockEarlyAccessProgramInTx(ctx, tx, program)
		}
		insertRun := func() {
			server.RaisePgResult(tx.Exec(ctx, `
                INSERT INTO early_access_run(program,run_date,mode,config_digest,start_time)
                VALUES ($1,$2::text::date,$3,$4,$5)
                ON CONFLICT (program,run_date) DO NOTHING
            `, program, date, config.Mode, config.Digest(), now))
		}
		if scheduled {
			insertRun()
		}
		readRun := `SELECT finish_time IS NOT NULL,admitted_fifo_count,admitted_random_count,admitted_manual_count
            FROM early_access_run WHERE program=$1 AND run_date=$2::text::date`
		if !preview {
			readRun += " FOR UPDATE"
		}
		err := tx.QueryRow(ctx, readRun, program, date).Scan(&result.Finished, &result.Fifo, &result.Random, &result.Manual)
		if !errors.Is(err, pgx.ErrNoRows) {
			server.Raise(err)
		}
		if result.Finished {
			if expect != "" {
				decisionErr = ErrEarlyAccessStaleDigest
			}
			return
		}
		result.Members = earlyAccessMembersInTx(ctx, tx, program)
		pause := GetEarlyAccessPauseInTx(ctx, tx, program)
		result.Paused = pause.Paused || config.MaxMembers <= result.Members
		// An interrupted run may have committed rows before it updated counts.
		var fifo, random int
		server.Raise(tx.QueryRow(ctx, `SELECT
            count(*) FILTER (WHERE admit_path='daily_fifo'),
            count(*) FILTER (WHERE admit_path='daily_random')
            FROM network_early_access WHERE program=$1 AND admit_run_date=$2::text::date`, program, date).Scan(&fifo, &random))
		result.Fifo = max(fifo, result.Fifo)
		result.Random = max(random, result.Random)
		remaining := min(config.MaxMembers-result.Members, config.DailyAdmit-result.Fifo-result.Random)
		if result.Paused {
			remaining = 0
		}
		selections := []earlyAccessSelection{}
		fifoIds := []server.Id{}
		take := func(path string, limit int) {
			if limit <= 0 {
				return
			}
			query := `SELECT a.network_id,a.request_time FROM network_early_access a
                JOIN network n USING (network_id)
                WHERE a.program=$1 AND a.state='waitlisted'`
			args := []any{program, limit}
			var order string
			if path == EarlyAccessAdmitPathDailyFifo {
				order = " ORDER BY a.request_time,a.network_id"
			} else {
				// ExperimentBucket's bytes (id, zero, date). Order by the full
				// hash so bucket collisions cannot favor older network ids.
				query += ` AND NOT (a.network_id=ANY($3::uuid[]))`
				order = ` ORDER BY sha256(uuid_send(a.network_id) || decode('00','hex') || convert_to($4,'UTF8')),a.network_id`
				args = append(args, fifoIds, date)
			}
			eligibility, args := earlyAccessEligibleNetworkSql(now, args)
			query += " AND " + eligibility + order + " LIMIT $2"
			if !preview {
				query += " FOR UPDATE OF a,n SKIP LOCKED"
			}
			rows, err := tx.Query(ctx, query, args...)
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					choice := earlyAccessSelection{Path: path}
					server.Raise(rows.Scan(&choice.NetworkId, &choice.RequestTime))
					selections = append(selections, choice)
					if path == EarlyAccessAdmitPathDailyFifo {
						fifoIds = append(fifoIds, choice.NetworkId)
						result.Fifo++
					} else {
						result.Random++
					}
				}
			})
		}
		// Round the first-come quota down. Any fractional place goes to the draw.
		firstCome := config.DailyAdmit * (earlyAccessBasisPointsWhole - config.RandomShareBps) / earlyAccessBasisPointsWhole
		take(EarlyAccessAdmitPathDailyFifo, min(remaining, firstCome-result.Fifo))
		take(EarlyAccessAdmitPathDailyRandom, remaining-len(selections))
		result.Digest = earlyAccessDigest(config.Digest(), result, pause, selections)
		if preview {
			return
		}
		if !scheduled {
			if expect != result.Digest {
				decisionErr = ErrEarlyAccessStaleDigest
				return
			}
			insertRun()
		}
		if config.Admits() {
			for _, choice := range selections {
				access, admitted, err := admitNetworkEarlyAccessInTx(ctx, tx, choice.NetworkId, program, choice.Path, now, now)
				server.Raise(err)
				if !admitted {
					panic("locked early access request changed")
				}
				admissions = append(admissions, access)
			}
		}
		server.RaisePgResult(tx.Exec(ctx, `
            UPDATE early_access_run SET admitted_fifo_count=$3,admitted_random_count=$4,
                mode=$5,config_digest=$6,finish_time=$7
            WHERE program=$1 AND run_date=$2::text::date
        `, program, date, result.Fifo, result.Random, config.Mode, config.Digest(), now))
	}, options...)
	if !preview && decisionErr == nil && !result.Finished {
		for _, access := range admissions {
			recordEarlyAccessAdmission(access)
		}
		updateEarlyAccessWaiting(ctx, program)
	}
	return result, decisionErr
}

// The operator must review a new plan after any change to a proposed action.
var ErrEarlyAccessStaleDigest = errors.New("early access: digest mismatch, preview again")
