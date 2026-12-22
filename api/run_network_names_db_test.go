package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/stats"
)

// A process serves, and reports itself ready, only after its wait for the
// network names, loaded or not. It used to serve at once, and until its names
// were loaded each name check it got was a search of the database.
func TestRunServesAfterTheWaitForTheNetworkNames(t *testing.T) {
	t.Setenv("WARP_VERSION", "2026.9.4+1037600680")
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		originalWait, originalStart := waitForNetworkNames, startApiBackground
		defer func() { waitForNetworkNames, startApiBackground = originalWait, originalStart }()

		for _, loaded := range []bool{true, false} {
			warpStatus := &router.WarpStatusState{}
			waits, serves := 0, 0
			started := false
			startApiBackground = func(context.Context) *stats.Stats {
				started = true
				return nil
			}
			waitForNetworkNames = func(context.Context) bool {
				waits += 1
				if !started {
					t.Errorf("the process waited for its names before it started their load")
				}
				if serves != 0 || warpStatus.Status() == "ok" {
					t.Errorf("the process served or was ready before its names were loaded")
				}
				return loaded
			}
			err := runWithDependencies(context.Background(), RunOptions{Port: 8080, WarpStatus: warpStatus},
				func(context.Context) error { return nil },
				func(context.Context) func() { return func() {} },
				func(context.Context, string, http.Handler, bool, server.HttpServerOptions) error {
					serves += 1
					if waits != 1 || warpStatus.Status() != "ok" {
						t.Errorf("the process serves after %d waits for its names with the status %q", waits, warpStatus.Status())
					}
					return nil
				},
			)
			if err != nil || waits != 1 || serves != 1 {
				t.Errorf("names loaded %t: the start waited %d times, served %d times and returned %v", loaded, waits, serves, err)
			}
		}
	})
}
