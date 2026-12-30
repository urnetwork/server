package api

// The compute views an owner reads from a terminal (DESIGN-COMPUTE §14; D-CACL-9, D-TEAM-7). On Community, and on a Pro
// network whose log is on its own devices, api holds no projection that names the owner's devices, so /compute/charges, /compute/statement, /compute/spend and /compute/terms take the owner's
// own sign-in. `ur` keeps none: it asks the person to allow the one read, and presents an admin token bound to it, whose
// command's body names the network and the query (sidecar's compute_view_command.go).
//
// The token reads as its person's sign-in for that read alone, and only as the personal owner of the network the command
// names. A device's token reads these views wherever api holds the log, so there an admin token stays refused.

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

func init() {
	for _, path := range sidecar.ComputeViewCommandPaths() {
		session.RegisterAdminCommandRouteWithBodyCheck(http.MethodGet, path, func(body []byte) error {
			_, err := sidecar.ParseComputeViewCommand(path, body)
			return err
		})
	}
}

// Serves route to an admin token's command. A view that was read spends the token and keeps its answer, which a replay
// gets again; a refused one spends nothing.
func (self *computeApiMount) serveViewCommand(w http.ResponseWriter, r *http.Request, clientSession *session.ClientSession, route *handler.ComputeApiRoute) {
	body, err := io.ReadAll(io.LimitReader(r.Body, sidecar.AdminCommandMaxBodyByteCount+1))
	if err != nil {
		self.writeRefusal(w, &computeApiMountRefusal{status: http.StatusBadRequest, code: handler.ComputeApiRefusalBadRequest})
		return
	}
	view, err := sidecar.ParseComputeViewCommand(route.Path, body)
	if err != nil {
		self.writeRefusal(w, &computeApiMountRefusal{status: http.StatusBadRequest, code: handler.ComputeApiRefusalBadRequest})
		return
	}
	ctx := clientSession.Ctx
	use := clientSession.AdminCommand
	caller := self.networkCaller(ctx, clientSession.ByJwt, true)
	if !computeApiCommandOwner(use, caller, view.NetworkId) {
		self.writeRefusal(w, &computeApiMountRefusal{status: http.StatusForbidden, code: handler.ComputeApiRefusalCredentialRefused})
		return
	}
	if !server.SidecarMg1Linked() {
		// the token's use has no table to be spent in
		self.writeRefusal(w, &computeApiMountRefusal{status: http.StatusServiceUnavailable, code: computeApiRefusalUnavailable, retryAfter: self.settings.UnlinkedRetryAfter})
		return
	}
	began := time.Now()
	answer := route.Serve(ctx, caller, view.Query, nil)
	computeApiNoteFailure(ctx, route, caller, answer, time.Since(began))
	if answer.Status == http.StatusOK {
		answer.Body = computeApiSpendViewCommand(ctx, use, answer.Body)
	}
	self.writeAnswer(w, answer)
}

// Spends use for read, the view its command read, and returns it; for a use spent before, the view its first use kept.
func computeApiSpendViewCommand(ctx context.Context, use *session.AdminCommandUse, read []byte) (answer []byte) {
	server.Tx(ctx, func(tx server.PgTx) {
		stored, first, err := model.ClaimAdminTokenUseInTx(ctx, tx, use, server.NowUtc().Truncate(time.Microsecond))
		server.Raise(err)
		if !first {
			answer = stored
			return
		}
		server.Raise(model.StoreAdminTokenUseResultInTx(ctx, tx, use.Jti, read))
		answer = read
	})
	return answer
}
