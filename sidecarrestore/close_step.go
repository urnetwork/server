package sidecarrestore

// §19.10's close step, the last of a site loss (OPS-M3-05; D-OPS-14, R-OPS-9, FS-41, FI-5, QD-214): after the 30 days
// re-seeding runs, with reseed turned off in sidecar.yml, the close report tells each network's admins, through their
// admin events (§7.11), which of their repos the restore could not bring back whole:
//
//	not re-seeded  a repo the resumed log projects as live or restorable that nothing re-seeded: no place/ on the first
//	               cluster, or no repo/ where it is placed, or one that is still keying, which a device set up and which
//	               took nothing back, since evs takes a re-seed's history only once repo/ is past keying
//	under reseed   a repo that came back only below a surviving reader's pin, under an EvsReseed (reseed/<repo>/ holds
//	               a statement), where a lost ERASE may let a stale mirror's slot keys return (§11.12's residual): the
//	               report names the repo, never an erasure
//	content lost   a repo that came back with versions whose content no device held any more, or that were sent with a
//	               deletion that never came back itself: evs names their refs in repo/ (evsservice/repo_lost.go), and a
//	               re-seed nobody ended leaves its ref named there. The person who sent the history back saw the files'
//	               names at the time, which evs cannot know
//	drops          content a stale mirror still held of a version its owner deleted is there again only until the
//	               repo's own drop, back with its history, deletes it (§11.13). The report says so and names none
//
// An ERASE no surviving device saw leaves nothing to name, and the report says so rather than imply it covers one
// (QD-214). A repo the log shreds (deleted with now, or past its 7 days unrestored) is not expected back and is not
// named. Each repo is listed once in the incident, and its admin event is written with its first listing, so the step
// may run again and adds nothing.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The list's rows the close step writes.
const (
	// a projected repo nothing re-seeded: table repo, row the repo, detail its network
	ListKindCloseNotReseeded = "close-repo-not-reseeded"
	// a repo back only under an EvsReseed: table repo, row the repo, detail its network
	ListKindCloseUnderReseed = "close-repo-under-reseed"
	// a repo back without the content of some versions: table repo, row the repo, detail its network
	ListKindCloseContentLost = "close-repo-content-lost"
	// a network's log that does not verify, whose repos the report cannot name: table proj, row the network, detail why
	ListKindCloseLogUnreadable = "close-log-unreadable"
	// what the report covers and does not: table close, row the incident, detail the words
	ListKindCloseReport = "close-report"
)

// The admin events' words for the report (§7.11): fixed, never built from input.
const (
	closeAdminEventActionNotReseeded = "restore.repo_not_reseeded"
	closeAdminEventActionUnderReseed = "restore.repo_under_reseed"
	closeAdminEventActionContentLost = "restore.repo_content_lost"
	closeAdminEventTargetRepo        = "repo"
	closeAdminEventResultListed      = "listed"
)

// The close report's words on what it cannot name.
const (
	closeReportEraseResidual = "an ERASE no surviving device saw leaves nothing to name: a repo under an EvsReseed is " +
		"where a lost ERASE may let a stale mirror's slot keys return (§11.12's residual)"
	closeReportDrops = "drops: content a stale mirror returned of a version its owner deleted goes with the repo's own " +
		"drop, which came back with its history, so none is named"
)

var (
	// The close runs only after the re-seeding period.
	ErrCloseTooEarly = errors.New("the close step waits for §19.10's re-seeding period")
	// reseed is still on in sidecar.yml.
	ErrCloseReseedOn = errors.New("reseed is on in sidecar.yml")
	// The incident's list records no end of storage qualification.
	ErrCloseNoHardwareEnd = errors.New("the incident records no end of the hardware step")
	// The incident has not completed its API replay behind the restore hold.
	ErrCloseNoApiEnd = errors.New("the incident records no end of the api step")
)

// The close step's tunables.
type CloseStepSettings struct {
	// Minimum re-seeding time once both the new hardware and the held API replay are ready.
	ReseedPeriod time.Duration
	// How long a deleted repo stays restorable, past which an unrestored one is shredded: §11.12's 7 days.
	RestorablePeriod time.Duration
	// The most keys one LIST returns.
	ListPageCount int
}

// The defaults.
func DefaultCloseStepSettings() *CloseStepSettings {
	return &CloseStepSettings{
		ReseedPeriod:     30 * 24 * time.Hour,
		RestorablePeriod: 7 * 24 * time.Hour,
		ListPageCount:    1000,
	}
}

