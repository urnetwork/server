//go:build sidecar_localstack

package model_test

// T3 for POST /network/config/adopt's model (storage-log-adopt-server): config_log_adopt_test.go's adoption, its
// refusals with nothing written, its kill-then-retry and a renewal's hand-back on the local stack's MinIO, each store a
// first metadata cluster through FileClusters in a bucket of its own (config_log_model_localstack_test.go's stack). It
// fails rather than skips when the stack is down.

import (
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/localstack"

	"github.com/urnetwork/server"
)

const (
	configLogAdoptStackEndpoint  = "127.0.0.1:59000"
	configLogAdoptStackAccessKey = "sidecar-local-test"
	configLogAdoptStackSecretKey = "sidecar-local-test-only"
	configLogAdoptStackBucket    = "sidecar-test-server-config-adopt"
)

// The stores handed out in this process, each in a bucket of its own.
var configLogAdoptStackStores atomic.Int64

// The local stack's MinIO as a first metadata cluster, in a bucket of its own, as T2's FakeBlobs give each store its
// own: a test's source and api's store hold the same network, so a shared bucket would show api the source's log
// before its adoption. Each network is new, so a bucket a run before left holds nothing of this run's.
func testConfigLogAdoptStackCluster(t testing.TB) sidecar.BlobCluster {
	ctx := t.Context()
	bucket := fmt.Sprintf("%s-%d", configLogAdoptStackBucket, configLogAdoptStackStores.Add(1))
	if err := localstack.CheckStackAddress(configLogAdoptStackEndpoint); err != nil {
		t.Fatal(err)
	}
	client, err := minio.New(configLogAdoptStackEndpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(configLogAdoptStackAccessKey, configLogAdoptStackSecretKey, ""),
		Region: "us-east-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	exists, err := client.BucketExists(ctx, bucket)
	if err != nil {
		t.Fatalf("the local stack's MinIO does not answer (local/stack.sh up): %v", err)
	}
	if !exists {
		if err := client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: "us-east-1"}); err != nil {
			t.Fatal(err)
		}
	}
	clusters, err := server.NewFileClusters(ctx, []*server.FileClusterConfig{{
		ClusterId: "meta-1",
		Kind:      server.FileClusterKindMetadata,
		First:     true,
		Endpoints: []string{configLogAdoptStackEndpoint},
		AccessKey: configLogAdoptStackAccessKey,
		SecretKey: configLogAdoptStackSecretKey,
		Bucket:    bucket,
		Region:    "us-east-1",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(clusters.Close)
	clusters.Check(ctx)
	cluster, err := clusters.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	return cluster
}

func TestConfigLogAdoptOneAdoptionOnMinio(t *testing.T) {
	server.DefaultTestEnv().Start(t)
	testConfigLogAdoptOneAdoption(t, testConfigLogAdoptStackCluster)
}

func TestConfigLogAdoptRefusesWithNothingWrittenOnMinio(t *testing.T) {
	server.DefaultTestEnv().Start(t)
	testConfigLogAdoptRefusesWithNothingWritten(t, testConfigLogAdoptStackCluster)
}

func TestConfigLogAdoptKillThenRetryOnMinio(t *testing.T) {
	server.DefaultTestEnv().Start(t)
	testConfigLogAdoptKillThenRetry(t, testConfigLogAdoptStackCluster)
}

func TestConfigLogAdoptRenewalOnMinio(t *testing.T) {
	server.DefaultTestEnv().Start(t)
	testConfigLogAdoptRenewal(t, testConfigLogAdoptStackCluster)
}

func TestConfigLogAdoptRenewalKillThenRetryOnMinio(t *testing.T) {
	server.DefaultTestEnv().Start(t)
	testConfigLogAdoptRenewalKillThenRetry(t, testConfigLogAdoptStackCluster)
}
