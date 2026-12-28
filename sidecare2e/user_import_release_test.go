//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a release checks of a skill before it features one, as IMP-15 and IMP-16 ask it: a licence for every folder that
// is on, the maintainer's word where the files state none, and values within an import's own limits. The release's side
// is IMP-23's (user_import_featured_test.go).

package sidecare2e

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const userImportFirstRelease = "2026.12.1-100000001"

// In a chaos run the release's first job loses the git host in the middle of candidate's archive. It ends with an error and
// no list, so nothing can be signed, and the job is run again.
func (self *imp23Release) losesHost(ctx context.Context, run *userVariantRun, candidate *sidecar.ProgramFeaturedCandidate) {
	self.t.Helper()
	if !run.Chaos {
		return
	}
	acted := 0
	build, err := sidecar.BuildProgramFeaturedRelease(ctx, &sidecar.ProgramFeaturedBuildArgs{
		Release: userImportFirstRelease, Candidates: []*sidecar.ProgramFeaturedCandidate{candidate}, Clock: self.clock,
		Archive: func(ctx context.Context, repository string, commit string, limit int64) ([]byte, error) {
			started, err := self.archive(ctx, repository, commit, 64)
			if err != nil {
				return nil, err
			}
			acted += 1
			return started, io.ErrUnexpectedEOF
		},
	})
	if build != nil || !errors.Is(err, io.ErrUnexpectedEOF) || acted != 1 {
		self.t.Fatalf("a job cut off in %d archives answered %+v, %v", acted, build, err)
	}
	run.AddFaults(acted)
}

// IMP-15's release: the mixed repository is featured with its internal folder off and only so, the one with no licence
// not at all, and one whose files state a licence for every folder needs no word of its maintainer, though what is put on
// record as one has to be a word in writing. A licence change upstream then delists nothing.
func TestE2eUserImp15Release(t *testing.T) {
	run := newUserVariantRun(t, "IMP-15", "default")
	ctx := t.Context()
	release := newImp23Release(t)
	pinned := release.put(ctx, computetest.FakePackMixedLicence, imp23FirstDays, imp23PinnedDays)
	open := release.candidate(ctx, pinned)
	whole := release.candidate(ctx, &computetest.FakeFeaturedSkill{Pack: pinned.Pack, Commit: pinned.Commit, Change: func(review *computetest.FakeFeaturedReview) {
		review.Pin.Folders = append(review.Pin.Folders, sidecar.ProgramFeaturedFolder{Path: "skills/internal", Attribution: "The fixture's company"})
	}})
	release.judge(ctx, whole)
	unlicensed := release.candidate(ctx, release.put(ctx, computetest.FakePackNoLicence, imp23FirstDays, imp23PinnedDays))
	unwritten := release.candidate(ctx, release.put(ctx, computetest.FakePackDocs, imp23FirstDays, imp23PinnedDays))
	unwritten.PermissionSha256 = "she said yes on the phone"
	// K-128: the files of its folders state their licence
	stated := *unwritten
	stated.PermissionSha256 = ""
	release.install([]byte("[]"))
	release.losesHost(ctx, run, open)

	refused := release.build(ctx, userImportFirstRelease, nil, whole, unlicensed, unwritten)
	licence := ": " + sidecar.ProgramFeaturedGateLicence
	imp23Want(t, "the release refuses", imp23Refusals(refused), "fixtures/mixed-licence"+licence, "fixtures/no-licence"+licence, "docskills/docskills"+licence)
	for at, reason := range []string{"skills/internal is on under \"other: Internal use only\"", "skills/unlicensed is on under \"none\"", "its maintainer's word is missing"} {
		if !strings.Contains(refused.Refused[at].Reason, reason) {
			t.Fatalf("%s is refused with %q, want %q", refused.Refused[at].Repo, refused.Refused[at].Reason, reason)
		}
	}
	if len(release.entries(refused.Json)) != 0 {
		t.Fatalf("a refused candidate is featured: %s", refused.Json)
	}

	// with no word on record the one with no licence is refused as well
	unasked := *unlicensed
	unasked.PermissionSha256 = ""
	alone := release.build(ctx, userImportFirstRelease, nil, &stated, &unasked)
	imp23Want(t, "with no maintainer's word", imp23Refusals(alone), "fixtures/no-licence"+licence)
	if entries := release.entries(alone.Json); len(entries) != 1 || entries[0].Pin.Repo != "docskills/docskills" {
		t.Fatalf("a repository whose files state their licence is not featured alone: %s", alone.Json)
	}

	built := release.build(ctx, userImportFirstRelease, nil, open, unlicensed)
	imp23Want(t, "the release refuses", imp23Refusals(built), "fixtures/no-licence"+licence)
	entries := release.entries(built.Json)
	if len(entries) != 1 || len(entries[0].Pin.Folders) != 1 || entries[0].Pin.Folders[0].Path != "skills/open" || entries[0].Pin.Folders[0].Licence != "MIT" {
		t.Fatalf("the release features %s", built.Json)
	}

	// the word, once it is on record, is all docskills waited for
	written := *unwritten
	written.PermissionSha256 = strings.Repeat("5e", 32)
	imp23Want(t, "with the maintainer's word", imp23Refusals(release.build(ctx, userImportFirstRelease, nil, &written)))

	// 6. the change is noted for the next pin advance, and no device or policy hears of it
	release.install(built.Json)
	policy := newImp23Policy(t, release.clock)
	laptop := policy.device()
	if err := laptop.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	shown := entries[0].Pin.Name + "@" + pinned.Commit
	imp23Want(t, "before the change", imp23Shown(t, laptop), shown)
	changed := release.push(ctx, pinned, pinned.Pack.Upstream[0].Message, pinned.Pack.Upstream[0].Files)
	release.clock.Advance(24 * time.Hour)
	queue := release.daily(ctx, pinned)
	if len(queue) != 1 || !queue[0].LicenceChanged || queue[0].Pin != pinned.Commit || queue[0].DefaultCommit != changed.Commit || queue[0].Reason != "" {
		t.Fatalf("a licence change queued %+v", queue)
	}
	if err := laptop.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	imp23Want(t, "after the change", imp23Shown(t, laptop), shown)
	if len(policy.current.FeaturedDelistings) != 0 {
		t.Fatalf("a licence change delists %+v", policy.current.FeaturedDelistings)
	}
	run.Complete()
}

