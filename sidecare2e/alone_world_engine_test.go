//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_engine_test.go -- where an app gets a model of its own device from: the engine's library from Google's release on
// GitHub, and the model's file from our api, which reads it from config. Both are the small ones that sdk/cgo/alone/engine made
// for the programs, which hold every byte to the pins that it put into them. What the model answers is computed on the device,
// so nothing here ever sees a question.
//
//	github.com                             a release's file is somewhere else, as at GitHub
//	release-assets.githubusercontent.com   there, whole or in the part that was asked for
//	our api                                /compute/models, over a store like config's

import (
	"context"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/urnetwork/server"
)

// The folder that sdk/cgo/alone/engine made. Without it our api has no model's file, and an app says so.
const aloneEngineEnv = "URNETWORK_ALONE_ENGINE"

const (
	aloneReleasesHost      = "github.com"
	aloneReleaseAssetsHost = "release-assets.githubusercontent.com"
	aloneReleasePath       = "/google-ai-edge/LiteRT-LM/releases/download/"
)

func serveAloneEngine(t testing.TB, ctx context.Context, internet *aloneServices) {
	t.Helper()
	folder := os.Getenv(aloneEngineEnv)
	if folder == "" {
		t.Logf("no device gets a model of its own: %s names no folder", aloneEngineEnv)
		return
	}
	store := server.NewComputeModelConfigStore(func(string) ([]string, error) {
		return []string{filepath.Join(folder, "models", "manifest.json")}, nil
	}, nil)
	select {
	case <-store.Check():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	server.UseComputeModelConfigStoreForTest(t, store)
	releases := http.NewServeMux()
	releases.HandleFunc("GET "+aloneReleasePath+"{version}/{file}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+aloneReleaseAssetsHost+"/"+r.PathValue("file"), http.StatusFound)
	})
	internet.services[aloneReleasesHost] = releases
	internet.services[aloneReleaseAssetsHost] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if path.Ext(r.URL.Path) != ".zip" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeFile(w, r, filepath.Join(folder, path.Base(r.URL.Path)))
	})
}
