package api

// A client event's id names the event only among its own network's and
// client's events (owner decision, 2026-12-11): the server stores a named event
// under an id derived from the caller's network and client and the event's
// id (controller.clientEventStoredId), so a resend is stored once and an id
// another network or another client sent never meets it. Before, the
// client's id was the table's key as sent, and an event whose id another
// network had stored was answered as accepted and dropped.

import (
	"net/http"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

// Sends one batch of events with a client token, all accepted.
func clientEventsIdTestSend(t testing.TB, fixture *routeAccessDbFixture, clientToken string, events ...any) {
	t.Helper()
	var result controller.ClientEventsSendResult
	fixture.call(t, http.MethodPost, "/client/events", "Bearer "+clientToken, map[string]any{"events": events}, http.StatusOK, &result)
	if result.Accepted != len(events) || len(result.Rejected) != 0 {
		t.Fatalf("accepted %d rejected %v, want all %d accepted", result.Accepted, result.Rejected, len(events))
	}
}

// The root cause: an event another network stored first under the same id is
// stored for the second network too.
func TestClientEventUnderAnotherNetworksEventIdIsStored(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		first := newRouteAccessDbFixture(t, ctx)
		second := newRouteAccessDbFixture(t, ctx)
		_, firstClientToken := first.mintClient(t, first.root(), nil)
		_, secondClientToken := second.mintClient(t, second.root(), nil)
		eventId := server.NewId()

		clientEventsIdTestSend(t, first, firstClientToken, groupDTestClientEvent(eventId, "small"))
		clientEventsIdTestSend(t, second, secondClientToken, groupDTestClientEvent(eventId, "small"))

		if count := groupDTestEventCount(ctx, first.networkId, model.EventWidgetAdded); count != 1 {
			t.Fatalf("the first network stored %d events, want one", count)
		}
		if count := groupDTestEventCount(ctx, second.networkId, model.EventWidgetAdded); count != 1 {
			t.Fatalf("the second network's event under the first's id was stored %d times, want once", count)
		}
	})
}

// Two clients of one network that name their events alike store both, and a
// resend of either stores nothing more.
func TestClientEventsOfTwoClientsUnderOneEventIdAreBothStored(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		_, firstClientToken := fixture.mintClient(t, fixture.root(), nil)
		_, secondClientToken := fixture.mintClient(t, fixture.root(), nil)
		eventId := server.NewId()

		clientEventsIdTestSend(t, fixture, firstClientToken, groupDTestClientEvent(eventId, "small"))
		clientEventsIdTestSend(t, fixture, secondClientToken, groupDTestClientEvent(eventId, "small"))
		// each client's resend
		clientEventsIdTestSend(t, fixture, firstClientToken, groupDTestClientEvent(eventId, "small"))
		clientEventsIdTestSend(t, fixture, secondClientToken, groupDTestClientEvent(eventId, "small"))

		if count := groupDTestEventCount(ctx, fixture.networkId, model.EventWidgetAdded); count != 2 {
			t.Fatalf("two clients' events under one id, each sent twice, stored %d events, want two", count)
		}
	})
}
