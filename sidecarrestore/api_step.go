package sidecarrestore

// §19.10's api step (OPS-M3-03), which runs after the abuse and dns steps and before api's public routes, the token
// exchange and CreateContract reopen. Each part is idempotent and keyed by the incident, and its outcomes go in the
// incident's list:
//
//	marker   the database is the one xops's restore script loaded under this incident (CheckRestoreMarker)
//	hold     sidecar.yml's restore_hold holds api's routes, the exchange and CreateContract (plan-OPS-restore-hold,
//	         QD-076), or the operator states by hand how they are held; neither refuses the step
//	heads    each network's proj/ entries past its restored network_acl_head are verified as §7.9's readers verify
//	         them and the head advanced (n, A_n, has_document), so a first policy document filed after the dumps
//	         holds: model.AdvanceAclHeadsAfterRestore for the restored heads, and model.AdvanceAclHeadAfterRestore for
//	         a network with a log and a restored row but no head, whose log began after the sidecar dump. A restored
//	         head whose log the store does not hold is listed (network-log-gone): the network was deleted after the
//	         dump, or its hosted store was at the end of its grace, and the restore brought its rows back. The row says
//	         whether the restored rows hold such a grace, since the account of one may still be its owner's. Nothing is
//	         deleted again here: the operator reads the list, and a site loss, whose logs its devices bring back,
//	         lists the same rows
//	effects  §7.10's effects again for every removal or revocation the log records past what the restored rows show,
//	         behind the head too (model.ReapplyRemovalEffects), each applied once, by its admin event; one from after the
//	         older dump's snapshot ends its device's sign-in again too
//	since    sidecar.yml's restored_since holds the older dump's snapshot time, or an earlier restore's, which GET
//	         /sidecar/limits tells every device: on a network that keeps its own log only the device that signed a removal
//	         can send it again, and it does (sidecar's identity_remove_again.go). The step doesn't end before the file holds
//	         one, and names the line
//	rev      rev/ objects owed again for every client and sidecar the restored rows record as removed within rev/'s
//	         20 minutes (model.RecreateRecentRevocations), which WriteSidecarRevTask lands
//	tokens   every sidecar_push_token row's rev raised by 2^32 and its update_time set to now, once per incident
//	         (model.RaisePushTokenRevisions; OPS-M8-01, FS-42), so §18.7's sweep applies each row above any revision
//	         the lost primary applied; see raisePushTokenRevisions for what "once" rests on
//
// It never reissues a statement or signs anything for a device (I-4): it applies what the log's signed entries and the
// restored rows already say. The end is the operator's: clear restore_hold, which reopens everything at once.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The list's rows the api step writes.
const (
	// a head that moved: table network_acl_head, row the network, detail from and to
	ListKindAclHeadAdvanced = "acl-head-advanced"
	// a head that could not move: detail why
	ListKindAclHeadRefused = "acl-head-refused"
	// a restored head whose log the store does not hold: table network_acl_head, row the network, detail the head and
	// what it means under this incident
	ListKindNetworkLogGone = "network-log-gone"
	// effects applied again: table network, row the network, detail how many entries'
	ListKindEffectsReapplied = "effects-reapplied"
	// a network whose effects could not be applied: detail why
	ListKindEffectsRefused = "effects-refused"
	// rev/ objects owed again: table rev, row the incident, detail how many
	ListKindRevOwed = "rev-owed"
	// how the hold stood while the step ran: table restore_hold, detail sidecar.yml or the operator's statement
	ListKindRestoreHold = "restore-hold"
	// since when the sidecars are told that the database lacks what was written: table restored_since, detail the time
	ListKindRestoredSince = "restored-since"
	// the push tokens' revisions raised: table sidecar_push_token, row the incident, detail the table's storage the
	// raise ran on (pushTokenRaiseDetail), how many rows rose and by how much
	ListKindPushTokensRaised = "push-tokens-raised"
	// no push token to raise: table sidecar_push_token, row the incident, detail why
	ListKindPushTokensSkipped = "push-tokens-skipped"
)

