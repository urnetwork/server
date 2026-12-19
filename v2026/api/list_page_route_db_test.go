package api

// GET /network/clients and GET /account/points answered a network's whole list
// in one answer with no bound, and /account/points twice over (`network_points`
// and its deprecated `account_points` alias). While the VPN tunnel is up, the
// apps' API calls are relayed through the iOS network extension, which reads an
// answer under a 2 MiB cap and a tight memory budget, so a network with enough
// devices or points could not read either list there. Each list now reads a
// page at a time with `limit` and `cursor`, a keyset in the order of an index
// it already has, and the devices list reads one device with `client_id`. A
// request with none of them reads the whole list in its legacy shape, for the
// app versions that page nothing. Through the router the API serves, against
// the database, with synthetic names and ids.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// the answer an app's network extension reads, at most
const listPageTestExtensionBodyCap = 2 << 20

// A network of the tests, with its network credential.
type listPageTestNetwork struct {
	networkId server.Id
	token     string
}

func newListPageTestNetwork(t testing.TB, ctx context.Context, prefix string) *listPageTestNetwork {
	t.Helper()
	networkId := server.NewId()
	userId := server.NewId()
	networkName := fmt.Sprintf("%s%s", prefix, strings.ReplaceAll(networkId.String(), "-", "")[:12])
	model.Testing_CreateNetwork(ctx, networkId, networkName, userId)
	return &listPageTestNetwork{
		networkId: networkId,
		token:     session.NewByJwt(networkId, userId, networkName, false, false).Testing_Sign(),
	}
}

// Serves one GET through the API router: its status and body.
func listPageTestGet(apiRouter *router.Router, path string, token string) (int, []byte) {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.RemoteAddr = "198.51.100.44:4000"
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	apiRouter.ServeHTTP(w, r)
	return w.Code, w.Body.Bytes()
}

// Serves one GET that must answer 200: the answer's top-level fields.
func listPageTestFields(t testing.TB, apiRouter *router.Router, path string, token string) map[string]json.RawMessage {
	t.Helper()
	code, body := listPageTestGet(apiRouter, path, token)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, code, body)
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatalf("GET %s: %s: %s", path, err, body)
	}
	return fields
}

// The field names of an answer, sorted.
func listPageTestFieldNames(fields map[string]json.RawMessage) []string {
	return slices.Sorted(maps.Keys(fields))
}

// The `idField` of each row of the answer's `listField`, in order.
func listPageTestIds(t testing.TB, fields map[string]json.RawMessage, listField string, idField string) []string {
	t.Helper()
	var rows []map[string]any
	if err := json.Unmarshal(fields[listField], &rows); err != nil {
		t.Fatalf("%s: %s: %s", listField, err, fields[listField])
	}
	ids := []string{}
	for _, row := range rows {
		id, ok := row[idField].(string)
		if !ok {
			t.Fatalf("%s row without %s: %v", listField, idField, row)
		}
		ids = append(ids, id)
	}
	return ids
}

// The answer's next cursor; "" when it has none, as the last page.
func listPageTestNextCursor(t testing.TB, fields map[string]json.RawMessage) string {
	t.Helper()
	raw, ok := fields["next_cursor"]
	if !ok {
		return ""
	}
	var nextCursor string
	if err := json.Unmarshal(raw, &nextCursor); err != nil || nextCursor == "" {
		t.Fatalf("next_cursor = %s", raw)
	}
	return nextCursor
}

// Walks a list from its first page, `limit` a page, and returns the ids it
// read, in order, and the number of pages. Each page holds at most `limit`
// rows, and every page but the last holds `limit` and a next cursor. A page
// never carries a field of the whole list's legacy shape (`legacyField`).
// `afterPage` runs after each page that has a next one.
func listPageTestWalk(
	t testing.TB,
	apiRouter *router.Router,
	token string,
	path string,
	listField string,
	idField string,
	legacyField string,
	limit int,
	afterPage func(pageCount int),
) (ids []string, pageCount int) {
	t.Helper()
	ids = []string{}
	cursor := ""
	for {
		pagePath := fmt.Sprintf("%s?limit=%d", path, limit)
		if cursor != "" {
			pagePath = fmt.Sprintf("%s&cursor=%s", pagePath, cursor)
		}
		fields := listPageTestFields(t, apiRouter, pagePath, token)
		if _, ok := fields[legacyField]; legacyField != "" && ok {
			t.Fatalf("GET %s carries %s: %v", pagePath, legacyField, listPageTestFieldNames(fields))
		}
		pageIds := listPageTestIds(t, fields, listField, idField)
		pageCount += 1
		if limit < len(pageIds) {
			t.Fatalf("GET %s: %d rows, more than the limit", pagePath, len(pageIds))
		}
		ids = append(ids, pageIds...)
		cursor = listPageTestNextCursor(t, fields)
		if cursor == "" {
			return ids, pageCount
		}
		if len(pageIds) != limit {
			t.Fatalf("GET %s: %d rows and a next page", pagePath, len(pageIds))
		}
		// a cursor that does not advance never ends
		if 100 < pageCount {
			t.Fatalf("GET %s: the walk does not end", path)
		}
		if afterPage != nil {
			afterPage(pageCount)
		}
	}
}

