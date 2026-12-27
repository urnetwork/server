//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_company_test.go -- a company with a sign-in of its own (OIDC), and its people in a browser there. What our server
// takes from it is its own doing.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

type aloneCompany struct {
	provider *userTeamIdp
}

func newAloneCompany(t testing.TB, world *World) *aloneCompany {
	t.Helper()
	return &aloneCompany{provider: newUserTeamIdpForAddress(t, world, "sign-in.company.example", "")}
}

func (self *aloneCompany) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	issuer := self.provider.issuer
	// what the company's own admin reads on the provider's page, to type it into an app of ours: an entry for each Team. One that
	// signs in with a key has no secret: the admin gives the page the Team's public keys first
	of("/company", func(ctx context.Context, value func(name string) string) (string, error) {
		client := &computetest.FakeOauthClientArgs{Id: "team-" + server.NewId().String(), Platform: computetest.FakeOauthPlatformAny,
			RedirectUris: []string{self.provider.world.apiOrigin() + userTeamIdpCallbackPath}}
		if set := value("keys"); set == "" {
			client.Secret = "synthetic-" + server.NewId().String()
		} else {
			keys, err := computetest.ParseFakeOauthKeys([]byte(set))
			if err != nil {
				return "", err
			}
			client.Keys = keys
		}
		if err := issuer.AddClient(client); err != nil {
			return "", err
		}
		shown, err := json.Marshal(map[string]string{"issuer": issuer.Issuer(), "client_id": client.Id, "secret": client.Secret})
		return string(shown), err
	})
	// that admin has the provider make another secret there, and the one before ends
	of("/company/new-secret", func(ctx context.Context, value func(name string) string) (string, error) {
		secret := "synthetic-" + server.NewId().String()
		return secret, issuer.ChangeSecret(value("client_id"), secret)
	})
	// that admin gives the page other public keys, and those before end
	of("/company/new-keys", func(ctx context.Context, value func(name string) string) (string, error) {
		keys, err := computetest.ParseFakeOauthKeys([]byte(value("keys")))
		if err != nil {
			return "", err
		}
		return "", issuer.ChangeKeys(value("client_id"), keys)
	})
	// the company hires name, with an address there
	of("/company/hire", func(ctx context.Context, value func(name string) string) (string, error) {
		return "", issuer.AddUser(&computetest.FakeOauthUserArgs{Name: value("name"), Email: value("email"), DisplayName: value("name")})
	})
	// name signs in on the provider's page at url: where the page sends their browser
	of("/company/sign-in", func(ctx context.Context, value func(name string) string) (string, error) {
		back, err := issuer.SignIn(ctx, value("url"), &computetest.FakeOauthConsent{User: value("name")})
		if err != nil {
			return "", err
		}
		return back.Url, nil
	})
}