var (
	// Neither sidecar.yml's restore_hold nor the operator's statement holds api's routes, the exchange and
	// CreateContract, so the step would replay the log while they serve the restored rows.
	ErrRestoreHoldOpen = errors.New("restore_hold does not hold api's routes, the token exchange and CreateContract")
	// sidecar.yml doesn't tell the sidecars since when the database lacks what was written, so on a network that keeps
	// its own log the removals after the backup would stay undone.
	ErrRestoredSinceUnset = errors.New("sidecar.yml's restored_since is unset or later than the older dump's snapshot time")
	// The restored database holds sidecar_push_token and this binary does not link MG8, so it cannot raise the rows:
	// the step must run from a sidecarctl that links MG8, or each restored row's next apply is refused as stale.
	ErrPushTokensUnlinked = errors.New("the restored database holds MG8's sidecar_push_token, which this binary does not link")
	// The caller left out a part that the step cannot do without, which a restore has to hear before anything moves.
	ErrApiStepDeps = errors.New("the api step lacks a part")
)

// The table §19.10's raise lifts, in schema public.
const pushTokenTable = "sidecar_push_token"

// The api step's tunables.
type ApiStepSettings struct {
	// The most keys one LIST of proj/ returns while the step finds the logs the first cluster holds.
	ListPageCount int
	// nil for model's defaults.
	Effects *model.ConfigLogEffectsSettings
	// nil for model's defaults; DeleteAfter is the 20 minutes rev/ objects are owed for.
	Rev *model.SidecarRevSettings
	// nil for model's defaults; RaiseBatchCount bounds the rows each transaction of the push tokens' raise lifts.
	PushToken *model.SidecarPushTokenSettings
}

// The defaults.
func DefaultApiStepSettings() *ApiStepSettings {
	return &ApiStepSettings{
		ListPageCount: 1000,
	}
}

// What the api step runs on.
type ApiStepDeps struct {
	// a log sequencer over the first metadata cluster, which reads every log from the store
	Sequencer *model.ConfigLogSequencer
	// the first metadata cluster, whose proj/ the step lists for networks with a log but no restored head
	FirstCluster sidecar.BlobCluster
	// whether sidecar.yml holds api's routes, the exchange and CreateContract now
	RestoreHeld func() bool
	// what sidecar.yml's restored_since reads now, zero for none
	RestoredSince func() time.Time
	// the clock rev/'s 20 minutes count back from
	Now func() time.Time
	// whether this binary links MG8, sidecar_push_token's group; nil for server.SidecarMg8Linked
	PushTokensLinked func() bool
	// nil for the defaults
	Settings *ApiStepSettings
}

// Refuses deps without a part that has no default, by the part's name.
func (self *ApiStepDeps) check() error {
	if self == nil {
		return fmt.Errorf("%w: all of them", ErrApiStepDeps)
	}
	parts := []struct {
		name    string
		present bool
	}{
		{name: "Sequencer", present: self.Sequencer != nil},
		{name: "FirstCluster", present: self.FirstCluster != nil},
		{name: "RestoreHeld", present: self.RestoreHeld != nil},
		{name: "RestoredSince", present: self.RestoredSince != nil},
		{name: "Now", present: self.Now != nil},
	}
	for _, part := range parts {
		if !part.present {
			return fmt.Errorf("%w: %s", ErrApiStepDeps, part.name)
		}
	}
	return nil
}

