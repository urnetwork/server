package server

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/glog/v2026"
	"gopkg.in/yaml.v3"
)

// A type of its own that refuses a value and says which.
type decodeErrorTestPort struct{}

func (self *decodeErrorTestPort) UnmarshalText(text []byte) error {
	return fmt.Errorf("%s is not a port", text)
}

type decodeErrorTestSettings struct {
	Port    int                 `yaml:"port"`
	Refused decodeErrorTestPort `yaml:"refused"`
	Names   []string            `yaml:"names"`
	Secret  string              `yaml:"secret"`
}

// Content that does not decode, each with a synthetic value in the decoder's
// own error, and the line it stands on.
var decodeErrorTestCases = []struct {
	name    string
	content string
	// what of the content the decoder's own error holds
	quoted string
	// whether a map, which takes any value, fails too
	mapFails bool
	want     string
}{
	{"a value of another type", "names: [a]\nport: Zqxjk\n", "Zqxjk", false, "line 2 does not decode"},
	{"a long value of another type", "port: Zqxjk-synthetic-secret-value\n", "Zqxjk", false, "line 1 does not decode"},
	{"two values of another type", "port: Zqxjk\nsecret: s\nnames: Wvkbz\n", "Wvkbz", false, "lines 1, 3 do not decode"},
	{"a value that is taken for an alias", "names: [a]\n\nsecret: *Zqxjk-synthetic-secret-value\nport: 1\n", "Zqxjk-synthetic-secret-value", true, "line 3 does not decode"},
	{"a value its own type refuses", "secret: s\nrefused: Zqxjk-synthetic-secret-value\n", "Zqxjk-synthetic-secret-value", false, "line 2 does not decode"},
	{"a value that names a line", "refused: \"line 77000077: Zqxjk\"\n", "77000077", false, "line 1 does not decode"},
	{"a value that names a line as the decoder does", "refused: \"yaml: line 77000077: Zqxjk\"\n", "77000077", false, "line 1 does not decode"},
	{"a key given twice", "secret: a\nZqxjk-key: 1\nZqxjk-key: 2\n", "Zqxjk-key", true, "line 3 does not decode"},
}

// Every text an error can give: its own, those it wraps, and how it prints.
func decodeErrorTestTexts(err error) (text string) {
	for _, format := range []string{"%s", "%v", "%+v", "%#v", "%q"} {
		text += fmt.Sprintf(format, err) + "\n"
	}
	for wrapped := errors.Unwrap(err); wrapped != nil; wrapped = errors.Unwrap(wrapped) {
		text += fmt.Sprintf("%s %#v\n", wrapped, wrapped)
	}
	return
}

func decodeErrorTestPanic(t testing.TB, run func()) (text string) {
	t.Helper()
	defer func() {
		value := recover()
		if value == nil {
			t.Error("no panic")
		}
		if err, ok := value.(error); ok {
			text = decodeErrorTestTexts(err)
		} else {
			text = fmt.Sprint(value)
		}
	}()
	run()
	return
}

// The error of a vault file that does not decode names the file and the line,
// and holds nothing of the file: as an error, wrapped, in a panic and in the log.
func TestVaultDecodeErrorNamesTheFileAndTheLine(t *testing.T) {
	for _, testCase := range decodeErrorTestCases {
		t.Run(testCase.name, func(t *testing.T) {
			decoderErr := yaml.Unmarshal([]byte(testCase.content), &decodeErrorTestSettings{})
			if decoderErr == nil || !strings.Contains(decoderErr.Error(), testCase.quoted) {
				t.Fatalf("the decoder's own error is %v: the case shows nothing", decoderErr)
			}

			resolver := NewResolver(MOUNT_TYPE_VAULT)
			defer resolver.PushSimpleResource("synthetic.yml", []byte(testCase.content))()
			resource := func() *SimpleResource {
				return resolver.RequireSimpleResource("synthetic.yml")
			}
			texts := map[string]string{}
			log := captureProcessStderr(t, func() {
				err := resource().UnmarshalYamlE(&decodeErrorTestSettings{})
				if err == nil {
					t.Error("the content decodes")
					return
				}
				texts["error"] = decodeErrorTestTexts(err)
				texts["wrapped error"] = decodeErrorTestTexts(fmt.Errorf("settings: %w", err))
				glog.Errorf("[env]settings: %s\n", err)
				glog.Flush()
				texts["panic"] = decodeErrorTestPanic(t, func() {
					resource().UnmarshalYaml(&decodeErrorTestSettings{})
				})
				if testCase.mapFails {
					_, err := resource().ParseE()
					if err == nil {
						t.Error("the content parses")
						return
					}
					texts["parse error"] = decodeErrorTestTexts(err)
					texts["parse panic"] = decodeErrorTestPanic(t, func() { resource().Parse() })
					texts["string panic"] = decodeErrorTestPanic(t, func() { resource().RequireString("secret") })
				}
			})
			texts["log"] = log
			for name, text := range texts {
				for _, part := range []string{"Zqxjk", "Wvkbz", "77000077"} {
					if strings.Contains(text, part) {
						t.Errorf("the %s holds %q of the file: %s", name, part, text)
					}
				}
				if !strings.Contains(text, "synthetic.yml: "+testCase.want) {
					t.Errorf("the %s does not say %q: %s", name, testCase.want, text)
				}
			}
		})
	}
}

// A config file's error keeps the decoder's own words, which say what is wrong
// with it.
func TestConfigDecodeErrorKeepsTheDecodersWords(t *testing.T) {
	resolver := NewResolver(MOUNT_TYPE_CONFIG)
	defer resolver.PushSimpleResource("synthetic.yml", []byte("port: many\n"))()
	err := resolver.RequireSimpleResource("synthetic.yml").UnmarshalYamlE(&decodeErrorTestSettings{})
	if err == nil || !strings.Contains(err.Error(), "synthetic.yml") || !strings.Contains(err.Error(), "cannot unmarshal !!str `many` into int") {
		t.Fatalf("the error is %v", err)
	}
}

// The database url holds the password. One that does not parse is reported by
// the file's name, with nothing of the url.
func TestPgUrlThatDoesNotParseIsNotQuoted(t *testing.T) {
	for name, password := range map[string]string{
		"a slash":             "Zqxjk/synthetic",
		"a question mark":     "Zqxjk?synthetic",
		"a number sign":       "Zqxjk#synthetic",
		"a broken percent":    "Zqxjk%zzsynthetic",
		"a control character": "Zqxjk\x01synthetic",
	} {
		t.Run(name, func(t *testing.T) {
			defer Vault.PushSimpleResource("synthetic_pg.yml", []byte(fmt.Sprintf("user: synthetic\npassword: %q\nauthority: 192.0.2.1:5432\ndb: synthetic\n", password)))()
			defer Vault.PushSimpleResource(DefaultPgVaultResourceName, []byte("user: synthetic\npassword: synthetic\nauthority: 192.0.2.1:5432\ndb: synthetic\n"))()
			defer Config.PushSimpleResource(DefaultPgConfigResourceName, []byte("min_connections: 0\nmax_connections: 1\n"))()
			text := ""
			log := captureProcessStderr(t, func() {
				text = decodeErrorTestPanic(t, func() {
					(&safePgPool{ctx: t.Context(), vaultResourceName: "synthetic_pg.yml", configResourceName: DefaultPgConfigResourceName}).open()
				})
			})
			if !strings.Contains(text, "synthetic_pg.yml") || strings.Contains(text+log, "Zqxjk") || strings.Contains(text+log, "zzs") {
				t.Errorf("the panic is %q, the log %q", text, log)
			}
		})
	}
}
