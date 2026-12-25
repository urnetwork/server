// The reads of the latency split (subnet_latency_split.go): the valid rows of
// the newest drained reliability block with the connect latency and measured
// throughput of each provider's connection on the row's hash, and each
// provider's newest successful URL probe tcp times. Both are bounded by the
// caller's deadline and write nothing.
package model

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The newest drained reliability block, false before the first drain.
func readSubnetLatencyDrainedBlock(ctx context.Context) (blockNumber int64, ok bool, returnErr error) {
	returnErr = server.HandleError1(func() error {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`SELECT max_drained_block FROM client_reliability_rollup WHERE singleton_id = 1`,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&blockNumber))
					ok = true
				}
			})
		}, server.OptNoRetry())
		return nil
	}, func(err error) error {
		return err
	})
	return
}

// The valid rows of a block, each with the provider's newest connect latency
// and newest measured throughput on the row's hash: each from the newest of its
// connections there, open now or closed since the block began, that has one.
// A provider can hold several connections on one hash (two transports, or one
// opened before the other closed), and the connect service tests the latency
// of some only (connect/transport.go: an H3 connection, or an H1 connection
// below transport version 2, is never tested), so the newest connection alone
// would miss a test the provider has. A connection closed since the block
// began served the block; a closed connection keeps no row (it is deleted
// as it closes), so only a connection open now answers, and an earlier
// release's closed rows until the reaper's next run.
func readSubnetLatencyBlockRows(ctx context.Context, blockNumber int64) (rows []subnetLatencyBlockRow, returnErr error) {
	rows = []subnetLatencyBlockRow{}
	returnErr = server.HandleError1(func() error {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
				SELECT
					client_reliability.client_id,
					client_reliability.network_id,
					client_reliability.client_address_hash,
					GREATEST(client_reliability.send_byte_count, client_reliability.receive_byte_count),
					latency.latency_ms,
					speed.bytes_per_second,
					client_reliability.latency_share_ppb
				FROM client_reliability
				LEFT JOIN LATERAL (
					SELECT network_client_latency.latency_ms
					FROM network_client_connection
					INNER JOIN network_client_latency ON
						network_client_latency.connection_id = network_client_connection.connection_id
					WHERE
						network_client_connection.client_id = client_reliability.client_id AND
						network_client_connection.client_address_hash = client_reliability.client_address_hash AND
						(network_client_connection.connected = true OR $2 <= network_client_connection.disconnect_time)
					ORDER BY network_client_connection.connect_time DESC
					LIMIT 1
				) latency ON true
				LEFT JOIN LATERAL (
					SELECT network_client_speed.bytes_per_second
					FROM network_client_connection
					INNER JOIN network_client_speed ON
						network_client_speed.connection_id = network_client_connection.connection_id
					WHERE
						network_client_connection.client_id = client_reliability.client_id AND
						network_client_connection.client_address_hash = client_reliability.client_address_hash AND
						(network_client_connection.connected = true OR $2 <= network_client_connection.disconnect_time)
					ORDER BY network_client_connection.connect_time DESC
					LIMIT 1
				) speed ON true
				WHERE
					client_reliability.valid = true AND
					client_reliability.block_number = $1
				`,
				blockNumber,
				reliabilityBlockTime(blockNumber),
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var row subnetLatencyBlockRow
					var latencyMillis *int64
					var bytesPerSecond *int64
					server.Raise(result.Scan(
						&row.clientId,
						&row.networkId,
						&row.clientAddressHash,
						&row.byteCount,
						&latencyMillis,
						&bytesPerSecond,
						&row.storedSharePpb,
					))
					if latencyMillis != nil {
						connectMillis := float64(*latencyMillis)
						row.connectMillis = &connectMillis
					}
					if bytesPerSecond != nil && 0 < *bytesPerSecond {
						row.capacityBytesPerSecond = float64(*bytesPerSecond)
					}
					rows = append(rows, row)
				}
			})
		}, server.OptNoRetry())
		return nil
	}, func(err error) error {
		return err
	})
	return
}

// Each provider's URL latency: the median of its newest successful URL probe
// tcp times, at most UrlRunCount of them, from the runs measured in the
// UrlRunMaxAge before now. A run counts when it had a success and reported a
// positive tcp time. The window is read once and each provider's newest runs
// are kept in memory, so no sort runs in the database.
func readSubnetLatencyUrlTcpMillis(ctx context.Context, now time.Time, settings *SubnetLatencySplitSettings) (urlTcpMillis map[server.Id]float64, returnErr error) {
	urlTcpMillis = map[server.Id]float64{}
	if settings.UrlRunCount <= 0 || settings.UrlRunMaxAge <= 0 {
		return
	}
	type run struct {
		measuredAt time.Time
		tcpMillis  float64
	}
	clientIdRuns := map[server.Id][]run{}
	returnErr = server.HandleError1(func() error {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
				SELECT
					client_id,
					measured_at,
					(url_probe_evidence->>'tcp_ms')::float8
				FROM provider_egress_health_history
				WHERE
					$1 <= measured_at AND
					measured_at <= $2 AND
					url_probe = true AND
					0 < ok_count AND
					jsonb_typeof(url_probe_evidence->'tcp_ms') = 'number'
				`,
				now.Add(-settings.UrlRunMaxAge).UTC(),
				now.UTC(),
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					var r run
					server.Raise(result.Scan(&clientId, &r.measuredAt, &r.tcpMillis))
					if r.tcpMillis <= 0 {
						continue
					}
					runs := clientIdRuns[clientId]
					// keep the newest UrlRunCount, newest first
					position := len(runs)
					for 0 < position && runs[position-1].measuredAt.Before(r.measuredAt) {
						position -= 1
					}
					if settings.UrlRunCount <= position {
						continue
					}
					runs = append(runs, run{})
					copy(runs[position+1:], runs[position:])
					runs[position] = r
					if settings.UrlRunCount < len(runs) {
						runs = runs[:settings.UrlRunCount]
					}
					clientIdRuns[clientId] = runs
				}
			})
		}, server.OptNoRetry())
		return nil
	}, func(err error) error {
		return err
	})
	if returnErr != nil {
		return
	}
	for clientId, runs := range clientIdRuns {
		values := make([]float64, 0, len(runs))
		for _, r := range runs {
			values = append(values, r.tcpMillis)
		}
		if median, ok := subnetLatencyMedian(values); ok {
			urlTcpMillis[clientId] = median
		}
	}
	return
}

// Each provider's URL probe outcomes in the window: its successes and its
// outcomes, for the success ratio the A/B compares its arms by.
func readSubnetLatencyUrlOutcomes(ctx context.Context, now time.Time, settings *SubnetLatencySplitSettings) (okCounts map[server.Id]int64, totalCounts map[server.Id]int64, returnErr error) {
	okCounts = map[server.Id]int64{}
	totalCounts = map[server.Id]int64{}
	if settings.UrlRunMaxAge <= 0 {
		return
	}
	returnErr = server.HandleError1(func() error {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
				SELECT client_id, SUM(ok_count), SUM(total_count)
				FROM provider_egress_health_history
				WHERE
					$1 <= measured_at AND
					measured_at <= $2 AND
					url_probe = true
				GROUP BY client_id
				`,
				now.Add(-settings.UrlRunMaxAge).UTC(),
				now.UTC(),
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					var okCount, totalCount int64
					server.Raise(result.Scan(&clientId, &okCount, &totalCount))
					okCounts[clientId] = okCount
					totalCounts[clientId] = totalCount
				}
			})
		}, server.OptNoRetry())
		return nil
	}, func(err error) error {
		return err
	})
	return
}
