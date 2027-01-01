// The authenticated http transports carry an inline payment to the ledger's
// balance refusal. The only retry is the admission step. No request body or
// streamed result needs to be read or buffered here.

package controller

import (
	"context"
	"errors"
	"net/http"
	"sync"

	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/mcpenclave"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Use a verified token's agent key, or the compute caller that the engine
// has authenticated. Resource is a server route, never a supplied url.
type X402ComputeWork struct {
	NetworkId   server.Id
	ApiKeyId    *server.Id
	ClientId    server.Id
	SidecarId   server.Id
	ListingSafe bool
	Resource    string
}

// The enclave endpoint calls this only after checking issuer, network,
// audience, scope and expiration. No client may select its own key.
func X402EnclaveCredit(session *mcpenclave.Session, next http.Handler) http.Handler {
	networkId, err := server.ParseId(session.NetworkId)
	if err != nil {
		return next
	}
	key, err := server.ParseId(session.ApiKeyId)
	if err != nil {
		return next
	}
	work := &X402ComputeWork{NetworkId: networkId, ApiKeyId: &key, ListingSafe: X402ListingSafeClient(session.ClientId), Resource: mcpenclave.McpPath}
	return work.Handler(next)
}

// Keep one decision per http request. A tool may report the result from
// another goroutine. Publish its answer before the transport writes.
type x402WorkResponse struct {
	http.ResponseWriter
	work      *X402ComputeWork
	header    http.Header
	stateLock sync.Mutex
	asked     bool
	started   bool
	reply     func(http.ResponseWriter)
	receipt   *X402PurchaseResult
	status    int
	replaced  bool
}

// An inline sale is possible only on a request that actually needs work.
// An ordinary successful response takes the usual streaming path.
func (self *X402ComputeWork) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := &x402WorkResponse{ResponseWriter: w, work: self, header: r.Header}
		ctx := sidecarcontroller.WithComputeInlineCredit(r.Context(), out.fund)
		next.ServeHTTP(out, r.WithContext(ctx))
		out.start()
	})
}

// Claim the payment once. There is no lock across a store or network call.
func (self *x402WorkResponse) fund(ctx context.Context, need *sidecarcontroller.ComputeCreditNeed) (bool, error) {
	if need.NetworkId != self.work.NetworkId || ctx.Err() != nil {
		return false, ctx.Err()
	}
	claimed := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.asked || self.started {
			return false
		}
		self.asked = true
		return true
	}()
	if !claimed {
		return false, nil
	}
	paid, retry, reply := self.work.offer(ctx, self.header, need)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.receipt, self.reply = paid, reply
	if reply != nil {
		return false, sidecarcontroller.ErrComputeCreditRequired
	}
	return retry, nil
}

