package computehost

// The block's second Redis, which holds the admissions of web searches (§14.4's {cmpa}): one that the block's
// redis-compute-admissions.yml names, that keeps nothing on disk. The engine asks it that before it admits a search
// (computeservice's checkPersistence), so an instance set up with a snapshot rule or an append-only file refuses every
// search rather than write who searched when to a disk.

import (
	"context"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar/computeservice"

	"github.com/urnetwork/server"
)

// The instance, or nil where the block's file doesn't name one: searches are refused, and the log says why.
func openHostAdmissions() *server.RedisInstance {
	instance, err := server.OpenRedisInstance(HostAdmissionsRedisFileName, nil)
	if err != nil {
		glog.Errorf("[compute]web searches are refused and everything else is served: the second Redis, which holds the admissions of searches, isn't set up: %v\n", err)
		return nil
	}
	return instance
}

// What the instance keeps on disk, for the engine's check, with a line in the log where searches are refused by it.
func hostAdmissionsPersistence(instance *server.RedisInstance) func(ctx context.Context) (*computeservice.ComputeRedisPersistence, error) {
	return func(ctx context.Context) (*computeservice.ComputeRedisPersistence, error) {
		snapshots, appendOnly, err := instance.Persistence(ctx)
		if err != nil {
			glog.Errorf("[compute]web searches are refused until the second Redis (%s) answers: %v\n", HostAdmissionsRedisFileName, err)
			return nil, err
		}
		if snapshots || appendOnly {
			glog.Errorf("[compute]web searches are refused: the second Redis (%s) writes to disk. Set `save \"\"` and `appendonly no` there, then restart this service\n", HostAdmissionsRedisFileName)
		}
		return &computeservice.ComputeRedisPersistence{Snapshots: snapshots, AppendOnly: appendOnly}, nil
	}
}
