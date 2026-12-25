package model

// The hosted storage of a deleted account: what its deletion queues, and what the job that deletes the storage reads
// and leaves of the rows. The job itself is sidecarrestore/deleted_network_storage.go's, run by taskworker.
//
// Until this, a deletion removed the network's rows, the head of its log among them, and left everything the network
// kept on the metadata clusters: its repos (mail, chats, files, drops, all sealed by its devices), its log and its
// devices' gkm objects. No later step could name them, since the rows that led to them were gone.
//
// The deletion now reads those rows in its own transaction, before it removes them, and queues the job there
// (controller.scheduleDeletedNetworkStorageInTx), so an account cannot be deleted without its storage's deletion:
//
//	repos     one request a network: its hosted log's head as the deletion found it, by which the job proves that the
//	          log it reads the repos from is whole
//	log       queued by the repos stage once nothing of the repos is left to shred: the log's own objects
//	sidecars  one request for each SidecarPageCount of the network's devices, whose gkm objects are named by device
//	          and by nothing else once sidecar_identity's rows are gone
//
// The time (DESIGN.md §11.13.1's delete row, "with no restore window, ... as a network's deletion deletes its evs
// data", and §21.9, "the repo shreds it starts"): there is none to wait for, so the job starts StartAfter on, when the
// last token a device of the network could still present to evs or gkm has ended. A deletion cannot be taken back, so
// no part of it waits for a second thought.
//
// A network that never had a hosted log queues nothing: a Community or Pro network keeps its storage on its own
// devices (DESIGN-COMPUTE §48.11). It is one with neither a head row nor a quota state, the row that outlives the head
// where a plan's end removed the log and its objects may still be going.
//
// A log that was on its way here as the account was deleted (network_log_arrival.go) may lie here in part, with no head
// that says so. None of its repos came yet, since they follow the log, so its log stage runs at once and no other.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The job's name in taskworker's sidecar job registry.
const DeletedNetworkStorageJobName = "network.deleted_storage"

// The job's stages (see the file header).
const (
	DeletedNetworkStorageStageRepos    = "repos"
	DeletedNetworkStorageStageLog      = "log"
	DeletedNetworkStorageStageSidecars = "sidecars"
	// what a move of a log to our servers left half written, on a network that lives (network_log_arrival.go): its log's
	// objects alone, and only while the move reads so
	DeletedNetworkStorageStageArrival = "arrival"
)

// The deletion each repo of a deleted network is shredded under, the same on every run.
func DeletedNetworkDeletionId(networkId server.Id) sidecar.Id {
	return sidecar.EvsGoneNetworkDeletionId(sidecar.Id(networkId))
}

// The job's args: ids, positions and a time alone (host_tasks.go), the same for every request under one once key.
type DeletedNetworkStorageArgs struct {
	Stage     string    `json:"stage"`
	NetworkId server.Id `json:"network_id"`
	// nothing is deleted before it, in Unix milliseconds
	StartMs int64 `json:"start_ms"`
	// the head of the network's log at its deletion; 0 with none, or where the deletion was not asked
	HeadVersion uint64 `json:"head_version,omitempty"`
	HeadChain   []byte `json:"head_chain,omitempty"`
	// a sidecars stage's page and its devices
	Page       int         `json:"page,omitempty"`
	SidecarIds []server.Id `json:"sidecar_ids,omitempty"`
}

// The request's once key: one a network and stage, and one a page of its devices.
func (self *DeletedNetworkStorageArgs) OnceKey() string {
	if self.Stage == DeletedNetworkStorageStageSidecars {
		return fmt.Sprintf("%s.%s.%s.%d", DeletedNetworkStorageJobName, self.Stage, self.NetworkId, self.Page)
	}
	if self.Stage == DeletedNetworkStorageStageArrival {
		return fmt.Sprintf("%s.%s.%s", DeletedNetworkStorageJobName, self.Stage, self.NetworkId)
	}
	// one key for the repos and the log stage: the second follows the first in the transaction that ends it, so neither
	// a kill between them nor the operator's request can run the first again beside the second
	return fmt.Sprintf("%s.%s", DeletedNetworkStorageJobName, self.NetworkId)
}

