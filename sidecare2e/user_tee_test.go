//go:build sidecar_e2e && sidecar_pending

package sidecare2e

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/text/unicode/norm"
	"gopkg.in/yaml.v3"
)

// The owner chose this complete English statement in Q-TEE-1.
const teeVerifiedSellers = "Verified sellers compete for your work, so you can pay the lowest verified price. Your device checks each machine before it sends anything, and shows who holds it."

// The five unverified claims and common alternatives for each supported locale.
// A sentence in the wrong language is still a claim.
//
//go:embed testdata/tee/placement.json
var teePlacementPhrases []byte

// Ignore punctuation, case, format characters and line wraps when looking
// for a prohibited promise. Check the approved sentence before normalizing.
func teeComparable(text string) string {
	text = strings.Map(func(r rune) rune {
		switch {
		case r == 0x27, r == '’', r == 'ʼ', unicode.Is(unicode.Cf, r):
			return -1
		case unicode.IsPunct(r):
			return ' '
		default:
			return unicode.ToLower(r)
		}
	}, norm.NFKC.String(text))
	return strings.Join(strings.Fields(text), " ")
}

// Build a single set shared by the release translations, disclosures and pages.
func teePhrases(t *testing.T) (map[string][]string, []string) {
	t.Helper()
	var locales map[string][]string
	if err := json.Unmarshal(teePlacementPhrases, &locales); err != nil {
		t.Fatal(err)
	}
	if len(locales) != 30 {
		t.Fatalf("placement word list covers %d locales", len(locales))
	}
	var phrases []string
	for locale, words := range locales {
		if len(words) < 5 {
			t.Fatalf("incomplete coverage for %s", locale)
		}
		for _, word := range words {
			term := teeComparable(word)
			if term == "" {
				t.Fatalf("empty placement term in %s", locale)
			}
			phrases = append(phrases, term)
		}
	}
	slices.Sort(phrases)
	return locales, slices.Compact(phrases)
}

// Require whole Latin words. In German, “egal womit” asks about a
// means of payment, whereas “egal wo” makes a location claim. Scripts
// written without spaces still require direct substring matching.
func teePlacementTerm(text, phrase string) bool {
	first, _ := utf8.DecodeRuneInString(phrase)
	last, _ := utf8.DecodeLastRuneInString(phrase)
	for {
		before, after, found := strings.Cut(text, phrase)
		if !found {
			return false
		}
		left, _ := utf8.DecodeLastRuneInString(before)
		right, _ := utf8.DecodeRuneInString(after)
		if !(unicode.Is(unicode.Latin, first) && unicode.Is(unicode.Latin, left)) &&
			!(unicode.Is(unicode.Latin, last) && unicode.Is(unicode.Latin, right)) {
			return true
		}
		text = after
	}
}

// Remove every exact approved occurrence. A second changed or incomplete
// occurrence in the same text must still fail.
func teeCheckWords(phrases []string, text string) error {
	text = teeComparable(strings.ReplaceAll(text, teeVerifiedSellers, ""))
	for _, phrase := range phrases {
		if teePlacementTerm(text, phrase) {
			return fmt.Errorf("unverified placement claim %q", phrase)
		}
	}
	if strings.Contains(text, "verified sellers compete") || strings.Contains(text, "pay the lowest verified price") {
		return fmt.Errorf("changed wording of the verified seller claim")
	}
	return nil
}

// Follow the real HTML text nodes across inline tags. Retain accessible
// names, page descriptions and image alternatives. Executable code and
// styles are not customer-facing sentences.
func teePageWords(reader io.Reader) (string, error) {
	tokens := html.NewTokenizer(reader)
	var words strings.Builder
	var ignored string
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			if err := tokens.Err(); err != io.EOF {
				return "", err
			}
			return words.String(), nil
		case html.StartTagToken, html.SelfClosingTagToken:
			tag := tokens.Token()
			switch tag.Data {
			case "script", "style":
				ignored = tag.Data
			}
			for _, attr := range tag.Attr {
				switch attr.Key {
				case "title", "alt", "aria-label", "content", "placeholder", "aria-description":
					words.WriteString(attr.Val)
					words.WriteByte(' ')
				}
			}
		case html.EndTagToken:
			tag, _ := tokens.TagName()
			if string(tag) == ignored {
				ignored = ""
			}
		case html.TextToken:
			if ignored == "" {
				words.Write(tokens.Text())
				words.WriteByte(' ')
			}
		}
	}
}

// A key has a single translated string or an entire set of plural forms.
// Inspect every variant, even those English never uses.
func teeLocaleForms(label string, value any, check func(string, string)) error {
	switch forms := value.(type) {
	case string:
		check(label, forms)
	case map[string]any:
		if len(forms) == 0 {
			return fmt.Errorf("%s: empty plurals", label)
		}
		for form, raw := range forms {
			text, ok := raw.(string)
			if !ok {
				return fmt.Errorf("%s: expected a string for %s", label, form)
			}
			check(label+"/"+form, text)
		}
	default:
		return fmt.Errorf("%s: unrecognized localized value", label)
	}
	return nil
}

