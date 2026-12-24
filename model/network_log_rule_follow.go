package model

// Each process's part of the rule that a network whose plan keeps its own storage keeps its log itself
// (network_log_hosted.go's rule row; owner decisions 816, 1188 and 1203). The rule is one row of the database and the
// answer each process reads is its own (NetworkLogLocalSettings.CommunityLocal), so every process that asks for it
// follows the row from its start: api, connect, taskworker, compute, dns and all.
//
//	off      sidecar.yml's own_storage is absent, false or unread, and the row is unset: nothing changes, every
//	         network's log is api's, and each process looks again every PollInterval
//	starts   own_storage reads enabled: true and the row is unset: the first process that sees it starts the rule
//	         (StartNetworkOwnStorageRule), and each other one finds the row at its next look
//	on       the row is set: the process follows it for good and looks no more, whatever the file says from then on.
//	         The logs written since are on people's own devices, so nothing here takes the rule back
//
// Two processes may read the rule differently for a minute or two after its start, sidecar.yml's reread and one
// PollInterval. No log can be written on both sides meanwhile: the first base reads the row itself
// (ClaimNetworkLogHosted).

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

type NetworkOwnStorageRuleSettings struct {
	// How often a process looks for the switch and the row until the rule is on. Non-positive looks once.
	PollInterval time.Duration
	// Bounds each read of the row, the one at a process's start among them, which it waits for.
	ReadTimeout time.Duration
}

func DefaultNetworkOwnStorageRuleSettings() *NetworkOwnStorageRuleSettings {
	return &NetworkOwnStorageRuleSettings{
		PollInterval: 30 * time.Second,
		ReadTimeout:  5 * time.Second,
	}
}

// Follows the rule in this process until it is on, ctx ends or the answered stop, which waits for the look under way.
// The row is read before it returns, so a process that starts after the rule never answers without it, unless the
// database does not answer within ReadTimeout. settings may be nil for the defaults. Nothing where MG2 is not linked,
// whose binary has no such row.
func FollowNetworkOwnStorageRule(ctx context.Context, settings *NetworkOwnStorageRuleSettings) (stop func()) {
	if settings == nil {
		settings = DefaultNetworkOwnStorageRuleSettings()
	}
	if !server.SidecarMg2Linked() {
		return func() {}
	}
	followCtx, cancel := context.WithCancel(ctx)
	// said once, until a look says something else
	failure := ""
	on := func(on bool, err error) bool {
		text := ""
		if err != nil && followCtx.Err() == nil {
			text = err.Error()
		}
		if text != "" && text != failure {
			glog.Errorf("[own-storage]the rule for new networks is not followed yet: %s\n", text)
		}
		failure = text
		return on
	}
	if on(followNetworkOwnStorageRow(followCtx, settings)) {
		cancel()
		return func() {}
	}
	var lifetime sync.WaitGroup
	lifetime.Go(func() {
		for !on(lookNetworkOwnStorageRule(followCtx, settings)) && 0 < settings.PollInterval {
			select {
			case <-followCtx.Done():
				return
			case <-time.After(settings.PollInterval):
			}
		}
	})
	return func() {
		cancel()
		lifetime.Wait()
	}
}

// One look: follows the row where it is set, else starts the rule where sidecar.yml's switch is on. Answers whether
// the rule is on in this process.
func lookNetworkOwnStorageRule(ctx context.Context, settings *NetworkOwnStorageRuleSettings) (bool, error) {
	if on, err := followNetworkOwnStorageRow(ctx, settings); on || err != nil {
		return on, err
	}
	if !server.CurrentSidecarConfig().OwnStorage() {
		return false, nil
	}
	started, err := StartNetworkOwnStorageRule(ctx, server.NowUtc())
	if err != nil {
		return false, err
	}
	if started {
		glog.Infof("[own-storage]sidecar.yml's own_storage is on: new networks whose plan keeps its own storage keep their log themselves from now on\n")
	}
	return true, nil
}

// Turns the rule on in this process where the row says since when. Answers whether it does.
func followNetworkOwnStorageRow(ctx context.Context, settings *NetworkOwnStorageRuleSettings) (bool, error) {
	readCtx, cancel := context.WithTimeout(ctx, settings.ReadTimeout)
	defer cancel()
	var ruleTime *time.Time
	if r := server.HandleError(func() {
		server.Db(readCtx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(readCtx, `SELECT own_storage_time FROM network_log_rule WHERE rule_id = 1`).Scan(&ruleTime))
		})
	}); r != nil {
		return false, errors.New("network log hosted: the rule for new networks did not read")
	}
	if ruleTime == nil {
		return false, nil
	}
	followNetworkOwnStorageRule()
	return true, nil
}

// This process's settings with the rule on, and nothing kept from before it.
func followNetworkOwnStorageRule() {
	for {
		previous := networkLogLocalSettings.Load()
		settings := *previous
		settings.CommunityLocal = true
		if networkLogLocalSettings.CompareAndSwap(previous, &settings) {
			break
		}
	}
	networkDowngradeGraceSnapshotLocal.clear()
}