// What the close step runs on. A nil field takes the real one where it has one.
type CloseStepDeps struct {
	// Each repo row a network's verified log holds, false with no log: model's sequencer's RestoreRepoRows.
	RepoRows func(ctx context.Context, networkId server.Id) ([]*protocol.AclRepo, bool, error)
	// The new clusters: place/ and proj/ on the first, each repo's own where it is placed.
	Blobs sidecar.BlobStore
	// Whether sidecar.yml's reseed is on.
	ReseedOn func() bool
	// Writes one admin event: model.AddAdminEventInTx in a transaction of its own.
	AddEvent func(ctx context.Context, event *model.AdminEvent) error
	Now      func() time.Time
	Settings *CloseStepSettings
	// Whether to check the database's restore marker: always, but for a test with no database.
	SkipMarker bool
}

// The first time both qualified hardware and the restored API could accept re-seeds.
// Older incident lists recorded hardware after api. Both orders retain their full window.
func reseedWindowStart(incident *Incident) (time.Time, error) {
	var hardwareEnd, apiEnd time.Time
	for _, row := range incident.RowsOfKind(ListKindStepEnded) {
		if row.Table != StepHardware && row.Table != StepApi {
			continue
		}
		text, _, _ := strings.Cut(row.Detail, " ")
		endTime, err := time.Parse(time.RFC3339, text)
		if err != nil {
			return time.Time{}, fmt.Errorf("%w: invalid %s step time %q", ErrIncidentList, row.Table, text)
		}
		if row.Table == StepHardware {
			hardwareEnd = endTime
		} else {
			apiEnd = endTime
		}
	}
	if hardwareEnd.IsZero() {
		return time.Time{}, ErrCloseNoHardwareEnd
	}
	if apiEnd.IsZero() {
		return time.Time{}, ErrCloseNoApiEnd
	}
	if apiEnd.After(hardwareEnd) {
		return apiEnd, nil
	}
	return hardwareEnd, nil
}

// Whether the log shreds the repo: deleted with now, or unrestored past its restorable period.
func closeRepoShredded(row *protocol.AclRepo, now time.Time, restorablePeriod time.Duration) bool {
	deletion := row.GetDeletion()
	if deletion == nil || len(deletion.GetDeletionId()) == 0 || deletion.GetRestoredAt() != 0 {
		return false
	}
	if deletion.GetNow() {
		return true
	}
	return !now.Before(time.UnixMilli(deletion.GetDeletedTimeMs()).Add(restorablePeriod))
}

// One thing the report names of a repo: its list kind and its admin event's action.
type closeRepoFinding struct {
	kind   string
	action string
}

var (
	closeRepoNotReseeded = closeRepoFinding{kind: ListKindCloseNotReseeded, action: closeAdminEventActionNotReseeded}
	closeRepoUnderReseed = closeRepoFinding{kind: ListKindCloseUnderReseed, action: closeAdminEventActionUnderReseed}
	closeRepoContentLost = closeRepoFinding{kind: ListKindCloseContentLost, action: closeAdminEventActionContentLost}
)

// What the report names of how the new clusters leave repoId, none for a repo that is back whole.
func readCloseRepo(ctx context.Context, blobs sidecar.BlobStore, firstCluster sidecar.BlobCluster, repoId sidecar.Id, pageCount int) ([]closeRepoFinding, error) {
	place, err := sidecar.ReadEvsRepoPlace(ctx, firstCluster, repoId)
	if errors.Is(err, sidecar.ErrEvsRepoNotPlaced) {
		return []closeRepoFinding{closeRepoNotReseeded}, nil
	}
	if err != nil {
		return nil, err
	}
	cluster, err := blobs.Cluster(place.ClusterId)
	if err != nil {
		return nil, err
	}
	object, _, err := sidecar.ReadEvsRepoObject(ctx, cluster, repoId)
	if errors.Is(err, sidecar.ErrEvsRepoNotFound) {
		return []closeRepoFinding{closeRepoNotReseeded}, nil
	}
	if err != nil {
		return nil, err
	}
	if object.GetState() == protocol.EvsRepoState_EVS_REPO_KEYING {
		return []closeRepoFinding{closeRepoNotReseeded}, nil
	}
	statements, _, err := cluster.List(ctx, "reseed/"+sidecar.EvsKeyId(repoId)+"/", "", min(1, pageCount))
	if err != nil {
		return nil, err
	}
	findings := []closeRepoFinding{}
	if 0 < len(statements) {
		findings = append(findings, closeRepoUnderReseed)
	}
	if 0 < len(object.GetLostRefIds()) || object.GetLostRefsMore() {
		findings = append(findings, closeRepoContentLost)
	}
	return findings, nil
}

