package model

// A lapsed stream's hop leaves its client's hop set once, and a publication of
// a live stream puts a removed hop back.

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// Main 12-14 (CPUOPT20 connect 1): the hop of a stream whose records had lapsed
// stayed in its client's hop set while the client's newer streams kept the set
// alive, and its resident read the stream's permission every 30 s. Removing it
// takes it off the set and moves the client's event id once, so the listeners
// read the set again; a second removal changes nothing. Another client's hop of
// the stream stays. If the stream is in fact live, its next publication adds
// the hop back and moves the event id.
func TestRemoveLapsedStreamHopRemovesTheHopOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sourceId, destinationId := server.NewId(), server.NewId()
		streamId := AddToStream(ctx, server.NewId(), sourceId, destinationId, nil)
		hopOf := func(clientId server.Id) (int64, StreamHop) {
			eventId, hops := GetStreamHops(ctx, clientId)
			if len(hops) != 1 {
				t.Fatalf("the client has %d hops, want 1", len(hops))
			}
			hop := slices.Collect(maps.Keys(hops))[0]
			if hop.StreamId() != streamId {
				t.Fatal("the client's hop is of another stream")
			}
			return eventId, hop
		}
		eventId, hop := hopOf(sourceId)
		destinationEventId, _ := hopOf(destinationId)

		if !RemoveLapsedStreamHop(ctx, sourceId, hop) {
			t.Fatal("the hop was not removed")
		}
		removedEventId, hops := GetStreamHops(ctx, sourceId)
		if len(hops) != 0 || removedEventId != eventId+1 {
			t.Fatalf("after the removal the client has %d hops at event %d, want none at %d", len(hops), removedEventId, eventId+1)
		}
		if RemoveLapsedStreamHop(ctx, sourceId, hop) {
			t.Fatal("a second removal removed the hop again")
		}
		if again := GetStreamEventId(ctx, sourceId); again != removedEventId {
			t.Fatalf("a second removal moved the event id from %d to %d", removedEventId, again)
		}
		if otherEventId, _ := hopOf(destinationId); otherEventId != destinationEventId {
			t.Fatal("the removal moved the other client's event id")
		}

		// the stream is live: its next contract publishes the hop again
		if AddToStream(ctx, server.NewId(), sourceId, destinationId, nil) != streamId {
			t.Fatal("the next contract joined another stream")
		}
		if republishedEventId, _ := hopOf(sourceId); republishedEventId != removedEventId+1 {
			t.Fatalf("the publication left the event id at %d, want %d", republishedEventId, removedEventId+1)
		}
	})
}