// Requires `ids` to be `expectedIds`, each once, in any order.
func listPageTestAssertEachOnce(t testing.TB, ids []string, expectedIds []string) {
	t.Helper()
	idCounts := map[string]int{}
	for _, id := range ids {
		idCounts[id] += 1
	}
	for id, count := range idCounts {
		if count != 1 {
			t.Fatalf("%s read %d times", id, count)
		}
	}
	connect.AssertEqual(t, slices.Sorted(maps.Keys(idCounts)), slices.Sorted(slices.Values(expectedIds)))
}

// The devices of a network the tests list, in client id order: `count`
// devices, each with its own device, and a child client of the first, which
// no list shows.
func createListPageTestDevices(t testing.TB, ctx context.Context, networkId server.Id, count int) []server.Id {
	t.Helper()
	clientIds := []server.Id{}
	for i := range count {
		clientId := server.NewId()
		model.Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, fmt.Sprintf("device %d", i), "synthetic spec")
		clientIds = append(clientIds, clientId)
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_client (client_id, network_id, source_client_id, description)
				VALUES ($1, $2, $3, 'child')
			`,
			server.NewId(),
			networkId,
			clientIds[0],
		))
	})
	slices.SortFunc(clientIds, func(a server.Id, b server.Id) int {
		return a.Cmp(b)
	})
	return clientIds
}

func listPageTestStrings(ids []server.Id) []string {
	idStrs := []string{}
	for _, id := range ids {
		idStrs = append(idStrs, id.String())
	}
	return idStrs
}

func setListPageTestClientActive(ctx context.Context, clientId server.Id, active bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = $2 WHERE client_id = $1`, clientId, active))
	})
}

// A page of the devices holds at most the page size, however many devices the
// network has. Before, the list answered every device.
func TestNetworkClientsPageIsBoundedByItsLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		apiRouter := router.NewRouter(ctx, Routes())

		network := newListPageTestNetwork(t, ctx, "clientspage")
		createListPageTestDevices(t, ctx, network.networkId, 7)

		fields := listPageTestFields(t, apiRouter, "/network/clients?limit=3", network.token)
		connect.AssertEqual(t, len(listPageTestIds(t, fields, "clients", "client_id")), 3)
		connect.AssertNotEqual(t, listPageTestNextCursor(t, fields), "")
	})
}

// A walk of the devices from the first page reads every device of the network
// once, and no other client: no child client, no inactive client, no other
// network's. A device added behind the cursor during the walk is not read, and
// no device is read twice, as an offset would; a device deactivated ahead of
// the cursor is not read.
func TestNetworkClientsCursorWalksEveryDeviceOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		apiRouter := router.NewRouter(ctx, Routes())

		network := newListPageTestNetwork(t, ctx, "clientswalk")
		clientIds := createListPageTestDevices(t, ctx, network.networkId, 7)
		inactiveClientId := server.NewId()
		model.Testing_CreateDevice(ctx, network.networkId, server.NewId(), inactiveClientId, "inactive", "synthetic spec")
		setListPageTestClientActive(ctx, inactiveClientId, false)
		other := newListPageTestNetwork(t, ctx, "clientsother")
		createListPageTestDevices(t, ctx, other.networkId, 2)

		for _, limit := range []int{1, 3, 6, 7, 8, model.MaxNetworkClientsPageLimit} {
			ids, pageCount := listPageTestWalk(t, apiRouter, network.token, "/network/clients", "clients", "client_id", "", limit, nil)
			listPageTestAssertEachOnce(t, ids, listPageTestStrings(clientIds))
			// a page is in client id order
			connect.AssertEqual(t, ids, listPageTestStrings(clientIds))
			connect.AssertEqual(t, pageCount, max(1, (len(clientIds)+limit-1)/limit))
		}

		// the least id there is sorts behind every cursor
		behindClientId, err := server.IdFromBytes([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1})
		connect.AssertEqual(t, err, nil)
		aheadClientId := clientIds[len(clientIds)-1]
		ids, _ := listPageTestWalk(t, apiRouter, network.token, "/network/clients", "clients", "client_id", "", 3, func(pageCount int) {
			if pageCount == 1 {
				model.Testing_CreateDevice(ctx, network.networkId, server.NewId(), behindClientId, "behind", "synthetic spec")
				setListPageTestClientActive(ctx, aheadClientId, false)
			}
		})
		listPageTestAssertEachOnce(t, ids, listPageTestStrings(clientIds[:len(clientIds)-1]))

		// the next walk reads the added device, and not the deactivated one
		ids, _ = listPageTestWalk(t, apiRouter, network.token, "/network/clients", "clients", "client_id", "", 3, nil)
		listPageTestAssertEachOnce(t, ids, listPageTestStrings(append([]server.Id{behindClientId}, clientIds[:len(clientIds)-1]...)))
	})
}

