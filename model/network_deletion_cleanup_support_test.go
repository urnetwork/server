//go:build sidecar_pending

package model

import (
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// One entry of member in networkId, with a message, a reply, a follow-up, a file, a log and a replay key: every place
// that holds what somebody wrote or sent. A nil member is a device's error report.
func addDeletedNetworkSupportEntry(t testing.TB, networkId server.Id, memberId *server.Id) (entryId int64) {
	t.Helper()
	ctx := t.Context()
	server.Tx(ctx, func(tx server.PgTx) {
		senderId := server.NewId()
		server.Raise(tx.QueryRow(ctx, `
			INSERT INTO feedback_entry (entry_id, product, network_id, member_id, sender_sidecar_id, sender_tagged, sender_person,
				tier, body, disclosure, status, seq, create_time, update_time)
			VALUES (nextval('feedback_entry_id_seq'), 'urnetwork', $1, $2, $3, false, true, 'human', 'synthetic message', 1, 'received', 2, now(), now())
			RETURNING entry_id
		`, networkId, memberId, senderId).Scan(&entryId))
		var threadSeq *int64
		if memberId != nil {
			threadSeq = &entryId
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO feedback_thread (product, member_id, thread_seq) VALUES ('urnetwork', $1, $2)
				ON CONFLICT (product, member_id) DO UPDATE SET thread_seq = EXCLUDED.thread_seq
			`, memberId, threadSeq))
		}
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO feedback_event (entry_id, seq, product, member_id, thread_seq, event_type, status, final, by_role, body, note, create_time)
			VALUES ($1, 2, 'urnetwork', $2, $3, 'note', 'received', false, 'support', 'synthetic follow-up', 'synthetic reply', now())
		`, entryId, memberId, threadSeq))
		for _, kind := range []string{"file", "bundle"} {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO feedback_attachment (entry_id, attachment_key, seq, attachment_kind, content_type, byte_count, sha256, blob_key, create_time)
				VALUES ($1, $2, 2, $2, 'text/plain', 1, 'synthetic', $3, now())
			`, entryId, kind, fmt.Sprintf("synthetic/%d/%s", entryId, kind)))
		}
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO feedback_coalesced_ref (sender_sidecar_id, client_ref, entry_id, seq, create_time) VALUES ($1, 'synthetic', $2, 2, now())
		`, senderId, entryId))
	})
	return
}

// How many rows the support tables hold of the entry.
func countDeletedNetworkSupportRows(t testing.TB, entryId int64) (count int64) {
	t.Helper()
	ctx := t.Context()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM feedback_entry WHERE entry_id = $1) + (SELECT count(*) FROM feedback_event WHERE entry_id = $1) +
				(SELECT count(*) FROM feedback_attachment WHERE entry_id = $1) + (SELECT count(*) FROM feedback_coalesced_ref WHERE entry_id = $1)
		`, entryId).Scan(&count))
	})
	return
}

// The rows that addDeletedNetworkSupportEntry writes for one entry.
const deletedNetworkSupportRowCount = int64(5)

// The keys the feedback service's sweep removes from the bucket now.
func countDeletedNetworkSupportBlobsDue(t testing.TB) (count int64) {
	t.Helper()
	ctx := t.Context()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM feedback_blob_cleanup WHERE NOT uploading AND due_time <= $1`, server.NowUtc().Add(time.Second)).Scan(&count))
	})
	return
}

// The privacy page says that feedback and its logs go with the account at once. What somebody wrote to support goes the
// same way: from their own network, and from the Teams they were in. Other people's entries and a Team's error reports stay.
func TestDeletedAccountTakesItsSupportConversation(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultDeletedNetworkCleanupSettings()
		settings.RowBatchCount = 1
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-support-"+server.NewId().String()[24:])
		team := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-team-"+server.NewId().String()[24:])
		memberId, otherMemberId := server.NewId(), server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_member (member_id, network_id, user_id, role) VALUES ($1, $2, $3, 'member')`, memberId, team.NetworkId, fixture.UserId))
		})
		gone := []int64{
			addDeletedNetworkSupportEntry(t, fixture.NetworkId, &fixture.UserId),
			addDeletedNetworkSupportEntry(t, fixture.NetworkId, &fixture.UserId),
			addDeletedNetworkSupportEntry(t, fixture.NetworkId, nil),
			addDeletedNetworkSupportEntry(t, team.NetworkId, &memberId),
		}
		kept := []int64{
			addDeletedNetworkSupportEntry(t, team.NetworkId, &otherMemberId),
			addDeletedNetworkSupportEntry(t, team.NetworkId, nil),
		}

		deletedNetwork := removeDeletedNetworkFixture(t, fixture)
		// the task's arguments are all the cleanup knows of the memberships, which are gone
		result := RemoveDeletedNetworkData(ctx, deletedNetwork, server.NowUtc(), settings)
		connect.AssertEqual(t, result.RowCounts["feedback_entry"], int64(len(gone)))
		for _, entryId := range gone {
			connect.AssertEqual(t, countDeletedNetworkSupportRows(t, entryId), int64(0))
		}
		for _, entryId := range kept {
			connect.AssertEqual(t, countDeletedNetworkSupportRows(t, entryId), deletedNetworkSupportRowCount)
		}
		connect.AssertEqual(t, countDeletedNetworkSupportBlobsDue(t), int64(2*len(gone)))
		var threads int64
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM feedback_thread WHERE member_id = ANY($1)`, idStrings([]server.Id{fixture.UserId, memberId})).Scan(&threads))
		})
		connect.AssertEqual(t, threads, int64(0))
	})
}

// A live preservation hold of a Team keeps what a deleted member wrote to support there until it ends, and the cleanup
// comes back for it. Their own network's goes at once.
func TestDeletedAccountsSupportConversationWaitsForATeamsHold(t *testing.T) {
	requireLegalHoldTables(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultDeletedNetworkCleanupSettings()
		settings.ClientReapAfterDeactivate = 0
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-support-"+server.NewId().String()[24:])
		team := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-team-"+server.NewId().String()[24:])
		memberId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_member (member_id, network_id, user_id, role) VALUES ($1, $2, $3, 'member')`, memberId, team.NetworkId, fixture.UserId))
		})
		own, held := addDeletedNetworkSupportEntry(t, fixture.NetworkId, &fixture.UserId), addDeletedNetworkSupportEntry(t, team.NetworkId, &memberId)
		holdEndTime := server.NowUtc().AddDate(0, 0, 90)
		testRetentionHold(t, ctx, team.NetworkId, server.NowUtc().Add(-time.Hour), holdEndTime)

		deletedNetwork := removeDeletedNetworkFixture(t, fixture)
		now := server.NowUtc().Add(time.Minute)
		result := RemoveDeletedNetworkData(ctx, deletedNetwork, now, settings)
		if result.Complete || result.NextClientDueTime == nil || !result.NextClientDueTime.Equal(now.UTC().Add(settings.HoldCheckInterval)) {
			t.Fatalf("the run under the hold = %+v, want its next look at the hold", result)
		}
		connect.AssertEqual(t, countDeletedNetworkSupportRows(t, own), int64(0))
		connect.AssertEqual(t, countDeletedNetworkSupportRows(t, held), deletedNetworkSupportRowCount)

		result = RemoveDeletedNetworkData(ctx, deletedNetwork, holdEndTime.Add(time.Minute), settings)
		if !result.Complete {
			t.Fatalf("the run after the hold = %+v, want complete", result)
		}
		connect.AssertEqual(t, countDeletedNetworkSupportRows(t, held), int64(0))
	})
}
