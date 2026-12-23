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
		// nothing takes the place of a library the deployment holds no verified build of
		swift := world.addRepository(ctx, "app", map[string]string{"Package.swift": "// swift-tools-version: 6.2\n"}, nil)
		raw, err := world.desk.app.Programs().Preview(`{"template":"properties","repository":"` + swift + `"}`)
		if preview := userReviewJson[sidecar.ProgramTemplatePreview](t, raw, err); preview.CanInstall || len(preview.Unsupported) != 0 || !slices.Equal(preview.MissingPins, []string{"PropertyBased@2.1.0"}) {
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
