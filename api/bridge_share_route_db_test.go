//go:build sidecar_pending

package api

// The routes of a share between two networks, through the router the API serves (§8.11, §17.16; decision 1438): the look,
// the claim it is held to, the list and the end, each by the credentials that may call it and no other, and the bytes
// they answer. What each does to the rows is model's tests'.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A network's fixture and a bound sidecar of its owner's.
type bridgeShareRouteSide struct {
	*routeAccessDbFixture
	sidecar *sidecarRouteClient
}

// Each of count networks with a bound sidecar, all of them in sidecar.yml's preview, whose logs their devices keep, as
// Community's rule leaves them: api then answers a role by its own rows.
func newBridgeShareRouteSides(t *testing.T, tb testing.TB, ctx context.Context, count int) (sides []*bridgeShareRouteSide) {
	t.Helper()
	networkIds := []string{}
	for range count {
		side := &bridgeShareRouteSide{routeAccessDbFixture: newRouteAccessDbFixture(tb, ctx)}
		sides = append(sides, side)
		networkIds = append(networkIds, fmt.Sprintf("%q", side.networkId))
	}
	tb.Cleanup(server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%s]\n", strings.Join(networkIds, ", "))))
	for _, side := range sides {
		side.sidecar = newSidecarRouteClient(t, side.routeAccessDbFixture, nil, nil)
		if status, code, _ := side.sidecar.bind(side.sidecar.binding(1)); status != http.StatusOK {
			tb.Fatalf("bind: %d %s", status, code)
		}
	}
	return
}

// The keys of a JSON object's answer.
func bridgeShareRouteKeys(t testing.TB, body []byte) []string {
	t.Helper()
	object := map[string]any{}
	if err := json.Unmarshal(body, &object); err != nil {
		t.Fatalf("%s: %s", err, body)
	}
	return slices.Sorted(maps.Keys(object))
}