// The api step (see the file header) under run's incident. A caller that lacks a part is refused before anything moves:
// the step's last parts would find it missing only with the heads advanced and the removals applied.
func RunApiStep(ctx context.Context, deps *ApiStepDeps, run *StepRun) error {
	if err := deps.check(); err != nil {
		return err
	}
	settings := deps.Settings
	if settings == nil {
		settings = DefaultApiStepSettings()
	}
	incident := run.Incident
	if err := CheckRestoreMarker(ctx, incident.IncidentId()); err != nil {
		return err
	}
	holdDetail := "sidecar.yml restore_hold"
	if !deps.RestoreHeld() {
		if run.Statement == "" {
			return fmt.Errorf("%w: set restore_hold: true in sidecar.yml, or state how they are held with --statement", ErrRestoreHoldOpen)
		}
		holdDetail = "stated by hand: " + run.Statement
	}
	older, err := incident.OlderSnapshotTime()
	if err != nil {
		return err
	}
	fmt.Fprintf(run.Out, "replaying the logs past the restored heads; the older dump's snapshot is %s\n", older.Format(time.RFC3339Nano))

	// heads
	outcomes, err := model.AdvanceAclHeadsAfterRestore(ctx, deps.Sequencer)
	if err != nil {
		return fmt.Errorf("the heads: %w", err)
	}
	headNetworkIds := map[server.Id]bool{}
	for _, outcome := range outcomes {
		headNetworkIds[outcome.NetworkId] = true
	}
	logNetworkIds, err := listLogNetworks(ctx, deps.FirstCluster, settings.ListPageCount)
	if err != nil {
		return fmt.Errorf("the logs on the first cluster: %w", err)
	}
	restored, err := restoredNetworkIds(ctx, logNetworkIds)
	if err != nil {
		return err
	}
	for _, networkId := range logNetworkIds {
		if headNetworkIds[networkId] || !restored[networkId] {
			continue
		}
		outcome, err := model.AdvanceAclHeadAfterRestore(ctx, deps.Sequencer, networkId)
		if err != nil {
			return fmt.Errorf("the head of %s: %w", networkId, err)
		}
		outcomes = append(outcomes, outcome)
	}
	incidentKind, _, err := incident.Kind()
	if err != nil {
		return err
	}
	inStore := map[server.Id]bool{}
	for _, networkId := range logNetworkIds {
		inStore[networkId] = true
	}
	advancedCount := 0
	goneCount, graceCount := 0, 0
	for _, outcome := range outcomes {
		if 0 < outcome.From && !inStore[outcome.NetworkId] {
			goneCount += 1
			grace, err := restoredGrace(ctx, outcome.NetworkId)
			if err != nil {
				return err
			}
			if grace != nil {
				graceCount += 1
			}
			if err := incident.Append(&ListRow{
				Kind: ListKindNetworkLogGone, Table: "network_acl_head", RowId: outcome.NetworkId.String(), Detail: networkLogGoneDetail(incidentKind, outcome.From, grace),
			}); err != nil {
				return err
			}
			// its head has nowhere to go: refused or not, the row above says why
			continue
		}
		var appendErr error
		switch {
		case outcome.Err != nil:
			appendErr = incident.Append(&ListRow{Kind: ListKindAclHeadRefused, Table: "network_acl_head", RowId: outcome.NetworkId.String(), Detail: outcome.Err.Error()})
		case outcome.To != outcome.From:
			advancedCount += 1
			appendErr = incident.Append(&ListRow{Kind: ListKindAclHeadAdvanced, Table: "network_acl_head", RowId: outcome.NetworkId.String(), Detail: fmt.Sprintf("%d -> %d", outcome.From, outcome.To)})
		}
		if appendErr != nil {
			return appendErr
		}
	}
	fmt.Fprintf(run.Out, "%d heads read, %d advanced, %d with no log in the store\n", len(outcomes), advancedCount, goneCount)
	if deletedCount := goneCount - graceCount; 0 < deletedCount && incidentKind == IncidentKindPostgres {
		fmt.Fprintf(run.Out, "the store lost nothing, so %d of those networks' accounts were deleted after the dump and are back: "+
			"delete again each account that the list's %s rows call deleted (bringyourctl network remove)\n", deletedCount, ListKindNetworkLogGone)
	}
	if 0 < graceCount && incidentKind == IncidentKindPostgres {
		fmt.Fprintf(run.Out, "%d of those networks were in the grace of their hosted store, whose end deletes the store and keeps the account: "+
			"do not delete these accounts unless their owners say that they had\n", graceCount)
	}

	// effects, for every network with a log whose rows came back
	effectNetworkIds := []server.Id{}
	for networkId := range headNetworkIds {
		effectNetworkIds = append(effectNetworkIds, networkId)
	}
	for _, networkId := range logNetworkIds {
		if restored[networkId] && !headNetworkIds[networkId] {
			effectNetworkIds = append(effectNetworkIds, networkId)
		}
	}
	slices.SortFunc(effectNetworkIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })
	effectsSettings := model.DefaultConfigLogEffectsSettings()
	if settings.Effects != nil {
		*effectsSettings = *settings.Effects
	}
	effectsSettings.RestoredSince = older
	effectsRefused := 0
	for _, networkId := range effectNetworkIds {
		count, effectsErr := model.ReapplyRemovalEffects(ctx, deps.Sequencer, networkId, effectsSettings)
		var appendErr error
		switch {
		case effectsErr != nil:
			// listed, and the step does not end: a removal left unapplied must keep the routes held
			effectsRefused += 1
			appendErr = incident.Append(&ListRow{Kind: ListKindEffectsRefused, Table: "network", RowId: networkId.String(), Detail: effectsErr.Error()})
		case 0 < count:
			appendErr = incident.Append(&ListRow{Kind: ListKindEffectsReapplied, Table: "network", RowId: networkId.String(), Detail: fmt.Sprintf("%d entries", count)})
		}
		if appendErr != nil {
			return appendErr
		}
	}
	if 0 < effectsRefused {
		return fmt.Errorf("%d networks' removals could not be applied again; the list names them, and the step runs again once they can", effectsRefused)
	}

	// rev/
	revCount, err := model.RecreateRecentRevocations(ctx, deps.Now(), settings.Rev)
	if err != nil {
		return fmt.Errorf("rev/: %w", err)
	}
	if err := incident.Append(&ListRow{Kind: ListKindRevOwed, Table: "rev", RowId: incident.IncidentId().String(), Detail: fmt.Sprintf("%d objects", revCount)}); err != nil {
		return err
	}
	fmt.Fprintf(run.Out, "%d networks' removals replayed, %d rev/ objects owed\n", len(effectNetworkIds), revCount)

	// push tokens, after the effects, whose removals tombstone tokens a revision up, so the raise lifts those too
	if err := raisePushTokenRevisions(ctx, deps, settings, run); err != nil {
		return fmt.Errorf("the push tokens: %w", err)
	}

	// whole seconds, as a person types the line; the device looks a few minutes further back
	since := older.Truncate(time.Second)
	// an earlier restore's time does too: a device that was away through both sends what it signed since the first again
	restoredSince := deps.RestoredSince()
	if restoredSince.IsZero() || restoredSince.After(since) {
		return fmt.Errorf("%w: set restored_since: %s in sidecar.yml beside restore_hold, keep it after the hold is cleared, and run the step again", ErrRestoredSinceUnset, since.Format(time.RFC3339))
	}
	if err := incident.Append(&ListRow{Kind: ListKindRestoredSince, Table: "restored_since", RowId: incident.IncidentId().String(), Detail: restoredSince.UTC().Format(time.RFC3339)}); err != nil {
		return err
	}

	if err := incident.Append(&ListRow{Kind: ListKindRestoreHold, Table: "restore_hold", RowId: incident.IncidentId().String(), Detail: holdDetail}); err != nil {
		return err
	}
	fmt.Fprintf(run.Out, "the api step is done: clear restore_hold in sidecar.yml to reopen api's routes, the token exchange and CreateContract\n")
	return nil
}

