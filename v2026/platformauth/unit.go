package platformauth

// The issuing job: one run issues the day's server keys, and the day's
// key-history and extender directory signer keys (G6, G8), and exits. A timer
// on one host runs it daily, in IssueSettings' window, with the root mounted
// for that run alone (connect PLATFORM-AUTH.md §7); the owner runs it by hand
// to bootstrap or to replace a key, which the watch alerts on as unscheduled.

import (
	"context"
	"crypto/mldsa"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// What a run reads besides its arguments. Tests replace each.
type issueRunDependencies struct {
	loadRoot       func(path string) (rootKey, error)
	loadWrapSecret func() ([]byte, error)
	loadHosts      func() ([]string, error)
	issuerHost     func() string
	issues         func(ctx context.Context, since time.Time) []*model.PlatformAuthIssue
	insert         func(ctx context.Context, key *model.PlatformAuthServerKey)
	now            func() time.Time
}

// A loaded root and its id.
type rootKey struct {
	root  *mldsa.PrivateKey
	keyId [protocol.PlatformKeyIdSize]byte
}

func defaultIssueRunDependencies() *issueRunDependencies {
	return &issueRunDependencies{
		loadRoot: func(path string) (rootKey, error) {
			root, keyId, err := LoadRoot(path)
			return rootKey{root: root, keyId: keyId}, err
		},
		loadWrapSecret: LoadWrapSecret,
		loadHosts: func() ([]string, error) {
			servicesYamlBytes, err := loadServicesYaml()
			if err != nil {
				return nil, err
			}
			return InventoryHosts(servicesYamlBytes)
		},
		issuerHost: func() string {
			host, _ := server.Host()
			if host == "" {
				return "unknown"
			}
			return host
		},
		issues: func(ctx context.Context, since time.Time) (issues []*model.PlatformAuthIssue) {
			return model.GetPlatformAuthIssues(ctx, since)
		},
		insert: model.InsertPlatformAuthServerKey,
		now:    time.Now,
	}
}

// Issues the day's server keys, once. A daily run (manual false) issues only
// in its window and only when no daily issue was made in today's window yet,
// so a timer that fires twice issues once. A manual run issues at once.
func RunIssue(ctx context.Context, rootPath string, manual bool) error {
	return runIssue(ctx, rootPath, manual, DefaultIssueSettings(), defaultIssueRunDependencies())
}

func runIssue(ctx context.Context, rootPath string, manual bool, settings *IssueSettings, dependencies *issueRunDependencies) error {
	now := dependencies.now().UTC()
	schedule := model.PlatformAuthScheduleManual
	if !manual {
		schedule = model.PlatformAuthScheduleDaily
		if !settings.InWindow(now) {
			return fmt.Errorf("a daily issue runs from %s for %s, UTC; it is %s", settings.TimeOfDay, settings.Window, now.Format(time.RFC3339))
		}
		windowStart := settings.windowStart(now)
		for _, issue := range dependencies.issues(ctx, windowStart) {
			if issue.Schedule == model.PlatformAuthScheduleDaily {
				glog.Infof("[platformauth]today's daily issue was made at %s\n", issue.IssueTime.Format(time.RFC3339))
				return nil
			}
		}
	}
	loaded, err := dependencies.loadRoot(rootPath)
	if err != nil {
		return err
	}
	if loaded.root == nil {
		return errors.New("no root")
	}
	wrapSecret, err := dependencies.loadWrapSecret()
	if err != nil {
		return err
	}
	hosts, err := dependencies.loadHosts()
	if err != nil {
		return err
	}
	issued, err := IssueServerKeys(ctx, loaded.root, wrapSecret, hosts, dependencies.issuerHost(), schedule, now, settings, dependencies.insert)
	glog.Infof("[platformauth]issued %d of %d server keys under root %x (%s)\n", len(issued), len(hosts), loaded.keyId[:8], schedule)
	if err != nil {
		return err
	}
	signerIssued, err := IssueSignerKeys(ctx, loaded.root, wrapSecret, dependencies.issuerHost(), schedule, now, settings, dependencies.insert)
	glog.Infof("[platformauth]issued %d of %d signer keys under root %x (%s)\n", len(signerIssued), len(SignerPurposes), loaded.keyId[:8], schedule)
	return err
}
