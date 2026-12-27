package api

// The Community payer through the real API resolver and the disposable database. A second connection commits
// a Team conversion between the Team check and the admin read. The original person keeps their membership id.

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Interpose once at the actual admin query without changing the resolver's database reads.
type computeApiConversion struct {
	convert func()
	fired   atomic.Bool
}

// The writer owns its own connection and finishes before the reader sends the statement.
func (self *computeApiConversion) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(strings.TrimSpace(data.SQL), "SELECT admin_user_id") && self.fired.CompareAndSwap(false, true) {
		done := make(chan any)
		go func() {
			done <- server.HandleError(self.convert)
		}()
		if failure := <-done; failure != nil {
			panic(failure)
		}
	}
	return ctx
}

// No query results are observed.
func (self *computeApiConversion) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

// A checkout with sales open only for this test's context and network.
type computeApiCheckout struct {
	requests []*controller.ComputeStripeCheckoutRequest
}

var registerComputeApiTestSales sync.Once

// The registered service stays closed for all other calls.
func (self *computeApiCheckout) Spendable(env operator.Env, ctx context.Context, networkId operator.Id) (bool, error) {
	return ctx.Value(computeApiSalesNetworkKey{}) == networkId, nil
}

// A Compute plan is sold where credit is. See controller.ComputePlanService.
func (self *computeApiCheckout) RunsWithPlan(env operator.Env, ctx context.Context, networkId operator.Id, use controller.ComputeSalesUse) (bool, error) {
	return self.Spendable(env, ctx, networkId)
}

type computeApiSalesNetworkKey struct{}

// Synthetic ledger keys. No host keys or real checkout service are used.
func (self *computeApiCheckout) PayerHashKey() ([]byte, error) {
	return []byte("synthetic api checkout payer key for tests"), nil
}

func (self *computeApiCheckout) PromoHashKey() ([]byte, error) {
	return []byte("synthetic api checkout promo key for tests"), nil
}

// Capture the payer selected by the checkout handler.
func (self *computeApiCheckout) CreateCheckout(ctx context.Context, request *controller.ComputeStripeCheckoutRequest) (*controller.ComputeStripeCheckoutSession, error) {
	self.requests = append(self.requests, request)
	return &controller.ComputeStripeCheckoutSession{
		SessionId: "test", Url: "https://checkout.invalid/test", ExpireTime: server.NowUtc().Add(time.Hour),
	}, nil
}