// The grace the restored rows hold of networkId's hosted store (§20.7), nil for none.
func restoredGrace(ctx context.Context, networkId server.Id) (grace *model.NetworkDowngradeGrace, returnErr error) {
	if r := server.HandleError(func() {
		grace, returnErr = model.GetNetworkDowngradeGrace(ctx, networkId)
	}); r != nil {
		return nil, fmt.Errorf("the grace of %s: %v", networkId, r)
	}
	return
}

// What a restored head of position with no log in the store means under the incident's kind. Only an account's deletion
// and the end of its hosted store's grace delete a log, and only the first takes the account.
func networkLogGoneDetail(kind IncidentKind, position uint64, grace *model.NetworkDowngradeGrace) string {
	switch {
	case kind == IncidentKindPostgres && grace != nil:
		return fmt.Sprintf("head %d, no log: the hosted store's grace ends %s, so the store alone may have been deleted after the dump, and the account stays",
			position, grace.EndTime.Format(time.RFC3339))
	case kind == IncidentKindPostgres:
		return fmt.Sprintf("head %d, no log: the account was deleted after the dump", position)
	}
	return fmt.Sprintf("head %d, no log: its devices bring it back, unless it was deleted after the dump", position)
}

// §19.10's raise (FS-42): every sidecar_push_token row's rev rises by 2^32 and its update_time becomes now, so §18.7's
// sweep applies each row above any revision the lost primary applied, and no later apply of a restored row, a POST's
// included, is refused as stale: a row changes far fewer than 2^32 times between a dump and a loss.
//
// Once per incident, since the step runs again and rev must stay far below 2^53, where the apply script compares
// revisions as numbers. The raise is recorded in the incident's list, which xops's restore script rewrites whole
// whenever it loads the dump, and the row names the table's storage, pg_relation_filenode, which the script's TRUNCATE
// replaces, so a run skips the raise only while the table holds the rows that raise lifted: after the dump is loaded
// again under the same incident the rows are the dump's again, and are raised again. The raise commits in batches
// (RaiseBatchCount) and is listed once it has ended, so a raise cut short runs again whole and the rows it reached
// rise twice, which keeps every revision above what the lost primary applied and still far below 2^53.
//
// A database before MG8 holds no sidecar_push_token, so no row has a revision to raise, and the raise is skipped and
// listed: the step runs before M8 too. A restored database that holds the table while this binary does not link MG8
// is refused, since skipping would leave the restored rows below the lost primary's revisions.
func raisePushTokenRevisions(ctx context.Context, deps *ApiStepDeps, settings *ApiStepSettings, run *StepRun) error {
	incident := run.Incident
	storage, present, err := pushTokenStorage(ctx)
	if err != nil {
		return err
	}
	if !present {
		fmt.Fprintf(run.Out, "no %s in the restored database, which predates MG8: no push token to raise\n", pushTokenTable)
		return incident.Append(&ListRow{Kind: ListKindPushTokensSkipped, Table: pushTokenTable, RowId: incident.IncidentId().String(), Detail: "no table: the database predates MG8"})
	}
	linked := deps.PushTokensLinked
	if linked == nil {
		linked = server.SidecarMg8Linked
	}
	if !linked() {
		return fmt.Errorf("%w: run the api step from a sidecarctl that links MG8", ErrPushTokensUnlinked)
	}
	storagePrefix := fmt.Sprintf("storage %d:", storage)
	for _, row := range incident.RowsOfKind(ListKindPushTokensRaised) {
		if row.RowId == incident.IncidentId().String() && strings.HasPrefix(row.Detail, storagePrefix) {
			fmt.Fprintf(run.Out, "the push tokens were raised under this incident already: %s\n", row.Detail)
			return nil
		}
	}
	raisedCount, err := model.RaisePushTokenRevisions(ctx, settings.PushToken)
	if err != nil {
		return err
	}
	if err := incident.Append(&ListRow{
		Kind:   ListKindPushTokensRaised,
		Table:  pushTokenTable,
		RowId:  incident.IncidentId().String(),
		Detail: pushTokenRaiseDetail(storage, raisedCount),
	}); err != nil {
		return err
	}
	fmt.Fprintf(run.Out, "%d push token rows raised by %d; taskworker's sweep applies each above what the lost primary applied\n", raisedCount, model.PushTokenRestoreRevisionRaise)
	return nil
}

