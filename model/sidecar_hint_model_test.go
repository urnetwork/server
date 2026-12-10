package model

// POST /sidecar/hint's rate and its hint on the private test Redis (D-PROTO-24, §6.8's Local stores, §18.7's Community
// wakes): 600 items a minute a network counted all or none in api-13's {sq_<network_id>} family, a refused count
// answering how long its window still runs; and the content-free evs hint written as an owning service writes one,
// the script on the target's {scp_<C>} and then the evs-class wake for a token holder, due at once for a phone whose
// app sleeps. The targets' read needs MG1's tables and is sidecar_hint_model_pending_test.go's.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/pushservice"

	"github.com/urnetwork/server"
)

// The counter as Redis holds it, and how long it still lives; "" for none.
func testSidecarHintRateHeld(t testing.TB, ctx context.Context, networkId server.Id) (held string, ttl time.Duration) {
	t.Helper()
	server.Redis(ctx, func(client server.RedisClient) {
		var err error
		held, err = client.Get(ctx, sidecarHintRateKey(networkId)).Result()
		if err != nil {
			held = ""
			return
		}
		ttl, err = client.PTTL(ctx, sidecarHintRateKey(networkId)).Result()
		if err != nil {
			t.Fatal(err)
		}
	})
	return
}

// The items counted for networkId in now's window.
func testSidecarHintItemCount(t testing.TB, ctx context.Context, networkId server.Id, now time.Time) int64 {
	t.Helper()
	itemCount, err := GetSidecarHintItemCount(ctx, networkId, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	return itemCount
}

// The wake-queue entries of clientId.
func testSidecarHintQueued(t testing.TB, ctx context.Context, clientId server.Id) []*pushservice.WakeEntry {
	t.Helper()
	settings := pushservice.DefaultWakeQueueSettings()
	key := pushservice.WakeQueueKey(pushservice.WakeQueueShard(connect.Id(clientId), settings.ShardCount))
	streamEntries, err := NewSidecarPushRedis(nil).StreamRange(ctx, key, "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	entries := []*pushservice.WakeEntry{}
	for _, streamEntry := range streamEntries {
		entry, err := pushservice.ParseWakeEntry(streamEntry)
		if err != nil {
			t.Fatal(err)
		}
		if entry.ClientId == connect.Id(clientId) {
			entries = append(entries, entry)
		}
	}
	return entries
}

// The hints in clientId's {scp_<C>}hint, oldest first.
func testSidecarHintStream(t testing.TB, ctx context.Context, clientId server.Id) []*protocol.PushHint {
	t.Helper()
	streamEntries, err := NewSidecarPushRedis(nil).StreamRange(ctx, pushservice.HintStreamKey(connect.Id(clientId)), "", 1000)
	if err != nil {
		t.Fatal(err)
	}
	hints := []*protocol.PushHint{}
	for _, streamEntry := range streamEntries {
		hint, err := pushservice.ParseHintEntry(streamEntry)
		if err != nil {
			t.Fatal(err)
		}
		hints = append(hints, hint)
	}
	return hints
}

// The version {scp_<C>}ver holds for topic, "" for none.
func testSidecarHintVersion(t testing.TB, ctx context.Context, clientId server.Id, topic string) string {
	t.Helper()
	fieldValues, err := NewSidecarPushRedis(nil).HashGetAll(ctx, pushservice.HintVersionsKey(connect.Id(clientId)))
	if err != nil {
		t.Fatal(err)
	}
	return string(fieldValues[topic])
}

// 600 items a minute a network, all of a call's items or none: a call past the limit counts nothing and learns how
// long the window still runs; another network has its own budget; the window turns on the minute; and the counter
// is one {sq_<network_id>} key in the family's form, living 48 h past its last write.
func TestSidecarHintRateCountsAllOrNoneAMinuteANetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, otherNetworkId := server.NewId(), server.NewId()
		settings := DefaultSidecarHintRateSettings()
		if settings.ItemsPerWindow != 600 || settings.Window != time.Minute || settings.KeyTtl != 48*time.Hour {
			t.Fatalf("the defaults: %+v", settings)
		}
		windowStart := time.UnixMilli(1_800_000_040_000 / 60_000 * 60_000)
		now := windowStart.Add(12_345 * time.Millisecond)

		for i := range 9 {
			if retryAfterMs, err := CountSidecarHintItems(ctx, networkId, 64, now, settings); err != nil || retryAfterMs != 0 {
				t.Fatalf("call %d: %d ms, %v", i, retryAfterMs, err)
			}
		}
		if itemCount := testSidecarHintItemCount(t, ctx, networkId, now); itemCount != 576 {
			t.Fatalf("%d items counted, want 576", itemCount)
		}
		// 25 more would pass 600: none of them is counted, and the wait is the window's rest
		retryAfterMs, err := CountSidecarHintItems(ctx, networkId, 25, now, settings)
		if err != nil || retryAfterMs != 60_000-12_345 {
			t.Fatalf("past the limit: %d ms, %v", retryAfterMs, err)
		}
		if itemCount := testSidecarHintItemCount(t, ctx, networkId, now); itemCount != 576 {
			t.Fatalf("a refused call counted: %d items", itemCount)
		}
		// 24 fill it exactly, and then not one more
		if retryAfterMs, err := CountSidecarHintItems(ctx, networkId, 24, now, settings); err != nil || retryAfterMs != 0 {
			t.Fatalf("the last 24: %d ms, %v", retryAfterMs, err)
		}
		if retryAfterMs, err := CountSidecarHintItems(ctx, networkId, 1, now, settings); err != nil || retryAfterMs != 60_000-12_345 {
			t.Fatalf("one past 600: %d ms, %v", retryAfterMs, err)
		}
		// in the window's last millisecond the wait is 1, never 0, which would read as counted
		if retryAfterMs, err := CountSidecarHintItems(ctx, networkId, 1, windowStart.Add(59_999*time.Millisecond), settings); err != nil || retryAfterMs != 1 {
			t.Fatalf("the window's last ms: %d ms, %v", retryAfterMs, err)
		}

		held, ttl := testSidecarHintRateHeld(t, ctx, networkId)
		if want := fmt.Sprintf("%d:600", windowStart.UnixMilli()/60_000); held != want {
			t.Errorf("the counter holds %q, want %q", held, want)
		}
		if ttl <= 47*time.Hour || 48*time.Hour < ttl {
			t.Errorf("the counter lives %s, want 48 h past its last write", ttl)
		}
		if key := sidecarHintRateKey(networkId); key != "{sq_"+networkId.String()+"}rate:sidecar_hint_items" {
			t.Errorf("the counter's key %q", key)
		}

		// another network's budget is its own
		if retryAfterMs, err := CountSidecarHintItems(ctx, otherNetworkId, 64, now, settings); err != nil || retryAfterMs != 0 {
			t.Fatalf("another network: %d ms, %v", retryAfterMs, err)
		}
		// the window turns: the next minute counts afresh, and the minute before reads as none of this one's
		next := windowStart.Add(time.Minute)
		if itemCount := testSidecarHintItemCount(t, ctx, networkId, next); itemCount != 0 {
			t.Fatalf("%d items of the minute before read in the next", itemCount)
		}
		if retryAfterMs, err := CountSidecarHintItems(ctx, networkId, 64, next, settings); err != nil || retryAfterMs != 0 {
			t.Fatalf("the next minute: %d ms, %v", retryAfterMs, err)
		}
		// A host whose clock is still in the previous minute cannot reopen that window or erase the new count.
		if retryAfterMs, err := CountSidecarHintItems(ctx, networkId, 1, next.Add(-time.Millisecond), settings); err != nil || retryAfterMs != 1 {
			t.Fatalf("a call from the previous minute: %d ms, %v", retryAfterMs, err)
		}
		if itemCount := testSidecarHintItemCount(t, ctx, networkId, next); itemCount != 64 {
			t.Fatalf("%d items counted in the next minute, want 64", itemCount)
		}
		// a call of more than the whole limit never passes, whatever the window holds
		if retryAfterMs, err := CountSidecarHintItems(ctx, server.NewId(), 601, now, settings); err != nil || retryAfterMs == 0 {
			t.Fatalf("601 items at once: %d ms, %v", retryAfterMs, err)
		}
		// a counter in no form the script writes counts as none used, and is replaced
		server.Redis(ctx, func(client server.RedisClient) {
			if err := client.Set(ctx, sidecarHintRateKey(otherNetworkId), "not a counter", time.Hour).Err(); err != nil {
				t.Fatal(err)
			}
		})
		if retryAfterMs, err := CountSidecarHintItems(ctx, otherNetworkId, 600, now, settings); err != nil || retryAfterMs != 0 {
			t.Fatalf("over a counter in another form: %d ms, %v", retryAfterMs, err)
		}
		if itemCount := testSidecarHintItemCount(t, ctx, otherNetworkId, now); itemCount != 600 {
			t.Fatalf("%d items counted over a counter in another form", itemCount)
		}
	})
}