func TestBridgeShareRoutesLookClaimListAndEnd(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sides := newBridgeShareRouteSides(t, tb, ctx, 3)
		x, y, z := sides[0], sides[1], sides[2]
		held := false
		tb.Cleanup(model.Testing_SetNetworkBridgeShareOutboundCheck(func(ctx context.Context, networkId server.Id) (bool, error) {
			return !held, nil
		}))
		codeHash := sha256.Sum256([]byte("an invite's code"))
		unknown := sha256.Sum256([]byte("no invite's code"))
		targetTable := []byte("sealed targets, which the server never opens")
		tableHash := sha256.Sum256(targetTable)
		otherHash := sha256.Sum256([]byte("another table"))
		look := func(side *bridgeShareRouteSide, codeHash [32]byte) (int, string) {
			w := side.serve(http.MethodPost, "/acl/accept-invite", side.sidecar.authorization(), map[string]any{"code_hash": codeHash[:], "look": true})
			return w.Code, w.Body.String()
		}

		var invited model.AclInviteResult
		x.call(tb, http.MethodPost, "/acl/invite", x.sidecar.authorization(), map[string]any{
			"code_hash": codeHash[:], "use_count": 1, "target_table": targetTable, "target_table_version": 1,
		}, http.StatusOK, &invited)

		status, body := look(y, codeHash)
		if keys := bridgeShareRouteKeys(tb, []byte(body)); status != http.StatusOK ||
			!slices.Equal(keys, []string{"expire_time", "network_id", "network_name", "target_table", "target_table_version"}) ||
			!strings.Contains(body, x.networkName) || !strings.Contains(body, base64.StdEncoding.EncodeToString(targetTable)) {
			tb.Errorf("a look: %d %s", status, body)
		}
		unknownStatus, unknownBody := look(y, unknown)
		held = true
		heldStatus, heldBody := look(y, codeHash)
		held = false
		if unknownStatus != http.StatusNotFound || heldStatus != unknownStatus || heldBody != unknownBody {
			tb.Errorf("an unknown code: %d %q, a held network's %d %q", unknownStatus, unknownBody, heldStatus, heldBody)
		}

		claim := func(tableHash [32]byte, status int, result any) {
			tb.Helper()
			y.call(tb, http.MethodPost, "/acl/accept-invite", y.sidecar.authorization(), map[string]any{
				"code_hash": codeHash[:], "target_table_sha256": tableHash[:],
			}, status, result)
		}
		claim(otherHash, http.StatusConflict, nil)
		var claimed model.NetworkBridgeShareResult
		claim(tableHash, http.StatusOK, &claimed)
		if claimed.ShareId != invited.ShareId || claimed.NetworkName != x.networkName || claimed.InvitedNetworkName != y.networkName {
			tb.Errorf("the claim: %+v", claimed)
		}
		if status, body := look(z, codeHash); status != http.StatusNotFound || body != unknownBody {
			tb.Errorf("a spent code: %d %q, an unknown one %q", status, body, unknownBody)
		}

		path := "/network/bridge/share/" + invited.ShareId.String()
		// the network's own token, its API key and its app's client token are no sidecar's
		_, appToken := y.mintClient(tb, y.root(), nil)
		for name, authorization := range map[string]string{"no credential": "", "the owner's sign-in": y.root(), "an API key": y.key(), "an app's client": "Bearer " + appToken} {
			for _, route := range [][2]string{{http.MethodDelete, path}, {http.MethodGet, "/network/bridge/shares"}} {
				if w := y.serve(route[0], route[1], authorization, nil); w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized {
					tb.Errorf("%s %s by %s: %d %s", route[0], route[1], name, w.Code, w.Body.String())
				}
			}
		}
		x.call(tb, http.MethodPut, path, x.sidecar.authorization(), map[string]any{"table": []byte("other targets"), "version": 2}, http.StatusBadRequest, nil)

		w := y.serve(http.MethodGet, "/network/bridge/shares", y.sidecar.authorization(), nil)
		list := struct {
			Shares []json.RawMessage `json:"shares"`
			Cut    *bool             `json:"cut"`
		}{}
		if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != http.StatusOK || len(list.Shares) != 1 || list.Cut == nil {
			tb.Fatalf("y's list: %d %s", w.Code, w.Body.String())
		}
		if keys := bridgeShareRouteKeys(tb, list.Shares[0]); !slices.Equal(keys, []string{
			"alias_table_version", "invited_network_id", "invited_network_name", "network_id", "network_name", "share_id", "target_table_version",
		}) {
			tb.Errorf("y's share: %s", list.Shares[0])
		}
		if w := z.serve(http.MethodGet, "/network/bridge/shares", z.sidecar.authorization(), nil); w.Code != http.StatusOK || strings.Contains(w.Body.String(), invited.ShareId.String()) {
			tb.Errorf("z's list: %d %s", w.Code, w.Body.String())
		}

		// the id without dashes is the same share, to the same callers
		plainPath := fmt.Sprintf("/network/bridge/share/%x", invited.ShareId.Bytes())
		dashed := y.serve(http.MethodGet, path, y.sidecar.authorization(), nil)
		plain := y.serve(http.MethodGet, plainPath, y.sidecar.authorization(), nil)
		if dashed.Code != http.StatusOK || plain.Code != dashed.Code || plain.Body.String() != dashed.Body.String() {
			tb.Errorf("the share by its id without dashes: %d %s, with them %d %s", plain.Code, plain.Body.String(), dashed.Code, dashed.Body.String())
		}
		z.call(tb, http.MethodGet, plainPath, z.sidecar.authorization(), nil, http.StatusNotFound, nil)
		z.call(tb, http.MethodDelete, plainPath, z.sidecar.authorization(), nil, http.StatusNotFound, nil)

		z.call(tb, http.MethodDelete, path, z.sidecar.authorization(), nil, http.StatusNotFound, nil)
		var ended model.EndNetworkBridgeShareResult
		x.call(tb, http.MethodDelete, plainPath, x.sidecar.authorization(), nil, http.StatusOK, &ended)
		if ended.ShareId != invited.ShareId {
			tb.Errorf("the end: %+v", ended)
		}
		x.call(tb, http.MethodDelete, path, x.sidecar.authorization(), nil, http.StatusNotFound, nil)
		y.call(tb, http.MethodGet, path, y.sidecar.authorization(), nil, http.StatusNotFound, nil)
		if status, body := look(y, codeHash); status != http.StatusNotFound || body != unknownBody {
			tb.Errorf("the claimer's look at a withdrawn code: %d %q", status, body)
		}
	})
}
