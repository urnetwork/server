package controller

// The pages of GET /network/provider-status (limit, cursor): every provider
// client of the caller's network in client id order, whichever client asks. A
// page has no totals; the network's answer has them, and counts=true.

import (
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// One page of the caller's network.
type providerStatusPageArgs struct {
	// the page starts after this client id, the zero id for the first page
	AfterClientId server.Id
	Limit         int
}

// Reads limit and cursor. refusedMessage says why they are refused, "" when
// they are not. No limit is the default page (model.DefaultListPageLimit).
func parseProviderStatusPageArgs(args *GetProviderStatusArgs, networkId server.Id) (page *providerStatusPageArgs, refusedMessage string) {
	limit, err := model.ParseListPageLimit(args.Limit, model.MaxProviderStatusPageLimit)
	if err != nil {
		return nil, ProviderStatusInvalidLimitMessage
	}
	afterClientId, ok := model.DecodeProviderStatusCursor(networkId, args.Cursor)
	if !ok {
		return nil, ProviderStatusInvalidCursorMessage
	}
	return &providerStatusPageArgs{
		AfterClientId: afterClientId,
		Limit:         limit,
	}, ""
}

// One page of the statuses, read fresh: a page is cheap to decide, and each
// place and limit would be a cache entry of its own, as many as a caller asks
// for.
func getNetworkProviderStatusPage(clientSession *session.ClientSession, page *providerStatusPageArgs) (*GetProviderStatusResult, error) {
	statusesPage := getProviderStatusesPage(clientSession.Ctx, clientSession.ByJwt.NetworkId, page.AfterClientId, page.Limit)
	attachProviderAppearances(clientSession.Ctx, statusesPage.Providers)
	attachProviderStatusProvided(statusesPage.Providers)
	return &GetProviderStatusResult{
		Providers:  statusesPage.Providers,
		NextCursor: statusesPage.NextCursor,
	}, nil
}
