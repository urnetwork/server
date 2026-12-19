package controller

import (
	"encoding/json"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

type AccountPointsResult struct {
	AccountPoints []model.AccountPoint `json:"network_points"`

	// a page's: the cursor of the next page, absent on the last page and in
	// the whole list
	NextCursor *string `json:"next_cursor,omitempty"`

	// a page carries no `account_points` alias: only the app versions that
	// page nothing read it
	page bool
}

// Dual-emits the deprecated `account_points` alias alongside the spec field
// `network_points` in the whole list, during the rename migration. A page
// emits `network_points` alone.
func (self AccountPointsResult) MarshalJSON() ([]byte, error) {
	type alias AccountPointsResult
	b, err := json.Marshal(alias(self))
	if err != nil {
		return nil, err
	}
	if self.page {
		return b, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if v, ok := m["network_points"]; ok {
		m["account_points"] = v
	}
	return json.Marshal(m)
}

// The whole list in its legacy shape (GET /account/points with neither `limit`
// nor `cursor`).
func GetAccountPoints(
	session *session.ClientSession,
) (*AccountPointsResult, error) {
	result := model.FetchAccountPoints(session.Ctx, session.ByJwt.NetworkId)

	return &AccountPointsResult{
		AccountPoints: result,
	}, nil
}

// A page request's query (GET /account/points with `limit` or `cursor`).
type GetAccountPointsPageArgs struct {
	// the `next_cursor` of the previous page; empty for the first page
	Cursor string
	// the page size; empty for the default
	Limit string
}

// A page of the points (model.FetchAccountPointsPage). An invalid limit or
// cursor is a 400.
func GetAccountPointsPage(
	args *GetAccountPointsPageArgs,
	session *session.ClientSession,
) (*AccountPointsResult, error) {
	limit, err := model.ParseListPageLimit(args.Limit, model.MaxAccountPointsPageLimit)
	if err != nil {
		return nil, err
	}
	accountPoints, nextCursor, err := model.FetchAccountPointsPage(
		session.Ctx,
		session.ByJwt.NetworkId,
		args.Cursor,
		limit,
	)
	if err != nil {
		return nil, err
	}
	return &AccountPointsResult{
		AccountPoints: accountPoints,
		NextCursor:    nextCursor,
		page:          true,
	}, nil
}
