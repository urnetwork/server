package controller

// st_publish_step_root_window_test.go — the epoch step report under the owner's
// wider root commit window (2026-12-14: 14,400 blocks, two days, scheduled on
// the coordinator under the same policy hash from a later epoch). Each epoch's
// window is read from its own coordinator policy, so a v2 commit stays due
// until its epoch's window closes, and the epoch before keeps 1,200 blocks.

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/model"
)

func TestStPublishStepCommitDeadlineFollowsTheEpochsWindow(t *testing.T) {
	windows := map[uint64]uint64{10: 1_200, 11: 1_200, 12: 14_400, 13: 14_400}
	starts := map[uint64]time.Time{
		12: stPublishStepTestTime(t, "2026-12-25 18:38:00"),
		13: stPublishStepTestTime(t, "2027-01-01 18:38:00"),
	}
	turn := func(at time.Time) (*StEpochState, *stPublishStepSources) {
		current := uint64(12)
		if !at.Before(starts[13]) {
			current = 13
		}
		state := &StEpochState{Epoch: current, PendingEpoch: current, EpochStartBlock: stPublishStepTestStartBlock(current), TEpochBlocks: 50_400,
			HeadBlock: stPublishStepTestStartBlock(current), HeadBlockTime: starts[current]}
		sources := &stPublishStepSources{
			v2Epoch: func(epoch uint64) (bool, error) {
				return true, nil
			},
			v2Window: func(epoch uint64) (uint64, uint64, error) {
				return stPublishStepTestStartBlock(epoch + 1), windows[epoch], nil
			},
			publishes: func(epoch uint64) []*model.StPublish {
				return nil
			},
		}
		return state, sources
	}
	for _, c := range []struct {
		at      string
		present []string
		absent  []string
	}{
		// 4 h 22 m after epoch 12's end: a 1,200-block window would have closed at
		// 22:38; epoch 11's did, and its commit is missed
		{"2027-01-01 23:00:00",
			[]string{"12 v2commit due 01-01 18:38:00 deadline 01-03 18:38:00", "12 v2close due 01-01 18:38:00", "11 v2commit missed 12-25 22:38:00"},
			[]string{"12 v2commit missed 01-01 22:38:00"}},
		// a day in, still due
		{"2027-01-02 18:38:00",
			[]string{"12 v2commit due 01-01 18:38:00 deadline 01-03 18:38:00"}, nil},
		// inside the 15 minutes of grace after its window closed
		{"2027-01-03 18:50:00",
			[]string{"12 v2commit due 01-01 18:38:00 deadline 01-03 18:38:00"}, nil},
		// past it, missed at its window's close
		{"2027-01-03 18:54:00",
			[]string{"12 v2commit missed 01-03 18:38:00"}, nil},
	} {
		at := stPublishStepTestTime(t, c.at)
		state, sources := turn(at)
		report, err := stPublishStepReadFrom(state, 12, at, sources)
		if err != nil {
			t.Fatalf("%s: %v", c.at, err)
		}
		lines := stPublishStepTestLines(report)
		for _, want := range c.present {
			if !slices.Contains(lines, want) {
				t.Errorf("%s: %q is not reported: %q", c.at, want, lines)
			}
		}
		for _, unwanted := range c.absent {
			if slices.Contains(lines, unwanted) {
				t.Errorf("%s: %q is reported: %q", c.at, unwanted, lines)
			}
		}
	}
}

// The deadline series' description names the window the chain sets, not a
// fixed length: before 2026-12-14 it said "1,200 blocks after the epoch's
// end", which a widened window makes wrong.
func TestStPublishStepDeadlineDescriptionNamesNoFixedWindow(t *testing.T) {
	description := stPublishStepDeadlineDesc.String()
	if strings.Contains(description, "1,200") || strings.Contains(description, "four hours") {
		t.Fatalf("the deadline series names a fixed window: %s", description)
	}
	if !strings.Contains(description, "root commit window of the epoch's coordinator policy") {
		t.Fatalf("the deadline series does not say where the window comes from: %s", description)
	}
}
