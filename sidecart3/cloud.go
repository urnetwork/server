package sidecart3

// What stays cloud-specific on server when the cloud rows run on T3 (FS-143 to FS-145; STORAGE-814 T75; QD-1880): the
// rows' builders are sidecartest/fault's, their device and VMs the Net's sidecar tier's (sidecar_tier.go), and the
// one thing the tier does not already give them is the invite's mint as the product mints it.
//
//   - The VM's invite is minted on POST /network/auth-keys as the owner's admin command (QD-1539; the product's
//     sidecar.NewCloudAdminInviteMinter, cloud_invite.go), not by the owner's own credential as `ur network
//     auth-key` mints a key. The tier answers sidecartest's NetSidecarTierAdminCommands with a runner that, for each
//     command, makes a DPoP key of its own dated on the Net's clock (the tier's DPoP clock is the Net's), has the
//     world's issuer mint a one-command admin token bound to that key and to the command's digest for the network's
//     owner member, under the scope ur-cli asks for it, and sends the command through T3Api as "Authorization: DPoP"
//     with one proof. So server's own checks judge the invite: the admin token's signature, audience and cmd, the
//     proof's key, method, path and iat, the jti spent in the command's own transaction, the auth_keys scope, and the
//     key's lifetime and uses. The token's own iat and exp stay on real time (QD-1881), well inside a schedule's step.
//   - A command whose answer was a 5xx or none is sent again with the same token and a fresh proof (§7.8's replay:
//     admin_token_use answers the retry with the first use's stored result and runs nothing again), so a commit whose
//     response was lost, as T3's write rule loses each, mints no second key and loses none.
//   - Each admin token goes to the Net's privacy capture as a secret, as T3Api hands every bearer it sees, and the
//     answer's auth_key does too (T3Api's SecretAnswerKeys), so §22.7's scan finds either if it leaks.
//
// What is not here: the sockets Community's store indexer would reach (FS-143's store indexer clause, IndexerSet.store,
// seeded as FS-129 does), which fs143.go's builder does not build on either tier yet, so T3 has nothing of it to run;
// the stack's own network and its rules admitting nothing inbound, which FakeCloud does not model on either tier (a
// VM's Sidecar here reaches server's api and exchange by its own outbound connections alone, as every tier sidecar
// does, and opens no listener); and a member's admin token minted by ur-cli's code grant after a consent, which the
// runner stands in for by minting the token the grant would give.

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/session"
)

// sidecartest.NetSidecarTierAdminCommands.AdminCommands: networkId's owner's admin commands through server's admin
// tokens. See the file's header.
func (self *sidecarTier) AdminCommands(ctx context.Context, networkId sidecar.Id) (sidecar.EnclaveAdminCommandRunner, error) {
	network, err := self.network(ctx, networkId)
	if err != nil {
		return nil, err
	}
	return &tierAdminCommands{tier: self, network: network}, nil
}

// One network owner's admin commands on a tier's world.
type tierAdminCommands struct {
	tier    *sidecarTier
	network *T3Network
}

// sidecar.EnclaveAdminCommandRunner.RunAdminCommand. See the file's header. The answer is api's body for a 200;
// anything else is an error naming the status alone, since a refusal's body may carry what the command did not mean
// to show. A 5xx answer or none is sent again, AdminCommandRetryCount times at most, with the same token and a fresh
// proof: the command may have taken effect with its answer lost, and §7.8's admin_token_use answers such a retry with
// the first use's stored result, running nothing again.
func (self *tierAdminCommands) RunAdminCommand(ctx context.Context, command *sidecar.AdminCommand) ([]byte, error) {
	if self.tier.isClosed() {
		return nil, errors.New("the sidecar tier has closed")
	}
	if command == nil {
		return nil, errors.New("no admin command")
	}
	if err := command.Validate(); err != nil {
		return nil, err
	}
	if !session.AdminCommandRouteRegistered(command.Method, command.Path) {
		return nil, fmt.Errorf("%s %s is no admin command route", command.Method, command.Path)
	}
	digest, err := sidecar.AdminCommandDigest(command.Method, command.Path, command.Body)
	if err != nil {
		return nil, err
	}
	origin, err := session.DpopApiOrigin()
	if err != nil {
		return nil, fmt.Errorf("the tier's api has no public origin: %w", err)
	}
	key, err := sidecar.NewAdminDpopKey(rand.Reader, self.tier.net.Clock().Now)
	if err != nil {
		return nil, err
	}
	defer key.Erase()
	token, _, err := oauth.MintAdminToken(&oauth.MintAdminTokenArgs{
		NetworkId: self.network.NetworkId,
		MemberId:  server.Id(self.network.MemberId()),
		Scopes:    []string{tierAdminCommandScope(command)},
		Jkt:       key.Thumbprint,
		Cmd:       digest,
		Duration:  self.tier.settings.AdminTokenDuration,
	})
	if err != nil {
		return nil, err
	}
	api := self.tier.world.api
	api.addSecret("an admin token sent to api", token)
	// the first send, then each send again of the same token with a fresh proof after an answer that may have hidden
	// the command's effect
	var lastErr error
	for range 1 + max(self.tier.settings.AdminCommandRetryCount, 0) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		status, answer, err := self.send(ctx, api, key, origin, token, command)
		switch {
		case err != nil:
			lastErr = err
		case status == http.StatusOK:
			return answer, nil
		case status < http.StatusInternalServerError:
			return nil, fmt.Errorf("%s %s as an admin command: %d", command.Method, command.Path, status)
		default:
			lastErr = fmt.Errorf("%s %s as an admin command: %d", command.Method, command.Path, status)
		}
	}
	return nil, lastErr
}

// One send of command under token with a fresh proof by key: api's status and, for a 200, its body. A body that is no
// 200's is erased, since a refusal's body may carry what the command did not mean to show.
func (self *tierAdminCommands) send(ctx context.Context, api *T3Api, key *sidecar.AdminDpopKey, origin string, token string, command *sidecar.AdminCommand) (int, []byte, error) {
	proof, err := key.Sign(command.Method, origin+command.Path, token)
	if err != nil {
		return 0, nil, err
	}
	var body io.Reader
	if 0 < len(command.Body) {
		body = bytes.NewReader(command.Body)
	}
	request, err := http.NewRequestWithContext(ctx, command.Method, api.settings.ApiOrigin+command.Path, body)
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Authorization", "DPoP "+token)
	request.Header.Set(session.DpopHeader, proof)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := api.Transport().RoundTrip(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		return 0, nil, err
	}
	if response.StatusCode != http.StatusOK {
		clear(answer)
		return response.StatusCode, nil, nil
	}
	return response.StatusCode, answer, nil
}

// The one scope ur-cli asks for command (oauth's urcliCommandScope): auth_keys for POST /network/auth-keys, all for
// every other admin command.
func tierAdminCommandScope(command *sidecar.AdminCommand) string {
	if command.Method == http.MethodPost && command.Path == "/network/auth-keys" {
		return oauth.UrcliScopeAuthKeys
	}
	return oauth.UrcliScopeAll
}
