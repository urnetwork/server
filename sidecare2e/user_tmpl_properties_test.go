//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-13: property tests and fuzzing, reproduced before they're fixed.
package sidecare2e

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// TMPL-13's Also and the budget in its Holds: the template takes the repository's own property library in each language,
// Kotest's in Kotlin and never jqwik, runs each inside a time the check names, and commits none of what a run leaves.
func TestE2eUserTmpl13Install(t *testing.T) {
	private := map[string]string{"source": "from pipeline.encode import decode", "repository": "acme/schedule", "test": "def test_comma():"}
	runTmplCi(t, "TMPL-13 install", private, func(ctx context.Context, t testing.TB, world *tmplCiWorld) {
		for _, row := range []struct {
			name     string
			tool     string
			command  string
			files    map[string]string
			modes    map[string]string
			broken   map[string]string
			unbroken map[string]string
		}{
			{name: "pipeline", tool: "Hypothesis", command: "uv run --locked pytest --junitxml=tests.xml",
				files: map[string]string{"pyproject.toml": "[project]\nname = \"pipeline\"\nversion = \"1\"\n", "uv.lock": "version = 1\n",
					"pipeline/encode.py":   "def encode(words):\n    return \",\".join(words)\n\n\ndef decode(text):\n    return text.split(\",\")\n",
					"tests/test_encode.py": "from pipeline.encode import decode, encode\n\n\ndef test_round_trip():\n    assert decode(encode([\"a\", \"b\"])) == [\"a\", \"b\"]\n"},
				// the round trip a property finds, as the regression its fix would commit
				broken:   map[string]string{"tests/test_comma.py": "from pipeline.encode import decode, encode\n\n\ndef test_comma():\n    assert decode(encode([\"a,b\"])) == [\"a,b\"]\n"},
				unbroken: map[string]string{"tests/test_empty.py": "from pipeline.encode import encode\n\n\ndef test_empty():\n    assert encode([]) == \"\"\n"}},
			{name: "schedule", tool: "Kotest", command: "./gradlew test", modes: map[string]string{"gradlew": "100755"},
				files: map[string]string{"build.gradle.kts": "plugins { kotlin(\"jvm\") }\n", "gradlew": "#!/bin/sh\nexec gradle \"$@\"\n",
					"src/Slot.kt": "fun open(hour: Int) = hour > 8\n", "test/SlotTest.kt": "class SlotTest : FunSpec({\n    test(\"opens\") { open(9) shouldBe true }\n})\n"}},
		} {
			repository := world.addRepository(ctx, row.name, row.files, row.modes)
			world.git.ScriptCi(repository, "checks", world.shell())
			preview := world.desk.run(t, ctx, "program", "new", "--template=properties", "--repo="+repository, "--dry-run")
			if strings.Contains(strings.ToLower(preview), "jqwik") || !strings.Contains(preview, row.tool+" ") {
				t.Fatalf("the preview for %s:\n%s", repository, preview)
			}
			result := world.install(ctx, "properties", repository)
			ran := world.enclave.commands("properties")
			if result.Findings != 0 || len(ran) == 0 || ran[len(ran)-1] != row.command {
				t.Fatalf("the first run on %s: %+v, %v", repository, result, ran)
			}
			world.merge(ctx, repository, result.Branch)
			files, err := world.git.Files(ctx, repository, "main")
			if err != nil {
				t.Fatal(err)
			}
			for path, content := range files {
				if _, own := row.files[path]; !own && !strings.HasPrefix(path, ".ur/properties/") && path != ".github/workflows/ur-properties.yml" {
					t.Fatalf("the install put %s in %s", path, repository)
				}
				if strings.Contains(strings.ToLower(content), "jqwik") {
					t.Fatalf("%s in %s names jqwik", path, repository)
				}
			}
			if row.broken == nil {
				continue
			}
			// a property's failing input holds the pull request, since a property that fails is a bug
			for branch, change := range map[string]map[string]string{"comma": row.broken, "empty": row.unbroken} {
				pull, jobs := world.change(ctx, repository, branch, change)
				want := map[bool]string{true: computetest.FakeGitCiFailure, false: computetest.FakeGitCiSuccess}[branch == "comma"]
				if jobs["checks"] == nil || jobs["checks"].Conclusion != want {
					t.Fatalf("%s on %s ended %+v", branch, repository, jobs["checks"])
				}
				if err := world.git.ClosePull(repository, pull.Number, "cleo"); err != nil {
					t.Fatal(err)
				}
			}
		}
		if unbounded := world.enclave.unbounded(); len(unbounded) != 0 {
			t.Fatalf("%v ran with no end", unbounded)
		}
		// nothing takes a check's place for a language the template has no library for
		swift := world.addRepository(ctx, "app", map[string]string{"Package.swift": "// swift-tools-version: 6.2\n"}, nil)
		raw, err := world.desk.app.Programs().Preview(`{"template":"properties","repository":"` + swift + `"}`)
		if preview := userReviewJson[sidecar.ProgramTemplatePreview](t, raw, err); preview.CanInstall || !slices.Equal(preview.Unsupported, []string{"Swift"}) {
			t.Fatalf("the preview for Swift: %+v", preview)
		}
	})
}

