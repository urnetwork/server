//go:build sidecar_testhooks && !windows

package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The index mode runs SEARCH-M10-40's driver through its counting store: the off and indexed legs commit content
// pushes, the indexed leg's carry their writers' index writes, which cost more metadata bytes a push than the off
// leg's, both drain, and the companion leg, which the driver does not run yet, fails closed with its reason and ends the
// run there. The index's records pad to at most 16 KiB each, so they ride staged in the push that changes the
// documents (DESIGN §11.7): the push grows, and no segment is uploaded beside it.
func TestIndexModeRunsTheSearchNotesLoad(t *testing.T) {
	newLoad, ok := indexLoads()[indexLoadSearchNotes]
	if !ok {
		t.Fatalf("no load %q in a sidecar_testhooks build", indexLoadSearchNotes)
	}
	load, err := newLoad(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer load.Close()
	blobs := sidecartest.NewFakeBlobs(sidecar.RealClock{}, nil, nil, nil)
	settings := DefaultIndexSettings()
	settings.LegDuration = 2 * time.Second
	settings.Legs = settings.Legs[:3]
	measurement := &IndexMeasurement{RowHeader: RowHeader{CommitSet: fixtureCommitSet(), Settings: map[string]string{}}}
	err = RunIndex(context.Background(), load, blobs, nil, settings, measurement)
	if err == nil || !strings.Contains(err.Error(), "companion") {
		t.Fatalf("the companion leg: %v", err)
	}
	off, indexed := measurement.Leg("off"), measurement.Leg(IndexClassIndexed)
	if off == nil || indexed == nil || off.Failure != "" || indexed.Failure != "" || !off.Drained || !indexed.Drained {
		t.Fatalf("the legs: %+v %+v", off, indexed)
	}
	if off.ContentPushes[IndexContentInRef] == 0 || indexed.ContentPushes[IndexContentInRef] == 0 || indexed.Events[IndexEventIndexedPush] == 0 {
		t.Fatalf("pushes: off %v, indexed %v %v", off.ContentPushes, indexed.ContentPushes, indexed.Events)
	}
	// what a push costs the metadata clusters: its writes, and their bytes by size class
	writesPerPush := func(leg *IndexLeg) (count float64, byteCount float64) {
		for _, operation := range leg.Operations {
			if operation.Kind == CountedCreate || operation.Kind == CountedOverwrite {
				count += float64(operation.Count)
				byteCount += float64(operation.Count * operation.ObjectByteCount)
			}
		}
		pushCount := float64(leg.ContentPushes[IndexContentInRef])
		return count / pushCount, byteCount / pushCount
	}
	// a push's index writes ride in its own objects and its own head CAS, so they cost bytes and need no write more
	offCount, offByteCount := writesPerPush(off)
	indexedCount, indexedByteCount := writesPerPush(indexed)
	if indexedCount < offCount || indexedByteCount <= offByteCount {
		t.Errorf("the indexed leg wrote %v writes and %v bytes a push, the off leg %v and %v", indexedCount, indexedByteCount, offCount, offByteCount)
	}
	for _, leg := range []*IndexLeg{off, indexed} {
		if leg.HddPutCount != 0 {
			t.Errorf("the %s leg uploaded %d segments beside its pushes", leg.Name, leg.HddPutCount)
		}
	}
	t.Logf("a push: indexed %v writes, %v bytes, %d segment puts; off %v writes, %v bytes, %d segment puts", indexedCount, indexedByteCount, indexed.HddPutCount,
		offCount, offByteCount, off.HddPutCount)
	if companion := measurement.Leg(IndexClassCompanion); companion == nil || !strings.Contains(companion.Failure, "companion") {
		t.Errorf("the companion leg's failure: %+v", companion)
	}
	if !measurement.Smoke {
		t.Error("legs of two seconds read as evidence")
	}
}
