package model

// A log in which somebody used an approval, and the next settings its Owner signed (sidecartest.SpentGrantLog), at a
// sequencer whose settings name no spend check, as every command that replays a stored log builds one, and at a re-seed
// after a site loss.

import (
	"errors"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

func newTestSpentGrantLog(t *testing.T, forged string) (*sidecartest.SpentGrantLog, sidecar.BlobCluster) {
	t.Helper()
	cluster := testReseedFakeCluster(t)
	log := sidecartest.NewSpentGrantLog(t.Context(), t, sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), cluster)
	t.Cleanup(log.Close)
	if forged != "" {
		log.ReplaceBase(log.ForgedBases()[forged])
	}
	return log, cluster
}

func TestEverySequencerJudgesAnApprovalAsApiDoes(t *testing.T) {
	for name, settings := range map[string]*ConfigLogSettings{"no settings": nil, "the defaults": DefaultConfigLogSettings(), "api's": NewApiConfigLogSettings(), "settings made by hand": {}} {
		if _, ok := NewConfigLogSequencer(testReseedFakeCluster(t), settings, nil).verifierSettings().AclSpendCheck.(*sidecar.SpendCheck); !ok {
			t.Errorf("%s: no spend check", name)
		}
	}
	for _, forged := range []string{"", "everybody is an Owner", "the approval was refused"} {
		log, cluster := newTestSpentGrantLog(t, forged)
		state, err := NewConfigLogSequencer(cluster, nil, nil).CaughtUpState(t.Context(), server.Id(log.NetworkId()))
		fork := &sidecar.ConfigForkError{}
		switch {
		case forged == "" && (err != nil || state == nil || !proto.Equal(state.Pin(), log.Tip)):
			t.Errorf("an honest log with an approval: %v", err)
		case forged != "" && (!errors.As(err, &fork) || !fork.RefusedBase || fork.N != log.BaseAt):
			t.Errorf("%s: %v, want a refused base at %d", forged, err, log.BaseAt)
		}
	}
}

func TestAReseedTakesARunWithAnApproval(t *testing.T) {
	for _, forged := range []string{"", "everybody is an Owner", "the approval was refused"} {
		log, _ := newTestSpentGrantLog(t, forged)
		signedGenesis, entries, rows := log.Stored()
		adoption, err := AdoptConfigRun(nil, []*ConfigReseedUpload{{
			SidecarId: server.Id(log.Admission.Owner().SidecarId), SignedGenesis: signedGenesis, Entries: entries, Rows: rows,
		}})
		if forged == "" && (err != nil || !proto.Equal(adoption.Tip, log.Tip)) {
			t.Errorf("an honest run with an approval: %+v (%v)", adoption, err)
		}
		if forged != "" && err == nil && proto.Equal(adoption.Tip, log.Tip) {
			t.Errorf("%s: the re-seed took the forged base", forged)
		}
	}
}
