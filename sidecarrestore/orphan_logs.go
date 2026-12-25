package sidecarrestore

// §19.10's postgres row at the frame (OPS-M3-03), with the deleted-network path the owner settled in QD-813
// (questions/ops-m3-03-orphan-deleted-signer.md): the ops step, which verifies what xops's restore script did and then
// lists every orphaned log, and the job sidecar_restore_orphan_log, which shreds the log's repos a week on and then
// deletes the log.
//
//	ops      the script restored the main dump, then the sidecar dump, under this incident: the database carries its
//	         marker and the list both snapshot times, which head it. The step never runs the script itself, which needs
//	         the dumps, a superuser and the restore host (xops/postgres-backup/restore.md)
//	orphans  a proj/ log on the first cluster whose network the restored rows lack belongs to a network newer than
//	         both dumps, lost with its rows. The step changes nothing of it: repo/ stays active, and nothing reaches a
//	         repo meanwhile, since the lost network's tokens are refused. It lists the log, each repo its verified log
//	         names with when it goes shredding, and the deletion owed, and queues the job for 7 d 10 min after the
//	         incident
//	job      once due, and only while the network's rows are still absent (rows that came back end it, nothing
//	         changed), it moves each repo the log names that is active, or still deleted under a RepoDelete of its
//	         own, to shredding{deletion_id = the incident id} by If-Match, which needs no signer, as DELETE with now
//	         does, and queues §11.12's shred for each repo shredding under the incident. A repo shredding or
//	         shredded under another deletion is left to that deletion's shred, and one the network moved to another
//	         store left nothing here to shred. It looks again on an interval until every other repo is shredded,
//	         and only then deletes the log's projrows/ and then its proj/ objects. A hold covering the network keeps
//	         the log to its end, read at the bound before each DELETE, as it keeps the repos at their shreds' own
//	         step; and nothing runs while sidecar.yml's reseed or restore_hold is on, when the network's rows may
//	         only not have been loaded yet. Both are read at each run's start and again before each repo's move
//	         and each page of deletes, so a restore begun mid-run stops the run at its next write
//
// The incident's time is the step's first run under it: the list keeps when the orphans' repos go shredding
// (orphan-shred-at), so a rerun lists every row as the first did and queues the same job, which the queue coalesces.
// A repo still deleted when the job runs is past its own RepoDelete's start, which came before the incident; that
// start reads a projection a lost network may not have, so the job shreds it under the incident too. A repo the path
// cannot take, keying or naming another network, holds its log for the operator: the step queues no job for it, and
// a job that finds one moves nothing. Every repo/ write rereads the object it changes and is If-Match on that read, so
// a rerun of the job after a crash, or two runs racing, move each repo once. The job's writes are P0 on the process's
// write budget (§11.13): repo/'s of kind lifecycle, as DELETE's are, and the log's deletes of kind log.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
)

// The list's rows the orphan path writes.
const (
	// a log whose network the restored rows lack: table proj, row the network, detail its repo count
	ListKindOrphanLog = "orphan-log"
	// a log the step could not read: nothing of it was touched
	ListKindOrphanLogUnreadable = "orphan-log-unreadable"
	// one of an orphan log's repos: table repo, row the repo, detail what becomes of it
	ListKindOrphanRepo = "orphan-repo"
	// when the job moves the incident's orphaned repos to shredding, written once: table proj, row the incident,
	// detail the time
	ListKindOrphanShredAt = "orphan-shred-at"
	// the log's proj/ and projrows/ objects, deleted by the job after the last of its repos' shreds
	ListKindOrphanLogDeleteOwed = "orphan-log-delete-owed"
	// a log the path leaves for the operator, with why: no job is queued, so nothing of it is shredded or deleted
	ListKindOrphanLogHeld = "orphan-log-held"
)

// What becomes of one orphan's repo, its orphan-repo row's detail.
const (
	// followed by the time the job moves it, or moved it, to shredding under the incident
	orphanRepoShreddingAtPrefix = "shredding at "
	// shredding or shredded under another deletion, whose shred the job waits for
	orphanRepoPast = "already shredding or shredded"
	// its content is in the store the network moved it to, and the tombstone left here holds none
	orphanRepoMovedAway = "moved away"
	orphanRepoNotPlaced = "never placed"
	// an active or deleted repo of a held log: it stays as it is
	orphanRepoKept = "kept with its held log"
	// followed by why the path cannot take it, which holds its log
	orphanRepoOtherPrefix = "left: "
)

