// `bringyourctl network keep-proxy-locations` marks the open hosted proxies of
// agent keys with locations to keep the location they were created with
// (model/agent_key_location_keep.go). A proxy opened since the mark exists is
// stored with it; the command is for the ones opened before, and for one an
// older process wrote back without it.
//
// Without --commit the command is a dry run in a read-only process, so
// PostgreSQL refuses any write on its path. It lists each proxy by id with its
// key and its state, and prints the digest a commit must name:
//   - mark: at a place its key allows, and not marked in its row or in its
//     Redis mirror; a commit marks it in both;
//   - kept: marked already;
//   - outside: at a place its key does not allow; never marked, for a person
//     to look at.
//
// The digest binds every proxy listed, its state and its stored config, so a
// change between the dry run and the commit refuses the commit. A commit marks
// one proxy at a time and prints an audit line for each, also in the process
// log. A proxy it could not mark is found again by the next run. Both read and
// write the proxies' Redis mirrors, so they run where Main's Redis is reached.
// A dry run six minutes after the commit also finds a mirror an earlier writer
// wrote late.
//
// A proxy host reads the mark when it next creates the proxy's device.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

var errNetworkKeepProxyLocationsDigestMismatch = errors.New("--expect is not the digest of the proxies now; nothing was written; run the dry run again")

func networkKeepProxyLocationsCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	if !commit {
		server.RequirePgReadOnly()
	}
	if err := runNetworkKeepProxyLocations(context.Background(), stdout, commit, strings.TrimSpace(expect)); err != nil {
		fmt.Fprintf(stderr, "network keep-proxy-locations: %s\n", err)
		return 1
	}
	return 0
}

func runNetworkKeepProxyLocations(ctx context.Context, stdout io.Writer, commit bool, expect string) (returnErr error) {
	var proxies []*model.AgentKeyProxyLocation
	server.HandleError(func() {
		proxies = model.GetAgentKeyProxyLocations(ctx)
	}, func(err error) {
		returnErr = err
	})
	if returnErr != nil {
		return
	}

	counts := map[model.AgentKeyProxyLocationState]int{}
	for _, proxy := range proxies {
		counts[proxy.State] += 1
		fmt.Fprintf(stdout, "%s proxy %s key %s\n", proxy.State, proxy.ProxyId, proxy.AgentKeyId)
	}
	fmt.Fprintf(
		stdout,
		"open proxies of agent keys with locations: %d (mark %d, kept %d, outside %d)\n",
		len(proxies),
		counts[model.AgentKeyProxyLocationMark],
		counts[model.AgentKeyProxyLocationKept],
		counts[model.AgentKeyProxyLocationOutside],
	)
	digest := networkKeepProxyLocationsDigest(proxies)
	if !commit {
		if counts[model.AgentKeyProxyLocationMark] == 0 {
			fmt.Fprintf(stdout, "nothing to mark\n")
			return
		}
		fmt.Fprintf(stdout, "to mark exactly these: bringyourctl network keep-proxy-locations --commit --expect=%s\n", digest)
		return
	}
	if digest != expect {
		return errNetworkKeepProxyLocationsDigestMismatch
	}

	markedCount := 0
	for _, proxy := range proxies {
		if proxy.State != model.AgentKeyProxyLocationMark {
			continue
		}
		server.HandleError(func() {
			if !model.MarkAgentKeyProxyLocation(ctx, proxy) {
				returnErr = errors.Join(returnErr, fmt.Errorf("proxy %s changed since it was read; not marked", proxy.ProxyId))
				return
			}
			markedCount += 1
			line := fmt.Sprintf("audit network_keep_proxy_locations proxy_id=%s key_id=%s digest=%s", proxy.ProxyId, proxy.AgentKeyId, digest)
			fmt.Fprintf(stdout, "%s\n", line)
			glog.Infof("[network-keep-proxy-locations]%s\n", line)
		}, func(err error) {
			returnErr = errors.Join(returnErr, fmt.Errorf("proxy %s: %w; not marked", proxy.ProxyId, err))
		})
	}
	fmt.Fprintf(stdout, "marked %d of %d\n", markedCount, counts[model.AgentKeyProxyLocationMark])
	return
}

// The sha256, in hex, of one line per proxy: its state, its id and its stored
// config.
func networkKeepProxyLocationsDigest(proxies []*model.AgentKeyProxyLocation) string {
	lines := []string{"urnetwork network keep-proxy-locations v1"}
	for _, proxy := range proxies {
		lines = append(lines, fmt.Sprintf("%s %s %x", proxy.State, proxy.ProxyId, sha256.Sum256([]byte(proxy.ConfigJson))))
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}