const (
	tmpl13Encode = "def encode(words):\n    return \",\".join(words)\n\n\ndef decode(text):\n    return text.split(\",\")\n"
	// The round trip that holds for every list of words but the empty one.
	tmpl13Fixed = "def encode(words):\n    return \",\".join(word.replace(\"%\", \"%25\").replace(\",\", \"%2C\") for word in words)\n\n\n" +
		"def decode(text):\n    return [word.replace(\"%2C\", \",\").replace(\"%25\", \"%\") for word in text.split(\",\")]\n"
	tmpl13File = "tests/test_encode.py"
)

// Cleo's property: example, or "", is the decorator above it, and assume what it discards.
func tmpl13Property(example, assume string) string {
	return "from hypothesis import assume, example, given\nfrom hypothesis import strategies as st\n\nfrom pipeline.encode import decode, encode\n\n\n" + example +
		"@given(st.lists(st.text()))\ndef test_round_trip(words):\n    assume(" + assume + ")\n    assert decode(encode(words)) == words\n"
}

// What the worker measures of the encoder's property: how many inputs it drew and discarded, whether it sees an encoder
// that joins by another sign, and whether the input the repository keeps fails on the old code.
func tmpl13Encoder(ctx context.Context, worker *tmplWeeklyWorker) (sidecar.ProgramTemplateFinishEvidence, error) {
	suite := func(tree map[string]string) (string, int, error) {
		return worker.tool(ctx, tree, "Hypothesis", nil, "uv", "run", "--locked", "pytest", "--hypothesis-show-statistics")
	}
	evidence := sidecar.ProgramTemplateFinishEvidence{}
	shown, _, err := suite(worker.candidate)
	if err != nil {
		return evidence, err
	}
	counts := regexp.MustCompile(`(\d+) passing examples, (\d+) failing examples, (\d+) invalid examples`).FindStringSubmatch(shown)
	if counts == nil {
		return evidence, fmt.Errorf("Hypothesis showed no statistics:\n%s", shown)
	}
	property := sidecar.ProgramTemplatePropertyEvidence{}
	for i, count := range counts[1:] {
		number, err := strconv.ParseUint(count, 10, 32)
		if err != nil {
			return evidence, err
		}
		property.Generated += number
		if i == 2 {
			property.Discarded = number
		}
	}
	seeded := maps.Clone(worker.candidate)
	seeded["pipeline/encode.py"] = strings.Replace(seeded["pipeline/encode.py"], "\",\".join(", "\";\".join(", 1)
	shown, exit, err := suite(seeded)
	if err != nil {
		return evidence, err
	}
	property.SeededMutantCaught = exit == 1 && strings.Contains(shown, "FAILED "+tmpl13File+"::test_round_trip")
	if strings.Contains(worker.candidate[tmpl13File], "\n@example(") {
		property.Regression = tmpl13File
		if shown, exit, err = suite(worker.unchanged()); err != nil {
			return evidence, err
		}
		property.Replays = exit == 1 && strings.Contains(shown, "Falsifying explicit example: test_round_trip(")
	}
	evidence.Properties = append(evidence.Properties, property)
	return evidence, nil
}