// The job that shreds an orphan log's repos and then deletes the log, in taskworker's sidecar job registry.
const OrphanLogJobName = "sidecar_restore_orphan_log"

var (
	// Job args that name no orphaned log or no time: no run of them can succeed, and none touched anything.
	ErrOrphanLogJobArgs = errors.New("sidecar_restore_orphan_log args invalid")
	// A repo the job found in a state the path cannot take: it moved nothing, and the log stays for the operator.
	ErrOrphanRepoLeft = errors.New("an orphaned log names a repo the deleted-network path cannot take")
)

// Why a run stopped before a repo's move, which ends the run and is no failure of it.
var (
	// a restore or a re-seed began
	errOrphanLogPaused = errors.New("a restore or a re-seed is under way")
	// the network's rows came back
	errOrphanLogRestored = errors.New("the network's rows came back")
)

// The tunables of the orphan path.
type OrphanLogSettings struct {
	// The most keys one LIST returns: of proj/, while the step finds the logs the first cluster holds, which costs
	// each network one LIST whatever its length, and of a log's objects while the job deletes them.
	ListPageCount int
	// How long after the incident the job moves the orphans' repos to shredding: 7 d 10 min, the start §11.12 gives a
	// RepoDelete (QD-813), so the network's rows may come back for a week.
	ShredAfter time.Duration
	// How many times a repo/ write is tried again after its If-Match lost or its answer was lost: 8, as evs's own
	// transitions retry.
	RepoTransitionRetryCount int
	// How long the job waits before it looks again while a repo's shred has not ended, a restore or a re-seed is
	// under way, or a hold has no trusted end: 1 h.
	RecheckInterval time.Duration
	// The most repos one job carries in its args. A log naming more is held for the operator, rather than carried
	// in pending_task's row.
	JobRepoMaxCount int
	// The XFS block size the job prices its P0 writes at (§11.13's cost rows): evs's own setting, whose default
	// stays in evsservice.
	PriceBlockByteCount int64
}

// The defaults.
func DefaultOrphanLogSettings() *OrphanLogSettings {
	return &OrphanLogSettings{
		ListPageCount:            1000,
		ShredAfter:               7*24*time.Hour + 10*time.Minute,
		RepoTransitionRetryCount: 8,
		RecheckInterval:          time.Hour,
		JobRepoMaxCount:          4096,
		PriceBlockByteCount:      evsservice.DefaultEvsSettings().PriceBlockByteCount,
	}
}

// What the orphan path runs on.
type OrphanLogDeps struct {
	// every cluster: the first holds proj/, projrows/ and place/, each repo's own cluster its repo/
	Blobs sidecar.BlobStore
	// a log sequencer over the first cluster, which reads each orphan's log from the store: the step's alone
	Sequencer *model.ConfigLogSequencer
	// where the job and the shreds are queued: the env's task queue
	Tasks sidecar.Tasks
	// the process's write budget, to which the job issues its writes as P0 (§11.13); nil issues them unpriced, as
	// in the ops step's process, which holds none and writes nothing to the clusters
	Budget sidecar.WriteBudget
	// the clock the incident and the job are timed by
	Now func() time.Time
	// the clock the job's holds are read on; nil is real time
	Clock sidecar.Clock
	// whether sidecar.yml's reseed or restore_hold is on, which the job waits out; nil reads as off
	Paused func() bool
	// nil for the defaults
	Settings *OrphanLogSettings
}

// The settings deps carry, or the defaults.
func (self *OrphanLogDeps) settings() *OrphanLogSettings {
	if self.Settings == nil {
		return DefaultOrphanLogSettings()
	}
	return self.Settings
}

// Whether a restore or a re-seed is under way.
func (self *OrphanLogDeps) paused() bool {
	return self.Paused != nil && self.Paused()
}

