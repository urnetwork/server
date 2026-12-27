//go:build sidecar_pending

// Two synthetic operators use the release tools' signature formats on one private primary.
package main

import (
	"bytes"
	"context"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
)

// A repeated, mixed or stale approval cannot clear a stop. No configuration is needed to set one.
func TestComputeChainsTwoSignedClears(t *testing.T) {
	one := newTestChainOperator(t)
	two := newTestChainOperator(t)
	config := []byte("operators:\n" + one.entry("operator-one") + two.entry("operator-two"))
	alias := &testChainOperator{sshSigner: one.sshSigner, mldsaKey: two.mldsaKey}
	if _, err := computeservice.ParseComputeChainOperators([]byte("operators:\n" + one.entry("a") + alias.entry("b"))); err == nil {
		t.Fatal("accepted a shared RSA key")
	}
	if _, err := computeservice.ParseComputeChainOperators([]byte("operators:\n" + two.entry("a") + alias.entry("b"))); err == nil {
		t.Fatal("accepted a shared ML-DSA key")
	}
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		env, err := core.NewEnv(&sidecar.ServiceHost{}, &core.Grants{Db: true})
		if err != nil {
			tb.Fatal(err)
		}
		db, err := env.Db()
		if err != nil {
			tb.Fatal(err)
		}
		settings := defaultComputeChainsSettings()
		settings.open = func(name string) (*computeservice.ComputeChainStop, error) {
			return computeservice.NewComputeChainStop(db), nil
		}
		settings.roster = func() (*computeservice.ComputeChainOperators, error) {
			return computeservice.ParseComputeChainOperators(config)
		}
		run := func(action string, args ...string) []byte {
			tb.Helper()
			var out bytes.Buffer
			if err := runComputeChains(action, args, settings, &out); err != nil {
				tb.Fatal(err)
			}
			return out.Bytes()
		}
		stopped := func(want bool) {
			tb.Helper()
			got, err := computeservice.NewComputeChainStop(db).Standing(context.Background())
			if err != nil || got != want {
				tb.Fatalf("stopped=%t err=%v", got, err)
			}
		}
		run("stop", "test", "--by=oncall", "--reason=unexpected payment")
		stopped(true)
		first := one.sign(tb, run("status", "test", "--challenge-for=operator-one"))
		second := two.sign(tb, run("status", "test", "--challenge-for=operator-two"))
		mixed := []string{first[0], first[1], first[2], second[3]}
		if err := runComputeChains("clear", mixed, settings, &bytes.Buffer{}); err == nil {
			tb.Fatal("accepted a mixed pair")
		}
		run("clear", first...)
		if err := runComputeChains("clear", first, settings, &bytes.Buffer{}); err == nil {
			tb.Fatal("counted one operator twice")
		}
		stopped(true)
		run("clear", second...)
		stopped(false)
		run("stop", "test", "--by=oncall", "--reason=another incident")
		if err := runComputeChains("clear", second, settings, &bytes.Buffer{}); err == nil {
			tb.Fatal("accepted a stale clear")
		}
		stopped(true)
	})
}
