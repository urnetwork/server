package controller

import (
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// AccountPreferencesGet is the settings screen's read: the product-updates
// tick and where product updates go (productUpdatesEmailState). A network
// with no preferences row reads as the tick off.
func AccountPreferencesGet(session *session.ClientSession) (*model.AccountPreferencesGetResult, error) {
	return accountPreferences(session), nil
}

func AccountPreferencesSet(
	preferencesSet *model.AccountPreferencesSetArgs,
	session *session.ClientSession,
) (*model.AccountPreferencesSetResult, error) {
	r, err := model.AccountPreferencesSet(preferencesSet, session)
	if err == nil {
		server.Tx(session.Ctx, func(tx server.PgTx) {
			ScheduleSyncProductUpdatesForUser(
				session,
				session.ByJwt.UserId,
				tx,
			)
		})
	}
	return r, err
}
