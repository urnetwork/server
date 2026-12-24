package handlers

import (
	"net/http"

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

// POST /network/member-invite-accept (§7.5, TEAM-M6-04). ur-cli's command sends
// the bearer in a header, since its body is what the consent page shows.
func AcceptNetworkMemberInvite(w http.ResponseWriter, r *http.Request) {
	impl := func(args *model.AcceptNetworkMemberInviteArgs, clientSession *session.ClientSession) (*model.AcceptNetworkMemberInviteResult, error) {
		args.HeaderBearer = r.Header.Get(model.NetworkInviteBearerHeader)
		return model.AcceptNetworkMemberInvite(args, clientSession)
	}
	router.WrapWithInputRequireAuth(impl, w, r)
}

// POST /auth/network-switch (§7.5, TEAM-M6-04).
func NetworkSwitch(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.NetworkSwitch, w, r)
}

// POST /network/member-invite-join: the proof an invited person's first device
// sends the device that invited them (§7.5), its body at most 1 KiB.
func NetworkMemberInviteJoin(w http.ResponseWriter, r *http.Request) {
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, model.DefaultNetworkInviteJoinSettings().MaxBodyByteCount)
	}
	router.WrapWithInputRequireAuth(model.NetworkMemberInviteJoin, w, r)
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
