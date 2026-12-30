// Tests for `sidecarctl evs delete-status` (owner decision 1586) on a reading a test gives: each cluster's line, and an
// exit that is 0 only when purge and drop read on and every cluster deletes.

package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

// The command ends without an error only where every cluster really deletes, and says of each other one why it does not.
func TestEvsDeleteStatusEndsWellOnlyWhenEveryClusterDeletes(t *testing.T) {
	meta := &evsDeleteStatusCluster{id: "meta-1", kind: "metadata"}
	seg := &evsDeleteStatusCluster{id: "seg-1", kind: "segment"}
	unrecorded := &evsDeleteStatusCluster{id: "seg-1", kind: "segment", withheld: "no build is recorded"}
	for _, c := range []struct {
		label   string
		reading *evsDeleteStatusReading
		text    string
		failure string
	}{
		{label: "all delete", reading: &evsDeleteStatusReading{purge: "on", drop: "on", clusters: []*evsDeleteStatusCluster{meta, seg}}, text: "seg-1 (segment): deletes"},
		{
			label: "one withholds", reading: &evsDeleteStatusReading{purge: "on", drop: "on", clusters: []*evsDeleteStatusCluster{meta, unrecorded}},
			text: "seg-1 (segment): DELETES NOTHING: no build is recorded", failure: "1 of 2 clusters",
		},
		{label: "observe", reading: &evsDeleteStatusReading{purge: "observe", drop: "on", clusters: []*evsDeleteStatusCluster{meta, seg}}, text: "purge observe, drop on", failure: "does not read on"},
		{label: "no cluster", reading: &evsDeleteStatusReading{purge: "on", drop: "on"}, failure: "no file cluster"},
	} {
		out := &bytes.Buffer{}
		err := runEvsDeleteStatusOn(t.Context(), []string{"test"}, func(ctx context.Context, env string) (*evsDeleteStatusReading, error) {
			if env != "test" {
				t.Errorf("read env %q", env)
			}
			return c.reading, nil
		}, out)
		if (err == nil) != (c.failure == "") || err != nil && !strings.Contains(err.Error(), c.failure) {
			t.Errorf("%s: ended %v, want %q", c.label, err, c.failure)
		}
		if !strings.Contains(out.String(), c.text) {
			t.Errorf("%s: printed %q, without %q", c.label, out.String(), c.text)
		}
	}
	unread := errors.New("the env's file clusters did not open")
	if err := runEvsDeleteStatusOn(t.Context(), []string{"test"}, func(context.Context, string) (*evsDeleteStatusReading, error) {
		return nil, unread
	}, &bytes.Buffer{}); !errors.Is(err, unread) {
		t.Errorf("an env that does not read ended %v", err)
	}
	for _, args := range [][]string{nil, {"test", "main"}, {"../test"}} {
		if err := runEvsDeleteStatusOn(t.Context(), args, func(context.Context, string) (*evsDeleteStatusReading, error) {
			t.Errorf("%q read an env", args)
			return nil, unread
		}, &bytes.Buffer{}); err == nil {
			t.Errorf("%q was taken", args)
		}
	}
}
