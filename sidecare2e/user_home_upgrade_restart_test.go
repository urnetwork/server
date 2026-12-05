//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The hosted side of the private handoff stays durable across a normal drain.
package sidecare2e

import (
	"bytes"
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
)

// Carries one ordinary user's terminal result across the hosted restart.
type userHomeUpgradeWriteResult struct {
	ack *sidecar.EvsWriteResult
	err error
}

// Names the one phone edit within the private in-process transport.
type userHomeUpgradeRestartContextKey struct{}

// Lets the first planning read see the real stopped private load balancer.
// While the new run becomes ready, later reads of this repo wait at its origin.
// The normal writer retries and sends exactly one push after readiness.
func writeUserHomeUpgradeDuringRestart(ctx context.Context, t testing.TB, world *World, networkId server.Id,
	repo *sidecar.EvsRepo, path string, body []byte,
) *sidecar.EvsWriteResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	block := world.Block(WorldBlockEvs)
	runs := block.RunCount()
	loadBalancer := &worldLb{block: block}
	repoPath := "/evs/v1/repos/" + sidecar.EvsKeyId(repo.RepoId())
	observed := make(chan int, 1)
	ready := make(chan struct{})
	var firstPlanningRead atomic.Bool
	var pushes atomic.Int32
	origin := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Context().Value(userHomeUpgradeRestartContextKey{}) != true {
			loadBalancer.ServeHTTP(w, request)
			return
		}
		if request.Method == http.MethodPost && request.URL.Path == repoPath+"/push" {
			pushes.Add(1)
		}
		if request.Method != http.MethodPost || request.URL.Path != repoPath+"/read" {
			loadBalancer.ServeHTTP(w, request)
			return
		}
		if firstPlanningRead.CompareAndSwap(false, true) {
			reply := httptest.NewRecorder()
			loadBalancer.ServeHTTP(reply, request)
			maps.Copy(w.Header(), reply.Header())
			w.WriteHeader(reply.Code)
			_, _ = reply.Body.WriteTo(w)
			observed <- reply.Code
			return
		}
		select {
		case <-ready:
			loadBalancer.ServeHTTP(w, request)
		case <-request.Context().Done():
		case <-ctx.Done():
		}
	})
	api := world.T3().Api()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("drain hosted EVS before the phone's edit: %v", err)
	}
	if err := api.ServeService(block.service, nil); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := api.ServeService(block.service, nil); err != nil {
			t.Errorf("detach the private restart observer: %v", err)
		}
		if err := api.ServeService(block.service, loadBalancer); err != nil {
			t.Errorf("restore the private EVS load balancer: %v", err)
		}
	}()
	if err := api.ServeService(block.service, origin); err != nil {
		t.Fatal(err)
	}
	editCtx := context.WithValue(ctx, userHomeUpgradeRestartContextKey{}, true)
	finished := make(chan userHomeUpgradeWriteResult, 1)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		ack, err := writeUserHomeUpgrade(editCtx, networkId, repo, path, body)
		finished <- userHomeUpgradeWriteResult{ack: ack, err: err}
	}()
	defer func() {
		cancel()
		<-joined
	}()
	select {
	case status := <-observed:
		if status != http.StatusServiceUnavailable || pushes.Load() != 0 {
			t.Fatalf("the phone's first planning read while drained got HTTP %d and %d pushes", status, pushes.Load())
		}
	case result := <-finished:
		t.Fatalf("the phone's edit finished before its unavailable planning read: %v", result.err)
	case <-ctx.Done():
		t.Fatalf("wait for the phone's planning read through the drained service: %v", ctx.Err())
	}
	if err := world.Start(WorldBlockEvs); err != nil || block.RunCount() != runs+1 {
		t.Fatalf("bring hosted EVS back for the pending phone edit: %v", err)
	}
	close(ready)
	select {
	case result := <-finished:
		if result.err != nil || result.ack == nil || pushes.Load() != 1 {
			t.Fatalf("the resumed edit did not commit in one push, observed %d: %v", pushes.Load(), result.err)
		}
		return result.ack
	case <-ctx.Done():
		t.Fatalf("wait for the phone's signed acknowledgement after restart: %v", ctx.Err())
		return nil
	}
}

// Independently checks both versions and their original signers, including
// the complete path history on the same ref that survived the first drain.
func checkUserHomeUpgradeResumedHistory(ctx context.Context, t testing.TB, reader *sidecar.EvsRepo, refId sidecar.Id, path string,
	originalText string, original *sidecar.EvsWriteResult, originalSigner sidecar.Id,
	newText string, edited *sidecar.EvsWriteResult, editSigner sidecar.Id,
) {
	t.Helper()
	history, err := reader.History(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true})
	if err != nil || history == nil || history.RefId != refId || history.HeadVersion != edited.Version ||
		!history.Whole || history.BelowUnknown || len(history.Versions) != 2 {
		t.Fatalf("the laptop did not see both retained versions on the original ref: %v", err)
	}
	want := []struct {
		ack    *sidecar.EvsWriteResult
		signer sidecar.Id
		text   string
	}{
		{ack: edited, signer: editSigner, text: newText},
		{ack: original, signer: originalSigner, text: originalText},
	}
	for index, version := range want {
		declared := history.Versions[index]
		if declared == nil || declared.Removed || declared.Ignored || declared.Version != version.ack.PathVersion ||
			declared.CommitVersion != version.ack.Version || declared.PushId != version.ack.PushId || declared.SignerSidecarId != version.signer {
			t.Fatalf("the signed history changed the acknowledged revision %d", version.ack.PathVersion)
		}
		var body bytes.Buffer
		read, err := reader.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: path, Version: version.ack.PathVersion, Fresh: true}, &body)
		if err != nil || read == nil || read.RefId != refId || read.HeadVersion != edited.Version || read.Version != version.ack.PathVersion ||
			read.CommitVersion != version.ack.Version || read.PushId != version.ack.PushId || read.SignerSidecarId != version.signer || body.String() != version.text {
			t.Fatalf("the laptop's independent read of signed revision %d differed: %v", version.ack.PathVersion, err)
		}
	}
}