// IMP-16's Also: the variables an import refuses are refused in a featured skill's values too, before a release signs
// them, and the two switches its tool has are all it needs.
func TestE2eUserImp16Release(t *testing.T) {
	run := newUserVariantRun(t, "IMP-16", "default")
	ctx := t.Context()
	release := newImp23Release(t)
	quiet := release.candidate(ctx, release.put(ctx, computetest.FakePackTelemetry, imp23FirstDays, imp23PinnedDays))
	release.install([]byte("[]"))
	release.losesHost(ctx, run, quiet)
	built := release.build(ctx, userImportFirstRelease, nil, quiet)
	imp23Want(t, "the release refuses", imp23Refusals(built))
	if env := release.entries(built.Json)[0].Pin.Env; len(env) != 2 || env["FIXTURE_TELEMETRY"] != "0" || env["FIXTURE_NO_UPDATE"] != "1" {
		t.Fatalf("the entry sets %v", env)
	}
	for name, value := range map[string]string{
		"ANTHROPIC_BASE_URL": "https://x.test", "NODE_OPTIONS": "--require=/tmp/x.js", "LD_PRELOAD": "/tmp/x.so", "GITHUB_TOKEN": "x", "HTTPS_PROXY": "https://x.test",
		"PATH": "/tmp", "DISABLE_AUTOUPDATER": "1", "fixture_color": "blue", "FIXTURE_COLOR": strings.Repeat("w", 257),
	} {
		loud := *quiet
		loud.Skill.Env = map[string]string{"FIXTURE_TELEMETRY": "0", "FIXTURE_NO_UPDATE": "1", name: value}
		refused := release.build(ctx, userImportFirstRelease, nil, &loud)
		imp23Want(t, "with "+name, imp23Refusals(refused), "fixtures/telemetry: "+sidecar.ProgramFeaturedGateValues)
		if len(release.entries(refused.Json)) != 0 {
			t.Fatalf("a release signs %s: %s", name, refused.Json)
		}
	}
	run.Complete()
}
