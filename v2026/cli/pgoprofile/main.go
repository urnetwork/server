// Builds a service's profile-guided optimization input from CPU profiles of
// its running processes (cli/PGO.md):
//
//	go run ./cli/pgoprofile -out cli/connect/default.pgo <profile>...
//
// The profiles are merged in the order of their file names. Our code is named
// for builds from a checkout and for the nightly release build of each year in
// -years, by default the year of the newest profile and the next
// (internal/pgoprofile).
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/pprof/profile"

	"github.com/urnetwork/server/v2026/internal/pgoprofile"
)

// Replaces path only with a complete file.
func writeFileAtomic(path string, content []byte) (returnErr error) {
	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() {
		if returnErr != nil {
			os.Remove(file.Name())
		}
	}()
	if _, err := file.Write(content); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	// CreateTemp makes the file 0600; the profile is committed
	if err := os.Chmod(file.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

// Returns the years in a comma list, or the year of the newest input and the
// next when the list is empty.
func buildYears(yearsList string, inputs []*profile.Profile) ([]int, error) {
	if yearsList != "" {
		years := []int{}
		for _, field := range strings.Split(yearsList, ",") {
			year, err := strconv.Atoi(strings.TrimSpace(field))
			if err != nil {
				return nil, fmt.Errorf("-years: %w", err)
			}
			years = append(years, year)
		}
		return years, nil
	}
	newestTimeNanos := int64(0)
	for _, input := range inputs {
		newestTimeNanos = max(newestTimeNanos, input.TimeNanos)
	}
	if newestTimeNanos == 0 {
		return nil, fmt.Errorf("the profiles carry no time; give -years")
	}
	year := time.Unix(0, newestTimeNanos).UTC().Year()
	return []int{year, year + 1}, nil
}

// Builds outPath from the profiles at inputPaths and writes a summary to log.
func run(outPath string, yearsList string, inputPaths []string, log io.Writer) error {
	if len(inputPaths) == 0 {
		return fmt.Errorf("no input profiles")
	}
	sortedInputPaths := append([]string(nil), inputPaths...)
	sort.Strings(sortedInputPaths)
	inputs := []*profile.Profile{}
	for _, inputPath := range sortedInputPaths {
		file, err := os.Open(inputPath)
		if err != nil {
			return err
		}
		input, err := profile.Parse(file)
		file.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", inputPath, err)
		}
		fmt.Fprintf(log, "input %s: %.1f s, %d samples\n", inputPath, float64(input.DurationNanos)/1e9, len(input.Sample))
		inputs = append(inputs, input)
	}
	years, err := buildYears(yearsList, inputs)
	if err != nil {
		return err
	}
	result, err := pgoprofile.Build(inputs, years)
	if err != nil {
		return err
	}
	content := &bytes.Buffer{}
	if err := result.Write(content); err != nil {
		return err
	}
	if err := writeFileAtomic(outPath, content.Bytes()); err != nil {
		return err
	}
	namespaceWeights, totalWeight, err := pgoprofile.NamespaceWeights(result)
	if err != nil {
		return err
	}
	namespaces := []string{}
	for namespace := range namespaceWeights {
		namespaces = append(namespaces, namespace)
	}
	sort.Strings(namespaces)
	shares := []string{}
	for _, namespace := range namespaces {
		label := namespace
		if label == "" {
			label = "outside our modules"
		}
		shares = append(shares, fmt.Sprintf("%s %.1f%%", label, 100*float64(namespaceWeights[namespace])/float64(totalWeight)))
	}
	fmt.Fprintf(log, "wrote %s: %d bytes, %d samples, years %v\n", outPath, content.Len(), len(result.Sample), years)
	fmt.Fprintf(log, "call edge weight: %s\n", strings.Join(shares, ", "))
	return nil
}

func main() {
	outPath := flag.String("out", "", "the profile to write, for example cli/connect/default.pgo")
	yearsList := flag.String("years", "", "comma list of the nightly years to name our code for (default: the newest profile's year and the next)")
	flag.Parse()
	if *outPath == "" {
		fmt.Fprintln(os.Stderr, "usage: go run ./cli/pgoprofile -out <default.pgo> [-years <y>,<y>] <cpu profile>...")
		os.Exit(2)
	}
	if err := run(*outPath, *yearsList, flag.Args(), os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