// Reprice from the refused hold. A concurrent top-up can cover the whole
// need. A paused sale, an ineligible key or a capped payment has no terms.
func (self *X402ComputeWork) offer(ctx context.Context, header http.Header, need *sidecarcontroller.ComputeCreditNeed) (*X402PurchaseResult, bool, func(http.ResponseWriter)) {
	key, safe := self.ApiKeyId, self.ListingSafe
	if key == nil {
		key, safe = model.AgentComputeKey(ctx, self.NetworkId, self.ClientId, self.SidecarId)
	}
	if safe {
		return nil, false, WriteX402ListingSafeShort
	}
	if key == nil {
		return nil, false, nil
	}
	var capNanoUsd *int64
	if policy := model.GetAgentKeyPolicy(ctx, *key); policy != nil {
		if policy.NetworkId != self.NetworkId || !policy.UsableAt(server.NowUtc()) {
			return nil, false, nil
		}
		capNanoUsd = policy.PaymentCapNanoUsd
	}
	paused := need.Paused
	var short int64
	if !paused {
		if !x402ComputeCreditLedgerReady() {
			return nil, false, nil
		}
		deps := x402ComputeCreditDepsOf(nil)
		env := deps.Env()
		db, err := env.Db()
		if err != nil {
			return nil, false, nil
		}
		paused, err = sidecarmodel.ComputeChainStopStanding(ctx, db)
		if err != nil {
			paused = true
		}
		if !paused {
			var estimate *sidecarcontroller.ComputeX402Offer
			if need.AvailableNanoUsd != nil {
				estimate = sidecarcontroller.ComputeX402OfferOf(need.NeedNanoUsd, *need.AvailableNanoUsd, capNanoUsd, false)
			} else {
				estimate, err = sidecarcontroller.ComputeX402OfferFor(env, ctx, deps.Ledger, &sidecarcontroller.ComputeX402OfferRequest{
					NetworkId: self.NetworkId, NeedNanoUsd: need.NeedNanoUsd, PaymentCapNanoUsd: capNanoUsd,
				})
				if err != nil {
					return nil, false, nil
				}
			}
			if estimate.Covered {
				return nil, true, nil
			}
			if !estimate.CapExceeded && estimate.Steps == 0 {
				return nil, false, nil
			}
			short = estimate.ShortNanoUsd
		}
	}
	offer, err := X402ComputeCreditOfferFor(self.Resource, short, capNanoUsd, paused)
	if err != nil {
		return nil, false, nil
	}
	required := func(w http.ResponseWriter) { WriteX402ComputeCreditRequired(w, offer) }
	if offer.Terms == nil {
		return nil, false, required
	}
	payment, err := x402PresentedPayment(header)
	if err != nil {
		return nil, false, func(w http.ResponseWriter) { http.Error(w, "Invalid payment header.", http.StatusBadRequest) }
	}
	if payment == "" {
		sku := x402ComputeCreditSku(offer.Steps)
		if err := x402PreSettleCheck(ctx, self.NetworkId, sku, key); err != nil {
			return nil, false, func(w http.ResponseWriter) { writeX402PurchaseError(w, err) }
		}
		return nil, false, required
	}
	paid, err := X402Purchase(ctx, self.NetworkId, payment, &X402PurchaseArgs{ApiKeyId: key, SkuId: offer.SkuId}, self.Resource)
	if err != nil {
		var refused *X402PaymentError
		if errors.As(err, &refused) {
			return nil, false, func(w http.ResponseWriter) { writeX402PurchaseError(w, refused) }
		}
		return nil, false, func(w http.ResponseWriter) { http.Error(w, "Credit is unavailable.", http.StatusServiceUnavailable) }
	}
	return paid, true, nil
}

// Defer the status until the first write. The json transport may have
// selected a status before the tool discovered that it needs credit.
func (self *x402WorkResponse) WriteHeader(code int) {
	if self.status == 0 {
		self.status = code
	}
}

// Commit the receipt or replace the refusal before any response bytes.
func (self *x402WorkResponse) start() {
	reply, paid, first := func() (func(http.ResponseWriter), *X402PurchaseResult, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.started {
			return nil, nil, false
		}
		self.started = true
		return self.reply, self.receipt, true
	}()
	if !first {
		return
	}
	if reply != nil {
		self.replaced = true
		self.Header().Del("Content-Length")
		self.Header().Del("Content-Encoding")
		reply(self.ResponseWriter)
		return
	}
	if paid != nil {
		writeX402PaymentResponse(self.ResponseWriter, paid)
	}
	if self.status != 0 {
		self.ResponseWriter.WriteHeader(self.status)
	}
}

// A replaced transport error must not follow a payment response.
func (self *x402WorkResponse) Write(data []byte) (int, error) {
	self.start()
	if self.replaced {
		return len(data), nil
	}
	return self.ResponseWriter.Write(data)
}

// Preserve streaming after the first write.
func (self *x402WorkResponse) Flush() {
	self.start()
	if !self.replaced {
		_ = http.NewResponseController(self.ResponseWriter).Flush()
	}
}

// Let the transport's deadline controls reach the original connection.
func (self *x402WorkResponse) Unwrap() http.ResponseWriter { return self.ResponseWriter }