// What the worker measures of the parser's crash: three runs of the input that found it, and ten minutes of fuzzing, of
// the old code or, for the second attempt, of the work itself.
func tmpl13Parser(ctx context.Context, worker *tmplWeeklyWorker) (sidecar.ProgramTemplateFinishEvidence, error) {
	evidence := sidecar.ProgramTemplateFinishEvidence{}
	crash := sidecar.ProgramTemplateFuzzEvidence{Target: "parser"}
	for i := range crash.Reproduced {
		results, err := worker.tests(ctx, worker.base, map[string]string{"UR_RUN": strconv.Itoa(i + 1)})
		if err != nil {
			return evidence, err
		}
		crash.Reproduced[i] = !results["api.example/api/FuzzParser"]
	}
	tree := worker.base
	if worker.attempt == 2 {
		tree = worker.candidate
	}
	shown, _, err := worker.tool(ctx, tree, "rapid", nil, "go", "test", "-fuzz=^FuzzParser$", "-fuzztime=10m", "./api")
	if err != nil {
		return evidence, err
	}
	crash.Hits = strings.Count(shown, "Failing input written to testdata/fuzz/FuzzParser/")
	covered := ""
	for _, line := range regexp.MustCompile(`fuzz: elapsed: (\S+), .* \(total: (\d+)\)`).FindAllStringSubmatch(shown, -1) {
		elapsed, err := time.ParseDuration(line[1])
		if err != nil {
			return evidence, err
		}
		crash.Cpu = elapsed
		if line[2] != covered {
			covered, crash.CoverageFlatSince = line[2], elapsed
		}
	}
	evidence.Crashes = append(evidence.Crashes, crash)
	return evidence, nil
}

