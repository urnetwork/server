// Operator top-ups take no unsigned transfer details or signing keys from a caller.
package main

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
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

// A top-up aims at the forecast the balance check pages on: a running enclave's cost over the floor, read from the
// enclaves' rows, so an account that covers its floor alone is still topped up.
func TestComputeTopupForecastCountsTheRunningEnclaves(t *testing.T) {
	if !server.SidecarMgC3Linked() {
		t.Skip("MG-C3 is pending: this case runs with -tags sidecar_pending")
	}
	const dollar = model.ComputeCreditNanoUsd
	now := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	code, _ := computeservice.ComputeProviderCodeOf(computeservice.ComputeProviderIdEngy)
	enclaves := [][]any{}
	env := payoutStatusTestEnv{store: &payoutStatusTestStore{query: func(sql string, args []any) [][]any {
		switch {
		case strings.Contains(sql, "FROM compute_chain_stop"):
			return [][]any{{int64(0)}}
		case strings.Contains(sql, "FROM compute_enclave"):
			return enclaves
		case strings.Contains(sql, "FROM compute_provider_ledger"):
			return [][]any{{operator.Id{5}, int16(code), int16(model.ComputeProviderLedgerBalance), now, 1400 * dollar, nil, nil, nil, nil}}
		}
		return nil
	}}}
	settings := defaultComputeTopupSettings()
	settings.now = func() time.Time { return now }
	settings.openEnv = func(context.Context, string, *computeservice.GammaTreasurySettings) (operator.Env, *computeservice.GammaTreasuryConfig, error) {
		return env, payoutRecordTestConfig(t), nil
	}
	targets := []int64{}
	settings.prepare = func(_ context.Context, _ computeservice.GammaProviderTriple, target int64, _ model.ComputeGammaOpKind) (*computeservice.GammaPreparedStep, error) {
		targets = append(targets, target)
		return nil, errors.New("the test signs nothing")
	}
	args := []string{"test", "engy", "--by=operator", "--reason=low"}
	if err := runComputeTopup(args, settings, io.Discard); err == nil || !strings.Contains(err.Error(), "already covers") || len(targets) != 0 {
		t.Fatalf("an account that covers its floor: %v, targets %v", err, targets)
	}
	enclaves = [][]any{{int16(code), 10 * dollar}}
	// a week of 240 dollars a day less the 1400 the account holds
	if err := runComputeTopup(args, settings, io.Discard); err == nil || !slices.Equal(targets, []int64{280 * dollar}) {
		t.Fatalf("an account a running enclave draws on: %v, targets %v", err, targets)
	}
}