// With none of `limit`, `cursor` and `client_id`, or only empty ones, the
// devices list is the whole list in its legacy shape: `clients` alone.
func TestNetworkClientsWithoutPageParametersKeepTheLegacyShape(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		apiRouter := router.NewRouter(ctx, Routes())

		network := newListPageTestNetwork(t, ctx, "clientslegacy")
		clientIds := createListPageTestDevices(t, ctx, network.networkId, 7)

		for _, path := range []string{"/network/clients", "/network/clients?limit=&cursor=&client_id="} {
			fields := listPageTestFields(t, apiRouter, path, network.token)
			connect.AssertEqual(t, listPageTestFieldNames(fields), []string{"clients"})
			listPageTestAssertEachOnce(t, listPageTestIds(t, fields, "clients", "client_id"), listPageTestStrings(clientIds))
		}
	})
}

// `client_id` reads that device alone, with its whole row; a client that is no
// device of the list (a child, an inactive client, another network's device)
// reads none.
func TestNetworkClientsClientIdReadsOneDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		apiRouter := router.NewRouter(ctx, Routes())

		network := newListPageTestNetwork(t, ctx, "clientsone")
		clientIds := createListPageTestDevices(t, ctx, network.networkId, 7)
		other := newListPageTestNetwork(t, ctx, "clientsoneother")
		otherClientIds := createListPageTestDevices(t, ctx, other.networkId, 1)

		fields := listPageTestFields(t, apiRouter, fmt.Sprintf("/network/clients?client_id=%s", clientIds[3]), network.token)
		connect.AssertEqual(t, listPageTestFieldNames(fields), []string{"clients"})
		var rows []map[string]any
		if err := json.Unmarshal(fields["clients"], &rows); err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, len(rows), 1)
		connect.AssertEqual(t, rows[0]["client_id"], clientIds[3].String())
		connect.AssertEqual(t, rows[0]["device_spec"], "synthetic spec")
		connect.AssertEqual(t, strings.HasPrefix(rows[0]["device_name"].(string), "device "), true)

		var childClientId server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT client_id FROM network_client WHERE source_client_id = $1`, clientIds[0]).Scan(&childClientId))
		})
		inactiveClientId := clientIds[5]
		setListPageTestClientActive(ctx, inactiveClientId, false)
		for _, clientId := range []server.Id{childClientId, inactiveClientId, otherClientIds[0], server.NewId()} {
			fields := listPageTestFields(t, apiRouter, fmt.Sprintf("/network/clients?client_id=%s", clientId), network.token)
			connect.AssertEqual(t, listPageTestIds(t, fields, "clients", "client_id"), []string{})
		}
	})
}

// An invalid page request is a 400, never the whole list.
func TestNetworkClientsRefusesAnInvalidPageRequest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		apiRouter := router.NewRouter(ctx, Routes())

		network := newListPageTestNetwork(t, ctx, "clientsinvalid")
		clientIds := createListPageTestDevices(t, ctx, network.networkId, 2)

		for _, query := range []string{
			"limit=0",
			fmt.Sprintf("limit=%d", model.MaxNetworkClientsPageLimit+1),
			"limit=two",
			"cursor=%21%21",
			"cursor=" + base64.RawURLEncoding.EncodeToString([]byte{1, 2, 3}),
			"client_id=nope",
			fmt.Sprintf("client_id=%s&limit=2", clientIds[0]),
			fmt.Sprintf("client_id=%s&cursor=%s", clientIds[0], base64.RawURLEncoding.EncodeToString(clientIds[0].Bytes())),
		} {
			code, body := listPageTestGet(apiRouter, "/network/clients?"+query, network.token)
			if code != http.StatusBadRequest {
				t.Fatalf("GET /network/clients?%s = %d: %s", query, code, body)
			}
		}
	})
}

// The points of a network the tests list: those of one payout, which share
// their create time, and those of a later one. The ids, unsorted.
func createListPageTestPoints(t testing.TB, ctx context.Context, networkId server.Id) []string {
	t.Helper()
	events := []model.AccountPointEvent{
		model.AccountPointEventReliability,
		model.AccountPointEventPayout,
		model.AccountPointEventPayoutMultiplier,
		model.AccountPointEventPayoutLinkedAccount,
	}
	paymentPlanId := server.NewId()
	apply := func(count int) {
		argsList := []model.ApplyAccountPointsArgs{}
		for i := range count {
			argsList = append(argsList, model.ApplyAccountPointsArgs{
				NetworkId:     networkId,
				Event:         events[i%len(events)],
				PointValue:    model.NanoPoints(1000 + i),
				PaymentPlanId: &paymentPlanId,
			})
		}
		server.Tx(ctx, func(tx server.PgTx) {
			model.ApplyAccountPointsBatchInTx(ctx, tx, argsList)
		})
	}
	// one transaction's rows share now()
	apply(9)
	apply(3)

	accountPointIds := []string{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT account_point_id FROM account_point WHERE network_id = $1`, networkId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var accountPointId server.Id
				server.Raise(result.Scan(&accountPointId))
				accountPointIds = append(accountPointIds, accountPointId.String())
			}
		})
	})
	connect.AssertEqual(t, len(accountPointIds), 12)
	return accountPointIds
}