// A push-tokens-raised row's detail: the storage the raise ran on, then how many rows rose by how much.
func pushTokenRaiseDetail(storage int64, raisedCount int64) string {
	return fmt.Sprintf("storage %d: %d rows by %d", storage, raisedCount, model.PushTokenRestoreRevisionRaise)
}

// The storage sidecar_push_token's rows are in, false while the database has no such table.
func pushTokenStorage(ctx context.Context) (storage int64, present bool, returnErr error) {
	var filenode *int64
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT pg_catalog.pg_relation_filenode(pg_catalog.to_regclass($1))::bigint`,
				"public."+pushTokenTable,
			).Scan(&filenode))
		})
	}); r != nil {
		return 0, false, fmt.Errorf("the storage of %s could not be read: %v", pushTokenTable, r)
	}
	if filenode == nil {
		return 0, false, nil
	}
	return *filenode, true, nil
}

// The api step as the process's frame runs it: on the env WARP_ENV names, the first cluster through api's own
// file-clusters-api.yml (plan-OPS-small-readings #7), a sequencer of its own over it that advances network_acl_head,
// and the hold as this process reads sidecar.yml.
func init() {
	RegisterStep(StepApi, func(ctx context.Context, run *StepRun) error {
		clusters, err := server.LoadFileClusters(ctx, apiStepFileClustersService, nil)
		if err != nil {
			return fmt.Errorf("the first metadata cluster: %w", err)
		}
		defer clusters.Close()
		firstCluster, err := clusters.FirstCluster()
		if err != nil {
			return err
		}
		return RunApiStep(ctx, &ApiStepDeps{
			Sequencer:    model.NewConfigLogSequencer(firstCluster, nil, model.AdvanceNetworkAclHead),
			FirstCluster: firstCluster,
			RestoreHeld:  func() bool { return server.CurrentSidecarConfig().RestoreHold() },
			RestoredSince: func() time.Time {
				return server.CurrentSidecarConfig().RestoredSince()
			},
			Now: server.NowUtc,
		}, run)
	})
}

// The block whose cluster credentials the api step uses: api's, which reach proj/, projrows/ and rev/ on the first
// cluster, all the step reads and owes.
const apiStepFileClustersService = "api"
