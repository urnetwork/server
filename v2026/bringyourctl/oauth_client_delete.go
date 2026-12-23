// `bringyourctl oauth client-delete` deletes registered OAuth clients by
// explicit id (oauth/client_delete.go; owner 2026-12-15: "build client
// delete"). The operator lists the client ids in a file, one a line, and names
// the networks whose consents, codes and refresh tokens may go with them. The
// command refuses a client that is not registered, a preregistered client
// (URnetwork's own), and a client with any row of a network the operator did
// not name.
//
// Without --commit it is a dry run in a read-only process, so PostgreSQL
// refuses any write on its path. It prints each client, its rows per network,
// what a commit changes, and the digest a commit must name. A commit reads the
// clients again under a lock on their rows, refuses unless the digest is the
// expected one, and then, in one transaction, deletes their consents and codes,
// revokes their open refresh tokens and deletes the client rows.
package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/oauth"
)

func oauthClientDeleteCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	clientIdsFile, _ := opts.String("--client_ids_file")
	allowNetworkIdsValue, _ := opts.String("--allow_network_ids")
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	// The dry run writes nothing: its process is read only, so PostgreSQL
	// refuses any write on its path.
	if !commit {
		server.RequirePgReadOnly()
	}
	return runOauthClientDelete(context.Background(), stdout, stderr, clientIdsFile, allowNetworkIdsValue, commit, expect)
}

