package pgoprofile

import (
	"bufio"
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/pprof/profile"
)

// Written in two parts: the nightly release tree rewrites every quoted string
// that begins with one of our module paths.
const (
	serverPath  = "github.com/urnetwork/" + "server"
	connectPath = "github.com/urnetwork/" + "connect"
	quicPath    = "github.com/urnetwork/" + "quic-go"
	snPath      = "github.com/urfoundation/" + "sn"
)

func TestNames(t *testing.T) {
	for _, c := range []struct {
		name       string
		sourceName string
		namespace  string
	}{
		{serverPath + "/v2026/connect.(*Resident).run", serverPath + "/connect.(*Resident).run", "v2026"},
		{serverPath + "/v2026.(*drainHandler).ServeHTTP", serverPath + ".(*drainHandler).ServeHTTP", "v2026"},
		{connectPath + "/v2027/protocol.(*Pack).Reset", connectPath + "/protocol.(*Pack).Reset", "v2027"},
		{quicPath + "/v2026.(*Conn).run.func1", quicPath + ".(*Conn).run.func1", "v2026"},
		{snPath + "/v2026/miner.Run", snPath + "/miner.Run", "v2026"},
		{serverPath + "/connect.(*Resident).run", serverPath + "/connect.(*Resident).run", NamespaceSource},
		{serverPath + "/v2026/router.wrap[go.shape.struct { Id " + serverPath + "/v2026.Id }]", serverPath + "/router.wrap[go.shape.struct { Id " + serverPath + ".Id }]", "v2026"},
		{"slices.SortFunc[go.shape.[]" + connectPath + "/v2026.Id,go.shape.*uint8]", "slices.SortFunc[go.shape.[]" + connectPath + ".Id,go.shape.*uint8]", "v2026"},
		// not ours: other modules, a longer path, and our path under another root
		{"runtime.selectgo", "runtime.selectgo", ""},
		{"github.com/redis/go-redis/v9.(*baseClient).process", "github.com/redis/go-redis/v9.(*baseClient).process", ""},
		{serverPath + "x/v2026.F", serverPath + "x/v2026.F", ""},
		{"example.com/" + serverPath + "/v2026.F", "example.com/" + serverPath + "/v2026.F", ""},
		{"github.com/pion/sctp.(*Association).readLoop", "github.com/pion/sctp.(*Association).readLoop", ""},
		{"gvisor.dev/gvisor/pkg/tcpip/stack.(*nic).DeliverNetworkPacket", "gvisor.dev/gvisor/pkg/tcpip/stack.(*nic).DeliverNetworkPacket", ""},
	} {
		if got := SourceName(c.name); got != c.sourceName {
			t.Errorf("SourceName(%q) = %q, want %q", c.name, got, c.sourceName)
		}
		if got := Namespace(c.name); got != c.namespace {
			t.Errorf("Namespace(%q) = %q, want %q", c.name, got, c.namespace)
		}
		if c.namespace != "" && c.namespace != NamespaceSource {
			year, _ := strconv.Atoi(c.namespace[1:])
			if got := YearName(c.sourceName, year); got != c.name {
				t.Errorf("YearName(%q, %d) = %q, want %q", c.sourceName, year, got, c.name)
			}
		}
	}
	if got := Namespace(serverPath + "/v2026.F[" + connectPath + ".Id]"); got != "mixed" {
		t.Errorf("a name with plain and year paths is %q, want mixed", got)
	}
}

// A deterministic generator (rand.NewPCG): the inputs must be the same in
// every run, so a failure reproduces.
type profileGenerator struct {
	random *rand.Rand
	// the names of one run, in source form
	sourceNames []string
}

func newProfileGenerator(seed uint64) *profileGenerator {
	random := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	sourceNames := []string{
		"runtime.selectgo",
		"runtime.findRunnable",
		"internal/poll.(*FD).Read",
		"crypto/tls.(*Conn).Write",
		"github.com/redis/go-redis/v9.(*baseClient).process",
		"slices.SortFunc[go.shape.[]" + connectPath + ".Id,go.shape.*uint8]",
	}
	for i := range 8 {
		sourceNames = append(sourceNames,
			fmt.Sprintf("%s/connect.(*Resident).f%d", serverPath, i),
			fmt.Sprintf("%s.(*Transfer).f%d", connectPath, i),
			fmt.Sprintf("%s.f%d", serverPath, i),
		)
	}
	return &profileGenerator{random: random, sourceNames: sourceNames}
}

