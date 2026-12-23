package model

// The post-quantum server keys of the platform's fronts (G2; server
// platform_auth_schema.go, platformauth, connect PLATFORM-AUTH.md).
//
// The issuer inserts one row per key it makes, and never changes or deletes
// one: the table is also the issue log the watch reads. A row's seed is
// sealed under the vault's wrapping secret for its host (platformauth), so a
// copy of the table alone yields no key.
//
// A front reads its host's newest key in date, off any connection's path.

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// How a key was issued: by the issuer's daily schedule, or by hand.
const (
	PlatformAuthScheduleDaily  = "daily"
	PlatformAuthScheduleManual = "manual"
)

// One issued key.
type PlatformAuthServerKey struct {
	CertificateHash []byte
	// the front host the key is for, by its inventory name
	Host        string
	Purpose     int
	IssuerKeyId []byte
	NotBefore   time.Time
	NotAfter    time.Time
	IssueTime   time.Time
	// the host of the process that issued it
	IssuerHost string
	// PlatformAuthSchedule...
	Schedule    string
	Certificate []byte
	WrappedSeed []byte
}

// Records an issued key.
func InsertPlatformAuthServerKey(ctx context.Context, key *PlatformAuthServerKey) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO platform_auth_server_key (
					certificate_hash,
					host,
					purpose,
					issuer_key_id,
					not_before,
					not_after,
					issue_time,
					issuer_host,
					schedule,
					certificate,
					wrapped_seed
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			`,
			key.CertificateHash,
			key.Host,
			key.Purpose,
			key.IssuerKeyId,
			key.NotBefore.UTC(),
			key.NotAfter.UTC(),
			key.IssueTime.UTC(),
			key.IssuerHost,
			key.Schedule,
			key.Certificate,
			key.WrappedSeed,
		))
	})
}

// The newest key of a purpose for host whose dates hold at, nil when none.
func GetPlatformAuthServerKey(ctx context.Context, host string, purpose int, at time.Time) *PlatformAuthServerKey {
	var key *PlatformAuthServerKey
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					certificate_hash,
					host,
					purpose,
					issuer_key_id,
					not_before,
					not_after,
					issue_time,
					issuer_host,
					schedule,
					certificate,
					wrapped_seed
				FROM platform_auth_server_key
				WHERE
					host = $1 AND
					purpose = $2 AND
					not_before <= $3 AND
					$3 < not_after
				ORDER BY not_before DESC
				LIMIT 1
			`,
			host,
			purpose,
			at.UTC(),
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				key = &PlatformAuthServerKey{}
				server.Raise(result.Scan(
					&key.CertificateHash,
					&key.Host,
					&key.Purpose,
					&key.IssuerKeyId,
					&key.NotBefore,
					&key.NotAfter,
					&key.IssueTime,
					&key.IssuerHost,
					&key.Schedule,
					&key.Certificate,
					&key.WrappedSeed,
				))
			}
		})
	})
	return key
}

// One issue as the watch reads it: no certificate and no seed.
type PlatformAuthIssue struct {
	Host       string
	Purpose    int
	NotAfter   time.Time
	IssueTime  time.Time
	IssuerHost string
	Schedule   string
}

// The issues at or after since, oldest first.
func GetPlatformAuthIssues(ctx context.Context, since time.Time) []*PlatformAuthIssue {
	issues := []*PlatformAuthIssue{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					host,
					purpose,
					not_after,
					issue_time,
					issuer_host,
					schedule
				FROM platform_auth_server_key
				WHERE issue_time >= $1
				ORDER BY issue_time
			`,
			since.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				issue := &PlatformAuthIssue{}
				server.Raise(result.Scan(
					&issue.Host,
					&issue.Purpose,
					&issue.NotAfter,
					&issue.IssueTime,
					&issue.IssuerHost,
					&issue.Schedule,
				))
				issues = append(issues, issue)
			}
		})
	})
	return issues
}

// The latest end of each host's keys of a purpose, by host: how long each
// host's fronts have a key in date.
func GetPlatformAuthHostKeyEnds(ctx context.Context, purpose int) map[string]time.Time {
	hostEnds := map[string]time.Time{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT host, MAX(not_after)
				FROM platform_auth_server_key
				WHERE purpose = $1
				GROUP BY host
			`,
			purpose,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var host string
				var end time.Time
				server.Raise(result.Scan(&host, &end))
				hostEnds[host] = end
			}
		})
	})
	return hostEnds
}

// The certificates of host's keys of a purpose whose dates hold at, newest
// first, at most limit: the extender directory signer's certificates a hello
// hands to a client with post quantum on (G8), since a record signed under any
// of them may still be valid. No seed is read.
func GetPlatformAuthCertificates(ctx context.Context, host string, purpose int, at time.Time, limit int) [][]byte {
	certificates := [][]byte{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT certificate
				FROM platform_auth_server_key
				WHERE
					host = $1 AND
					purpose = $2 AND
					not_before <= $3 AND
					$3 < not_after
				ORDER BY not_before DESC
				LIMIT $4
			`,
			host,
			purpose,
			at.UTC(),
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var certificate []byte
				server.Raise(result.Scan(&certificate))
				certificates = append(certificates, certificate)
			}
		})
	})
	return certificates
}
