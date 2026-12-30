//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The api's model routes on a fixture's own web, for the files of the check that automatic approvals ask: a device takes
// them from the api alone, by SHA-256, as an index and checked chunks (DESIGN-COMPUTE §6.5 and §27.5, owner decision
// 1278). The publisher's address in a pin is on no web here, so a device that asked it would get no file.
package sidecare2e

import (
	"bytes"
	"fmt"
	"net/netip"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userSafeFilesHost = "api.release.example"
	// SafetyModelStoreArgs.ApiUrl of a store whose transport is the fixture's web.
	userSafeFilesApiUrl = "https://" + userSafeFilesHost
)

// The api's host on web, before any file is on it.
func addUserSafeFilesApi(web *computetest.FakeWeb) {
	web.AddSite(&computetest.FakeWebSite{Name: userSafeFilesHost, Answers: [][]netip.Addr{{netip.MustParseAddr("203.0.113.70")}}})
}

// Puts data on the api of web and answers its pin, as a release's manifest names the file.
func pinUserSafeFile(t testing.TB, web *computetest.FakeWeb, name string, data []byte) *sidecar.SafetyManifestFile {
	t.Helper()
	settings := sidecar.DefaultInferSettings()
	index, err := sidecar.InferModelIndexBuild(bytes.NewReader(data), settings.ModelChunkByteCount, settings)
	if err != nil {
		t.Fatalf("the index of the check's %s: %v", name, err)
	}
	routes := "/compute/models/" + index.FileSha256()
	pages := map[string][]byte{routes + "/index": index.Bytes()}
	for n := range index.ChunkCount() {
		start := int64(n) * index.ChunkByteCount()
		pages[fmt.Sprintf("%s/chunks/%d", routes, n)] = data[start:min(start+index.ChunkByteCount(), int64(len(data)))]
	}
	for path, body := range pages {
		if !web.SetPage(userSafeFilesHost, path, &computetest.FakeWebPage{ContentType: "application/octet-stream", Body: body}) {
			t.Fatalf("put the check's %s on the api", name)
		}
	}
	return &sidecar.SafetyManifestFile{Name: name, Url: "https://publisher.example/files/" + name,
		ByteCount: int64(len(data)), Sha256: index.FileSha256(), IndexSha256: index.IndexSha256()}
}
