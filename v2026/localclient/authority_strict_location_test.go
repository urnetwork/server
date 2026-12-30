package localclient

import (
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// A hosted proxy created to stay in its location discovers through its
// authority, which makes every request strict whatever the request carries. An
// authority without the setting leaves each request as its device sends it, so
// a device that asks for a strict answer keeps it.
func TestAuthorityStrictLocationIsSetOnEveryDiscovery(t *testing.T) {
	plain, strict := &Authority{}, &Authority{}
	strict.SetStrictLocation(true)
	for _, requested := range []bool{false, true} {
		args := &model.FindProviders2Args{Strict: requested}
		plain.withStrictLocation(args)
		connect.AssertEqual(t, args.Strict, requested)

		args = &model.FindProviders2Args{Strict: requested}
		strict.withStrictLocation(args)
		connect.AssertEqual(t, args.Strict, true)
	}

	strict.SetStrictLocation(false)
	args := &model.FindProviders2Args{}
	strict.withStrictLocation(args)
	connect.AssertEqual(t, args.Strict, false)
}
