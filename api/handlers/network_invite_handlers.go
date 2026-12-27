package handlers

import (
	"fmt"
	"io"
	"net/http"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// POST /network/member-invite (§7.5, TEAM-M6-04).
func CreateNetworkMemberInvite(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.CreateNetworkMemberInvite, w, r)
}

// GET /network/member-invites?after=<invite_id>: the team's open invites, for the people who may make such ones (§7.5). A
// one-command admin token names the page in its body, as at GET /network/members.
func GetNetworkMemberInvites(w http.ResponseWriter, r *http.Request) {
	args := &model.GetNetworkMemberInvitesArgs{}
	if value := r.URL.Query().Get("after"); value != "" {
		after, err := server.ParseId(value)
		if err != nil {
			http.Error(w, "Invalid invite id.", http.StatusBadRequest)
			return
		}
		args.After = &after
	}
	impl := func(clientSession *session.ClientSession) (*model.GetNetworkMemberInvitesResult, error) {
		if clientSession.AdminCommand == nil {
			return model.GetNetworkMemberInvites(args, clientSession)
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, int64(sidecar.AdminCommandMaxBodyByteCount)+1))
		if err != nil {
			return nil, err
		}
		commandArgs, err := model.NetworkMemberInvitesCommandArgs(body)
		if err != nil || sidecar.AdminCommandMaxBodyByteCount < len(body) {
			return nil, fmt.Errorf("%d %s", http.StatusBadRequest, "Invalid page command.")
		}
		return model.GetNetworkMemberInvites(commandArgs, clientSession)
	}
	router.WrapRequireAuth(router.PrivateErrors(impl), w, r)
}

// POST /network/member-invite-revoke {invite_id}: takes an open invite back (§7.5).
func RevokeNetworkMemberInvite(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(router.PrivateErrorsWithInput(model.RevokeNetworkMemberInvite), w, r)
}

// POST /network/member-invite-accept (§7.5, TEAM-M6-04). ur-cli's command sends
// the bearer in a header, since its body is what the consent page shows.
func AcceptNetworkMemberInvite(w http.ResponseWriter, r *http.Request) {
	impl := func(args *model.AcceptNetworkMemberInviteArgs, clientSession *session.ClientSession) (*model.AcceptNetworkMemberInviteResult, error) {
		args.HeaderBearer = r.Header.Get(model.NetworkInviteBearerHeader)
		return model.AcceptNetworkMemberInvite(args, clientSession)
	}
	router.WrapWithInputRequireAuth(impl, w, r)
}

// POST /network/member-invite-read (§7.5): which team the invite is for, with no
// sign-in. Its body has the bearer, so it is at most 1 KiB and never logged.
func ReadNetworkMemberInvite(w http.ResponseWriter, r *http.Request) {
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
	}
	router.WrapWithInputNoAuth(router.PrivateErrorsWithInput(controller.ReadNetworkMemberInvite), w, r)
}

// POST /auth/network-switch (§7.5, TEAM-M6-04).
func NetworkSwitch(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.NetworkSwitch, w, r)
}

// POST /auth/terminal-sign-in: the person's own sign-in for one command of `ur`.
func TerminalSignIn(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.TerminalSignIn, w, r)
}

// POST /network/member-invite-join: the proof an invited person's first device
// sends the device that invited them (§7.5), its body at most 1 KiB.
func NetworkMemberInviteJoin(w http.ResponseWriter, r *http.Request) {
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, model.DefaultNetworkInviteJoinSettings().MaxBodyByteCount)
	}
	router.WrapWithInputRequireAuth(controller.NetworkMemberInviteJoin, w, r)
}

// GET /network/member-invite-joins?after=<sidecar_id>: the devices that ask to
// join the team, unverified, for the people who may invite and, by their own
// invites, for their devices (§7.5).
func GetNetworkMemberInviteJoins(w http.ResponseWriter, r *http.Request) {
	args := &model.GetNetworkMemberInviteJoinsArgs{}
	if value := r.URL.Query().Get("after"); value != "" {
		after, err := server.ParseId(value)
		if err != nil {
			http.Error(w, "Invalid sidecar id.", http.StatusBadRequest)
			return
		}
		args.After = &after
	}
	impl := func(clientSession *session.ClientSession) (*model.GetNetworkMemberInviteJoinsResult, error) {
		return model.GetNetworkMemberInviteJoins(args, clientSession)
	}
	router.WrapRequireAuth(impl, w, r)
}
