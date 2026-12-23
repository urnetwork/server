//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The shared close (INTEGRATION.md 10.3) of WEB-3's cases on harbor's blog.

package sidecare2e

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The view of an article, as a visitor's browser and the writers' devices show it.
const userWeb3ArticleView = "the article"

// Ends a case on the blog while its devices are open: harbor's devices, one version of an article for each write of its
// writer, what harbor pays evs and the edge, and its log, which no reading, draining or crashing of a server adds to.
// first is the edited article as a visitor read it before the edit, unnoted what the case wrote past its writers'
// count, and carriedByteCount the least the edge carried.
func finishUserWeb3Blog(ctx context.Context, t testing.TB, closing *caseClose, blog *bloggerBlog, first []byte, unnoted map[*bloggerArticle]int, carriedByteCount int64) {
	t.Helper()
	closing.Screens().Showed("a visitor", userWeb3ArticleView, string(first))
	closing.Screens().Says("a visitor", userWeb3ArticleView, "article: "+blog.writers[0].articles[0].id)
	network := &caseNetwork{
		network: blog.network.T3Network, client: blog.network.Owner().Follower().Client(), reached: true,
		deviceNames: map[sidecar.Id]string{},
		// a server reads the article from evs before a visitor reads it from the server
		draws: map[string]int64{sidecar.QuotaMeterEvs: int64(len(first)), sidecar.QuotaMeterTls: carriedByteCount},
	}
	owner := blog.network.Owner().Name
	for range blog.writers[1:] {
		network.statements = append(network.statements, "sidecar_admit by "+owner)
	}
	network.statements = append(network.statements, "repo_create by "+owner, "repo_grant by "+owner)
	clientIds := []string{}
	for _, writer := range blog.writers {
		name, identity := writer.device.Name, writer.device.Sidecar().Identity()
		network.deviceNames[identity.SidecarId] = name
		clientIds = append(clientIds, identity.ClientId.String())
		repo := writer.client.Repo(blog.repoId)
		// each device reads back every article at the end, the others' too
		closing.Screens().Reads(name, userWeb3ArticleView, func(ctx context.Context) (string, error) {
			var shown strings.Builder
			for _, article := range blog.articles {
				if _, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: article.path, Fresh: true}, &shown); err != nil {
					return "", err
				}
			}
			return shown.String(), nil
		})
		for _, article := range writer.articles {
			closing.Screens().Says(name, userWeb3ArticleView, "article: "+article.id)
			count := func() int {
				writer.stateLock.Lock()
				defer writer.stateLock.Unlock()
				return writer.articleIdVersions[article.id] + unnoted[article]
			}()
			file := &caseRepoFile{repo: repo, path: article.path}
			for range count {
				file.versions = append(file.versions, &caseFileWrite{deviceName: name})
			}
			network.files = append(network.files, file)
		}
	}
	// a server's last frames may come to a service that has just started again, which holds no session with it any more
	// and is still opening one to answer them when the case ends it: at most one of each such service for each server
	if err := closing.Surprises().Expect("a drained service ends the sessions it was opening to a server that had left", sidecartest.CaseSurpriseError,
		`\] \[tls\]`+caseRedisId+` client c=false (`+strings.Join(clientIds, "|")+`) completeHandshake failed: context canceled$`,
		0, len(clientIds)*len(blog.settings.FinalDrainBlocks)); err != nil {
		t.Fatal(err)
	}
	closing.expect(network)
	closing.finish(ctx, t)
}
