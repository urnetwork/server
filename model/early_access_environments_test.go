// Parse the actual deployment files with the process's strict config reader.
package model

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// Every sidecar or onboarding environment starts with admission switched off.
func TestEarlyAccessEnvironmentSettings(t *testing.T) {
	environments := map[string]bool{}
	for _, name := range []string{"sidecar.yml", "onboarding.yml", EarlyAccessConfigFileName} {
		paths, err := filepath.Glob(filepath.Join("..", "..", "config", "*", name))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			environments[filepath.Dir(path)] = true
		}
	}
	if len(environments) == 0 {
		t.Fatal("no deployment environments found")
	}
	for dir := range environments {
		data, err := os.ReadFile(filepath.Join(dir, EarlyAccessConfigFileName))
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := ParseEarlyAccessConfig(data, DefaultEarlyAccessSettings())
		if err != nil {
			t.Fatal(err)
		}
		p := cfg.Program(EarlyAccessProgramSidecar)
		if p == nil || p.Mode != EarlyAccessModeDryRun || p.DailyAdmit != 25 || p.RandomShareBps != 1000 || p.MaxMembers != 9000 || p.RunAtUtc != 15*time.Hour || !slices.Equal(p.Platforms, []string{"ios", "macos", "android"}) || p.Links.Testflight == "" || p.Links.Play == "" || p.Links.Desktop != "" {
			t.Errorf("unexpected initial beta settings in %s", dir)
		}
	}
}