// A conversion racing a checkout cannot substitute the synthetic Team owner.
// The next request requires the actual member credential.
func TestComputeApiCommunityCheckoutPayer(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		networkId := server.NewId()
		ownerId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "compute-community-payer", ownerId)
		mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
		login := session.NewByJwt(networkId, ownerId, "compute-community-payer", false, false)
		personal := func() *handler.ComputeApiCaller {
			tb.Helper()
			caller := mount.networkCaller(ctx, login, true)
			if !caller.Community || !caller.CommunityOwnerSignedIn || !caller.MayBuy() ||
				caller.MemberId == nil || *caller.MemberId != ownerId {
				tb.Fatalf("personal Community payer: %+v, want %v", caller, ownerId)
			}
			return caller
		}
		personal()
		if tier := model.NetworkTierOf(ctx, networkId); tier != model.NetworkTierFree {
			tb.Fatalf("initial tier: %v", tier)
		}
		now := server.NowUtc()
		balance := &model.TransferBalance{
			NetworkId: networkId, Pro: true, StartTime: now.Add(-time.Hour), EndTime: now.Add(time.Hour),
			StartBalanceByteCount: 1024, BalanceByteCount: 1024,
		}
		// Abort the free-tier read once. Commit the upgrade between attempts, bypassing the cache.
		// The retry must discard both the free-tier marker and the payer of the failed attempt.
		retryCtx := server.Testing_WithTxRerunHook(ctx, func() {
			server.Tx(ctx, func(tx server.PgTx) {
				model.AddTransferBalanceInTx(ctx, tx, balance)
			})
			// Pro alone keeps its own storage and names its payer as Community does; a compute plan does not
			model.Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, now)
		})
		var aborted atomic.Bool
		stop := server.SetPgCommitFaultForTest(tb, func(attempt context.Context, commit func() error, rollback func()) error {
			if attempt == retryCtx && aborted.CompareAndSwap(false, true) {
				rollback()
				return &pgconn.PgError{Code: "40001", Message: "retry the billing read"}
			}
			return commit()
		})
		paid := mount.networkCaller(retryCtx, login, true)
		stop()
		if !aborted.Load() || paid.Community || paid.CommunityOwnerSignedIn || paid.MemberId != nil || !paid.MayBuy() {
			tb.Fatalf("a compute plan's network with a warm free-tier cache: %+v", paid)
		}
		if server.SidecarMgC1Linked() {
			// the plan ends and Pro runs on
			model.Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateEnded, now)
			personal()
			// an API key of it is never its owner's own sign-in
			if apiKey := mount.networkCaller(ctx, login, false); !apiKey.Community || apiKey.CommunityOwnerSignedIn {
				tb.Fatalf("a Pro network that keeps its own storage, by an API key: %+v", apiKey)
			}
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "UPDATE transfer_balance SET end_time = $2 WHERE balance_id = $1", balance.BalanceId, now.Add(-time.Minute)))
		})
		personal()
		if !server.SidecarMg6Linked() {
			return
		}

		ownerOfRecord := server.NewId()
		conversion := &computeApiConversion{convert: func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_user (user_id, user_name, auth_type, credential_change_time)
					VALUES ($1, 'team', $2, now())
				`, ownerOfRecord, model.AuthTypeTeamOwnerOfRecord))
				server.RaisePgResult(tx.Exec(ctx, "UPDATE network SET admin_user_id = $2 WHERE network_id = $1", networkId, ownerOfRecord))
				server.RaisePgResult(tx.Exec(ctx, "INSERT INTO network_team (network_id) VALUES ($1)", networkId))
				_, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{
					NetworkId: networkId, UserId: ownerId, MemberId: &ownerId, Role: model.NetworkMemberRoleOwner,
				})
				server.Raise(err)
			})
		}}
		scope, err := server.NewTestPgQueryScope(ctx, conversion)
		if err != nil {
			tb.Fatal(err)
		}
		defer func() {
			if err := scope.Close(); err != nil {
				tb.Error(err)
			}
		}()
		inFlight := personal()
		if !conversion.fired.Load() {
			tb.Fatal("the conversion did not run before the admin read")
		}
		stale := mount.networkCaller(ctx, login, true)
		if !stale.Community || stale.CommunityOwnerSignedIn || stale.MemberId != nil || stale.MayBuy() || stale.SeesNetwork() {
			tb.Fatalf("memberless credential after Team conversion: %+v", stale)
		}
		teamLogin := *login
		teamLogin.MemberId = &ownerId
		member := mount.networkCaller(ctx, &teamLogin, true)
		if member.Role != bridge.MemberRole_MEMBER_ROLE_OWNER || !member.MayBuy() || member.CommunityOwnerSignedIn ||
			member.MemberId == nil || *member.MemberId != ownerId {
			tb.Fatalf("the first Team member: %+v", member)
		}
		if !server.SidecarMgC1Linked() {
			return
		}

		registerComputeApiTestSales.Do(func() {
			controller.RegisterComputeSpendableService("api_community_checkout_test", &computeApiCheckout{})
		})
		env, err := core.NewEnv(&sidecar.ServiceHost{}, &core.Grants{Db: true})
		if err != nil {
			tb.Fatal(err)
		}
		stripe := &computeApiCheckout{}
		checkout := handler.NewComputeCheckoutHandler(nil,
			func() controller.ComputeLedgerSecrets { return stripe },
			func() controller.ComputeStripeCheckout { return stripe },
		)
		buy := func(caller *handler.ComputeApiCaller) error {
			sales := context.WithValue(ctx, computeApiSalesNetworkKey{}, networkId)
			_, err := checkout(env, sales, caller, &handler.ComputeApiRequest{Body: []byte(`{"credits":25}`)})
			return err
		}
		for _, caller := range []*handler.ComputeApiCaller{paid, stale} {
			refusal, ok := buy(caller).(*handler.ComputeApiRefusal)
			if !ok || refusal.Status != http.StatusForbidden || refusal.Code != handler.ComputeApiRefusalCredentialRefused || len(stripe.requests) != 0 {
				tb.Fatalf("checkout without a payer: %v, %d sessions", refusal, len(stripe.requests))
			}
		}
		for i, caller := range []*handler.ComputeApiCaller{inFlight, member} {
			if err := buy(caller); err != nil {
				tb.Fatal(err)
			}
			if len(stripe.requests) != i+1 || stripe.requests[i].NetworkId != networkId || stripe.requests[i].MemberId != ownerId {
				tb.Fatalf("wrong checkout payer: %+v", stripe.requests)
			}
		}
	})
}