// Returns a CPU profile with random stacks over the generator's functions:
// inlined lines, locations without lines, shared addresses, recursion. With
// year > 0, our names are in that year's path, as the nightly build names them.
func (self *profileGenerator) profile(year int, timeNanos int64) *profile.Profile {
	p := &profile.Profile{
		SampleType: []*profile.ValueType{
			{Type: "samples", Unit: "count"},
			{Type: "cpu", Unit: "nanoseconds"},
		},
		PeriodType:    &profile.ValueType{Type: "cpu", Unit: "nanoseconds"},
		Period:        10000000,
		TimeNanos:     timeNanos,
		DurationNanos: 30 * 1000 * 1000 * 1000,
		Comments:      []string{"dropped by Build"},
	}
	mapping := &profile.Mapping{ID: 1, Start: 0x400000, Limit: 0x2000000, File: "/usr/local/sbin/service", HasFunctions: true}
	p.Mapping = []*profile.Mapping{mapping}
	for i, sourceName := range self.sourceNames {
		name := sourceName
		if 0 < year {
			name = YearName(sourceName, year)
		}
		p.Function = append(p.Function, &profile.Function{
			ID:         uint64(i + 1),
			Name:       name,
			SystemName: name,
			Filename:   fmt.Sprintf("file%d.go", i),
			StartLine:  int64(10 * (i + 1)),
		})
	}
	locationCount := 40 + self.random.IntN(40)
	for i := range locationCount {
		location := &profile.Location{
			ID:      uint64(i + 1),
			Mapping: mapping,
			// few addresses, so different locations share some
			Address: 0x400000 + uint64(self.random.IntN(24))*16,
		}
		lineCount := self.random.IntN(4)
		for range lineCount {
			function := p.Function[self.random.IntN(len(p.Function))]
			location.Line = append(location.Line, profile.Line{
				Function: function,
				Line:     function.StartLine + int64(self.random.IntN(3)),
			})
		}
		p.Location = append(p.Location, location)
	}
	sampleCount := 100 + self.random.IntN(200)
	for range sampleCount {
		sample := &profile.Sample{
			Label: map[string][]string{"dropped": {"by Build"}},
		}
		depth := 1 + self.random.IntN(6)
		for range depth {
			location := p.Location[self.random.IntN(len(p.Location))]
			if 0 < len(sample.Location) && self.random.IntN(5) == 0 {
				// recursion
				location = sample.Location[self.random.IntN(len(sample.Location))]
			}
			sample.Location = append(sample.Location, location)
		}
		count := int64(1 + self.random.IntN(9))
		sample.Value = []int64{count, count * p.Period}
		p.Sample = append(p.Sample, sample)
	}
	return p
}

// Returns the edge weights of p renamed into namespace: our names in source
// form become namespace's names.
func renameEdges(edgeWeights map[Edge]int64, namespace string) map[Edge]int64 {
	renamed := map[Edge]int64{}
	for edge, weight := range edgeWeights {
		if namespace != NamespaceSource && edge.Namespace() == NamespaceSource {
			year, _ := strconv.Atoi(namespace[1:])
			edge = Edge{
				Caller:         YearName(edge.Caller, year),
				CallSiteOffset: edge.CallSiteOffset,
				Callee:         YearName(edge.Callee, year),
			}
		}
		renamed[edge] += weight
	}
	return renamed
}

// A build in one namespace reads, from the built profile, exactly the edges
// and weights of the merged inputs in its own names: checked against the
// inputs on many generated profiles, from source and from year builds.
func TestBuildKeepsEachNamespaceEdges(t *testing.T) {
	for seed := range uint64(200) {
		generator := newProfileGenerator(seed)
		inputs := []*profile.Profile{}
		inputCount := 1 + int(seed%3)
		for i := range inputCount {
			// a capture from a checkout build, or from a nightly
			year := []int{0, 2026, 2025}[(int(seed)+i)%3]
			inputs = append(inputs, generator.profile(year, int64(1_800_000_000+i)*1_000_000_000))
		}

		sourceInputs := []*profile.Profile{}
		for _, input := range inputs {
			sourceInput := input.Copy()
			for _, function := range sourceInput.Function {
				function.Name = SourceName(function.Name)
			}
			sourceInputs = append(sourceInputs, sourceInput)
		}
		expectedSourceEdgeWeights := map[Edge]int64{}
		expectedTotal := int64(0)
		ourTotal := int64(0)
		for _, sourceInput := range sourceInputs {
			edgeWeights, total, err := EdgeWeights(sourceInput)
			if err != nil {
				t.Fatal(err)
			}
			for edge, weight := range edgeWeights {
				expectedSourceEdgeWeights[edge] += weight
				if edge.Namespace() == NamespaceSource {
					ourTotal += weight
				}
			}
			expectedTotal += total
		}

		years := []int{2026, 2027}
		built, err := Build(inputs, years)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		builtEdgeWeights, builtTotal, err := EdgeWeights(built)
		if err != nil {
			t.Fatal(err)
		}
		if want := expectedTotal + int64(len(years))*ourTotal; builtTotal != want {
			t.Fatalf("seed %d: total weight %d, want %d", seed, builtTotal, want)
		}
		for _, namespace := range []string{NamespaceSource, "v2026", "v2027"} {
			namespaceEdgeWeights := map[Edge]int64{}
			for edge, weight := range builtEdgeWeights {
				if edgeNamespace := edge.Namespace(); edgeNamespace == "" || edgeNamespace == namespace {
					namespaceEdgeWeights[edge] = weight
				}
			}
			expected := renameEdges(expectedSourceEdgeWeights, namespace)
			if len(namespaceEdgeWeights) != len(expected) {
				t.Fatalf("seed %d namespace %s: %d edges, want %d", seed, namespace, len(namespaceEdgeWeights), len(expected))
			}
			for edge, weight := range expected {
				if namespaceEdgeWeights[edge] != weight {
					t.Fatalf("seed %d namespace %s: edge %v weighs %d, want %d", seed, namespace, edge, namespaceEdgeWeights[edge], weight)
				}
			}
		}
		for _, sample := range built.Sample {
			if len(sample.Label) != 1 || len(sample.Label[NamespaceLabel]) != 1 {
				t.Fatalf("seed %d: sample labels %v", seed, sample.Label)
			}
		}
		if len(built.Comments) != 0 {
			t.Fatalf("seed %d: comments kept", seed)
		}
	}
}

