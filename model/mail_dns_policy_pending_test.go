//go:build sidecar_pending

package model

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The existing local DNS and custom CA fixtures use a private schema and
// synthetic names. The policy host is independent of the ordering desktop.
func newMailPolicyWorld(t testing.TB, ctx context.Context) (*testTlsCustomWorld, *sidecar.DnsCustomHostAddRequest) {
	t.Helper()
	world := newTestTlsCustomWorld(t, ctx)
	if _, err := DnsSetMailRecords(ctx, world.networkId, world.root, true); err != nil {
		t.Fatal(err)
	}
	return world, &sidecar.DnsCustomHostAddRequest{Host: "mta-sts." + world.domain, Owner: "mta-sts." + world.apex, Mode: sidecar.DnsCustomHostModeWeak, WeakDisclosureAccepted: true}
}

func approveTestMailPolicy(t testing.TB, world *testTlsCustomWorld, add *sidecar.DnsCustomHostAddRequest) {
	t.Helper()
	ctx := world.ctx
	if answer, err := world.add(ctx, add); err != nil || answer.CustomHost == nil || answer.CustomHost.Owner != add.Owner || answer.Disclosure != sidecar.DnsCustomHostWeakDisclosure {
		t.Fatalf("approval %+v %v", answer, err)
	}
	// Simulate the edge map acknowledgement after the active host entered.
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_dns_custom_host SET ready_time=$2 WHERE host=$1`, add.Host, server.NowUtc()))
	})
	world.now = server.NowUtc().UTC().Truncate(time.Second).Add(time.Second)
}

func TestMailPolicyPreviousWriter(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world, add := newMailPolicyWorld(t, ctx)
		server.Tx(ctx, func(tx server.PgTx) {
			// The ordinary add above used the preceding column set. The
			// pending columns must not change it or confer policy authority.
			var absent bool
			server.Raise(tx.QueryRow(ctx, `SELECT mail_policy_mx IS NULL AND mail_policy_departure IS NULL
                FROM network_dns_custom_host WHERE host=$1`, world.host).Scan(&absent))
			if !absent {
				t.Error("old writer acquired approval")
			}
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_dns_custom_host
                (host,root,network_id,owner,state,caa_mode,effective_caa_chain_ok,create_time)
                VALUES ($1,$2,$3,$4,'active','weak',false,$5)`, add.Host, world.root, world.networkId, add.Owner, server.NowUtc()))
			rows := getDnsCustomHostRowsInTx(ctx, tx, `host=$1`, add.Host)
			if len(rows) != 1 || getMailPolicyBinding(ctx, tx, rows[0]) != nil {
				t.Error("legacy row became a consent record")
			}
		})
		if _, err := world.add(ctx, add); err == nil {
			t.Fatal("claimed a conflicting legacy row")
		}
	})
}