// A page of the points holds at most the page size, and `network_points`
// alone. Before, the list answered every point, twice.
func TestAccountPointsPageIsBoundedByItsLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		apiRouter := router.NewRouter(ctx, Routes())

		network := newListPageTestNetwork(t, ctx, "pointspage")
		createListPageTestPoints(t, ctx, network.networkId)

		fields := listPageTestFields(t, apiRouter, "/account/points?limit=4", network.token)
		connect.AssertEqual(t, listPageTestFieldNames(fields), []string{"network_points", "next_cursor"})
		connect.AssertEqual(t, len(listPageTestIds(t, fields, "network_points", "account_point_id")), 4)
	})
}

// A walk of the points from the first page reads every point of the network
// once, the points that share a create time included, and no other network's.
func TestAccountPointsCursorWalksEveryPointOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		apiRouter := router.NewRouter(ctx, Routes())

		network := newListPageTestNetwork(t, ctx, "pointswalk")
		accountPointIds := createListPageTestPoints(t, ctx, network.networkId)
		other := newListPageTestNetwork(t, ctx, "pointsother")
		createListPageTestPoints(t, ctx, other.networkId)

		for _, limit := range []int{1, 2, 5, 11, 12, 13, model.MaxAccountPointsPageLimit} {
			ids, pageCount := listPageTestWalk(t, apiRouter, network.token, "/account/points", "network_points", "account_point_id", "account_points", limit, nil)
			listPageTestAssertEachOnce(t, ids, accountPointIds)
			connect.AssertEqual(t, pageCount, max(1, (len(accountPointIds)+limit-1)/limit))
		}
	})
}

// With neither `limit` nor `cursor`, or only empty ones, the points are the
// whole list in its legacy shape: `network_points` and its `account_points`
// alias, the same rows.
func TestAccountPointsWithoutPageParametersKeepTheLegacyShape(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		apiRouter := router.NewRouter(ctx, Routes())

		network := newListPageTestNetwork(t, ctx, "pointslegacy")
		accountPointIds := createListPageTestPoints(t, ctx, network.networkId)

		for _, path := range []string{"/account/points", "/account/points?limit=&cursor="} {
			fields := listPageTestFields(t, apiRouter, path, network.token)
			connect.AssertEqual(t, listPageTestFieldNames(fields), []string{"account_points", "network_points"})
			connect.AssertEqual(t, string(fields["account_points"]), string(fields["network_points"]))
			listPageTestAssertEachOnce(t, listPageTestIds(t, fields, "network_points", "account_point_id"), accountPointIds)
		}
	})
}

// An invalid page request is a 400, never the whole list.
func TestAccountPointsRefusesAnInvalidPageRequest(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		apiRouter := router.NewRouter(ctx, Routes())

		network := newListPageTestNetwork(t, ctx, "pointsinvalid")
		createListPageTestPoints(t, ctx, network.networkId)

		// a cursor of the right shape whose event is longer than the column
		longEventCursor := base64.RawURLEncoding.EncodeToString(append(make([]byte, 24), strings.Repeat("e", 65)...))
		for _, query := range []string{
			"limit=0",
			fmt.Sprintf("limit=%d", model.MaxAccountPointsPageLimit+1),
			"limit=two",
			"cursor=%21%21",
			"cursor=" + base64.RawURLEncoding.EncodeToString([]byte{1, 2, 3}),
			"cursor=" + longEventCursor,
		} {
			code, body := listPageTestGet(apiRouter, "/account/points?"+query, network.token)
			if code != http.StatusBadRequest {
				t.Fatalf("GET /account/points?%s = %d: %s", query, code, body)
			}
		}
	})
}

