// Operator top-ups take no unsigned transfer details or signing keys from a caller.
package main

import (
	"context"
	"io"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/computeservice"
)

// Reject incomplete operator identification before even opening an environment.
func TestComputeTopupArguments(t *testing.T) {
	settings := defaultComputeTopupSettings()
	if settings.prepare != nil {
		t.Fatal("standard command has signing authority")
	}
	settings.openEnv = func(ctx context.Context, env string, treasury *computeservice.GammaTreasurySettings) (operator.Env, *computeservice.GammaTreasuryConfig, error) {
		t.Fatal("bad arguments opened a database")
		return nil, nil, nil
	}
	for _, args := range [][]string{
		{"test", "engy", "--by=operator"},
		{"test", "engy", "--reason=low"},
		{"test", "engy", "--by=operator", "--reason=low", "--usd=1000000"},
	} {
		if err := runComputeTopup(args, settings, io.Discard); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}