// A count the rate cannot run with is an error before Redis is asked, never a pass: no network, no items, and
// settings out of range.
func TestSidecarHintRateRefusesWhatItCannotCount(t *testing.T) {
	ctx := context.Background()
	now := time.UnixMilli(1_800_000_000_000)
	networkId := server.NewId()
	broken := func(update func(settings *SidecarHintRateSettings)) *SidecarHintRateSettings {
		settings := DefaultSidecarHintRateSettings()
		update(settings)
		return settings
	}
	for name, count := range map[string]func() (uint32, error){
		"no network": func() (uint32, error) { return CountSidecarHintItems(ctx, server.Id{}, 1, now, nil) },
		"no items":   func() (uint32, error) { return CountSidecarHintItems(ctx, networkId, 0, now, nil) },
		"negative":   func() (uint32, error) { return CountSidecarHintItems(ctx, networkId, -1, now, nil) },
		"before the epoch": func() (uint32, error) {
			return CountSidecarHintItems(ctx, networkId, 1, time.UnixMilli(-1), nil)
		},
		"no limit": func() (uint32, error) {
			return CountSidecarHintItems(ctx, networkId, 1, now, broken(func(settings *SidecarHintRateSettings) { settings.ItemsPerWindow = 0 }))
		},
		"no window": func() (uint32, error) {
			return CountSidecarHintItems(ctx, networkId, 1, now, broken(func(settings *SidecarHintRateSettings) { settings.Window = 0 }))
		},
		"a ttl inside the window": func() (uint32, error) {
			return CountSidecarHintItems(ctx, networkId, 1, now, broken(func(settings *SidecarHintRateSettings) { settings.KeyTtl = time.Second }))
		},
		"no time for redis": func() (uint32, error) {
			return CountSidecarHintItems(ctx, networkId, 1, now, broken(func(settings *SidecarHintRateSettings) { settings.RedisTimeout = 0 }))
		},
	} {
		if retryAfterMs, err := count(); !errors.Is(err, ErrSidecarHintRate) || retryAfterMs != 0 {
			t.Errorf("%s: %d ms, %v", name, retryAfterMs, err)
		}
	}
}

