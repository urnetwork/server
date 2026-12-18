package controller

// POST /sidecar/hint {hints: [{sidecar_id, topic, version, kind}]} (D-PROTO-24, §6.8's Local stores, §18.7's Community
// wakes; owner decision 816): a Community store's holder asks api to hint the subscribers whose lease is live and
// whose hints stream to it is closed, a phone whose app sleeps among them, as an owning service would, so a connected
// target's resident publishes the hint and §19.4's push sender wakes one that is not. Client class, on §7.4's
// strict_exp allowlist.
//
//	caller   any sidecar's client: the bearer's client is bound to an active sidecar identity of its own network.
//	         Community callers and upgraded networks alike, since a Pro or Team network's local stores serve until
//	         their migrations end (question storage-plan-sidecar-hint-route, QD-1571)
//	format   1 to ItemMaxCount (64) items, each a sidecar id, an evs:<repo_id> topic in the form subscribers match
//	         (evs: and the id's 36-character string, where the design's text writes 32 hex; QD-1571), a canonical
//	         decimal version above 0 within uint64 and kind EVS_HEAD_CHANGED, with no other field, so no hint bytes
//	         reach api. A body in any other form is 400 for the whole call, and nothing is counted or written
//	rate     600 items a minute per network, all of a call's items or none, in api-13's {sq_<network_id>} rates
//	         (model/sidecar_hint_model.go); past it 429 {retry_after_ms} with Retry-After, nothing counted or
//	         written, the holder keeping the newest version per repo and target to ask again. Every item of a call
//	         counts, a refused one too, so asking for another network's sidecars spends the caller's own budget
//	targets  each item's sidecar is a client of the caller's network, its newest binding's client while its identity
//	         is active; an item that fails answers 403 alone, alike for another network's sidecar, a revoked one and
//	         one api never bound, and is not written. api reads no projection row for it (§8.10)
//	effect   per item, §6.8's script on the target's {scp_<C>} and §18.7's enqueue for the evs wake class, through
//	         api's waking writer; 200 with each item's result in the order asked: 200, 403, or 503 for an item
//	         whose hint was not written, which the holder's next push or the subscriber's resync covers
//
// A mail receiver's wake for a closed app paired with it (§15.4's paired mail; QD-1684; sidecar's
// mail_remote_wake.go) comes here as one more item in this form: EVS_HEAD_CHANGED on the member's mailbox topic,
// evs:<mailbox repo>, for the paired device's sidecar, as the owner decided on 2026-12-08 (question
// storage-mail-paired-wake-kind), which dropped a MAIL_RECEIVED kind. So the route takes no new kind or field, api
// learns only that a repo moved, nothing of the mail, and the per-item refusals and the rate hold for it as for every
// other item; the push sender wakes the app through the evs wake class.
//
// Dark until M8, as POST /sidecar/wake is: while MG1 is not in the binary or sidecar.yml's wake switch is off the
// handler answers 503 with Retry-After before it reads the body. A check that cannot run refuses: the caller's
// binding or the targets unread, or the rate uncounted, is 503 for the call, and nothing is hinted unverified or
// uncounted. Nothing here logs a sidecar, a client or a repo id (I-13).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// POST /sidecar/hint's tunables, every limit a setting (QD-702).
type SidecarHintSettings struct {
	// The most items one call carries: 64 (D-PROTO-24), sidecar.SidecarHintMaxItemCount. Must be positive.
	ItemMaxCount int
	// The network's rate: 600 items a minute.
	Rate *model.SidecarHintRateSettings
}

func DefaultSidecarHintSettings() *SidecarHintSettings {
	return &SidecarHintSettings{
		ItemMaxCount: sidecar.SidecarHintMaxItemCount,
		Rate:         model.DefaultSidecarHintRateSettings(),
	}
}

// The process's settings, and what a test replaces: the clock the rate's window turns on, the targets' read and the
// hint's write.
var sidecarHintSettings = DefaultSidecarHintSettings()
var sidecarHintNow = server.NowUtc
var sidecarHintTargets = model.GetSidecarHintTargetClients
var sidecarHintWrite = model.SidecarHintEvs

// One target's hint. Any other field refuses the body, so no hint bytes reach api.
type SidecarHintItem struct {
	// The sidecar to hint: a client of the caller's network.
	SidecarId server.Id `json:"sidecar_id"`
	// evs:<repo_id>, the id in its 36-character string form.
	Topic string `json:"topic"`
	// The holder's push sequence for the repo, a canonical decimal: no sign, no leading zero, above 0, within uint64.
	Version string `json:"version"`
	// EVS_HEAD_CHANGED.
	Kind string `json:"kind"`
}

// Decodes the item's four fields and refuses any other.
func (self *SidecarHintItem) UnmarshalJSON(data []byte) error {
	type plainItem SidecarHintItem
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	item := plainItem{}
	if err := decoder.Decode(&item); err != nil {
		return err
	}
	*self = SidecarHintItem(item)
	return nil
}

// POST /sidecar/hint's body.
type SidecarHintArgs struct {
	Hints []*SidecarHintItem `json:"hints"`
}

// Decodes the request envelope, which carries only the hints list.
func (self *SidecarHintArgs) UnmarshalJSON(data []byte) error {
	type plainArgs SidecarHintArgs
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	args := plainArgs{}
	if err := decoder.Decode(&args); err != nil {
		return err
	}
	*self = SidecarHintArgs(args)
	return nil
}

// One item's answer.
type SidecarHintItemResult struct {
	// 200 when the hint was written; 403 for a target that is no client of the caller's network; 503 for one whose
	// hint was not written.
	Status int `json:"status"`
}

