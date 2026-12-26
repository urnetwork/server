//go:build linux && amd64 && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_storage_test.go -- what a network stores with us beside its plan and its credit (owner decisions 1341 and 1426):
// the hour that passes, which taskworker charges, and how much one network's plan includes. The amount is a row of that
// network's own, as an operator writes one, so every other journey keeps the plans' 10 GB, and no journey needs 10 GB of files.

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"

	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The hourly run of taskworker over every network, one at a time.
type aloneStorage struct {
	compute *aloneCompute
	runLock sync.Mutex
}

// The networks that taskworker's compute_storage names, read by the same statement, with a look at one of them.
type aloneStorageSampler struct {
	networkId sidecar.Id
	// its bytes above what its plan includes, 0 while it is not named
	aboveByteCount int64
}

func (self *aloneStorageSampler) StorageSample(ctx context.Context, after *sidecar.Id, limit int) ([]*computeledger.ComputeStorageSample, error) {
	page, err := model.NetworkStorageChargeSampleNetworks(ctx, (*server.Id)(after), limit)
	if err != nil {
		return nil, err
	}
	samples := []*computeledger.ComputeStorageSample{}
	for _, each := range page {
		sample := &computeledger.ComputeStorageSample{NetworkId: sidecar.Id(each.NetworkId), StoredByteCount: each.StoredByteCount}
		if sample.NetworkId == self.networkId {
			self.aboveByteCount = sample.StoredByteCount
		}
		samples = append(samples, sample)
	}
	return samples, nil
}

// An hour of storage passes. Answers what lay above the network's included amount in it, and what an hour of that costs.
func (self *aloneStorage) hour(ctx context.Context, networkId sidecar.Id) (string, error) {
	self.runLock.Lock()
	defer self.runLock.Unlock()
	sampler := &aloneStorageSampler{networkId: networkId}
	if _, err := computeledger.ComputeStorageCharge(self.compute.env, ctx, self.compute.ledger, sampler); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(map[string]int64{"above_byte_count": sampler.aboveByteCount,
		"hour_nano_usd": computeledger.ComputeStorageHourNanoUsd(self.compute.ledger, sampler.aboveByteCount)})
	return string(encoded), err
}

func (self *aloneStorage) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	of("/storage/hour", func(ctx context.Context, value func(name string) string) (string, error) {
		networkId, err := sidecar.ParseId(value("network_id"))
		if err != nil {
			return "", err
		}
		return self.hour(ctx, networkId)
	})
	of("/storage/included", func(ctx context.Context, value func(name string) string) (string, error) {
		networkId, err := sidecar.ParseId(value("network_id"))
		if err != nil {
			return "", err
		}
		byteCount, err := strconv.ParseInt(value("byte_count"), 10, 64)
		if err != nil {
			return "", err
		}
		if byteCount <= 0 {
			return "", errors.New("a plan with storage includes some")
		}
		return "", model.SetNetworkSidecarLimit(ctx, server.Id(networkId), "storage", byteCount, "a journey: an included amount that its few files pass")
	})
}
