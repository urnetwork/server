//go:build sidecar_pending

package api_test

// The compute views an admin token reads for a Community network's owner (compute_view_command.go), through api's
// route set on Postgres with MG1 and MG-C1.

import (
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"
)

// On Community, and on a Pro network whose log is on its own devices, the owner's admin token reads the spend, the charges,
// a statement and the compute terms, each one command, and its replay gets the first answer again, spending no second use. The token is
// refused, spending nothing, for a command that names another network, a person who does not own the network, a token
// short of the all scope, and a network on a compute plan, whose devices read the views themselves; and for a body its
// consent would not have shown.
func TestComputeViewsReadByTheCommunityOwnersAdminToken(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		const domain = "compute-view-command.example"
		t.Setenv("WARP_DOMAIN", domain)
		defer oauth.Testing_SetIssuer("https://auth." + domain)()
		defer oauth.Testing_SetSignerKeys(oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetAdmin))()
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true})()
		if !server.SidecarMg1Linked() || !server.SidecarMgC1Linked() {
			t.Fatal("the compute ledger's or the admin tokens' tables are not linked")
		}
		// the api's start gives its routes the operator Env the handlers read the ledger with
		operatorEnv, err := core.NewEnv(&sidecar.ServiceHost{}, &core.Grants{Db: true})
		if err != nil {
			t.Fatal(err)
		}
		previousEnv := operator.GlobalEnv()
		operator.SetGlobalEnv(operatorEnv)
		defer operator.SetGlobalEnv(previousEnv)
		networkId, ownerId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "compute-view-"+networkId.String(), ownerId)
		defer model.Testing_SetNetworkStoragePlanRules(true)()
		paidId, paidOwnerId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, paidId, "compute-view-"+paidId.String(), paidOwnerId)
		localId, localOwnerId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, localId, "compute-view-"+localId.String(), localOwnerId)
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			for _, proId := range []server.Id{paidId, localId} {
				model.AddTransferBalanceInTx(ctx, tx, &model.TransferBalance{
					NetworkId: proId, Pro: true, StartTime: now.Add(-time.Hour), EndTime: now.Add(time.Hour),
					StartBalanceByteCount: 1024, BalanceByteCount: 1024,
				})
			}
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
				VALUES ($1, $2, $3, 'view-plan', $4, $5, $6, $4)
			`, paidId, int16(sidecarmodel.ComputeTierLevelPro), int16(sidecarmodel.ComputeMarketStripe), now,
				now.Add(30*24*time.Hour), int16(sidecarmodel.ComputeTierStateActive)))
		})

		dpopKey, err := sidecar.NewAdminDpopKey(rand.Reader, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		defer dpopKey.Erase()
		handler := router.NewRouter(ctx, api.Routes())
		mint := func(command *sidecar.AdminCommand, tokenNetworkId server.Id, memberId server.Id, scope string) string {
			digest, err := sidecar.AdminCommandDigest(command.Method, command.Path, command.Body)
			if err != nil {
				t.Fatal(err)
			}
			token, _, err := oauth.MintAdminToken(&oauth.MintAdminTokenArgs{
				NetworkId: tokenNetworkId, MemberId: memberId, Scopes: []string{scope}, Jkt: dpopKey.Thumbprint, Cmd: digest, Duration: time.Minute,
			})
			if err != nil {
				t.Fatal(err)
			}
			return token
		}
		serve := func(command *sidecar.AdminCommand, token string) *httptest.ResponseRecorder {
			proof, err := dpopKey.Sign(command.Method, "https://api."+domain+command.Path, token)
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequestWithContext(ctx, command.Method, command.Path, strings.NewReader(string(command.Body)))
			request.RemoteAddr = "198.51.100.45:4000"
			request.Header.Set("Authorization", "DPoP "+token)
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set(session.DpopHeader, proof)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			return response
		}
		useCount := func() (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM admin_token_use`).Scan(&count))
			})
			return
		}
		commandsOf := func(id server.Id) []*sidecar.AdminCommand {
			spend, spendErr := sidecar.ComputeSpendCommand(sidecar.Id(id), sidecar.ComputeSpendByModel)
			charges, chargesErr := sidecar.ComputeChargesCommand(sidecar.Id(id), "")
			statement, statementErr := sidecar.ComputeStatementCommand(sidecar.Id(id), now.Format("2006-01"))
			terms, termsErr := sidecar.ComputeTermsCommand(sidecar.Id(id))
			if spendErr != nil || chargesErr != nil || statementErr != nil || termsErr != nil {
				t.Fatal(spendErr, chargesErr, statementErr, termsErr)
			}
			return []*sidecar.AdminCommand{spend, charges, statement, terms}
		}
		reads := commandsOf(networkId)
		for i, command := range append(reads, commandsOf(localId)...) {
			networkId, ownerId := networkId, ownerId
			if len(reads) <= i {
				networkId, ownerId = localId, localOwnerId
			}
			if !session.AdminCommandRouteRegistered(command.Method, command.Path) || session.CheckAdminCommandBody(command.Method, command.Path, command.Body) != nil {
				t.Errorf("no consent shows %s of %s", command.Path, command.Body)
			}
			token := mint(command, networkId, ownerId, oauth.UrcliScopeAll)
			first := serve(command, token)
			if first.Code != http.StatusOK || len(first.Body.String()) < 3 {
				t.Fatalf("%s for its owner: %d %s", command.Path, first.Code, first.Body.String())
			}
			if again := serve(command, token); again.Code != http.StatusOK || again.Body.String() != first.Body.String() {
				t.Errorf("%s answered its replay %d %s, not %s", command.Path, again.Code, again.Body.String(), first.Body.String())
			}
			if spent := useCount(); spent != i+1 {
				t.Errorf("%d reads spent %d uses", i+1, spent)
			}
		}
		spent := useCount()
		for _, refused := range []struct {
			name      string
			commandOf server.Id
			networkId server.Id
			memberId  server.Id
			scope     string
		}{
			{name: "another network's command", commandOf: paidId, networkId: networkId, memberId: ownerId, scope: oauth.UrcliScopeAll},
			{name: "a person who owns another network", commandOf: networkId, networkId: networkId, memberId: paidOwnerId, scope: oauth.UrcliScopeAll},
			{name: "the auth_keys scope", commandOf: networkId, networkId: networkId, memberId: ownerId, scope: oauth.UrcliScopeAuthKeys},
			{name: "a network on a compute plan", commandOf: paidId, networkId: paidId, memberId: paidOwnerId, scope: oauth.UrcliScopeAll},
		} {
			for _, command := range commandsOf(refused.commandOf) {
				if answer := serve(command, mint(command, refused.networkId, refused.memberId, refused.scope)); answer.Code != http.StatusForbidden ||
					!strings.Contains(answer.Body.String(), "credential_refused") {
					t.Errorf("%s read %s: %d %s", refused.name, command.Path, answer.Code, answer.Body.String())
				}
			}
		}
		unshown := &sidecar.AdminCommand{Method: http.MethodGet, Path: "/compute/spend", Body: []byte(`{"network":"` + networkId.String() + `","agent":"all"}`)}
		if answer := serve(unshown, mint(unshown, networkId, ownerId, oauth.UrcliScopeAll)); answer.Code != http.StatusBadRequest ||
			session.CheckAdminCommandBody(unshown.Method, unshown.Path, unshown.Body) == nil {
			t.Errorf("a query no view has: %d %s", answer.Code, answer.Body.String())
		}
		if count := useCount(); count != spent {
			t.Errorf("the refused reads spent %d uses", count-spent)
		}
	})
}