// The close step (see the file header) under run's incident.
func RunCloseStep(ctx context.Context, deps *CloseStepDeps, run *StepRun) error {
	settings := deps.Settings
	if settings == nil {
		settings = DefaultCloseStepSettings()
	}
	now := deps.Now
	if now == nil {
		now = server.NowUtc
	}
	addEvent := deps.AddEvent
	if addEvent == nil {
		addEvent = addCloseAdminEvent
	}
	incident := run.Incident
	if !deps.SkipMarker {
		if err := CheckRestoreMarker(ctx, incident.IncidentId()); err != nil {
			return err
		}
	}
	reseedStart, err := reseedWindowStart(incident)
	if err != nil {
		return err
	}
	if closeAt := reseedStart.Add(settings.ReseedPeriod); now().Before(closeAt) {
		return fmt.Errorf("%w: re-seeding runs until %s", ErrCloseTooEarly, closeAt.UTC().Format(time.RFC3339))
	}
	if deps.ReseedOn() {
		return fmt.Errorf("%w: set reseed: false, wait for the blocks' next read, then run close again", ErrCloseReseedOn)
	}
	firstCluster, err := deps.Blobs.FirstCluster()
	if err != nil {
		return err
	}
	networkIds, err := listLogNetworks(ctx, firstCluster, settings.ListPageCount)
	if err != nil {
		return fmt.Errorf("the logs on the first cluster: %w", err)
	}
	counts := map[string]int{}
	for _, networkId := range networkIds {
		rows, found, err := deps.RepoRows(ctx, networkId)
		if err != nil || !found {
			reason := "the log does not verify from its genesis"
			if err != nil {
				reason = err.Error()
			}
			if err := appendOnce(incident, &ListRow{Kind: ListKindCloseLogUnreadable, Table: "proj", RowId: networkId.String(), Detail: reason}); err != nil {
				return err
			}
			continue
		}
		for _, row := range rows {
			if closeRepoShredded(row, now(), settings.RestorablePeriod) {
				continue
			}
			repoId, err := sidecar.IdFromBytes(row.GetRepoId())
			if err != nil {
				return fmt.Errorf("network %s's log holds a repo row with no id", networkId)
			}
			findings, err := readCloseRepo(ctx, deps.Blobs, firstCluster, repoId, settings.ListPageCount)
			if err != nil {
				return fmt.Errorf("repo %s: %w", repoId, err)
			}
			for _, finding := range findings {
				counts[finding.kind] += 1
				listed := slices.ContainsFunc(incident.RowsOfKind(finding.kind), func(held *ListRow) bool { return held.RowId == repoId.String() })
				if listed {
					continue
				}
				// the event first, so a run cut short between the two writes the event again rather than never
				targetId := server.Id(repoId)
				event := &model.AdminEvent{
					NetworkId:  networkId,
					ActorKind:  model.AdminEventActorSystem,
					Action:     finding.action,
					TargetKind: closeAdminEventTargetRepo,
					TargetId:   &targetId,
					Result:     closeAdminEventResultListed,
				}
				if err := addEvent(ctx, event); err != nil {
					return fmt.Errorf("network %s's admin event for repo %s: %w", networkId, repoId, err)
				}
				if err := incident.Append(&ListRow{Kind: finding.kind, Table: "repo", RowId: repoId.String(), Detail: "network " + networkId.String()}); err != nil {
					return err
				}
			}
		}
	}
	for _, words := range []string{closeReportEraseResidual, closeReportDrops} {
		if err := incident.Append(&ListRow{Kind: ListKindCloseReport, Table: "close", RowId: incident.IncidentId().String(), Detail: words}); err != nil {
			return err
		}
	}
	fmt.Fprintf(run.Out, "the close report is done: %d networks' logs read, %d repos nothing re-seeded, %d back only under an EvsReseed, %d back without all their content; %s; %s\n",
		len(networkIds), counts[ListKindCloseNotReseeded], counts[ListKindCloseUnderReseed], counts[ListKindCloseContentLost], closeReportEraseResidual, closeReportDrops)
	return nil
}

// One admin event in a transaction of its own.
func addCloseAdminEvent(ctx context.Context, event *model.AdminEvent) (returnErr error) {
	if !server.SidecarMg1Linked() {
		return errors.New("this binary does not link MG1's admin events")
	}
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			model.AddAdminEventInTx(ctx, tx, event)
		})
	}); r != nil {
		return fmt.Errorf("%v", r)
	}
	return nil
}

// The close reads projections and placements on the first metadata cluster and follows placements to any
// metadata cluster. Its operator credential can only read those objects and list the required prefixes.
func init() {
	RegisterStep(StepClose, func(ctx context.Context, run *StepRun) error {
		settings := server.DefaultFileClusterSettings()
		settings.NoChecks = true
		clusters, err := server.LoadFileClusters(ctx, "restore", settings)
		if err != nil {
			return fmt.Errorf("the file clusters: %w", err)
		}
		defer clusters.Close()
		firstCluster, err := clusters.FirstCluster()
		if err != nil {
			return err
		}
		sequencer := model.NewConfigLogSequencer(firstCluster, nil, nil)
		return RunCloseStep(ctx, &CloseStepDeps{
			RepoRows: sequencer.RestoreRepoRows,
			Blobs:    clusters,
			ReseedOn: func() bool { return server.CurrentSidecarConfig().Reseed() },
		}, run)
	})
}
