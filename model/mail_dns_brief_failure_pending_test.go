//go:build sidecar_pending

// A brief lapse and its recovery must reach the enrolled reader even when
// neither operation was a repair and no persistent alarm was raised.
package model

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Use the real worker, authenticated read and serialized fields so the same
// fixture can also exercise a writer that only retained the final answer.
func TestMailDnsBriefFailureHistory(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		networkId, userId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "mail-"+userId.String(), userId)
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		owner := session.NewLocalClientSession(ctx, "192.0.2.4:3000", session.NewByJwt(networkId, userId, "personal", false, false))
		t.Cleanup(owner.Cancel)
		apex := label + "." + root
		host := &fakeMailDnsHost{values: map[string]string{}}
		job := NewMailDnsJob(host)
		job.Alarm = func(reason string, page bool) {}
		start := server.NowUtc().Truncate(time.Millisecond).Add(-time.Hour)
		if _, err := job.Run(ctx, root, nil, start); err != nil {
			t.Fatal(err)
		}
		for i, value := range []string{"", "10 elsewhere.example.", "", ""} {
			if value == "" {
				delete(host.values, apex+" MX")
			} else {
				host.values[apex+" MX"] = value
			}
			at := start.Add(time.Duration(i+1) * time.Minute)
			if err := job.check(ctx, networkId, root, &MailDnsPass{Before: at}, at); err != nil {
				t.Fatal(err)
			}
		}
		records, err := GetMailRecords(owner, false, false, false)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(records)
		if err != nil {
			t.Fatal(err)
		}
		var reply struct {
			Domains []struct {
				Observations []*MailRecordChange `json:"observations"`
			} `json:"domains"`
		}
		if err := json.Unmarshal(encoded, &reply); err != nil {
			t.Fatal(err)
		}
		var changes []*MailRecordChange
		for _, domain := range reply.Domains {
			for _, event := range domain.Observations {
				if event.Owner == apex && event.Type == "MX" {
					changes = append(changes, event)
				}
			}
		}
		if len(changes) != 2 || changes[0].Action != "check.ok" || changes[1].Action != "check.wrong" ||
			changes[0].Time != start.Add(3*time.Minute).UnixMilli() || changes[1].Time != start.Add(2*time.Minute).UnixMilli() {
			t.Fatalf("brief MX lapse and recovery lost or repeated: %s", encoded)
		}
	})
}