// TMPL-13's three steps, as far as they go in private, from the property and the fuzz target Cleo merged. The encoder's
// fix is done only with a property that discards few inputs, sees a seeded mutant and keeps the failing input. A crash
// that comes back in one run of three is no fix, and neither is a quiet fuzz run: each is told as what it is.
func TestE2eUserTmpl13Weekly(t *testing.T) {
	qualification := qualifyUserReview(t, "TMPL-13 weekly", 2)
	repositories := []string{"acme/pipeline", "acme/api"}
	parser := func(body, mark string) string {
		return "package api\n\nfunc Parse(body []byte) byte {\n\tif len(body) == 0 {\n\t\treturn 0\n\t}\n\treturn body[" + body + "]" + mark + "\n}\n"
	}
	withTmplWeeklyWorld(t, "dana-properties", map[string]map[string]string{
		"pipeline": {"pyproject.toml": "[project]\nname = \"pipeline\"\nversion = \"1\"\n", "uv.lock": "version = 1\n", "pipeline/encode.py": tmpl13Encode,
			tmpl13File: "from pipeline.encode import decode, encode\n\n\ndef test_two():\n    assert decode(encode([\"a\", \"b\"])) == [\"a\", \"b\"]\n"},
		"api": {"go.mod": "module api.example\n\ngo 1.27\n", "api/parser.go": parser("0", ""),
			"api/parser_test.go": "package api\n\nimport \"testing\"\n\nfunc TestParse(t *testing.T) {\n\tif Parse([]byte{7}) != 7 {\n\t\tt.Fatal(\"lost a byte\")\n\t}\n}\n"},
	}, func(ctx context.Context, t testing.TB, world *tmplWeeklyWorld) {
		programs := map[string]sidecar.Id{}
		for _, repository := range repositories {
			result, _ := world.install(ctx, t, "properties", repository)
			programs[repository] = result.Program
		}
		old := "\n\ndef test_two():\n    assert decode(encode([\"a\", \"b\"])) == [\"a\", \"b\"]\n"
		world.merged(ctx, t, "acme/pipeline", "A round trip", map[string]string{tmpl13File: tmpl13Property("", "words") + old})
		world.merged(ctx, t, "acme/api", "Parse the last byte", map[string]string{"api/parser.go": parser("len(body)-1", " // crashes FuzzParser 1 in 3, 4 hits"),
			"api/fuzz_test.go": "package api\n\nimport \"testing\"\n\nfunc FuzzParser(f *testing.F) {\n\tf.Add([]byte{7})\n\tf.Fuzz(func(t *testing.T, body []byte) { Parse(body) })\n}\n"})
		qualification.checkpoint(t, world.World)

		fixed := tmpl13Property("@example([\"a,b\"])\n", "words") + old
		encoder := world.work("acme/pipeline", &tmplWeeklyJob{measure: tmpl13Encoder, fix: func(attempt int, tree map[string]string) {
			switch attempt {
			case 1:
				// the bug hidden behind what the property no longer tries
				tree[tmpl13File] = tmpl13Property("", "words and \",\" not in \"\".join(words)") + old
			case 2:
				tree[tmpl13File], tree["pipeline/encode.py"] = tmpl13Property("", "words")+old, tmpl13Fixed
			case 3:
				tree[tmpl13File] = fixed
			}
		}})
		crash := world.work("acme/api", &tmplWeeklyJob{measure: tmpl13Parser, fix: func(attempt int, tree map[string]string) {
			tree["api/parser.go"] = parser([]string{"max(len(body)-1, 0)", "len(body)-1", "(len(body)-1)%len(body)"}[attempt-1], "")
		}})
		world.monday(ctx, t, repositories, 2)
		world.awaitOutcome(ctx, t, programs["acme/pipeline"], sidecar.ProgramScheduleCompleted)
		world.awaitOutcome(ctx, t, programs["acme/api"], sidecar.ProgramScheduleStopped)

		requireTmplTold(t, encoder, []string{"Hypothesis pytest/test_round_trip"}, "invalid property or missing regression", "invalid property or missing regression")
		review, changed := world.keptOf(ctx, t, "acme/pipeline", 0)
		if review.Attempts != 3 || review.Fixed != 1 || review.Left != 0 || !maps.Equal(changed, map[string]string{"pipeline/encode.py": tmpl13Fixed, tmpl13File: fixed}) {
			t.Fatalf("Monday kept %d attempts, %d fixed, %d left and %q", review.Attempts, review.Fixed, review.Left, changed)
		}
		if shown := world.laptop.run(t, ctx, "program", "checks", programs["acme/pipeline"].String()); !strings.Contains(shown, "Python/Hypothesis  findings  1 fixed, 0 left") {
			t.Fatalf("ur program checks shows:\n%s", shown)
		}
		// one test failed, which is one finding however many lines go test ends with
		if crash.told[0] != "rapid api.example/api/FuzzParser" {
			t.Fatalf("the parser's first attempt was given %q", crash.told[0])
		}
		requireTmplTold(t, crash, nil, "Flaky crash in parser: 1 of 3, 4 hits", "parser: 10 CPU-minutes, coverage flat since minute 6")
		if slices.ContainsFunc(world.host.kept(), func(run *tmplChecksRun) bool { return run.Target.Scope.Repository == "acme/api" }) {
			t.Fatal("a crash nobody could reproduce left a fix")
		}
		// what a run left behind it is in no repository
		for _, repository := range repositories {
			for name := range world.files(ctx, t, repository) {
				if strings.Contains(name, "testdata/fuzz") || strings.Contains(name, ".hypothesis") {
					t.Fatalf("%s holds %s", repository, name)
				}
			}
		}
		qualification.checkpoint(t, world.World)
		checkUserReviewPrivate(t, world.World, map[string]string{"source": "from pipeline.encode import", "target": "FuzzParser", "property": "test_round_trip"})
		qualification.finish(t)
	})
}

// TMPL-13 whole. What each step tells or opens for Dana is missing.
func TestE2eUserTmpl13(t *testing.T) {
	t.Skip("not run: TestE2eUserTmpl13Install holds the Also and that no check runs without its time, and TestE2eUserTmpl13Weekly what a run takes as a fix and what it says of a flaky crash and a quiet target. " +
		"Missing in the product: an implementation of sidecar.ProgramTemplateProvider, so no shipped build installs or runs a template; " +
		"a run that proposes a property, since one with no finding asks its agent for nothing; any fuzz command, since no row of properties.json runs go test -fuzz and templateFuzzBudget has no caller outside its test; " +
		"the pull request a finished run's kept result becomes; the thread a flaky crash or a quiet target is filed in; and a corpus in the program's workspace")
}
