// `sidecarctl network deleted-storage <env>` counts the hosted storage left of accounts that are gone, and with
// --queue=<count> queues its deletion (sidecarrestore/deleted_network_storage.go).
//
// Since the job network.deleted_storage exists, an account's deletion queues it in its own transaction. Accounts deleted
// before left their repos (mail, chats, files, all sealed), their logs and their devices' key objects on the clusters.
// Nothing but this command finds those, and it deletes nothing by itself:
//
//   - without --queue it reads: the logs on the first cluster, the network and deleted_network rows, and each repo of a
//     network that is gone. It prints counts, and with --list a line for each such network.
//   - with --queue=<count> it counts again and queues the job for the networks whose deletion is on record and whose log
//     reads, only while they are exactly <count>: the number the owner was shown is the number deleted. taskworker then
//     does the work; a legal hold delays no key's end and keeps only the ciphertext and the log it covers.
//
// It leaves out, and says how many: accounts whose deletion is under way, a request of the job being in the queue, and
// those deleted in the last days with none (SurveySettleInterval), so it never starts a second deletion beside one that
// is just ending. An account whose own job found its log missing is named apart: nobody can say which repos it had. So
// is a repo that a gone account's log names and that itself names no account: nothing deletes it, and its account's
// request waits in the queue for good, so this line is where somebody learns of it.
//
// One line is of accounts that exist: a plan ended, its grace is over, and the account's log does not read, so the
// deletion of its content (quota.downgrade_grace_delete) stands still. taskworker looks at such an account again after
// 1 h, then 2, 4 and so on up to 24 h, and says so each time in its log; this list names all of them at once.
//
// A log whose network has neither a row nor a record of a deletion is never queued: the account was deleted before
// deletions were recorded, or its rows were lost in a restore, and the rows cannot tell which. §19.10's restore step
// has its own path for the second.
//
// It runs as taskworker does, under the WARP_ENV that names the env, with taskworker's cluster credentials, since those
// alone reach every metadata cluster. The operator names the env twice, so a slip in either reads and queues nothing.

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecarrestore"
)

// The block whose cluster credentials the command uses, as the restore's ops step does.
const deletedStorageFileClustersService = "taskworker"

// The command's registration.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "network deleted-storage",
		usage:   "<env> [--list] [--queue=<count>] [--timeout=<duration>]",
		summary: "Count the hosted storage left of deleted accounts, deleting nothing; with --queue, queue its deletion for the accounts whose deletion is on record, only while they are exactly that many.",
		run:     runNetworkDeletedStorage,
	})
}

// How a run reaches its env. Tests replace both.
type networkDeletedStorageSettings struct {
	// Bounds the whole run: one LIST a hosted network and a few reads a repo of a network that is gone. A run that
	// ends first queued nothing and is run again. Non-positive expires at once.
	timeout time.Duration
	// The env's clusters, log reader and queue, and what closes them, refusing an env that is not the process's.
	openDeps func(ctx context.Context, env string) (*sidecarrestore.DeletedNetworkStorageDeps, func(), error)
}

// The settings of a run. A caller changes its own copy.
func defaultNetworkDeletedStorageSettings() *networkDeletedStorageSettings {
	return &networkDeletedStorageSettings{
		timeout:  time.Hour,
		openDeps: openNetworkDeletedStorageDeps,
	}
}

// The deps of a run against the env WARP_ENV names, which must be env, and what closes them.
func openNetworkDeletedStorageDeps(ctx context.Context, env string) (*sidecarrestore.DeletedNetworkStorageDeps, func(), error) {
	processEnv, err := sidecarctlProcessEnv()
	if err != nil {
		return nil, nil, err
	}
	if processEnv != env {
		return nil, nil, fmt.Errorf("this process runs as WARP_ENV=%s and was asked for %s; run it with WARP_ENV=%s", processEnv, env, env)
	}
	clusters, err := server.LoadFileClusters(ctx, deletedStorageFileClustersService, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("the file clusters: %w", err)
	}
	firstCluster, err := clusters.FirstCluster()
	if err != nil {
		clusters.Close()
		return nil, nil, err
	}
	tasks := sidecarhost.NewTasks(nil)
	return &sidecarrestore.DeletedNetworkStorageDeps{
		Blobs:     clusters,
		Tasks:     tasks,
		Sequencer: model.NewConfigLogSequencer(firstCluster, nil, nil),
		Pending: func(ctx context.Context) ([]*sidecar.TaskRequest, error) {
			return tasks.PendingRequests(ctx, model.DeletedNetworkStorageJobName)
		},
	}, func() { clusters.Close() }, nil
}

// `sidecarctl network deleted-storage`, ending early on SIGINT or SIGTERM.
func runNetworkDeletedStorage(args []string, out io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runNetworkDeletedStorageWithSettings(ctx, args, defaultNetworkDeletedStorageSettings(), out)
}