// The networks whose logs the first cluster holds, in key order: one LIST each, skipping past every network's entries
// once it has seen one.
func listLogNetworks(ctx context.Context, firstCluster sidecar.BlobCluster, pageCount int) ([]server.Id, error) {
	networkIds := []server.Id{}
	startAfter := ""
	for {
		infos, _, err := firstCluster.List(ctx, "proj/", startAfter, pageCount)
		if err != nil {
			return nil, err
		}
		if len(infos) == 0 {
			return networkIds, nil
		}
		key := infos[0].Key
		rest := strings.TrimPrefix(key, "proj/")
		slash := strings.IndexByte(rest, '/')
		if slash <= 0 {
			// no entry key: step past it
			startAfter = key
			continue
		}
		networkId, err := server.ParseId(rest[:slash])
		if err == nil && strings.HasPrefix(key, sidecar.ConfigEntryKeyPrefix(sidecar.Id(networkId))) {
			networkIds = append(networkIds, networkId)
		}
		// '~' sorts after every digit and '_', so the next LIST begins at the next network
		startAfter = "proj/" + rest[:slash] + "/~"
	}
}

// The ids of networkIds the restored network rows hold.
func restoredNetworkIds(ctx context.Context, networkIds []server.Id) (restored map[server.Id]bool, returnErr error) {
	restored = map[server.Id]bool{}
	if len(networkIds) == 0 {
		return restored, nil
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT network_id FROM network WHERE network_id = ANY($1)`, networkIds)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var networkId server.Id
					server.Raise(result.Scan(&networkId))
					restored[networkId] = true
				}
			})
		})
	}); r != nil {
		return nil, fmt.Errorf("the restored network rows: %v", r)
	}
	return restored, nil
}

// The job's args: the incident, the orphan's network, its repos and when they go shredding, ids and a time alone
// (host_tasks.go).
type orphanLogJobArgs struct {
	IncidentId server.Id   `json:"incident_id"`
	NetworkId  server.Id   `json:"network_id"`
	RepoIds    []server.Id `json:"repo_ids"`
	ShredAt    time.Time   `json:"shred_at"`
}

// The job's queue entry for one orphan's log, once-keyed by incident and network.
func orphanLogJobRequest(incidentId server.Id, networkId server.Id, args []byte, runAt time.Time) *sidecar.TaskRequest {
	return &sidecar.TaskRequest{
		Name:    OrphanLogJobName,
		OnceKey: incidentId.String() + "/" + networkId.String(),
		Args:    args,
		RunAt:   runAt,
	}
}

// What becomes of one repo, its orphan-repo row's detail. It reads the same on every run of the step under the
// incident, so a rerun after the job moved a repo lists nothing new.
func orphanRepoDetail(read *EvsRepoRead, incidentId sidecar.Id, held bool, shredAt time.Time) string {
	switch {
	case read.Object == nil:
		return orphanRepoNotPlaced
	case read.Left != "":
		return orphanRepoOtherPrefix + read.Left
	case read.MovedAway():
		return orphanRepoMovedAway
	case read.Movable() && held:
		return orphanRepoKept
	case read.Movable(), read.MovedUnder(incidentId) && !held:
		return orphanRepoShreddingAtPrefix + shredAt.UTC().Format(time.RFC3339Nano)
	}
	return orphanRepoPast
}

// When the incident's orphaned repos go shredding: the time the list records, or, at the step's first need of it,
// now and ShredAfter, recorded before any row names it.
func orphanShredTime(incident *Incident, now time.Time, settings *OrphanLogSettings) (time.Time, error) {
	rows := incident.RowsOfKind(ListKindOrphanShredAt)
	if len(rows) == 0 {
		shredAt := now.Add(settings.ShredAfter).UTC()
		err := incident.Append(&ListRow{
			Kind:   ListKindOrphanShredAt,
			Table:  "proj",
			RowId:  incident.IncidentId().String(),
			Detail: shredAt.Format(time.RFC3339Nano),
		})
		if err != nil {
			return time.Time{}, err
		}
		return shredAt, nil
	}
	for _, row := range rows {
		if row.RowId != incident.IncidentId().String() || row.Detail != rows[0].Detail {
			return time.Time{}, fmt.Errorf("%w: the orphans' shred times are not one time of this incident", ErrIncidentList)
		}
	}
	shredAt, err := time.Parse(time.RFC3339Nano, rows[0].Detail)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: the orphans' shred time %q is no time", ErrIncidentList, rows[0].Detail)
	}
	return shredAt.UTC(), nil
}

// The orphan path for the incident (see the file header).
func RunOrphanLogs(ctx context.Context, deps *OrphanLogDeps, run *StepRun) error {
	settings := deps.settings()
	incident := run.Incident
	firstCluster, err := deps.Blobs.FirstCluster()
	if err != nil {
		return err
	}
	networkIds, err := listLogNetworks(ctx, firstCluster, settings.ListPageCount)
	if err != nil {
		return fmt.Errorf("the logs on the first cluster: %w", err)
	}
	restored, err := restoredNetworkIds(ctx, networkIds)
	if err != nil {
		return err
	}
	orphanCount := 0
	for _, networkId := range networkIds {
		if restored[networkId] {
			continue
		}
		orphanCount += 1
		if err := runOrphanLog(ctx, deps, settings, firstCluster, incident, networkId); err != nil {
			return fmt.Errorf("orphaned log of %s: %w", networkId, err)
		}
	}
	fmt.Fprintf(run.Out, "%d logs on the first cluster, %d of them orphaned\n", len(networkIds), orphanCount)
	return nil
}

// One orphan's log: list it and each of its repos, and queue the job that shreds them a week on and then deletes the
// log, unless a repo holds it. Nothing of the log or its repos changes here.
func runOrphanLog(ctx context.Context, deps *OrphanLogDeps, settings *OrphanLogSettings, firstCluster sidecar.BlobCluster, incident *Incident, networkId server.Id) error {
	repoIds, found, err := deps.Sequencer.RestoreRepoIds(ctx, networkId)
	if err != nil || !found {
		reason := "the log does not verify from its genesis"
		if err != nil {
			reason = err.Error()
		}
		// a log the step cannot read is left whole, for the operator
		return incident.Append(&ListRow{Kind: ListKindOrphanLogUnreadable, Table: "proj", RowId: networkId.String(), Detail: reason})
	}
	if err := incident.Append(&ListRow{Kind: ListKindOrphanLog, Table: "proj", RowId: networkId.String(), Detail: fmt.Sprintf("%d repos", len(repoIds))}); err != nil {
		return err
	}
	reads := make([]*EvsRepoRead, 0, len(repoIds))
	held := ""
	jobRepoIds := []server.Id{}
	for _, repoId := range repoIds {
		read, err := ReadPlacedRepo(ctx, deps.Blobs, firstCluster, networkId, repoId)
		if err != nil {
			return err
		}
		reads = append(reads, read)
		if read.Left != "" && held == "" {
			held = orphanRepoOtherPrefix + read.Left
		}
		if read.Object != nil {
			jobRepoIds = append(jobRepoIds, server.Id(repoId))
		}
	}
	if held == "" && settings.JobRepoMaxCount < len(jobRepoIds) {
		held = fmt.Sprintf("%d repos, past the job's %d", len(jobRepoIds), settings.JobRepoMaxCount)
	}
	shredAt := time.Time{}
	if held == "" {
		shredAt, err = orphanShredTime(incident, deps.Now(), settings)
		if err != nil {
			return err
		}
	}
	incidentId := sidecar.Id(incident.IncidentId())
	for index, repoId := range repoIds {
		detail := orphanRepoDetail(reads[index], incidentId, held != "", shredAt)
		if err := incident.Append(&ListRow{Kind: ListKindOrphanRepo, Table: "repo", RowId: repoId.String(), Detail: detail}); err != nil {
			return err
		}
	}
	if held != "" {
		// a repo the path cannot take keeps the whole log, and every repo of it, for the operator
		return incident.Append(&ListRow{Kind: ListKindOrphanLogHeld, Table: "proj", RowId: networkId.String(), Detail: held})
	}
	args, err := json.Marshal(&orphanLogJobArgs{IncidentId: incident.IncidentId(), NetworkId: networkId, RepoIds: jobRepoIds, ShredAt: shredAt})
	if err != nil {
		return err
	}
	// a rerun's request coalesces with the first, at its time and with its args
	if err := deps.Tasks.Schedule(ctx, orphanLogJobRequest(incident.IncidentId(), networkId, args, shredAt)); err != nil {
		return err
	}
	return incident.Append(&ListRow{
		Kind:   ListKindOrphanLogDeleteOwed,
		Table:  "proj",
		RowId:  networkId.String(),
		Detail: "proj/ and projrows/ deleted after the last shred of its repos",
	})
}

// One run of the job (see the file header). Before its time, during a restore, or with the network's rows back, it
// changes nothing. It is idempotent: a run after a crash finds what is left and does it.
func RunOrphanLogJob(ctx context.Context, deps *OrphanLogDeps, args []byte) error {
	settings := deps.settings()
	jobArgs := &orphanLogJobArgs{}
	if err := json.Unmarshal(args, jobArgs); err != nil {
		return fmt.Errorf("%w: %v", ErrOrphanLogJobArgs, err)
	}
	if jobArgs.IncidentId == (server.Id{}) || jobArgs.NetworkId == (server.Id{}) || jobArgs.ShredAt.IsZero() {
		return fmt.Errorf("%w: no incident, network or shred time", ErrOrphanLogJobArgs)
	}
	now := deps.Now()
	again := func(runAt time.Time) error {
		return deps.Tasks.Schedule(ctx, orphanLogJobRequest(jobArgs.IncidentId, jobArgs.NetworkId, args, runAt))
	}
	if deps.paused() {
		// a later restore is loading the rows: the network's, come back since, may only not be there yet
		return again(now.Add(settings.RecheckInterval))
	}
	networkRestored := func() (bool, error) {
		restored, err := restoredNetworkIds(ctx, []server.Id{jobArgs.NetworkId})
		return restored[jobArgs.NetworkId], err
	}
	if restored, err := networkRestored(); err != nil || restored {
		// the network's rows came back: its log and its repos are its own again, and the job ends
		return err
	}
	if now.Before(jobArgs.ShredAt) {
		// early, as a run the queue gave sooner: nothing changes before the week is out
		return again(jobArgs.ShredAt)
	}
	firstCluster, err := deps.Blobs.FirstCluster()
	if err != nil {
		return err
	}
	// every repo read before any moves, so one the path cannot take leaves them all as they are
	for _, repoId := range jobArgs.RepoIds {
		read, err := ReadPlacedRepo(ctx, deps.Blobs, firstCluster, jobArgs.NetworkId, sidecar.Id(repoId))
		if err != nil {
			return err
		}
		if read.Left != "" {
			return fmt.Errorf("%w: repo %s: %s", ErrOrphanRepoLeft, repoId, read.Left)
		}
	}
	priceTable, err := evsservice.DefaultPriceTable(settings.PriceBlockByteCount)
	if err != nil {
		return err
	}
	incidentId := sidecar.Id(jobArgs.IncidentId)
	shredding := false
	for _, repoId := range jobArgs.RepoIds {
		read, err := ReadPlacedRepo(ctx, deps.Blobs, firstCluster, jobArgs.NetworkId, sidecar.Id(repoId))
		if err != nil {
			return err
		}
		read, err = MoveRepoToShreddingUnsigned(ctx, &RepoShredMove{
			Budget:     deps.Budget,
			PriceTable: priceTable,
			RetryCount: settings.RepoTransitionRetryCount,
			// no move is undone, and one waits on the write budget's and the clusters' time
			BeforeWrite: func(ctx context.Context, read *EvsRepoRead) error {
				if deps.paused() {
					return errOrphanLogPaused
				}
				restored, err := networkRestored()
				if err != nil {
					return err
				}
				if restored {
					return errOrphanLogRestored
				}
				return nil
			},
		}, read, jobArgs.NetworkId, sidecar.Id(repoId), incidentId, now)
		switch {
		case errors.Is(err, errOrphanLogPaused):
			return again(now.Add(settings.RecheckInterval))
		case errors.Is(err, errOrphanLogRestored):
			return nil
		case err != nil:
			return err
		}
		switch {
		case read.Left != "":
			return fmt.Errorf("%w: repo %s: %s", ErrOrphanRepoLeft, repoId, read.Left)
		case read.Shredded(), read.MovedAway():
			// nothing of it is left here to shred
		case read.MovedUnder(incidentId):
			// moved now or by a run before, which may have ended before it queued the shred: queued again, it
			// coalesces with one already queued
			if err := QueueRepoShred(ctx, deps.Tasks, sidecar.Id(repoId), incidentId, now); err != nil {
				return err
			}
			shredding = true
		default:
			// shredding under another deletion, whose own shred runs
			shredding = true
		}
	}
	if shredding {
		return again(now.Add(settings.RecheckInterval))
	}
	deletePrice, err := priceTable.Price(evsservice.WriteOperation{Kind: evsservice.WriteOperationDelete, Count: 1})
	if err != nil {
		return err
	}
	holds := sidecar.NewHoldSet(deps.Blobs, deps.Clock, nil)
	// why the deletes stopped, when they did
	var cover *sidecar.HoldCover
	restored := false
	how := &PrefixDelete{
		Budget:    deps.Budget,
		Kind:      sidecar.WriteP0KindLog,
		Price:     deletePrice,
		PageCount: settings.ListPageCount,
		BeforePage: func(ctx context.Context) (bool, error) {
			if deps.paused() {
				return false, nil
			}
			var err error
			restored, err = networkRestored()
			return !restored, err
		},
		BeforeDelete: func(ctx context.Context, key string) (bool, error) {
			next, err := holds.CoveringAtDelete(ctx, cover, sidecar.Id(jobArgs.NetworkId), sidecar.Id{})
			if err != nil {
				return false, err
			}
			cover = next
			return !cover.Covered(), nil
		},
	}
	for _, prefix := range []string{
		fmt.Sprintf("projrows/%s/", sidecar.Id(jobArgs.NetworkId)),
		sidecar.ConfigEntryKeyPrefix(sidecar.Id(jobArgs.NetworkId)),
	} {
		done, err := DeleteFirstClusterPrefix(ctx, how, firstCluster, prefix)
		switch {
		case err != nil:
			return err
		case done:
		case restored:
			return nil
		case cover != nil && cover.Covered():
			return again(holdLookAgainAt(cover, now, settings.RecheckInterval))
		default:
			return again(now.Add(settings.RecheckInterval))
		}
	}
	return nil
}

// The ops step (see the file header): the script's work verified, then the orphan path.
func RunOpsStep(ctx context.Context, deps *OrphanLogDeps, run *StepRun) error {
	if err := CheckRestoreMarker(ctx, run.Incident.IncidentId()); err != nil {
		return err
	}
	sidecarTime, mainTime, err := run.Incident.SnapshotTimes()
	if err != nil {
		return err
	}
	fmt.Fprintf(run.Out, "restored under incident %s: the sidecar dump of %s and the main dump of %s\n",
		run.Incident.IncidentId(), sidecarTime.Format(time.RFC3339Nano), mainTime.Format(time.RFC3339Nano))
	return RunOrphanLogs(ctx, deps, run)
}

// The ops step as the process's frame runs it: on the env WARP_ENV names, every cluster through taskworker's
// file-clusters-taskworker.yml, which alone reaches repo/ on every metadata cluster and proj/, and the env's task
// queue for the job. The step writes nothing to the clusters, so it holds no write budget.
func init() {
	RegisterStep(StepOps, func(ctx context.Context, run *StepRun) error {
		clusters, err := server.LoadFileClusters(ctx, orphanLogFileClustersService, nil)
		if err != nil {
			return fmt.Errorf("the file clusters: %w", err)
		}
		defer clusters.Close()
		firstCluster, err := clusters.FirstCluster()
		if err != nil {
			return err
		}
		return RunOpsStep(ctx, &OrphanLogDeps{
			Blobs:     clusters,
			Sequencer: model.NewConfigLogSequencer(firstCluster, nil, nil),
			Tasks:     sidecarhost.NewTasks(nil),
			Now:       server.NowUtc,
		}, run)
	})
}

// The block whose cluster credentials the ops step and the job use: taskworker's.
const orphanLogFileClustersService = "taskworker"