// The args a request of the job carries.
func ParseDeletedNetworkStorageArgs(argsBytes []byte) (*DeletedNetworkStorageArgs, error) {
	args := &DeletedNetworkStorageArgs{}
	if err := json.Unmarshal(argsBytes, args); err != nil {
		return nil, err
	}
	if err := args.Check(); err != nil {
		return nil, err
	}
	return args, nil
}

// The head the deletion found, nil with none.
func (self *DeletedNetworkStorageArgs) Head() *NetworkAclHead {
	if self.HeadVersion == 0 {
		return nil
	}
	return &NetworkAclHead{NetworkId: self.NetworkId, Version: self.HeadVersion, Chain: self.HeadChain}
}

// Whether a run can work from the args.
func (self *DeletedNetworkStorageArgs) Check() error {
	if self.NetworkId == (server.Id{}) || self.StartMs <= 0 {
		return errors.New("no network or start")
	}
	if self.HeadVersion != 0 && len(self.HeadChain) != sha256.Size {
		return fmt.Errorf("a head with a chain of %d bytes", len(self.HeadChain))
	}
	switch self.Stage {
	case DeletedNetworkStorageStageRepos, DeletedNetworkStorageStageLog, DeletedNetworkStorageStageArrival:
		return nil
	case DeletedNetworkStorageStageSidecars:
		if len(self.SidecarIds) == 0 {
			return errors.New("a sidecars stage with no sidecar")
		}
		return nil
	}
	return fmt.Errorf("stage %q", self.Stage)
}

// The request that runs args at runAt, for at most maxTime (zero: the host's default).
func (self *DeletedNetworkStorageArgs) Request(runAt time.Time, maxTime time.Duration) *sidecar.TaskRequest {
	// ids, digests and integers alone: the marshal cannot fail
	argsBytes, _ := json.Marshal(self)
	return &sidecar.TaskRequest{
		Name:    DeletedNetworkStorageJobName,
		OnceKey: self.OnceKey(),
		Args:    argsBytes,
		RunAt:   runAt,
		MaxTime: maxTime,
	}
}

type DeletedNetworkStorageSettings struct {
	// How long after the deletion the job starts: 20 min, since a service token lives 15 and api drops what it
	// mirrors of one 5 later (§7.8), so nothing of the network can still write while its storage goes.
	StartAfter time.Duration
	// The most devices one request names.
	SidecarPageCount int
	// How long one run may take: 30 min, as the plan's end's job.
	RunMaxTime time.Duration
}

func DefaultDeletedNetworkStorageSettings() *DeletedNetworkStorageSettings {
	return &DeletedNetworkStorageSettings{
		StartAfter:       20 * time.Minute,
		SidecarPageCount: 500,
		RunMaxTime:       30 * time.Minute,
	}
}