// Parses the command line, counts, and queues when told to.
func runNetworkDeletedStorageWithSettings(ctx context.Context, args []string, settings *networkDeletedStorageSettings, out io.Writer) error {
	flags := flag.NewFlagSet("network deleted-storage", flag.ContinueOnError)
	listFlag := flags.Bool("list", false, "")
	queueFlag := flags.Int("queue", -1, "")
	timeoutFlag := flags.Duration("timeout", settings.timeout, "")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	if len(positionals) != 1 {
		return sidecarctlUsageErrorf("want <env>, got %q", positionals)
	}
	queueGiven := false
	flags.Visit(func(given *flag.Flag) {
		queueGiven = queueGiven || given.Name == "queue"
	})
	if queueGiven && *queueFlag <= 0 {
		return sidecarctlUsageErrorf("--queue takes the number of accounts the count printed, above zero")
	}
	ctx, cancel := context.WithTimeout(ctx, *timeoutFlag)
	defer cancel()

	return sidecarctlServerCall(func() error {
		deps, closeDeps, err := settings.openDeps(ctx, positionals[0])
		if err != nil {
			return err
		}
		defer closeDeps()
		survey, err := sidecarrestore.SurveyDeletedNetworkStorage(ctx, deps)
		if err != nil {
			return fmt.Errorf("the count did not finish, so nothing was queued: %w", err)
		}
		printDeletedNetworkStorageSurvey(out, survey, *listFlag)
		queueableCount := len(survey.Queueable())
		if !queueGiven {
			fmt.Fprintf(out, "nothing was deleted or queued; --queue=%d would queue the deletion for the deleted accounts that read\n", queueableCount)
			return nil
		}
		if queueableCount != *queueFlag {
			return fmt.Errorf("--queue=%d, but %d deleted accounts have storage that can be deleted now: nothing was queued; look at the count again", *queueFlag, queueableCount)
		}
		queued, err := sidecarrestore.QueueDeletedNetworkStorage(ctx, deps, survey)
		if err != nil {
			return fmt.Errorf("%d of %d deletions were queued: %w; run it again, one already queued is not queued twice", queued, queueableCount, err)
		}
		fmt.Fprintf(out, "queued the deletion of the hosted storage of %d deleted accounts; taskworker runs it\n", queued)
		return nil
	})
}

// The counts, and with list a line for each network that is gone: ids and counts alone. How many are under a hold is
// said, and never which: an order may be sealed (owner decision 184), and a hold changes nothing in what is queued.
func printDeletedNetworkStorageSurvey(out io.Writer, survey *sidecarrestore.DeletedNetworkStorageSurvey, list bool) {
	fmt.Fprintf(out, "%d hosted logs, %d of them of accounts that exist\n", survey.LogCount, survey.NetworkCount)
	fmt.Fprintf(out, "%d of deleted accounts left out: their deletion is under way, %d of them did not read\n", survey.UnderWayCount, len(survey.UnderWayUnread))
	if list {
		for _, left := range survey.UnderWayUnread {
			fmt.Fprintf(out, "  %s  did not read: %v\n", left.Record.NetworkId, left.Err)
		}
	}
	fmt.Fprintf(out, "%d of deleted accounts left out: deleted in the last %v, count again later\n", survey.RecentCount, sidecarrestore.DefaultDeletedNetworkStorageJobSettings().SurveySettleInterval)
	fmt.Fprintf(out, "%d deleted accounts whose log is missing: their repos are unknown and stay\n", len(survey.LogMissing))
	if list {
		for _, record := range survey.LogMissing {
			fmt.Fprintf(out, "  %s  %s %s\n", record.NetworkId, record.Source, record.DeleteTime.Format(time.RFC3339))
		}
	}
	for _, group := range []struct {
		name  string
		lefts []*sidecarrestore.DeletedNetworkStorageLeft
	}{
		{name: "of deleted accounts", lefts: survey.Deleted},
		{name: "of accounts with neither a row nor a record of a deletion, which this never queues", lefts: survey.Unrecorded},
	} {
		repoCount, heldCount, errCount := 0, 0, 0
		for _, left := range group.lefts {
			repoCount += left.LeftCount
			if left.Held {
				heldCount += 1
			}
			if left.Err != nil {
				errCount += 1
			}
		}
		fmt.Fprintf(out, "%d %s: %d repos not yet shredded, %d accounts under a legal hold, %d that did not read\n", len(group.lefts), group.name, repoCount, heldCount, errCount)
		if !list {
			continue
		}
		for _, left := range group.lefts {
			deleted := "no record"
			if left.Record.Source != "" {
				deleted = fmt.Sprintf("%s %s", left.Record.Source, left.Record.DeleteTime.Format(time.RFC3339))
			}
			fmt.Fprintf(out, "  %s  %s  %d of %d repos left", left.Record.NetworkId, deleted, left.LeftCount, left.RepoCount)
			if left.Err != nil {
				fmt.Fprintf(out, "  did not read: %v", left.Err)
			}
			fmt.Fprintf(out, "\n")
		}
	}
	fmt.Fprintf(out, "%d repos named by a gone account's log that name no account themselves: nothing deletes them\n", len(survey.Nameless))
	if list {
		for _, repo := range survey.Nameless {
			fmt.Fprintf(out, "  %s  repo %s  %s\n", repo.NetworkId, sidecar.EvsKeyId(repo.RepoId), repo.State)
		}
	}
	fmt.Fprintf(out, "%d accounts that exist are past the grace after their plan's end: %d of them have a log that does not read, so nothing of theirs is deleted until it is repaired\n", survey.GraceDueCount, len(survey.GraceUnread))
	if list {
		for _, unread := range survey.GraceUnread {
			fmt.Fprintf(out, "  %s  grace ended %s  did not read: %v\n", unread.NetworkId, unread.EndTime.Format(time.RFC3339), unread.Err)
		}
	}
}