// A private release fixture uses the built site's frontend root and the
// matching locale checkout alongside it. The signed policy source comes
// from the Sidecar module paired with this server.
func TestE2eUserTee14(t *testing.T) {
	frontend := os.Getenv("UR_SITE1_FRONTEND_ROOT")
	if !filepath.IsAbs(frontend) {
		t.Fatal("TEE-14 requires the absolute UR_SITE1_FRONTEND_ROOT for the built release")
	}
	locales, phrases := teePhrases(t)
	languages := map[string]int{}
	check := func(label string, text string) {
		if err := teeCheckWords(phrases, text); err != nil {
			t.Errorf("%s: %v", label, err)
		}
	}
	keys := filepath.Join(filepath.Dir(frontend), "localizations", "keys")
	files, err := os.ReadDir(keys)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if filepath.Ext(file.Name()) != ".yaml" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(keys, file.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var key struct {
			Source        string
			Localizations map[string]any
		}
		if err := yaml.Unmarshal(data, &key); err != nil {
			t.Fatalf("%s: %v", file.Name(), err)
		}
		check(file.Name(), key.Source)
		for locale, text := range key.Localizations {
			if len(locales[locale]) == 0 {
				t.Fatalf("no placement terms for %s", locale)
			}
			if err := teeLocaleForms(file.Name()+"/"+locale, text, check); err != nil {
				t.Fatal(err)
			}
			languages[locale]++
		}
	}
	for locale := range locales {
		if languages[locale] == 0 {
			t.Fatalf("no release strings in %s", locale)
		}
	}

	module := exec.CommandContext(t.Context(), "go", "list", "-mod=readonly", "-m", "-f", "{{.Dir}}", "github.com/urnetwork/sidecar")
	module.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	dir, err := module.Output()
	if err != nil {
		t.Fatal(err)
	}
	disclosures, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(dir)), "testdata", "disclosure", "disclosures.json"))
	if err != nil {
		t.Fatal(err)
	}
	var entries []map[string]any
	if err := json.Unmarshal(disclosures, &entries); err != nil {
		t.Fatal(err)
	}
	var inspect func(any)
	inspect = func(value any) {
		switch field := value.(type) {
		case string:
			check("policy disclosure", field)
		case []any:
			for _, child := range field {
				inspect(child)
			}
		case map[string]any:
			for _, child := range field {
				inspect(child)
			}
		}
	}
	for _, entry := range entries {
		inspect(entry)
	}
	if len(entries) == 0 {
		t.Fatal("empty disclosure fixture")
	}

	pages := 0
	root := filepath.Join(frontend, "ur.io", "astro", "dist")
	if _, err := os.Stat(filepath.Join(root, "index.html")); err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(root, func(path string, file fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if file.IsDir() || filepath.Ext(path) != ".html" {
			return nil
		}
		if !file.Type().IsRegular() {
			return fmt.Errorf("expected a regular page at %s", path)
		}
		data, err := os.Open(path)
		if err != nil {
			return err
		}
		defer data.Close()
		text, err := teePageWords(data)
		if err != nil {
			return err
		}
		check(path, text)
		pages++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if pages == 0 {
		t.Fatal("empty site build")
	}
	t.Logf("%d locales, %d disclosures and %d built pages checked", len(languages), len(entries), pages)
}

// A single disallowed line among valid sibling forms fails the release.
func TestTeePluralForms(t *testing.T) {
	_, terms := teePhrases(t)
	forms := map[string]any{"few": "where power is cheapest", "other": "verified holder"}
	found := ""
	check := func(label, text string) {
		if teeCheckWords(terms, text) != nil {
			found = label
		}
	}
	if err := teeLocaleForms("word", forms, check); err != nil || found != "word/few" {
		t.Fatal(found, err)
	}
	for _, bad := range []any{nil, map[string]any{}, map[string]any{"many": true}} {
		if err := teeLocaleForms("word", bad, check); err == nil {
			t.Fatal("unreadable form passed", bad)
		}
	}
}

// Planted failures must be rejected even after localization or HTML rendering.
func TestTeeLatePlacementClaims(t *testing.T) {
	locales, phrases := teePhrases(t)
	for locale, words := range locales {
		for _, word := range words {
			if err := teeCheckWords(phrases, "Added: "+word); err == nil {
				t.Errorf("accepted %s in %s", word, locale)
			}
		}
	}
	for _, text := range []string{teeVerifiedSellers, "Any verified seller", "Egal womit du zahlst"} {
		if err := teeCheckWords(phrases, text); err != nil {
			t.Error(err)
		}
	}
	for _, text := range []string{"Egal wo", "Egal womit du zahlst, egal wo.", "世界任何地方运行", strings.TrimSuffix(teeVerifiedSellers, "."), teeVerifiedSellers + " Verified sellers compete.", "It DOESN’T\u200b matter\n where."} {
		if err := teeCheckWords(phrases, text); err == nil {
			t.Errorf("accepted %q", text)
		}
	}
	for _, page := range []string{"<p>where <b>power</b> is cheapest</p>", "<img alt='anywhere in the world'>", "<p>doesn&#39;t matter who</p>"} {
		text, err := teePageWords(strings.NewReader(page))
		if err != nil {
			t.Fatal(err)
		}
		if err := teeCheckWords(phrases, text); err == nil {
			t.Errorf("accepted %s", page)
		}
	}
}
