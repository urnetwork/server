// The newest settled epoch of every deployment and node operator, as this
// process last saw it, which the payout group reads name their epochs by
// (provider_payout_diversity.go).
//
// An epoch's resolutions are written in one transaction, and until it commits
// every search for the newest epoch passes each row written so far. A read
// that searched for itself would pass them again for each exit and epoch it
// reads. So a process looks the newest epochs up about once a minute, one look
// at a time and within a time limit of its own, and no request waits for a
// look while the process knows the epochs. A look that fails leaves the last
// known epochs in use. An epoch that settles is read once a look has seen it.
//
// While a process knows no epochs, at its start, a read waits for the look
// that runs, in the time its request gives it, and fails with it: the rule then
// groups the exits as after any failed read.
package model

import (
	"context"
	mathrand "math/rand/v2"
	"sync"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

const (
	// How long after a look the next one may start, on average: each wait is
	// drawn from three to five quarters of it, so that processes started
	// together do not keep looking together.
	payoutNewestEpochsInterval = time.Minute
	// How long one look may take, connection included.
	payoutNewestEpochsTimeout = 2 * time.Second
)

// Every deployment and node operator with its newest settled epoch. A loose
// scan of st_payout_wallet_resolution_coldkey finds the deployments and
// operators, and one search finds each one's newest epoch.
const payoutNewestEpochsSql = `
	WITH RECURSIVE resolution_scope AS (
		(
			SELECT deployment_key, no_id
			FROM st_payout_wallet_resolution
			ORDER BY deployment_key, no_id
			LIMIT 1
		)
		UNION ALL
		SELECT next_scope.deployment_key, next_scope.no_id
		FROM resolution_scope
		CROSS JOIN LATERAL (
			SELECT deployment_key, no_id
			FROM st_payout_wallet_resolution
			WHERE (deployment_key, no_id) > (resolution_scope.deployment_key, resolution_scope.no_id)
			ORDER BY deployment_key, no_id
			LIMIT 1
		) next_scope
	)
	SELECT resolution_scope.deployment_key, resolution_scope.no_id, newest.epoch
	FROM resolution_scope
	CROSS JOIN LATERAL (
		SELECT max(epoch) AS epoch
		FROM st_payout_wallet_resolution
		WHERE
			deployment_key = resolution_scope.deployment_key AND
			no_id = resolution_scope.no_id
	) newest
	WHERE newest.epoch IS NOT NULL
`

// One deployment and node operator, and the newest epoch with resolutions.
type payoutNewestEpoch struct {
	deploymentKey string
	noId          int64
	epoch         int64
}

// Looks the newest epochs up, on a replica when one is attached. ctx carries
// the look's own time: its end is counted and returned like any error, and not
// reported as an unexpected one.
func lookUpPayoutNewestEpochs(ctx context.Context) ([]payoutNewestEpoch, error) {
	return server.HandleRequestError2(ctx, func() ([]payoutNewestEpoch, error) {
		newestEpochs := []payoutNewestEpoch{}
		var lookErr error
		server.ReplicaDb(ctx, func(conn server.PgConn) {
			rows, err := conn.Query(ctx, payoutNewestEpochsSql)
			if err != nil {
				lookErr = err
				return
			}
			defer rows.Close()
			for rows.Next() {
				var newestEpoch payoutNewestEpoch
				if err := rows.Scan(&newestEpoch.deploymentKey, &newestEpoch.noId, &newestEpoch.epoch); err != nil {
					lookErr = err
					return
				}
				newestEpochs = append(newestEpochs, newestEpoch)
			}
			lookErr = rows.Err()
		}, server.OptReadOnly(), server.OptNoRetry())
		return newestEpochs, lookErr
	}, func(err error) ([]payoutNewestEpoch, error) {
		return nil, err
	})
}

// One look, for the reads that wait for it.
type payoutNewestEpochsLook struct {
	// closed when the look has ended, after the rest is set
	done         chan struct{}
	newestEpochs []payoutNewestEpoch
	err          error
}

// The newest epochs this process knows, and its looks. Safe for concurrent
// use.
type payoutNewestEpochs struct {
	lookUp func(context.Context) ([]payoutNewestEpoch, error)
	now    func() time.Time

	stateLock    sync.Mutex
	newestEpochs []payoutNewestEpoch
	// whether a look has succeeded
	known bool
	// the running look, nil while none runs
	running *payoutNewestEpochsLook
	// when the next look is due, once a look has succeeded
	nextLookTime time.Time
	// looks failed since the last that succeeded
	failureCount int
}

func newPayoutNewestEpochs(lookUp func(context.Context) ([]payoutNewestEpoch, error), now func() time.Time) *payoutNewestEpochs {
	return &payoutNewestEpochs{lookUp: lookUp, now: now}
}

var payoutGroupNewestEpochs = newPayoutNewestEpochs(lookUpPayoutNewestEpochs, time.Now)

func init() {
	server.OnReset(func() {
		payoutGroupNewestEpochs.clear()
	})
}

// The newest epochs this process knows. Starts a look when one is due and none
// runs. Only while the process knows no epochs does it wait, for the running
// look and no longer than ctx, and return its error. The caller must not change
// the result.
func (self *payoutNewestEpochs) get(ctx context.Context) ([]payoutNewestEpoch, error) {
	newestEpochs, look := self.startDueLook()
	if look == nil {
		return newestEpochs, nil
	}
	select {
	case <-look.done:
		return look.newestEpochs, look.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// The epochs the process knows, or while it knows none the look that runs.
func (self *payoutNewestEpochs) startDueLook() ([]payoutNewestEpoch, *payoutNewestEpochsLook) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.running == nil && (!self.known || !self.now().Before(self.nextLookTime)) {
		look := &payoutNewestEpochsLook{done: make(chan struct{})}
		self.running = look
		go server.HandleError(func() {
			defer close(look.done)
			self.run(look)
		})
	}
	if self.known {
		return self.newestEpochs, nil
	}
	return nil, self.running
}

// Looks once and keeps what it found, or the last known epochs when it fails.
// One failed look is quiet: another in a row is logged.
func (self *payoutNewestEpochs) run(look *payoutNewestEpochsLook) {
	// no request's end ends the look
	ctx, cancel := context.WithTimeout(context.Background(), payoutNewestEpochsTimeout)
	defer cancel()
	look.newestEpochs, look.err = self.lookUp(ctx)

	failureCount := 0
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.running != look {
			// clear overtook it
			return
		}
		self.running = nil
		self.nextLookTime = self.now().Add(payoutNewestEpochsWait())
		if look.err != nil {
			self.failureCount += 1
			failureCount = self.failureCount
			return
		}
		self.newestEpochs = look.newestEpochs
		self.known = true
		self.failureCount = 0
	}()
	// a process without epochs looks again with its next read: say so at the
	// second, fourth, eighth failure and so on
	if 1 < failureCount && failureCount&(failureCount-1) == 0 {
		glog.Warningf("[nclm]findproviders2 newest epoch looks fail: %d in a row, the last: %v\n", failureCount, look.err)
	}
}

// Forgets the epochs. A look that runs leaves nothing behind.
func (self *payoutNewestEpochs) clear() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.newestEpochs = nil
	self.known = false
	self.running = nil
	self.nextLookTime = time.Time{}
	self.failureCount = 0
}

// The wait from one look to the next.
func payoutNewestEpochsWait() time.Duration {
	return payoutNewestEpochsInterval*3/4 + mathrand.N(payoutNewestEpochsInterval/2)
}

// The newest epochCount epochs of every deployment and node operator, as the
// arrays providerEarningColdkeysSql takes.
func payoutSettledEpochArgs(newestEpochs []payoutNewestEpoch, epochCount int) (deploymentKeys []string, noIds []int64, epochs []int64) {
	deploymentKeys, noIds, epochs = []string{}, []int64{}, []int64{}
	for _, newestEpoch := range newestEpochs {
		for epoch := max(0, newestEpoch.epoch-int64(epochCount)+1); epoch <= newestEpoch.epoch; epoch += 1 {
			deploymentKeys = append(deploymentKeys, newestEpoch.deploymentKey)
			noIds = append(noIds, newestEpoch.noId)
			epochs = append(epochs, epoch)
		}
	}
	return
}