func TestBuildIsDeterministic(t *testing.T) {
	write := func() []byte {
		generator := newProfileGenerator(7)
		inputs := []*profile.Profile{generator.profile(2026, 1), generator.profile(0, 2)}
		built, err := Build(inputs, []int{2026, 2027})
		if err != nil {
			t.Fatal(err)
		}
		content := &bytes.Buffer{}
		if err := built.Write(content); err != nil {
			t.Fatal(err)
		}
		return content.Bytes()
	}
	if !bytes.Equal(write(), write()) {
		t.Fatal("two builds of the same inputs differ")
	}
}

func TestBuildRefusesBadInput(t *testing.T) {
	generator := newProfileGenerator(1)
	noStartLines := generator.profile(0, 1)
	for _, function := range noStartLines.Function {
		function.StartLine = 0
	}
	if _, err := Build([]*profile.Profile{noStartLines}, []int{2026}); err == nil {
		t.Error("a profile without start lines was accepted")
	}
	heap := generator.profile(0, 1)
	heap.SampleType = []*profile.ValueType{{Type: "inuse_space", Unit: "bytes"}, {Type: "alloc_space", Unit: "bytes"}}
	if _, err := Build([]*profile.Profile{heap}, []int{2026}); err == nil {
		t.Error("a heap profile was accepted")
	}
	if _, err := Build([]*profile.Profile{generator.profile(0, 1)}, []int{2026, 2026}); err == nil {
		t.Error("a year given twice was accepted")
	}
	if _, err := Build([]*profile.Profile{generator.profile(0, 1)}, []int{3000}); err == nil {
		t.Error("a year outside the year paths was accepted")
	}
}

// EdgeWeights must read a profile as this Go toolchain's compiler does. The
// toolchain's preprofile writes the compiler's edge map; compare them on
// generated profiles.
func TestEdgeWeightsMatchToolchain(t *testing.T) {
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	directory := t.TempDir()
	for seed := range uint64(20) {
		generator := newProfileGenerator(seed)
		p, err := Build([]*profile.Profile{generator.profile(int(2025+seed%2), 1)}, []int{2026, 2027})
		if err != nil {
			t.Fatal(err)
		}
		inputPath := filepath.Join(directory, fmt.Sprintf("%d.pgo", seed))
		outputPath := filepath.Join(directory, fmt.Sprintf("%d.preprofile", seed))
		content := &bytes.Buffer{}
		if err := p.Write(content); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(inputPath, content.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		command := exec.Command(goPath, "tool", "preprofile", "-i", inputPath, "-o", outputPath)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("go tool preprofile: %v\n%s", err, output)
		}
		toolchainEdgeWeights := readPreprofile(t, outputPath)
		edgeWeights, _, err := EdgeWeights(p)
		if err != nil {
			t.Fatal(err)
		}
		if len(edgeWeights) != len(toolchainEdgeWeights) {
			t.Fatalf("seed %d: %d edges, the toolchain reads %d", seed, len(edgeWeights), len(toolchainEdgeWeights))
		}
		for edge, weight := range toolchainEdgeWeights {
			if edgeWeights[edge] != weight {
				t.Fatalf("seed %d: edge %v weighs %d, the toolchain reads %d", seed, edge, edgeWeights[edge], weight)
			}
		}
	}
}

// Reads the toolchain's preprofile format: a header line, then per edge the
// caller, the callee, and "<call site offset> <weight>".
func readPreprofile(t *testing.T, path string) map[Edge]int64 {
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	if !scanner.Scan() || scanner.Text() != "GO PREPROFILE V1" {
		t.Fatalf("%s: not a preprofile", path)
	}
	edgeWeights := map[Edge]int64{}
	for scanner.Scan() {
		caller := scanner.Text()
		if !scanner.Scan() {
			t.Fatalf("%s: no callee after %q", path, caller)
		}
		callee := scanner.Text()
		if !scanner.Scan() {
			t.Fatalf("%s: no weight after %q", path, callee)
		}
		fields := strings.Fields(scanner.Text())
		if len(fields) != 2 {
			t.Fatalf("%s: weight line %q", path, scanner.Text())
		}
		callSiteOffset, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		weight, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		edgeWeights[Edge{Caller: caller, CallSiteOffset: callSiteOffset, Callee: callee}] += weight
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return edgeWeights
}
