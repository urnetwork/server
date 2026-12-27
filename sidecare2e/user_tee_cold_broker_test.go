//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEE-2 where a person's runs start together: each call reserves on the provider account's one row in turn, so on a
// broker that has served nothing yet some wait longer than the database lets them. Such a run is told when to come
// again, as at any busy provider, and is served when it does. It is never told that its machine could not be verified.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
)

// Sends a call again after the time its answer names, as a harness does that is told to come back.
type userTeePatience struct {
	next http.RoundTripper

	stateLock sync.Mutex
	// how many calls have yet to get their first answer, and what the last of them calls
	waiting int
	reached func()
	// how many calls were told to come back
	told int
}

// Counts from here: answered is called once count calls have their first answer.
func (self *userTeePatience) expect(count int, answered func()) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.waiting, self.reached, self.told = count, answered, 0
}

// How many calls were told to come back since expect.
func (self *userTeePatience) toldCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.told
}

// Notes a call's first answer.
func (self *userTeePatience) answered(told bool) {
	reached := func() func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if told {
			self.told += 1
		}
		self.waiting -= 1
		if self.waiting == 0 {
			return self.reached
		}
		return nil
	}()
	if reached != nil {
		reached()
	}
}

// See http.RoundTripper.
func (self *userTeePatience) RoundTrip(request *http.Request) (*http.Response, error) {
	defer request.Body.Close()
	for first := true; ; first = false {
		body, err := request.GetBody()
		if err != nil {
			return nil, err
		}
		attempt := request.Clone(request.Context())
		attempt.Body = body
		answer, wait, err := self.send(attempt)
		if first {
			self.answered(0 < wait)
		}
		if err != nil || wait == 0 {
			return answer, err
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-request.Context().Done():
			timer.Stop()
			return nil, request.Context().Err()
		}
	}
}

// Sends attempt: its answer, and how long to wait before the next where the answer is a busy provider's and says so.
func (self *userTeePatience) send(attempt *http.Request) (*http.Response, time.Duration, error) {
	answer, err := self.next.RoundTrip(attempt)
	if err != nil || answer.StatusCode != http.StatusServiceUnavailable {
		return answer, 0, err
	}
	body, err := io.ReadAll(answer.Body)
	answer.Body.Close()
	if err != nil {
		return nil, 0, err
	}
	answer.Body = io.NopCloser(bytes.NewReader(body))
	showUserTee(userTeeLaptop, userTeeCodexShown, string(body))
	seconds, err := strconv.Atoi(answer.Header.Get("Retry-After"))
	if err != nil || seconds < 1 || !bytes.Contains(body, []byte(strconv.Quote(string(sidecar.InferErrorCapacity)))) {
		// any other refusal is the run's end
		return answer, 0, nil
	}
	return answer, time.Duration(seconds) * time.Second, nil
}

// Closes the connections no call uses, for http.Client.CloseIdleConnections.
func (self *userTeePatience) CloseIdleConnections() {
	if next, ok := self.next.(interface{ CloseIdleConnections() }); ok {
		next.CloseIdleConnections()
	}
}

// Keeps the seller account's one row locked, as calls ahead of the case's would, until free. Nothing is reserved.
func (self *userTeeWorld) holdAccountRow(ctx context.Context) (free func()) {
	self.t.Helper()
	account := computemodel.ComputeUsdcAccountRef{Provider: int16(computeservice.ComputeProviderCodeChutes), AccountId: userTeeAccount, UnitId: userTeeUnit}
	held, freed, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var heldOnce, freedOnce sync.Once
	go func() {
		// the check runs with the row locked, and its error ends the transaction with nothing written
		ended <- computemodel.ComputeUsdcReserve(self.env, ctx, account, operator.Id(sidecar.NewId()), 1, time.Now().UTC(),
			func(computemodel.ComputeUsdcAccountState) error {
				heldOnce.Do(func() { close(held) })
				select {
				case <-freed:
				case <-ctx.Done():
				}
				return errUserTeeRowFreed
			})
	}()
	select {
	case <-held:
	case err := <-ended:
		self.t.Fatalf("lock the seller account's row: %v", err)
	}
	return func() { freedOnce.Do(func() { close(freed) }) }
}

// Ends holdAccountRow's transaction.
var errUserTeeRowFreed = errors.New("the seller account's row is free again")

// TEE-2's Also on a cold broker: 16 of her Codex runs start together while the account's row is taken. Each is told to
// come back, comes back, and is served once and paid once.
func TestE2eUserTee2ColdBroker(t *testing.T) {
	const errand, answer = "Willow canary: count the berths.", "Maple canary: three berths."
	machines := userTeeMachines(4)
	args := userTeeFastWorldArgs(machines, machines[0], userTeeRecorded)
	// her app has none of these runs, so her Codex says what came of them
	args.Close = func(closing *caseClose) {
		leaveUserTeeChecks(closing, userTeeRecorded)
		closing.Screens().Says(userTeeLaptop, userTeeCodexShown, answer, string(sidecar.InferErrorCapacity))
	}
	args.Deps = func(_ *userTeeWorld, deps *computeservice.ComputeEngineDeps) {
		// the shipped half minute, twice, would be a good part of the case
		deps.Tee.Account.CapacityRetryAfter = 5 * time.Second
	}
	runUserTeeCase(t, 2, args, func(ctx context.Context, world *userTeeWorld) {
		dana := world.addPerson(ctx, "user-tee-2-cold-dana")
		gateway := dana.openGateway(ctx)
		defer gateway.close()
		patience := &userTeePatience{next: gateway.client.Transport}
		gateway.client.Transport = patience
		plantUserTee("errand", errand)
		plantUserTee("answer", answer)
		runs := &userTeeRuns{person: dana, gateway: gateway, atOnce: userTeeCodexCount, errand: errand, answer: answer}
		runs.reset()
		together := func() {
			free := world.holdAccountRow(ctx)
			defer free()
			patience.expect(userTeeCodexCount, free)
			runs.codex(ctx, userTeeCodexCount)
			if told := patience.toldCount(); told != userTeeCodexCount {
				world.t.Fatalf("%d of %d runs were told to come back while the account's row was taken", told, userTeeCodexCount)
			}
		}

		together()
		world.reached("16 runs on a broker that had served nothing")
		// the schedule's fault leaves the broker cold again
		world.cutAt(ctx, 0, 1, dana)
		together()
		world.reached("16 more")

		world.requireScriptSpent(0)
		if calls := world.requireServedRecorded(ctx, dana); len(calls) != 2*userTeeCodexCount {
			world.t.Fatalf("the record holds %d calls, wanted one of each of the %d runs", len(calls), 2*userTeeCodexCount)
		}
		// a hold that a told run left open would still be held here
		world.requireLedger(ctx, directFixtureFunding, dana)
	})
}