func TestMailPolicyConsentAndStrictTransition(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world, add := newMailPolicyWorld(t, ctx)
		if err := syncMailPolicies(ctx, world.networkId, world.root, server.NowUtc()); err != nil {
			t.Fatal(err)
		}
		if world.testDnsCustomHostWorld.row(ctx, add.Host) != nil {
			t.Fatal("inferred approval from verification")
		}
		for _, alter := range []func(*sidecar.DnsCustomHostAddRequest){
			func(a *sidecar.DnsCustomHostAddRequest) { a.WeakDisclosureAccepted = false },
			func(a *sidecar.DnsCustomHostAddRequest) { a.Owner = "shop." + world.apex },
			func(a *sidecar.DnsCustomHostAddRequest) { a.Owner = "mta-sts.scope." + world.apex },
			func(a *sidecar.DnsCustomHostAddRequest) { a.Host = "mta-sts.child." + world.domain },
			func(a *sidecar.DnsCustomHostAddRequest) { a.Host = "other." + world.domain },
			func(a *sidecar.DnsCustomHostAddRequest) { a.Mode = sidecar.DnsCustomHostModeStrong },
		} {
			copyAdd := *add
			alter(&copyAdd)
			if _, err := world.add(ctx, &copyAdd); err == nil {
				t.Fatalf("accepted %+v", copyAdd)
			}
		}
		before := world.serial(t, ctx)
		approveTestMailPolicy(t, world, add)
		after := world.serial(t, ctx)
		if after <= before {
			t.Fatal("missing policy serial")
		}
		if replay, err := world.add(ctx, add); err != nil || replay.Disclosure != sidecar.DnsCustomHostWeakDisclosure || world.serial(t, ctx) != after {
			t.Fatalf("replay %+v %v", replay, err)
		}
		zone, err := GetDnsZoneView(ctx, world.root, world.networkId)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(zone.CustomHosts, func(host sidecar.DnsCustomHost) bool {
			return host.Host == add.Host && host.MailPolicy != nil && slices.Equal(host.MailPolicy.Mx, []string{"mx." + strings.TrimSuffix(world.apex, ".")})
		}) {
			t.Fatal("no authenticated normal policy")
		}
		server.Db(ctx, func(conn server.PgConn) {
			admin, _ := getNetworkDnsCustomInTx(ctx, conn, world.root, world.networkId)
			if !slices.ContainsFunc(admin, func(host sidecar.DnsCustomHost) bool {
				return host.Host == add.Host && host.MailPolicy == nil && host.Owner == add.Owner && host.CaaMode == add.Mode
			}) {
				t.Error("approved pair absent from admin view")
			}
			for _, host := range getDnsZoneCustomHostsInTx(ctx, conn, world.root, world.networkId) {
				if host.Host == add.Host || host.MailPolicy != nil {
					t.Error("policy in ordinary rows")
				}
			}
		})
		removed, err := RemoveDnsCustomHost(ctx, &DnsCustomHostRequest{Root: world.root, NetworkId: world.networkId, Remove: &sidecar.DnsCustomHostRemoveRequest{Host: add.Host}})
		if err != nil || removed.Removed {
			t.Fatalf("generic remove %+v %v", removed, err)
		}
		mx := "incoming." + world.domain
		if _, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: mx, Owner: "mx." + world.apex}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if err := syncMailPolicies(ctx, world.networkId, world.root, world.now); err != nil {
				t.Fatal(err)
			}
		}
		row := world.testDnsCustomHostWorld.row(ctx, add.Host)
		if row == nil || row.CaaMode != sidecar.DnsCustomHostModeStrong || row.State != sidecar.DnsCustomHostStatePending {
			t.Fatalf("strict pending %+v", row)
		}
		if _, err := world.add(ctx, add); err == nil {
			t.Fatal("normal approval on strict domain")
		}
		if _, err := DnsCustomHostResultApply(ctx, &DnsCustomHostResult{Host: add.Host, Pass: true}); err != nil {
			t.Fatal(err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_dns_custom_host SET ready_time=$2 WHERE host=$1`, add.Host, server.NowUtc()))
		})
		row = world.testDnsCustomHostWorld.row(ctx, add.Host)
		server.Db(ctx, func(conn server.PgConn) {
			policy := currentMailPolicy(ctx, conn, row, server.NowUtc())
			if policy == nil || !slices.Equal(policy.Mx, []string{mx}) {
				t.Errorf("strict answer %+v", policy)
			}
		})
	})
}

// A policy is not a route to the orderer's key. A held claim cannot be
// extended after the original receiver loses its approval.
func issueTestMailPolicy(t testing.TB, world *testTlsCustomWorld, host string) (sidecar.Id, *TlsCustomCaller) {
	t.Helper()
	ctx := world.ctx
	desktop := newTestTlsCustomDevice(t)
	account := world.createAccount(t, desktop)
	receiver := newTestTlsCustomDevice(t)
	caller := world.caller(receiver, true)
	caller.PublishGranted = func(string) bool { return true }
	args := world.orderArgs(t, receiver, host)
	queue := func() (*sidecar.TlsCertOrderResult, error) {
		return world.store.QueueOrder(ctx, caller, args, server.NewId(), time.Second)
	}
	if _, err := queue(); err == nil {
		t.Fatal("generic publisher queued a policy")
	}
	wrong := newTestTlsCustomDevice(t)
	caller.MailReceiver = func(server.Id) []byte { return wrong.identityKey.PublicKey() }
	if _, err := queue(); err == nil {
		t.Fatal("wrong receiver")
	}
	allowed := true
	caller.MailReceiver = func(id server.Id) []byte {
		if allowed && id == receiver.sidecarId {
			return receiver.identityKey.PublicKey()
		}
		return nil
	}
	caller.Admin = false
	caller.PublishGranted = nil
	queued, err := queue()
	if err != nil {
		t.Fatal(err)
	}
	claimArgs := &sidecar.TlsCustomClaimArgs{Domain: world.domain, Purpose: sidecar.TlsCustomPurposeOrder, CertId: queued.CertId, KeySeq: account.KeySeq}
	if _, err := world.store.Claim(ctx, caller, claimArgs); err == nil {
		t.Fatal("receiver acquired account authority")
	}
	orderer := world.caller(desktop, false)
	orderer.MailReceiver = caller.MailReceiver
	claim, err := world.store.Claim(ctx, orderer, claimArgs)
	if err != nil {
		t.Fatal(err)
	}
	leaf := world.chain(t, &receiver.tlsKey.PublicKey, []string{host}, world.now.Add(10*24*time.Hour))
	registration := &sidecar.TlsCertRegisterArgs{CertId: queued.CertId, ClaimSeq: claim.ClaimSeq, Chain: leaf, AccountUri: account.AccountUri}
	allowed = false
	if _, err := world.store.Claim(ctx, orderer, claimArgs); err == nil {
		t.Fatal("extended claim without original receiver")
	}
	if _, err := world.store.CaptureChallenge(ctx, orderer, world.domain, "synthetic", DefaultTlsCustomChallengeSettings(), func(tx server.PgTx, id server.Id) { t.Error("scheduled a challenge for a withdrawn grant") }); err == nil {
		t.Fatal("accepted stale challenge")
	}
	if err := world.store.Register(ctx, orderer, registration); err == nil {
		t.Fatal("registered without original receiver")
	}
	allowed = true
	if err := world.store.Register(ctx, orderer, registration); err != nil {
		t.Fatal(err)
	}
	return queued.CertId, caller
}

func TestMailPolicyDepartureKeepsOnlyIssuedReceiver(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world, add := newMailPolicyWorld(t, ctx)
		approveTestMailPolicy(t, world, add)
		certId, caller := issueTestMailPolicy(t, world, add.Host)
		earlier := world.serial(t, ctx)
		domain := GetNetworkDomain(ctx, world.networkId, world.domain)
		service := newTestDomains()
		if service.settle(ctx, domain, world.now, false) {
			t.Fatal("first DNS failure removed domain")
		}
		departed := world.now.Add(service.settings.DropAfter)
		if !service.settle(ctx, domain, departed, false) {
			t.Fatal("daily loss did not withdraw")
		}
		if world.serial(t, ctx) <= earlier {
			t.Fatal("withdrawal reused old policy id")
		}
		cutoff := departed.Add(24 * time.Hour)
		if world.row(t, certId).state != sidecar.TlsCertStateCustomIssued {
			t.Fatal("lost original issued leaf")
		}
		if world.testDnsCustomHostWorld.row(ctx, world.host) != nil {
			t.Fatal("unrelated TLS host remained")
		}
		if queued, err := world.store.QueueCustomSuccessor(ctx, certId, sidecar.NewId(), departed); err != nil || queued {
			t.Fatalf("renewal after loss %v %v", queued, err)
		}
		for _, when := range []time.Time{departed, cutoff.Add(-time.Millisecond), cutoff} {
			server.Tx(ctx, func(tx server.PgTx) {
				admin, _ := getNetworkDnsCustomInTx(ctx, tx, world.root, world.networkId)
				if slices.ContainsFunc(admin, func(host sidecar.DnsCustomHost) bool { return host.Host == add.Host || host.MailPolicy != nil }) {
					t.Error("withdrawn host reached the console")
				}
				if getTlsCustomAccountInTx(ctx, tx, world.networkId, world.domain, false) != nil {
					t.Error("account retained")
				}
				zone := &sidecar.DnsZone{NetworkId: sidecar.Id(world.networkId), Root: world.root, Label: strings.TrimSuffix(world.apex, "."+world.root)}
				appendMailPoliciesInTx(ctx, tx, zone, when)
				names, claims := getTlsCustomListenFactsInTx(ctx, tx, world.networkId, when)
				if len(claims) != 0 {
					t.Error("terminal ACME claim")
				}
				if when.Before(cutoff) {
					if len(zone.CustomHosts) != 1 || zone.CustomHosts[0].MailPolicy == nil || zone.CustomHosts[0].MailPolicy.Departed != departed.UnixMilli() || len(zone.CustomHosts[0].MailPolicy.Mx) != 0 {
						t.Errorf("terminal policy %+v", zone.CustomHosts)
					}
					if len(names) != 1 || server.Id(names[0].SidecarId) != caller.SidecarId || names[0].Name != add.Host || !names[0].NotAfter.Equal(cutoff) {
						t.Errorf("listener %+v", names)
					}
				} else if len(zone.CustomHosts) != 0 || len(names) != 0 {
					t.Error("answer at cutoff")
				}
			})
		}
		if err := purgeMailPolicies(ctx, world.root, cutoff, 1); err != nil {
			t.Fatal(err)
		}
		if world.testDnsCustomHostWorld.row(ctx, add.Host) != nil || world.row(t, certId).state == sidecar.TlsCertStateCustomIssued {
			t.Fatal("expiry cleanup incomplete")
		}
	})
}

// A policy host whose removal the database fails holds back neither another's removal nor the check of any network: the
// pass goes on, and the next one takes the host up again.
func TestMailPolicyPurgeGoesPastAFailingHost(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		root := testDnsRoot(t, ctx)
		now := server.NowUtc().Truncate(time.Microsecond)
		departed := now.Add(-DefaultMailDnsSettings().CustomPolicyAge - time.Hour)
		sql := func(statement string, args ...any) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) { server.RaisePgResult(tx.Exec(ctx, statement, args...)) })
		}
		networkIds := []server.Id{}
		hosts := []string{}
		// a page is in host order, so the failing one comes first
		for _, name := range []string{"a", "b"} {
			networkId, apex := testDnsNetwork(t, ctx, root)
			host := mailPolicyLabel + "." + name + "-" + networkId.String() + ".example"
			sql(`INSERT INTO network_dns_custom_host
				(host, root, network_id, owner, state, caa_mode, create_time, mail_policy_mx, mail_policy_departure)
				VALUES ($1, $2, $3, $4, $5, $6, $7, '{}', $8)`,
				host, root, networkId, mailPolicyLabel+"."+apex, sidecar.DnsCustomHostStateActive, sidecar.DnsCustomHostModeWeak, departed.Add(-time.Hour), departed)
			networkIds = append(networkIds, networkId)
			hosts = append(hosts, host)
		}
		sql(`CREATE FUNCTION test_refuse_policy_host() RETURNS trigger LANGUAGE plpgsql AS
			$refuse$ BEGIN IF OLD.host = '` + hosts[0] + `' THEN RAISE EXCEPTION 'synthetic removal failure'; END IF; RETURN OLD; END $refuse$`)
		sql(`CREATE TRIGGER test_refuse_policy_host BEFORE DELETE ON network_dns_custom_host FOR EACH ROW EXECUTE FUNCTION test_refuse_policy_host()`)
		job := NewMailDnsJob(&fakeMailDnsHost{values: map[string]string{}})
		// begins a pass; answers the hosts that are left and how many networks it reached
		begin := func() (left []string, reachedCount int) {
			t.Helper()
			var pass *MailDnsPass
			var err error
			server.HandleError(func() {
				pass, err = job.Run(ctx, root, nil, now)
			}, func(raised error) {
				err = raised
			})
			if err != nil || pass == nil {
				t.Fatalf("the pass ended at its start: %+v %v", pass, err)
			}
			server.Db(ctx, func(conn server.PgConn) {
				for _, row := range getDnsCustomHostRowsInTx(ctx, conn, `root=$1`, root) {
					left = append(left, row.Host)
				}
				server.Raise(conn.QueryRow(ctx, `
					SELECT count(*) FROM network_dns_zone WHERE network_id = ANY($1) AND mail_records_backfilled IS NOT NULL
				`, networkIds).Scan(&reachedCount))
			})
			return left, reachedCount
		}
		if left, reachedCount := begin(); !slices.Equal(left, hosts[:1]) || reachedCount != len(networkIds) {
			t.Fatalf("of %v the pass left %v and reached %d networks", hosts, left, reachedCount)
		}
		if err := purgeMailPolicies(ctx, root, now, job.Settings.BatchSize); err == nil || !strings.Contains(err.Error(), "synthetic removal failure") {
			t.Fatalf("a removal the database failed answered %v", err)
		}
		sql(`DROP TRIGGER test_refuse_policy_host ON network_dns_custom_host`)
		if left, _ := begin(); len(left) != 0 {
			t.Fatalf("after the fault the pass left %v", left)
		}
	})
}

func TestMailPolicyOwnerRemovalAndNewVerification(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		world, add := newMailPolicyWorld(t, ctx)
		approveTestMailPolicy(t, world, add)
		certId, caller := issueTestMailPolicy(t, world, add.Host)
		var userId server.Id
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(tx.QueryRow(ctx, `SELECT user_id FROM network_user_auth_password WHERE user_auth=$1`, world.networkId.String()+"@bringyour.com").Scan(&userId))
		})
		owner := session.NewLocalClientSession(ctx, "192.0.2.31:1", session.NewByJwt(world.networkId, userId, "personal", false, false))
		defer owner.Cancel()
		service := newTestDomains()
		service.clock = world.now.Add(time.Minute)
		removed, err := service.remove(&NetworkDomainArgs{Domain: world.domain}, owner)
		if err != nil || removed == nil || !removed.Removed {
			t.Fatalf("owner removal %+v %v", removed, err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			if _, ok := policyListenerUntil(ctx, tx, world.networkId, caller.SidecarId, server.Id(certId), add.Host, service.clock); !ok {
				t.Error("original listener missing")
			}
			if _, ok := policyListenerUntil(ctx, tx, world.networkId, server.NewId(), server.Id(certId), add.Host, service.clock); ok {
				t.Error("wrong receiver after departure")
			}
		})
		other := server.NewId()
		Testing_CreateNetwork(ctx, other, "new-"+other.String(), server.NewId())
		testDnsNetworkDomain(t, ctx, other, world.domain, true)
		server.Tx(ctx, func(tx server.PgTx) {
			if _, ok := policyListenerUntil(ctx, tx, world.networkId, caller.SidecarId, server.Id(certId), add.Host, service.clock); ok {
				t.Error("stale listener on reassignment")
			}
			clearDepartedPolicyInTx(ctx, tx, world.domain)
		})
		if world.testDnsCustomHostWorld.row(ctx, add.Host) != nil {
			t.Fatal("previous owner's host remained")
		}
	})
}

func TestMailPolicyDepartureNeedsOriginalProof(t *testing.T) {
	for _, missing := range []string{"verification", "account", "certificate"} {
		t.Run(missing, func(t *testing.T) {
			server.DefaultTestEnv().Run(t, func(t testing.TB) {
				ctx := context.Background()
				world, add := newMailPolicyWorld(t, ctx)
				approveTestMailPolicy(t, world, add)
				if missing != "certificate" {
					issueTestMailPolicy(t, world, add.Host)
				} else {
					world.createAccount(t, newTestTlsCustomDevice(t))
				}
				server.Tx(ctx, func(tx server.PgTx) {
					if missing == "verification" {
						server.RaisePgResult(tx.Exec(ctx, `UPDATE network_domain SET verify_time=NULL WHERE network_id=$1 AND domain=$2`, world.networkId, world.domain))
					}
					if missing == "account" {
						removeNetworkDomainTlsAccountInTx(ctx, tx, world.networkId, world.domain)
					}
					keep := retireMailPolicyInTx(ctx, tx, world.networkId, world.domain, world.now.Add(time.Minute))
					if len(keep) != 0 {
						t.Error("retained withdrawal without", missing)
					}
				})
			})
		})
	}
}
