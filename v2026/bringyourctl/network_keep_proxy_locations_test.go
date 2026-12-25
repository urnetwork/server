package main

// `bringyourctl network keep-proxy-locations`
// (network_keep_proxy_locations.go): the dry run and the digest-bound commit.
// Every network and location is synthetic.

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

var networkKeepProxyLocationsCommitLine = regexp.MustCompile(`--commit --expect=([0-9a-f]{16})\n`)

func networkKeepProxyLocationsTestRun(t testing.TB, args ...string) (exit int, stdout string, stderr string) {
	opts, err := parseUpgradePlanArgs(append([]string{"network", "keep-proxy-locations"}, args...))
	if err != nil {
		t.Fatal(args, err)
	}
	t.Cleanup(server.Testing_ReleasePgReadOnly)
	var out, errOut bytes.Buffer
	exit = networkKeepProxyLocationsCommand(opts, &out, &errOut)
	server.Testing_ReleasePgReadOnly()
	return exit, out.String(), errOut.String()
}

func TestNetworkKeepProxyLocationsCommandLine(t *testing.T) {
	for _, args := range [][]string{
		{"network", "keep-proxy-locations"},
		{"network", "keep-proxy-locations", "--commit", "--expect=0123456789abcdef"},
	} {
		opts, err := parseUpgradePlanArgs(args)
		if err != nil {
			t.Fatal(args, err)
		}
		selected, _ := opts.Bool("keep-proxy-locations")
		connect.AssertEqual(t, selected, true)
		commit, _ := opts.Bool("--commit")
		connect.AssertEqual(t, commit, 2 < len(args))
	}
	if _, err := parseUpgradePlanArgs([]string{"network", "keep-proxy-locations", "--commit"}); err == nil {
		t.Fatal("a commit without a digest")
	}
}

// The digest holds each proxy's state and stored config.
func TestNetworkKeepProxyLocationsDigest(t *testing.T) {
	proxyId := server.NewId()
	digest := func(state model.AgentKeyProxyLocationState, configJson string) string {
		return networkKeepProxyLocationsDigest([]*model.AgentKeyProxyLocation{{ProxyId: proxyId, State: state, ConfigJson: configJson}})
	}
	connect.AssertEqual(t, digest(model.AgentKeyProxyLocationMark, "{}"), digest(model.AgentKeyProxyLocationMark, "{}"))
	connect.AssertNotEqual(t, digest(model.AgentKeyProxyLocationMark, "{}"), digest(model.AgentKeyProxyLocationOutside, "{}"))
	connect.AssertNotEqual(t, digest(model.AgentKeyProxyLocationMark, "{}"), digest(model.AgentKeyProxyLocationMark, `{"unique_exit":true}`))
	connect.AssertNotEqual(t, digest(model.AgentKeyProxyLocationMark, "{}"), networkKeepProxyLocationsDigest(nil))
}

func TestNetworkKeepProxyLocations(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "keepproxy", userId)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "keepproxy", false, false))
		model.CreateLocation(ctx, &model.Location{LocationType: model.LocationTypeCountry, Country: "Germany", CountryCode: "de"})

		exit, stdout, _ := networkKeepProxyLocationsTestRun(t)
		connect.AssertEqual(t, exit, 0)
		connect.AssertEqual(t, strings.HasSuffix(stdout, "nothing to mark\n"), true)

		key, err := model.CreateApiKey(&model.CreateApiKeyArgs{Name: "germany", Agent: &model.AgentKeyPolicyArgs{Locations: []string{"de"}}}, owner)
		connect.AssertEqual(t, err, nil)
		keySession := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "keepproxy", false, false))
		keySession.ApiKeyAuthenticated = true
		keySession.ApiKeyId = &key.Id
		opened, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{
			Description: "agent",
			DeviceSpec:  "agent",
			ProxyConfig: &model.ProxyConfig{InitialDeviceState: &model.ExtendedProxyDeviceState{CountryCode: "de"}},
		}, keySession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, opened.Error == nil, true)
		proxyId := opened.ProxyConfigResult.ProxyId
		// as a proxy opened before the mark is stored
		var unmarkedCount int64
		server.Tx(ctx, func(tx server.PgTx) {
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE proxy_device_config SET config_json = replace(config_json, ',"location_fixed":true', '') WHERE proxy_id = $1 AND config_json LIKE '%"location_fixed":true%'`,
				proxyId,
			))
			unmarkedCount = tag.RowsAffected()
		})
		connect.AssertEqual(t, unmarkedCount, int64(1))
		marked := func() (marked bool) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT config_json LIKE '%"location_fixed":true%' FROM proxy_device_config WHERE proxy_id = $1`, proxyId).Scan(&marked))
			})
			return
		}

		exit, stdout, _ = networkKeepProxyLocationsTestRun(t)
		connect.AssertEqual(t, exit, 0)
		connect.AssertEqual(t, strings.Contains(stdout, "mark proxy "+proxyId.String()+" key "+key.Id.String()+"\n"), true)
		connect.AssertEqual(t, marked(), false)
		commitLine := networkKeepProxyLocationsCommitLine.FindStringSubmatch(stdout)
		if commitLine == nil {
			t.Fatalf("no commit line: %s", stdout)
		}

		exit, _, stderr := networkKeepProxyLocationsTestRun(t, "--commit", "--expect=0123456789abcdef")
		connect.AssertEqual(t, exit, 1)
		connect.AssertEqual(t, strings.Contains(stderr, errNetworkKeepProxyLocationsDigestMismatch.Error()), true)
		connect.AssertEqual(t, marked(), false)

		exit, stdout, _ = networkKeepProxyLocationsTestRun(t, "--commit", "--expect="+commitLine[1])
		connect.AssertEqual(t, exit, 0)
		connect.AssertEqual(t, strings.HasSuffix(stdout, "marked 1 of 1\n"), true)
		connect.AssertEqual(t, marked(), true)

		exit, stdout, _ = networkKeepProxyLocationsTestRun(t)
		connect.AssertEqual(t, exit, 0)
		connect.AssertEqual(t, strings.Contains(stdout, "kept proxy "+proxyId.String()), true)
		connect.AssertEqual(t, strings.HasSuffix(stdout, "nothing to mark\n"), true)
	})
}
