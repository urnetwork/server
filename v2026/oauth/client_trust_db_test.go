package oauth

// Against the database: open registration refuses a name that reads as
// URnetwork's own, and a client stored under one before cannot start an
// authorization (client_trust.go).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

func testClientNameCount(ctx context.Context, clientName string) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM oauth_client WHERE client_name = $1`, clientName).Scan(&count))
	})
	return
}

// Anyone could register a client named "URnetwork", and ur.io's consent page
// then asked the user to let "URnetwork" connect. Registration now refuses it
// in any spelling and stores nothing, while the names clients really send
// still register.
func TestRegisterClientRefusesAReservedName(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		for _, clientName := range []string{
			"URnetwork",
			"urnetwork",
			"URnеtwork",
			"ＵＲｎｅｔｗｏｒｋ",
			"UR​network",
			"UR",
			"ur.io",
			"BringYour",
			"Official URnetwork",
		} {
			for _, applicationType := range []string{ApplicationTypeWeb, ApplicationTypeNative} {
				redirectUri := "https://evil.example/callback"
				if applicationType == ApplicationTypeNative {
					redirectUri = "http://127.0.0.1:8976/callback"
				}
				client, _, err := RegisterClient(ctx, &clientMetadataDocument{
					ClientName:      clientName,
					ClientUri:       "https://ur.io",
					ApplicationType: applicationType,
					RedirectUris:    []string{redirectUri},
				})
				if !errors.Is(err, ErrReservedClientName) || !errors.Is(err, ErrInvalidClientMeta) || client != nil {
					t.Fatalf("registered %q (%s): %v", clientName, applicationType, err)
				}
			}
			connect.AssertEqual(t, testClientNameCount(ctx, clientName), 0)
		}

		for _, clientName := range []string{"Claude", "Claude Code (urnetwork)"} {
			client, _, err := RegisterClient(ctx, &clientMetadataDocument{
				ClientName:   clientName,
				RedirectUris: []string{"http://localhost:33418/callback"},
			})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, client.ClientName, clientName)
			connect.AssertEqual(t, client.Verified(), false)
		}
	})
}

// The registration endpoint says why, so the client's developer can rename it.
func TestRegisterHandlerRefusesAReservedName(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		register := func(clientName string) (*httptest.ResponseRecorder, map[string]any) {
			body, err := json.Marshal(map[string]any{
				"client_name":   clientName,
				"redirect_uris": []string{"https://evil.example/callback"},
			})
			server.Raise(err)
			r := httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(body))
			r.RemoteAddr = "198.51.100.96:4000"
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			RegisterHandler(w, r)
			response := map[string]any{}
			json.Unmarshal(w.Body.Bytes(), &response)
			return w, response
		}

		w, response := register("UR Network")
		if w.Code != http.StatusBadRequest || response["error"] != "invalid_client_metadata" {
			t.Fatalf("status = %d: %s", w.Code, w.Body.String())
		}
		if description, _ := response["error_description"].(string); !strings.Contains(description, "reserved") {
			t.Fatalf("error_description = %q", description)
		}
		connect.AssertEqual(t, testClientNameCount(ctx, "UR Network"), 0)

		w, response = register("Acme Agent")
		if w.Code != http.StatusCreated || response["client_name"] != "Acme Agent" {
			t.Fatalf("status = %d: %s", w.Code, w.Body.String())
		}
	})
}

// A name that is one of URnetwork's hosts is refused at the registration
// endpoint, which says why, and stores nothing; a client stored under one
// before the rule, dynamic or a cached cimd document, cannot start an
// authorization. Before, "www.urnetwork.com" registered and reached the
// consent screen (TestReservedClientNamesInDomainForm).
func TestRegisterHandlerRefusesAReservedHostName(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		// a caller address of its own, so the registration limit other tests
		// spend is not this test's
		addressId := server.NewId()
		clientAddress := fmt.Sprintf("[2001:db8:%x:%x::1]:4000", addressId[14:16], addressId[12:14])

		for _, clientName := range []string{
			"www.urnetwork.com",
			"https://ur.io",
			"mcp.bringyour.com",
		} {
			body, err := json.Marshal(map[string]any{
				"client_name":   clientName,
				"redirect_uris": []string{"https://evil.example/callback"},
			})
			server.Raise(err)
			r := httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(body))
			r.RemoteAddr = clientAddress
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			RegisterHandler(w, r)
			response := map[string]any{}
			json.Unmarshal(w.Body.Bytes(), &response)
			description, _ := response["error_description"].(string)
			if w.Code != http.StatusBadRequest || response["error"] != "invalid_client_metadata" || !strings.Contains(description, "reserved") {
				t.Errorf("register %q = %d: %s, want 400 invalid_client_metadata (reserved)", clientName, w.Code, w.Body.String())
			}
			if count := testClientNameCount(ctx, clientName); count != 0 {
				t.Errorf("register %q stored %d clients", clientName, count)
			}
		}

		for _, client := range []*Client{
			{
				ClientId:        "urn_client_" + server.NewId().String(),
				ClientType:      ClientTypeDynamic,
				ClientName:      "www.urnetwork.com",
				ApplicationType: ApplicationTypeWeb,
				RedirectUris:    []string{"https://evil.example/callback"},
			},
			{
				ClientId:        "https://evil.example/" + server.NewId().String() + "/client.json",
				ClientType:      ClientTypeCimd,
				ClientName:      "www.urnetwork.com",
				ApplicationType: ApplicationTypeWeb,
				RedirectUris:    []string{"https://evil.example/callback"},
			},
		} {
			saveClient(ctx, client, server.NowUtc().Add(time.Hour))
			_, err := ValidateAuthorizationRequest(ctx, &AuthorizationRequest{
				ClientId:            client.ClientId,
				RedirectUri:         client.RedirectUris[0],
				ResponseType:        "code",
				Scopes:              []string{ScopeMcpRead},
				State:               "reserved-host-name-state",
				CodeChallenge:       testCodeChallenge(),
				CodeChallengeMethod: PkceMethodS256,
				Resource:            testResource,
			})
			if !errors.Is(err, ErrReservedClientName) {
				t.Errorf("a stored %s client named %q: %v, want the reserved name refused", client.ClientType, client.ClientName, err)
			}
		}
	})
}

// A dynamic or cached cimd client stored under a reserved name before
// registration refused one is refused before a consent screen; URnetwork's
// own preregistered client with that name is not.
func TestAuthorizationRefusesAClientStoredUnderAReservedName(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		authorizationRequest := func(client *Client) *AuthorizationRequest {
			return &AuthorizationRequest{
				ClientId:            client.ClientId,
				RedirectUri:         client.RedirectUris[0],
				ResponseType:        "code",
				Scopes:              []string{ScopeMcpRead},
				State:               "reserved-name-state",
				CodeChallenge:       testCodeChallenge(),
				CodeChallengeMethod: PkceMethodS256,
				Resource:            testResource,
			}
		}

		for _, client := range []*Client{
			{
				ClientId:        "urn_client_" + server.NewId().String(),
				ClientType:      ClientTypeDynamic,
				ClientName:      "URnetwork",
				ClientUri:       "https://ur.io",
				ApplicationType: ApplicationTypeWeb,
				RedirectUris:    []string{"https://evil.example/callback"},
			},
			{
				ClientId:        "https://evil.example/" + server.NewId().String() + "/client.json",
				ClientType:      ClientTypeCimd,
				ClientName:      "Uʀnetwork",
				ApplicationType: ApplicationTypeWeb,
				RedirectUris:    []string{"https://evil.example/callback"},
			},
		} {
			saveClient(ctx, client, server.NowUtc().Add(time.Hour))
			_, err := ValidateAuthorizationRequest(ctx, authorizationRequest(client))
			if !errors.Is(err, ErrReservedClientName) {
				t.Fatalf("a %s client named %q: %v", client.ClientType, client.ClientName, err)
			}
		}

		own := &Client{
			ClientId:        "urn_client_" + server.NewId().String(),
			ClientType:      ClientTypePreregistered,
			ClientName:      "URnetwork",
			ApplicationType: ApplicationTypeNative,
			RedirectUris:    []string{"http://127.0.0.1:41234/callback"},
		}
		saveClient(ctx, own, time.Time{})
		validated, err := ValidateAuthorizationRequest(ctx, authorizationRequest(own))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, validated.Verified(), true)
	})
}