// Only an evs:<repo_id> topic in the form subscribers match, at a version above 0, is written: anything else is
// refused before any writer runs.
func TestSidecarHintEvsTakesAnEvsTopicAlone(t *testing.T) {
	ctx := context.Background()
	repoId := sidecar.NewId()
	for name, topic := range map[string]string{
		"core":            sidecar.PushTopicCore,
		"team":            sidecar.PushTopicTeam,
		"mail":            sidecar.PushTopicMail,
		"gkm":             sidecar.PushTopicGkm,
		"a gkm group":     sidecar.PushTopicGkmGroup(repoId),
		"32 hex":          "evs:" + sidecar.EvsKeyId(repoId),
		"the zero repo":   sidecar.PushTopicEvs(sidecar.Id{}),
		"no repo":         "evs:",
		"nothing":         "",
		"an evs sub path": sidecar.PushTopicEvs(repoId) + "/ref",
	} {
		if err := SidecarHintEvs(ctx, server.NewId(), topic, 1); !errors.Is(err, ErrSidecarHintEvs) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := SidecarHintEvs(ctx, server.NewId(), sidecar.PushTopicEvs(repoId), 0); !errors.Is(err, ErrSidecarHintEvs) {
		t.Errorf("version 0: %v", err)
	}
}

// The hint as an owning service writes it: the target's {scp_<C>}ver holds the repo's version exactly, a value past
// 2^53 included, the stream's entry carries the topic, the version and EVS_HEAD_CHANGED with no hint bytes, and a
// token holder's evs-class wake follows, due at once while its resident is down and deferred while it is live; a
// client with no token is hinted and not woken; and a lower version never lowers the one held.
func TestSidecarHintEvsWritesTheContentFreeHintAndItsWake(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer server.Testing_PushSidecarConfig("sidecar:\n  wake: {enabled: true}\n")()
		redis := NewSidecarPushRedis(nil)
		phoneClientId, desktopClientId, liveClientId := server.NewId(), server.NewId(), server.NewId()
		token := pushservice.WakeTokenValue(sidecar.PushTokenPlatformApns, "synthetic-apns-token-0123456789")
		for _, clientId := range []server.Id{phoneClientId, liveClientId} {
			if err := redis.Set(ctx, pushservice.HintTokenKey(connect.Id(clientId)), token, 0); err != nil {
				t.Fatal(err)
			}
		}
		if err := redis.Set(ctx, pushservice.HintLiveKey(connect.Id(liveClientId)), []byte("1"), 90*time.Second); err != nil {
			t.Fatal(err)
		}

		topic := sidecar.PushTopicEvs(sidecar.NewId())
		// evs's push sequence is near 1.8e18, past what a double holds exactly (§6.8's Hints)
		const version = uint64(1_800_000_000_000_000_123)
		before := time.Now().UnixMilli()
		for _, clientId := range []server.Id{phoneClientId, desktopClientId, liveClientId} {
			if err := SidecarHintEvs(ctx, clientId, topic, version); err != nil {
				t.Fatal(err)
			}
		}
		after := time.Now().UnixMilli()
		for name, clientId := range map[string]server.Id{"the phone": phoneClientId, "the desktop": desktopClientId, "the live phone": liveClientId} {
			if held := testSidecarHintVersion(t, ctx, clientId, topic); held != "1800000000000000123" {
				t.Errorf("%s: ver holds %q", name, held)
			}
			hints := testSidecarHintStream(t, ctx, clientId)
			if len(hints) != 1 {
				t.Fatalf("%s: %d hints", name, len(hints))
			}
			hint := hints[0]
			if hint.GetTopic() != topic || hint.GetVersion() != version || hint.GetKind() != uint32(protocol.MessageType_EVS_HEAD_CHANGED) || len(hint.GetHint()) != 0 {
				t.Errorf("%s: hint %+v", name, hint)
			}
		}

		phoneWakes := testSidecarHintQueued(t, ctx, phoneClientId)
		if len(phoneWakes) != 1 || phoneWakes[0].TopicClass != "evs" || phoneWakes[0].Version != version || phoneWakes[0].DueMs < before || after < phoneWakes[0].DueMs {
			t.Errorf("the sleeping phone's wake: %+v", phoneWakes)
		}
		if desktopWakes := testSidecarHintQueued(t, ctx, desktopClientId); len(desktopWakes) != 0 {
			t.Errorf("a client with no token was woken: %+v", desktopWakes)
		}
		// a live resident's wake waits the queue's defer on, for the resident's ack
		deferMs := pushservice.DefaultWakeQueueSettings().DeferTimeout.Milliseconds()
		liveWakes := testSidecarHintQueued(t, ctx, liveClientId)
		if len(liveWakes) != 1 || liveWakes[0].TopicClass != "evs" || liveWakes[0].DueMs < before+deferMs || after+deferMs < liveWakes[0].DueMs {
			t.Errorf("the live phone's wake, which waits for its resident's ack: %+v", liveWakes)
		}

		// a lower version, as a call that came late carries, never lowers the one held
		if err := SidecarHintEvs(ctx, phoneClientId, topic, version-1); err != nil {
			t.Fatal(err)
		}
		if held := testSidecarHintVersion(t, ctx, phoneClientId, topic); held != "1800000000000000123" {
			t.Errorf("a lower version lowered ver to %q", held)
		}
		// and the largest version is exact too
		if err := SidecarHintEvs(ctx, phoneClientId, topic, ^uint64(0)); err != nil {
			t.Fatal(err)
		}
		if held := testSidecarHintVersion(t, ctx, phoneClientId, topic); held != "18446744073709551615" {
			t.Errorf("the largest version: ver holds %q", held)
		}
	})
}

// With sidecar.yml's wake switch off the hint is written and no wake follows it: the switch is §18.7's enqueue's.
func TestSidecarHintEvsWakesNoOneWhileTheWakeSwitchIsOff(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer server.Testing_PushSidecarConfig("sidecar:\n  wake: {enabled: false}\n")()
		clientId := server.NewId()
		token := pushservice.WakeTokenValue(sidecar.PushTokenPlatformApns, "synthetic-apns-token-0123456789")
		if err := NewSidecarPushRedis(nil).Set(ctx, pushservice.HintTokenKey(connect.Id(clientId)), token, 0); err != nil {
			t.Fatal(err)
		}
		topic := sidecar.PushTopicEvs(sidecar.NewId())
		if err := SidecarHintEvs(ctx, clientId, topic, 7); err != nil {
			t.Fatal(err)
		}
		if held := testSidecarHintVersion(t, ctx, clientId, topic); held != "7" {
			t.Errorf("ver holds %q", held)
		}
		if wakes := testSidecarHintQueued(t, ctx, clientId); len(wakes) != 0 {
			t.Errorf("woken with the switch off: %+v", wakes)
		}
	})
}