// POST /sidecar/hint's 200: one result an item, in the order asked.
type SidecarHintResult struct {
	Results []*SidecarHintItemResult `json:"results"`
}

// A call past the network's rate: 429 with Retry-After and {"error", "code", "retry_after_ms"}.
type SidecarHintRateError struct {
	RetryAfterMs uint32
}

func (self *SidecarHintRateError) Error() string {
	return fmt.Sprintf("%d The network's hints are at their limit.", http.StatusTooManyRequests)
}

// Whole seconds, rounded up.
func (self *SidecarHintRateError) RetryAfterSeconds() int {
	return int((int64(self.RetryAfterMs) + 999) / 1000)
}

// The coded body with the wait, which the holder's batcher reads.
func (self *SidecarHintRateError) HttpErrorResultBody() any {
	return map[string]any{
		"error":          "The network's hints are at their limit.",
		"code":           "rate_limited",
		"retry_after_ms": self.RetryAfterMs,
	}
}

// Whether the route is open: MG1, whose bindings name clients, in the binary, and sidecar.yml's wake switch on, the
// switch §18.7's enqueue reads too. The handler asks before it reads the body.
func SidecarHintOpen() bool {
	return server.SidecarMg1Linked() && server.CurrentSidecarConfig().Wake()
}

// The versions of the items, each a valid one; false when the body is in no form the route takes (the file header's
// format).
func sidecarHintVersions(args *SidecarHintArgs, settings *SidecarHintSettings) ([]uint64, bool) {
	if args == nil || len(args.Hints) == 0 || settings.ItemMaxCount < len(args.Hints) {
		return nil, false
	}
	versions := make([]uint64, len(args.Hints))
	for i, item := range args.Hints {
		if item == nil || item.SidecarId == (server.Id{}) || item.Kind != sidecar.SidecarHintKindEvsHeadChanged || !sidecar.ValidSidecarHintTopic(item.Topic) {
			return nil, false
		}
		version, ok := sidecar.ParseSidecarHintVersion(item.Version)
		if !ok {
			return nil, false
		}
		versions[i] = version
	}
	return versions, true
}

// Reads the store with what a failed read raises turned into an error, so an unread check refuses.
func sidecarHintRead(read func()) (returnErr error) {
	server.HandleError(read, func(err error) {
		returnErr = err
	})
	return
}

// See the file header.
func SidecarHint(args *SidecarHintArgs, clientSession *session.ClientSession) (*SidecarHintResult, error) {
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	settings := sidecarHintSettings
	versions, ok := sidecarHintVersions(args, settings)
	if !ok {
		return nil, fmt.Errorf("%d 1 to %d hints, each a sidecar_id, an evs topic, a decimal version and kind %s.", http.StatusBadRequest, settings.ItemMaxCount, sidecar.SidecarHintKindEvsHeadChanged)
	}
	if byJwt == nil || byJwt.ClientId == nil {
		return nil, fmt.Errorf("%d The caller is not a client.", http.StatusForbidden)
	}
	var caller *model.SidecarIdentityView
	if err := sidecarHintRead(func() {
		caller = model.GetSidecarIdentityByClient(ctx, byJwt.NetworkId, *byJwt.ClientId)
	}); err != nil {
		return nil, fmt.Errorf("%d The caller's binding is not available.", http.StatusServiceUnavailable)
	}
	if caller == nil || caller.NetworkId != byJwt.NetworkId || caller.Status != model.SidecarIdentityStatusActive {
		return nil, fmt.Errorf("%d The caller is no sidecar's client.", http.StatusForbidden)
	}

	retryAfterMs, err := model.CountSidecarHintItems(ctx, byJwt.NetworkId, len(args.Hints), sidecarHintNow(), settings.Rate)
	if err != nil {
		return nil, fmt.Errorf("%d The hint limit is not available.", http.StatusServiceUnavailable)
	}
	if 0 < retryAfterMs {
		return nil, &SidecarHintRateError{RetryAfterMs: retryAfterMs}
	}

	sidecarIds := make([]server.Id, 0, len(args.Hints))
	named := map[server.Id]bool{}
	for _, item := range args.Hints {
		if !named[item.SidecarId] {
			named[item.SidecarId] = true
			sidecarIds = append(sidecarIds, item.SidecarId)
		}
	}
	clientIds, err := sidecarHintTargets(ctx, byJwt.NetworkId, sidecarIds)
	if err != nil {
		return nil, fmt.Errorf("%d The network's clients are not available.", http.StatusServiceUnavailable)
	}

	result := &SidecarHintResult{Results: make([]*SidecarHintItemResult, len(args.Hints))}
	for i, item := range args.Hints {
		status := http.StatusOK
		if clientId, ok := clientIds[item.SidecarId]; !ok {
			// one answer for another network's sidecar, a revoked one and an unknown one, so nothing is told
			status = http.StatusForbidden
		} else if err := sidecarHintWriteItem(ctx, clientId, item.Topic, versions[i]); err != nil {
			status = http.StatusServiceUnavailable
		}
		result.Results[i] = &SidecarHintItemResult{Status: status}
	}
	return result, nil
}

// One item's hint, with what the write raises turned into an error: one target's failure is that item's alone.
func sidecarHintWriteItem(ctx context.Context, clientId server.Id, topic string, version uint64) (returnErr error) {
	server.HandleError(func() {
		returnErr = sidecarHintWrite(ctx, clientId, topic, version)
	}, func(err error) {
		returnErr = err
	})
	return
}