// The largest page of each list, of its largest rows, stays well below the
// answer an app's network extension reads: devices with every text field at
// its column's 256 characters, two roles and two live connections each; points
// with every id. Logs the bytes a row of each answer takes.
func TestListLargestPagesFitTheExtensionBodyCap(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		apiRouter := router.NewRouter(ctx, Routes())

		network := newListPageTestNetwork(t, ctx, "listlargest")
		deviceCount := model.MaxNetworkClientsPageLimit + 1
		clientIds := []server.Id{}
		deviceIds := []server.Id{}
		for range deviceCount {
			clientIds = append(clientIds, server.NewId())
			deviceIds = append(deviceIds, server.NewId())
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO device (device_id, network_id, device_name, device_spec, create_time)
					SELECT device_id, $2, repeat('n', 256), repeat('s', 256), now()
					FROM unnest($1::uuid[]) AS device_id
				`,
				deviceIds,
				network.networkId,
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_client (client_id, network_id, device_id, description, principal)
					SELECT client_device.client_id, $3, client_device.device_id, repeat('d', 256), repeat('p', 256)
					FROM unnest($1::uuid[], $2::uuid[]) AS client_device (client_id, device_id)
				`,
				clientIds,
				deviceIds,
				network.networkId,
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_client_role (client_id, role)
					SELECT client_id, role
					FROM unnest($1::uuid[]) AS client_id, (VALUES ('synthetic-role-a'), ('synthetic-role-b')) AS roles (role)
				`,
				clientIds,
			))
		})
		handlerId := model.CreateNetworkClientHandler(ctx)
		for _, clientId := range clientIds {
			for range 2 {
				_, _, _, _, err := model.ConnectNetworkClient(ctx, clientId, "192.0.2.1:0", handlerId)
				connect.AssertEqual(t, err, nil)
			}
		}

		paymentPlanId := server.NewId()
		accountPaymentId := server.NewId()
		pointCount := model.MaxAccountPointsPageLimit + 1
		argsList := []model.ApplyAccountPointsArgs{}
		for i := range pointCount {
			argsList = append(argsList, model.ApplyAccountPointsArgs{
				NetworkId:        network.networkId,
				Event:            model.AccountPointEventPayoutLinkedAccount,
				PointValue:       model.NanoPoints(1_000_000_000_000 + i),
				PaymentPlanId:    &paymentPlanId,
				AccountPaymentId: &accountPaymentId,
			})
		}
		server.Tx(ctx, func(tx server.PgTx) {
			model.ApplyAccountPointsBatchInTx(ctx, tx, argsList)
		})

		for _, c := range []struct {
			path      string
			listField string
			rowCount  int
			largest   bool
		}{
			{path: fmt.Sprintf("/network/clients?limit=%d", model.MaxNetworkClientsPageLimit), listField: "clients", rowCount: model.MaxNetworkClientsPageLimit, largest: true},
			{path: "/network/clients", listField: "clients", rowCount: deviceCount},
			{path: fmt.Sprintf("/account/points?limit=%d", model.MaxAccountPointsPageLimit), listField: "network_points", rowCount: model.MaxAccountPointsPageLimit, largest: true},
			{path: "/account/points", listField: "network_points", rowCount: pointCount},
		} {
			code, body := listPageTestGet(apiRouter, c.path, network.token)
			connect.AssertEqual(t, code, http.StatusOK)
			fields := map[string]json.RawMessage{}
			if err := json.Unmarshal(body, &fields); err != nil {
				t.Fatal(err)
			}
			connect.AssertEqual(t, len(listPageTestIds(t, fields, c.listField, map[string]string{"clients": "client_id", "network_points": "account_point_id"}[c.listField])), c.rowCount)
			t.Logf("GET %s: %d bytes, %d rows, %d bytes a row", c.path, len(body), c.rowCount, len(body)/c.rowCount)
			if c.largest && listPageTestExtensionBodyCap/2 < len(body) {
				t.Fatalf("GET %s: %d bytes, more than half the %d an extension reads", c.path, len(body), listPageTestExtensionBodyCap)
			}
		}
	})
}
