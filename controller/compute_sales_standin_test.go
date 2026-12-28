package controller

// What a test's networks can spend compute credit on, in place of the services a compute block answers for
// (sidecar/computeservice's inference_sales.go, search_sales.go and enclave_sales.go), whose answer is closed where no
// block runs: a test of a purchase opens its own network and no other.

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"

	"github.com/urnetwork/server"
)

// A service that can spend credit for the networks a test opens: sales open for them alone.
type testComputeSpendable struct {
	stateLock  sync.Mutex
	networkIds map[operator.Id]bool
}

func (self *testComputeSpendable) Spendable(env operator.Env, ctx context.Context, networkId operator.Id) (bool, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.networkIds[networkId], nil
}

func (self *testComputeSpendable) open(networkId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.networkIds[networkId] = true
}

func (self *testComputeSpendable) close(networkId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.networkIds, networkId)
}

// Registered once a test binary: the registries take one each.
var (
	testComputeSpendableOnce sync.Once
	testComputeSpendableSale = &testComputeSpendable{networkIds: map[operator.Id]bool{}}
)

// Has networkId able to spend credit on web search and on nothing else, by the answer a broker keeps in Redis for the
// programs that sell (sidecar/computeservice's sales_answer.go).
func testBrokerSearchAnswer(t testing.TB, ctx context.Context, env operator.Env, networkId server.Id) {
	t.Helper()
	redis, err := env.Redis()
	if err != nil {
		t.Fatal(err)
	}
	now := server.NowUtc()
	answer := fmt.Sprintf(`{"at_ms":%d,"until_ms":{%q:%d}}`, now.UnixMilli(), computeservice.ComputeSalesWebSearch, now.Add(time.Hour).UnixMilli())
	if err := redis.Set(ctx, computeservice.ComputeSalesRedisKey(sidecar.Id(networkId)), []byte(answer), time.Hour); err != nil {
		t.Fatal(err)
	}
}
