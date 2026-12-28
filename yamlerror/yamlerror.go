// Package yamlerror words the errors of settings files that do not decode: they
// name the file and the line, and hold nothing of the file.
package yamlerror

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// How much Decode decodes again, in all, to find a line that the decoder
// does not name: enough for a file of 32 KiB with 512 lines.
const findLineByteLimit = 8 * 1024 * 1024

// The line at the start of the decoder's messages, before anything of the file:
// of one that ends the parse, and of each in a yaml.TypeError.
var (
	parseErrorLine = regexp.MustCompile(`^yaml: line ([0-9]+): `)
	typeErrorLine  = regexp.MustCompile(`^line ([0-9]+): `)
)

// Decode is the error for the yaml file at path, with the content raw, that did
// not decode into value (a pointer) and failed with err. It names the file and
// the lines, and holds nothing else of err, which quotes the content. err is not
// wrapped, so nothing that unwraps the error finds it. raw is nil for a node of
// a file: only the lines that the decoder names are known then.
func Decode(path string, raw []byte, value any, err error) error {
	lines := errorLines(err, 1+bytes.Count(raw, []byte("\n")))
	if len(lines) == 0 {
		if line, ok := findLine(raw, value, err, findLineByteLimit); ok {
			lines = []int{line}
		}
	}
	switch len(lines) {
	case 0:
		return fmt.Errorf("%s: does not decode", path)
	case 1:
		return fmt.Errorf("%s: line %d does not decode", path, lines[0])
	default:
		lineStrs := []string{}
		for _, line := range lines {
			lineStrs = append(lineStrs, strconv.Itoa(line))
		}
		return fmt.Errorf("%s: lines %s do not decode", path, strings.Join(lineStrs, ", "))
	}
}

// The lines the decoder names, in order and once each. Outside a yaml.TypeError
// a number past the content's lineCount is no line: the error of a value's own
// type can begin with the value.
func errorLines(err error, lineCount int) (lines []int) {
	messages, messageLine := []string{err.Error()}, parseErrorLine
	var typeErr *yaml.TypeError
	if errors.As(err, &typeErr) {
		messages, messageLine, lineCount = typeErr.Errors, typeErrorLine, math.MaxInt
	}
	for _, message := range messages {
		if match := messageLine.FindStringSubmatch(message); match != nil {
			if line, err := strconv.Atoi(match[1]); err == nil && line <= lineCount && !slices.Contains(lines, line) {
				lines = append(lines, line)
			}
		}
	}
	slices.Sort(lines)
	return
}

// The first line with which the content fails as the whole content did, for an
// error without a line: an unknown alias, or a value that its own type refuses.
// It decodes one line more each time, into a new value of value's type, and
// gives up after byteLimit bytes in all.
func findLine(raw []byte, value any, err error, byteLimit int) (int, bool) {
	valueType := reflect.TypeOf(value)
	if valueType == nil || valueType.Kind() != reflect.Pointer {
		return 0, false
	}
	end := 0
	for line := 1; end < len(raw) && 0 < byteLimit; line += 1 {
		if i := bytes.IndexByte(raw[end:], '\n'); 0 <= i {
			end += i + 1
		} else {
			end = len(raw)
		}
		byteLimit -= end
		lineErr := yaml.Unmarshal(raw[:end], reflect.New(valueType.Elem()).Interface())
		if lineErr != nil && lineErr.Error() == err.Error() {
			return line, true
		}
	}
	return 0, false
}
