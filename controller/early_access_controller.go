// The balance response is the only membership read. Never expose a member
// link on a request card or use the number waiting to advertise a program.
package controller

import (
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Programs on this network's plan. An absent field hides the program.
type EarlyAccessPlan struct {
	Sidecar *EarlyAccessProgram `json:"sidecar"`
}

// No row means out. A manual admission may have no request time.
type EarlyAccessProgram struct {
	// QD-1915. Every open state carries the configured quota, including zero.
	DailyAdmit  int                     `json:"daily_admit"`
	State       string                  `json:"state"`
	RequestTime *time.Time              `json:"request_time,omitempty"`
	Paused      bool                    `json:"paused"`
	PauseReason string                  `json:"pause_reason,omitempty"`
	Position    int64                   `json:"position,omitempty"`
	Waiting     int64                   `json:"waiting,omitempty"`
	Links       *model.EarlyAccessLinks `json:"links,omitempty"`
}

// Keep the plan closed when configuration or pause state is unknown.
// Guest claims on old tokens may outlive an upgrade or disappear on refresh.
func earlyAccessPlan(clientSession *session.ClientSession, now time.Time) *EarlyAccessPlan {
	program := model.EarlyAccess().Program(model.EarlyAccessProgramSidecar)
	if program == nil || !program.Open() {
		return nil
	}
	ctx := clientSession.Ctx
	pause, ok := model.GetEarlyAccessPause(ctx, program.Program, now)
	if !ok {
		return nil
	}
	sidecar := &EarlyAccessProgram{
		DailyAdmit:  program.DailyAdmit,
		State:       "out",
		Paused:      pause.Paused,
		PauseReason: pause.Reason,
	}
	plan := &EarlyAccessPlan{Sidecar: sidecar}
	if clientSession.ByJwt.LagGuest || !model.HasAnyAuthMethod(ctx, clientSession.ByJwt.UserId) {
		sidecar.State = "guest"
		return plan
	}
	networkId := clientSession.ByJwt.NetworkId
	access := model.GetNetworkEarlyAccess(ctx, networkId, program.Program)
	if access == nil {
		return plan
	}
	sidecar.State = access.State
	sidecar.RequestTime = access.RequestTime
	if access.Admitted() {
		links := program.Links
		sidecar.Links = &links
	} else {
		place := model.GetEarlyAccessPlace(ctx, networkId, program.Program, now)
		if place == nil {
			// The row changed under us, or the count could not be read.
			return nil
		}
		sidecar.Position = place.Position
		sidecar.Waiting = place.Waiting
	}
	return plan
}