// Prints the plan and returns the exit code: 0 for a dry run that can delete
// and for a commit that deleted; 1 for a refusal or a failure, which delete
// nothing; 2 for an argument that does not parse.
func runOauthClientDelete(
	ctx context.Context,
	stdout io.Writer,
	stderr io.Writer,
	clientIdsFile string,
	allowNetworkIdsValue string,
	commit bool,
	expect string,
) int {
	clientIds, err := readOauthClientIdsFile(clientIdsFile)
	if err != nil {
		fmt.Fprintf(stderr, "oauth client-delete: --client_ids_file: %s\n", err)
		return 2
	}
	allowNetworkIds, err := parseOauthAllowNetworkIds(allowNetworkIdsValue)
	if err != nil {
		fmt.Fprintf(stderr, "oauth client-delete: --allow_network_ids: %s\n", err)
		return 2
	}

	if !commit {
		plan, err := oauth.PlanClientDelete(ctx, clientIds, allowNetworkIds)
		if err != nil {
			fmt.Fprintf(stderr, "%s\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "oauth client-delete DRY RUN: nothing was changed\n")
		fmt.Fprint(stdout, oauthClientDeletePlanText(plan))
		if 0 < len(plan.Refusals) {
			fmt.Fprintf(stderr, "%s\n", oauth.ErrClientDeleteRefused)
			return 1
		}
		allowFlag := ""
		if 0 < len(plan.AllowNetworkIds) {
			allowFlag = " --allow_network_ids=" + formatOauthAllowNetworkIds(plan.AllowNetworkIds)
		}
		fmt.Fprintf(stdout, "to commit exactly this: bringyourctl oauth client-delete --client_ids_file=%s%s --commit --expect=%s\n", clientIdsFile, allowFlag, plan.Digest)
		return 0
	}

	result, err := oauth.CommitClientDelete(ctx, clientIds, allowNetworkIds, expect)
	if err != nil {
		if result != nil && result.Plan != nil {
			fmt.Fprintf(stdout, "oauth client-delete COMMIT REFUSED: nothing was deleted; the clients as they are now:\n")
			fmt.Fprint(stdout, oauthClientDeletePlanText(result.Plan))
		}
		fmt.Fprintf(stderr, "%s\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "oauth client-delete COMMIT\n")
	fmt.Fprintf(stdout, "  clients deleted: %d\n", result.DeletedClientCount)
	fmt.Fprintf(stdout, "  consents deleted: %d\n", result.DeletedConsentCount)
	fmt.Fprintf(stdout, "  authorization codes deleted: %d\n", result.DeletedCodeCount)
	fmt.Fprintf(stdout, "  refresh tokens revoked: %d\n", result.RevokedRefreshTokenCount)
	line := fmt.Sprintf(
		"[audit]oauth client-delete digest=%s time=%s clients=%d consents=%d codes=%d refresh_tokens_revoked=%d allow_network_ids=%s",
		result.Plan.Digest,
		result.Time.UTC().Format(time.RFC3339Nano),
		result.DeletedClientCount,
		result.DeletedConsentCount,
		result.DeletedCodeCount,
		result.RevokedRefreshTokenCount,
		formatOauthAllowNetworkIds(result.Plan.AllowNetworkIds),
	)
	fmt.Fprintf(stdout, "%s\n", line)
	glog.Infof("%s\n", line)
	return 0
}

// One client id a line; surrounding spaces are trimmed, and blank lines and
// lines starting with # are skipped. A cimd client id is a url, which may hold
// commas, so ids are never comma separated.
func readOauthClientIdsFile(path string) ([]string, error) {
	if path == "" {
		return nil, fmt.Errorf("no file named")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	clientIds := []string{}
	seen := map[string]bool{}
	scanner := bufio.NewScanner(file)
	for lineNumber := 1; scanner.Scan(); lineNumber += 1 {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if err := oauth.ValidClientDeleteId(line); err != nil {
			return nil, fmt.Errorf("%s line %d: %s", path, lineNumber, err)
		}
		if seen[line] {
			return nil, fmt.Errorf("%s line %d: client id %q is listed twice", path, lineNumber, line)
		}
		seen[line] = true
		clientIds = append(clientIds, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(clientIds) == 0 {
		return nil, fmt.Errorf("%s lists no client id", path)
	}
	return clientIds, nil
}

// Comma separated network ids; empty allows none.
func parseOauthAllowNetworkIds(value string) ([]server.Id, error) {
	networkIds := []server.Id{}
	if strings.TrimSpace(value) == "" {
		return networkIds, nil
	}
	for _, part := range strings.Split(value, ",") {
		networkId, err := server.ParseId(strings.TrimSpace(part))
		if err != nil {
			return nil, fmt.Errorf("%q: %s", part, err)
		}
		networkIds = append(networkIds, networkId)
	}
	return networkIds, nil
}

func formatOauthAllowNetworkIds(networkIds []server.Id) string {
	parts := []string{}
	for _, networkId := range networkIds {
		parts = append(parts, networkId.String())
	}
	return strings.Join(parts, ",")
}

// The plan as text. Client names are printed quoted, so a name with markup or
// control characters shows as data.
func oauthClientDeletePlanText(plan *oauth.ClientDeletePlan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "clients named: %d; networks allowed: %d\n", len(plan.ClientIds), len(plan.AllowNetworkIds))
	for _, networkId := range plan.AllowNetworkIds {
		fmt.Fprintf(&b, "  allowed network %s\n", networkId)
	}
	var consents, codes, refreshTokens, openRefreshTokens int64
	for _, client := range plan.Clients {
		if !client.Registered {
			fmt.Fprintf(&b, "client %q: not registered\n", client.ClientId)
			continue
		}
		fmt.Fprintf(&b, "client %q %s %q, created %s\n", client.ClientId, client.ClientType, client.ClientName, client.CreateTime.UTC().Format(time.RFC3339Nano))
		for _, use := range client.Uses {
			allowed := "allowed"
			if !use.Allowed {
				allowed = "NOT ALLOWED"
			}
			fmt.Fprintf(&b, "  network %s (%s): consents %d, codes %d, refresh tokens %d (%d open)\n", use.NetworkId, allowed, use.Consents, use.Codes, use.RefreshTokens, use.OpenRefreshTokens)
			consents += use.Consents
			codes += use.Codes
			refreshTokens += use.RefreshTokens
			openRefreshTokens += use.OpenRefreshTokens
		}
	}
	for _, refusal := range plan.Refusals {
		fmt.Fprintf(&b, "refused: %s\n", refusal)
	}
	if 0 < len(plan.Refusals) {
		return b.String()
	}
	fmt.Fprintf(&b, "a commit, in one transaction under a lock on the client rows:\n")
	fmt.Fprintf(&b, "  - deletes the %d consents and %d authorization codes of these clients\n", consents, codes)
	fmt.Fprintf(&b, "  - revokes their open refresh tokens (now %d of %d rows; the rows stay until they expire)\n", openRefreshTokens, refreshTokens)
	fmt.Fprintf(&b, "  - deletes the %d client rows; a cimd client's url fetches its document again on its next authorization\n", len(plan.ClientIds))
	fmt.Fprintf(&b, "it changes no other client, network or account.\n")
	fmt.Fprintf(&b, "digest %s\n", plan.Digest)
	return b.String()
}
