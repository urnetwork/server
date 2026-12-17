package model

// st_makeup_model.go — the automatic make-up's journal (controller/st_makeup.go):
// its audit events live in st_demand_event beside the funder's, one kind for each
// step, with every input and transaction in their data. Read-only here; the
// events are written with AddStDemandEvent.

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/urnetwork/server/v2026"
)

// StDemandEvent is one recorded event of the demand deposit's funder or of the
// automatic make-up.
type StDemandEvent struct {
	EventTime time.Time
	Epoch     uint64
	Kind      string
	Data      map[string]any
}

// GetStDemandEventsOfKinds is a deployment's events of the given kinds whose
// epoch is at least fromEpoch, oldest first.
func GetStDemandEventsOfKinds(ctx context.Context, deploymentKey StDeploymentKey, kinds []string, fromEpoch uint64) []*StDemandEvent {
	key := requireStDeploymentKey(deploymentKey)
	events := []*StDemandEvent{}
	if len(kinds) == 0 {
		return events
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT event_time, epoch, kind, data FROM st_demand_event
			WHERE deployment_key = $1 AND kind = ANY($2) AND epoch >= $3
			ORDER BY event_time, event_id
		`, key, kinds, int64(min(fromEpoch, uint64(^uint64(0)>>1))))
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var eventTime time.Time
				var epoch int64
				var kind string
				var raw []byte
				server.Raise(result.Scan(&eventTime, &epoch, &kind, &raw))
				data := map[string]any{}
				decoder := json.NewDecoder(bytes.NewReader(raw))
				decoder.UseNumber()
				if decoder.Decode(&data) != nil || epoch < 0 {
					continue
				}
				events = append(events, &StDemandEvent{EventTime: eventTime.UTC(), Epoch: uint64(epoch), Kind: kind, Data: data})
			}
		})
	})
	return events
}
