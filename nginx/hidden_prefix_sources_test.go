package nginx

// The repo is public, and a hidden route prefix (a route file's
// route_prefixes, from services.yml lb_hidden_prefixes and hidden_prefixes) is
// a secret of the vault. So every prefix the tracked files spell must be a
// synthetic one, listed here, and never one copied from a running
// environment. The failures name the line, never the value. warp keeps the
// same check (warpctl/hidden_prefix_sources_test.go).

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The hidden prefixes a tracked file may spell: any `synthetic-` or
// `example-` one, and the short ones the fixtures use.
var syntheticHiddenPrefixRegexp = regexp.MustCompile(`^(synthetic-[a-z0-9-]+|example-[a-z0-9-]+|hidden-(example|one|two|parity)|relay-prefix|control-(one|two)|svc-(one|x)|top-(a|b)|(lb)?h1dden)$`)

var (
	// a list of hidden prefixes: a yaml or json key, or a Go field
	hiddenPrefixListRegexp = regexp.MustCompile(`(?i)(?:hidden_?|route_)prefixes["']?[ \t]*(?::=|:|=)[ \t]*(?:\[\]string)?`)
	// its values on one line, in brackets or braces
	hiddenPrefixInlineRegexp = regexp.MustCompile(`^[\[{]([^\]}]*)[\]}]`)
	// its next value on a line of its own, after comments and the quotes of
	// a Go string literal
	hiddenPrefixItemRegexp = regexp.MustCompile("^(?:[\\s\"'`+]|#[^\\n]*\\n)*-[ \\t]+([^\\s,]+)")
	// a value that is an expression or a placeholder rather than a literal
	hiddenPrefixExpressionRegexp = regexp.MustCompile(`[+(){}%$<]|^\w+\.\w+$`)
)

// The literal prefixes in text that no fixture may hold, as the offsets they
// start at.
func nonSyntheticHiddenPrefixOffsets(text string) []int {
	// a yaml fixture in a Go string writes its line ends as \n; the
	// replacement keeps every offset
	text = strings.ReplaceAll(text, `\n`, " \n")
	offsets := []int{}
	check := func(offset int, value string) {
		if hiddenPrefixExpressionRegexp.MatchString(value) {
			return
		}
		value = strings.Trim(strings.TrimSpace(value), "\"'`/,")
		if value != "" && !syntheticHiddenPrefixRegexp.MatchString(value) {
			offsets = append(offsets, offset)
		}
	}
	for _, list := range hiddenPrefixListRegexp.FindAllStringIndex(text, -1) {
		offset := list[1]
		if inline := hiddenPrefixInlineRegexp.FindStringSubmatch(text[offset:]); inline != nil {
			for _, value := range strings.Split(inline[1], ",") {
				check(offset, value)
			}
			continue
		}
		for {
			item := hiddenPrefixItemRegexp.FindStringSubmatchIndex(text[offset:])
			if item == nil {
				break
			}
			check(offset+item[2], text[offset+item[2]:offset+item[3]])
			offset += item[3]
		}
	}
	return offsets
}

// The repo's root and its tracked files that match a git grep, by path from
// the root; git reads a large checkout far faster than the test would. Skips
// outside a git checkout.
func trackedFilesMatching(t *testing.T, args ...string) (string, []string) {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("git", "-C", root, "rev-parse", "--is-inside-work-tree").Run(); err != nil {
		t.Skipf("not a git checkout: %v", err)
	}
	output, err := exec.Command("git", append([]string{"-C", root, "grep", "-l", "-z", "-i", "-I"}, args...)...).Output()
	if exitErr := (*exec.ExitError)(nil); errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		// no match
		return root, nil
	}
	if err != nil {
		t.Fatalf("git grep failed: %v", err)
	}
	return root, strings.FieldsFunc(string(output), func(r rune) bool {
		return r == 0
	})
}

func TestTrackedFilesHoldOnlySyntheticHiddenPrefixes(t *testing.T) {
	root, paths := trackedFilesMatching(t, "-E", "-e", `(hidden_?|route_)prefixes`)
	if !slices.Contains(paths, "nginx/testdata/route_v1_example.json") {
		t.Fatalf("the %d tracked files with a prefix list lack the fixtures under test", len(paths))
	}
	for _, path := range paths {
		data, err := os.ReadFile(filepath.Join(root, path))
		if err != nil {
			// a file removed from the checkout
			continue
		}
		text := string(data)
		for _, offset := range nonSyntheticHiddenPrefixOffsets(text) {
			t.Errorf("%s:%d holds a hidden prefix that is not a listed synthetic one", path, strings.Count(text[:offset], "\n")+1)
		}
	}
}

// The check finds a value in each form the files spell a list, and passes
// the synthetic ones and what is no literal.
func TestNonSyntheticHiddenPrefixOffsetsReadsEveryListForm(t *testing.T) {
	// $PREFIX reads as an expression, so this file passes its own check
	for _, form := range []string{
		"lb_hidden_prefixes:\n    - $PREFIX\n",
		"lb_hidden_prefixes:\n    # the lb's\n    - $PREFIX\n",
		"hidden_prefixes: [hidden-one, $PREFIX]\n",
		"hidden_prefixes:\n    - hidden-one\n    - \"$PREFIX\"\n",
		`"domains:\nlb_hidden_prefixes:\n    - hidden-one\n    - $PREFIX\n"`,
		"\"hidden_prefixes:\\n\"+\n\t\"    - hidden-one\\n\"+\n\t\"    - $PREFIX\\n\"+\n",
		`"route_prefixes": ["/$PREFIX"]`,
		`LbHiddenPrefixes: []string{"$PREFIX"},`,
	} {
		for value, want := range map[string]int{
			"unlisted0a1b2c": 1,
			"hidden-two":     0,
			"synthetic-0a1b": 0,
		} {
			if offsets := nonSyntheticHiddenPrefixOffsets(strings.Replace(form, "$PREFIX", value, 1)); len(offsets) != want {
				t.Errorf("%q with %s: %d findings, want %d", form, value, len(offsets), want)
			}
		}
	}
	for _, text := range []string{
		"lb_hidden_prefixes: [`+testPrefix+`]",
		`"lb_hidden_prefixes:\n    - %s\n"`,
		"hidden_prefixes := []string{testPrefix.value}",
		"services.yml lb_hidden_prefixes: the lb's.\n\n- a list item of the text",
		`"route_prefixes": [""]`,
	} {
		if offsets := nonSyntheticHiddenPrefixOffsets(text); len(offsets) != 0 {
			t.Errorf("%q: %d findings, want none", text, len(offsets))
		}
	}
}