// What the deletion of networkId at deleteTime queues, read in its transaction before it removes the rows this reads:
// the repos stage and a sidecars stage for each page of the network's devices, none for a network that never had a
// hosted log (see the file header).
func DeletedNetworkStorageRequestsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, deleteTime time.Time, settings *DeletedNetworkStorageSettings) ([]*sidecar.TaskRequest, error) {
	if settings == nil {
		settings = DefaultDeletedNetworkStorageSettings()
	}
	if !server.SidecarMg2Linked() || networkId == (server.Id{}) {
		return nil, nil
	}
	head, err := getNetworkAclHeadInTx(ctx, tx, networkId)
	if err != nil {
		return nil, err
	}
	startTime := deleteTime.Add(max(settings.StartAfter, 0)).UTC()
	if head == nil {
		if networkLogArrivalWritingInTx(ctx, tx, networkId) {
			log := &DeletedNetworkStorageArgs{Stage: DeletedNetworkStorageStageLog, NetworkId: networkId, StartMs: startTime.UnixMilli()}
			return []*sidecar.TaskRequest{log.Request(startTime, settings.RunMaxTime)}, nil
		}
		hosted := false
		server.Raise(tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM network_quota_state WHERE network_id = $1)`, networkId).Scan(&hosted))
		if !hosted {
			return nil, nil
		}
	}
	repos := &DeletedNetworkStorageArgs{Stage: DeletedNetworkStorageStageRepos, NetworkId: networkId, StartMs: startTime.UnixMilli()}
	if head != nil {
		repos.HeadVersion, repos.HeadChain = head.Version, head.Chain
	}
	requests := []*sidecar.TaskRequest{repos.Request(startTime, settings.RunMaxTime)}
	if !server.SidecarMg1Linked() {
		return requests, nil
	}
	// every device the network ever had: identities are never reaped, a removed device's included (§5.15)
	sidecarIds := []server.Id{}
	result, err := tx.Query(ctx, `SELECT sidecar_id FROM sidecar_identity WHERE network_id = $1 ORDER BY sidecar_id`, networkId)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var sidecarId server.Id
			server.Raise(result.Scan(&sidecarId))
			sidecarIds = append(sidecarIds, sidecarId)
		}
	})
	pageCount := max(settings.SidecarPageCount, 1)
	for page := 0; page*pageCount < len(sidecarIds); page += 1 {
		sidecars := &DeletedNetworkStorageArgs{
			Stage:      DeletedNetworkStorageStageSidecars,
			NetworkId:  networkId,
			StartMs:    startTime.UnixMilli(),
			Page:       page,
			SidecarIds: sidecarIds[page*pageCount : min((page+1)*pageCount, len(sidecarIds))],
		}
		requests = append(requests, sidecars.Request(startTime, settings.RunMaxTime))
	}
	return requests, nil
}

// A network as its rows show it to the job.
type DeletedNetworkRecord struct {
	NetworkId server.Id
	// its network row is there: the network is not deleted, or a restore brought it back
	Exists bool
	// its deletion's record, empty and zero without one
	Source     string
	DeleteTime time.Time
}

// Whether the network was deleted and stays so: its row is gone, and its deletion is on record. A network that is only
// missing, as after a restore from before it was made, was not deleted (QD-813).
func (self *DeletedNetworkRecord) Deleted() bool {
	return self != nil && !self.Exists && self.Source != ""
}

// Each of networkIds as its rows show it, in the order given.
func GetDeletedNetworkRecords(ctx context.Context, networkIds []server.Id) (records []*DeletedNetworkRecord, returnErr error) {
	records = []*DeletedNetworkRecord{}
	if len(networkIds) == 0 {
		return records, nil
	}
	if r := server.HandleError(func() {
		byNetworkId := map[server.Id]*DeletedNetworkRecord{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `
				SELECT named.network_id, network.network_id IS NOT NULL, COALESCE(deleted_network.source, ''), deleted_network.delete_time
				FROM unnest($1::uuid[]) AS named(network_id)
				LEFT JOIN network ON network.network_id = named.network_id
				LEFT JOIN deleted_network ON deleted_network.network_id = named.network_id
			`, networkIds)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					record := &DeletedNetworkRecord{}
					var deleteTime *time.Time
					server.Raise(result.Scan(&record.NetworkId, &record.Exists, &record.Source, &deleteTime))
					if deleteTime != nil {
						record.DeleteTime = deleteTime.UTC()
					}
					byNetworkId[record.NetworkId] = record
				}
			})
		})
		for _, networkId := range networkIds {
			records = append(records, byNetworkId[networkId])
		}
	}); r != nil {
		return nil, errors.New("deleted network storage: the networks' rows did not read")
	}
	return records, nil
}

// Removes what the rows still say of a deleted network's hosted storage, once the storage is gone: a head row a
// deletion that is not an account's left (a guest's), and a quota state the nightly count wrote after the deletion.
// It changes nothing of a network whose row is there.
func RemoveDeletedNetworkStorageRows(ctx context.Context, networkId server.Id, now time.Time) (returnErr error) {
	if !server.SidecarMg2Linked() {
		return nil
	}
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			exists := false
			server.Raise(tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM network WHERE network_id = $1)`, networkId).Scan(&exists))
			if exists {
				return
			}
			copyHeldAclHeadBeforeRemovalInTx(ctx, tx, networkId, now)
			removeNetworkAclHeadInTx(ctx, tx, networkId)
			removeNetworkQuotaStateInTx(ctx, tx, networkId)
		})
	}); r != nil {
		return errors.New("deleted network storage: the rows left of the network did not go")
	}
	return nil
}
