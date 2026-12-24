// Builds and reads the profile-guided optimization input of a service
// (cli/<service>/default.pgo) from CPU profiles of its running processes.
// cli/PGO.md has the procedure.
//
// The Go compiler matches a profile to code by function name. The nightly
// release build moves our modules to a year path (github.com/urnetwork/server
// becomes github.com/urnetwork/server/v2026), and a build from a checkout keeps
// the plain path. So one file names our code in several namespaces:
//   - "source", the plain names: every merged input sample, unchanged except
//     that a year path in a name is removed;
//   - "v<year>" for each year asked for: each call edge the compiler counts that
//     names our code, once more as a sample of its own, with our names in that
//     year's path.
//
// A build names our code in exactly one namespace, and the other namespaces'
// names match nothing in it. So it reads the same call edges with the same
// weights as from a profile in its own names alone. Only the total weight grows,
// by the weight of our edges for each year; the compiler uses the total for the
// cut of its hot edges (the top 99% of the weight).
//
// Call edges follow the Go 1.27 toolchain (cmd/internal/pgo and
// internal/profile, see `EdgeWeights`): the compiler reads only the two
// leaf-most locations of a sample, a node is a function line at an address, and
// a sample counts each pair of nodes once.
package pgoprofile

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"

	"github.com/google/pprof/profile"
)

// The label that marks each sample's namespace, so `go tool pprof
// -tagfocus=pgo_namespace=source` shows the merged input alone.
const NamespaceLabel = "pgo_namespace"

// The namespace of plain names, as a checkout builds them.
const NamespaceSource = "source"

// Our module paths, which the nightly release build moves to a year path.
// A name may hold several, for example in the type arguments of a generic
// function.
var ourModulePattern = regexp.MustCompile(
	`(^|[^A-Za-z0-9_.\-/])` +
		`(github\.com/urnetwork/(?:server|connect|glog|quic-go|goidenticons|proxy|userwireguard|sdk)|github\.com/urfoundation/sn)` +
		`(/v20[0-9][0-9])?` +
		`([/.])`,
)

// Returns name with every year path of our modules removed.
func SourceName(name string) string {
	return ourModulePattern.ReplaceAllString(name, "${1}${2}${4}")
}

// Returns a source name with our modules moved to the year path.
func YearName(sourceName string, year int) string {
	return ourModulePattern.ReplaceAllString(sourceName, "${1}${2}/v"+strconv.Itoa(year)+"${4}")
}

// Returns the namespace that name belongs to: NamespaceSource, "v<year>", or ""
// for a name outside our modules (the standard library and other modules).
// A name that mixes plain and year paths belongs to none we build, and returns
// "mixed".
func Namespace(name string) string {
	namespace := ""
	for _, match := range ourModulePattern.FindAllStringSubmatch(name, -1) {
		matchNamespace := NamespaceSource
		if match[3] != "" {
			matchNamespace = match[3][1:]
		}
		if namespace != "" && namespace != matchNamespace {
			return "mixed"
		}
		namespace = matchNamespace
	}
	return namespace
}

// Returns the namespace of year.
func YearNamespace(year int) string {
	return "v" + strconv.Itoa(year)
}

// One call edge, as the Go compiler keys it.
type Edge struct {
	Caller         string
	CallSiteOffset int64
	Callee         string
}

// Returns the namespace of the edge: the namespace of its names that are in our
// modules, "" when neither is, and "mixed" when they differ.
func (self Edge) Namespace() string {
	callerNamespace := Namespace(self.Caller)
	calleeNamespace := Namespace(self.Callee)
	switch {
	case callerNamespace == "":
		return calleeNamespace
	case calleeNamespace == "" || calleeNamespace == callerNamespace:
		return callerNamespace
	default:
		return "mixed"
	}
}

// Returns the index of the sample value the compiler reads: the first of
// samples/count and cpu/nanoseconds.
func compilerValueIndex(p *profile.Profile) (int, error) {
	for i, sampleType := range p.SampleType {
		if (sampleType.Type == "samples" && sampleType.Unit == "count") ||
			(sampleType.Type == "cpu" && sampleType.Unit == "nanoseconds") {
			return i, nil
		}
	}
	return 0, fmt.Errorf("not a CPU profile: no samples/count or cpu/nanoseconds value")
}

// A node of the compiler's graph: a function line at an address.
type node struct {
	name      string
	address   uint64
	startLine int64
	line      int64
}

// A line of a location in a sample, with the location it came from.
type frame struct {
	location *profile.Location
	// nil for a location without lines
	line *profile.Line
}

func (self frame) node() node {
	if self.line == nil || self.line.Function == nil {
		return node{address: self.location.Address}
	}
	return node{
		name:      self.line.Function.Name,
		address:   self.location.Address,
		startLine: self.line.Function.StartLine,
		line:      self.line.Line,
	}
}

// One counted call from parent to child in a sample.
type countedCall struct {
	parent frame
	child  frame
}

// Returns the calls the compiler counts in sample: the lines of its two
// leaf-most locations, caller first (a location lists its innermost inlined
// line first), each pair of different nodes once.
func countedCalls(sample *profile.Sample) []countedCall {
	frames := []frame{}
	last := min(1, len(sample.Location)-1)
	for i := last; i >= 0; i-- {
		location := sample.Location[i]
		if len(location.Line) == 0 {
			frames = append(frames, frame{location: location})
			continue
		}
		for j := len(location.Line) - 1; j >= 0; j-- {
			frames = append(frames, frame{location: location, line: &location.Line[j]})
		}
	}
	calls := []countedCall{}
	seenNodePairs := map[[2]node]bool{}
	for i := 1; i < len(frames); i++ {
		parentNode := frames[i-1].node()
		childNode := frames[i].node()
		if parentNode == childNode {
			continue
		}
		nodePair := [2]node{parentNode, childNode}
		if seenNodePairs[nodePair] {
			continue
		}
		seenNodePairs[nodePair] = true
		calls = append(calls, countedCall{parent: frames[i-1], child: frames[i]})
	}
	return calls
}

// Returns the call-edge weights the Go compiler reads from p, and their total.
// The total includes every edge, also those in namespaces a build does not use.
// The compiler refuses a profile without function start lines; so does this.
func EdgeWeights(p *profile.Profile) (map[Edge]int64, int64, error) {
	valueIndex, err := compilerValueIndex(p)
	if err != nil {
		return nil, 0, err
	}
	hasStartLine := false
	for _, function := range p.Function {
		hasStartLine = hasStartLine || function.StartLine != 0
	}
	if !hasStartLine {
		return nil, 0, fmt.Errorf("profile has no function start lines")
	}
	edgeWeights := map[Edge]int64{}
	totalWeight := int64(0)
	for _, sample := range p.Sample {
		weight := sample.Value[valueIndex]
		if weight == 0 {
			continue
		}
		for _, call := range countedCalls(sample) {
			parentNode := call.parent.node()
			childNode := call.child.node()
			edge := Edge{
				Caller:         parentNode.name,
				CallSiteOffset: parentNode.line - parentNode.startLine,
				Callee:         childNode.name,
			}
			edgeWeights[edge] += weight
			totalWeight += weight
		}
	}
	return edgeWeights, totalWeight, nil
}

// Returns the call-edge weight of each namespace in p ("" for edges outside
// our modules), and the total.
func NamespaceWeights(p *profile.Profile) (map[string]int64, int64, error) {
	edgeWeights, totalWeight, err := EdgeWeights(p)
	if err != nil {
		return nil, 0, err
	}
	namespaceWeights := map[string]int64{}
	for edge, weight := range edgeWeights {
		namespaceWeights[edge.Namespace()] += weight
	}
	return namespaceWeights, totalWeight, nil
}

// Checks that input is a CPU profile the compiler can use.
func checkInput(input *profile.Profile) error {
	if _, err := compilerValueIndex(input); err != nil {
		return err
	}
	if input.PeriodType == nil || input.PeriodType.Type != "cpu" {
		return fmt.Errorf("not a CPU profile: period type %v", input.PeriodType)
	}
	for _, function := range input.Function {
		if function.StartLine != 0 {
			return nil
		}
	}
	return fmt.Errorf("profile has no function start lines")
}

// Merges the CPU profiles in inputs and returns the profile with our code named
// for source builds and for each of years (see the package comment). The inputs
// are not changed. The result depends only on the inputs and their order.
//
// Labels, comments and frame filters of the inputs are dropped: the compiler
// reads none of them.
func Build(inputs []*profile.Profile, years []int) (*profile.Profile, error) {
	if len(inputs) == 0 {
		return nil, fmt.Errorf("no input profiles")
	}
	sourceInputs := make([]*profile.Profile, 0, len(inputs))
	for i, input := range inputs {
		if err := checkInput(input); err != nil {
			return nil, fmt.Errorf("input %d: %w", i, err)
		}
		sourceInput := input.Copy()
		sourceInput.Comments = nil
		sourceInput.DocURL = ""
		sourceInput.DropFrames = ""
		sourceInput.KeepFrames = ""
		for _, sample := range sourceInput.Sample {
			sample.Label = map[string][]string{NamespaceLabel: {NamespaceSource}}
			sample.NumLabel = nil
			sample.NumUnit = nil
		}
		for _, function := range sourceInput.Function {
			function.Name = SourceName(function.Name)
			function.SystemName = SourceName(function.SystemName)
		}
		sourceInputs = append(sourceInputs, sourceInput)
	}
	// Merge also joins the functions that differed only in their year path.
	merged, err := profile.Merge(sourceInputs)
	if err != nil {
		return nil, err
	}

	sortedYears := append([]int(nil), years...)
	sort.Ints(sortedYears)
	for i, year := range sortedYears {
		// the year paths that Namespace recognizes
		if year < 2000 || 2099 < year {
			return nil, fmt.Errorf("year %d is outside 2000 to 2099", year)
		}
		if 0 < i && year == sortedYears[i-1] {
			return nil, fmt.Errorf("year %d given twice", year)
		}
	}

	nextLocationId := uint64(len(merged.Location) + 1)
	nextFunctionId := uint64(len(merged.Function) + 1)
	for _, location := range merged.Location {
		nextLocationId = max(nextLocationId, location.ID+1)
	}
	for _, function := range merged.Function {
		nextFunctionId = max(nextFunctionId, function.ID+1)
	}

	baseSamples := merged.Sample
	for _, year := range sortedYears {
		yearNamespace := YearNamespace(year)
		yearFunctions := map[*profile.Function]*profile.Function{}
		yearFunction := func(function *profile.Function) *profile.Function {
			if function == nil || Namespace(function.Name) != NamespaceSource {
				return function
			}
			if renamed, ok := yearFunctions[function]; ok {
				return renamed
			}
			renamed := &profile.Function{
				ID:         nextFunctionId,
				Name:       YearName(function.Name, year),
				SystemName: YearName(function.SystemName, year),
				Filename:   function.Filename,
				StartLine:  function.StartLine,
			}
			nextFunctionId++
			yearFunctions[function] = renamed
			merged.Function = append(merged.Function, renamed)
			return renamed
		}
		yearLocation := func(from *profile.Location, leafFirstFrames ...frame) *profile.Location {
			location := &profile.Location{
				ID:      nextLocationId,
				Mapping: from.Mapping,
				Address: from.Address,
			}
			nextLocationId++
			for _, f := range leafFirstFrames {
				if f.line == nil {
					// a location without lines keeps none
					continue
				}
				location.Line = append(location.Line, profile.Line{
					Function: yearFunction(f.line.Function),
					Line:     f.line.Line,
					Column:   f.line.Column,
				})
			}
			merged.Location = append(merged.Location, location)
			return location
		}
		for _, sample := range baseSamples {
			for _, call := range countedCalls(sample) {
				edge := Edge{Caller: call.parent.node().name, Callee: call.child.node().name}
				if edge.Namespace() != NamespaceSource {
					continue
				}
				// One sample for one call: the same two nodes in the year names, at the
				// same addresses, so the compiler counts exactly this edge from it.
				var locations []*profile.Location
				if call.parent.location == call.child.location {
					locations = []*profile.Location{
						yearLocation(call.child.location, call.child, call.parent),
					}
				} else {
					locations = []*profile.Location{
						yearLocation(call.child.location, call.child),
						yearLocation(call.parent.location, call.parent),
					}
				}
				merged.Sample = append(merged.Sample, &profile.Sample{
					Location: locations,
					Value:    append([]int64(nil), sample.Value...),
					Label:    map[string][]string{NamespaceLabel: {yearNamespace}},
				})
			}
		}
	}

	// Joins the year samples of the same call.
	result := merged.Compact()
	if err := result.CheckValid(); err != nil {
		return nil, err
	}
	if err := VerifyNamespaces(result, sortedYears); err != nil {
		return nil, err
	}
	return result, nil
}

// Checks that p names our code in the source namespace and in exactly the
// namespaces of years, each with the same call edges and weights, and that no
// edge mixes namespaces. Returns the first difference found.
func VerifyNamespaces(p *profile.Profile, years []int) error {
	edgeWeights, _, err := EdgeWeights(p)
	if err != nil {
		return err
	}
	namespaceSourceEdgeWeights := map[string]map[Edge]int64{}
	for edge, weight := range edgeWeights {
		namespace := edge.Namespace()
		if namespace == "" {
			continue
		}
		if namespace == "mixed" {
			return fmt.Errorf("edge %v mixes namespaces", edge)
		}
		sourceEdge := Edge{
			Caller:         SourceName(edge.Caller),
			CallSiteOffset: edge.CallSiteOffset,
			Callee:         SourceName(edge.Callee),
		}
		if namespaceSourceEdgeWeights[namespace] == nil {
			namespaceSourceEdgeWeights[namespace] = map[Edge]int64{}
		}
		namespaceSourceEdgeWeights[namespace][sourceEdge] += weight
	}
	sourceEdgeWeights := namespaceSourceEdgeWeights[NamespaceSource]
	if len(sourceEdgeWeights) == 0 {
		return fmt.Errorf("no call edge names our code")
	}
	expectedNamespaces := map[string]bool{NamespaceSource: true}
	for _, year := range years {
		expectedNamespaces[YearNamespace(year)] = true
	}
	for namespace := range namespaceSourceEdgeWeights {
		if !expectedNamespaces[namespace] {
			return fmt.Errorf("unexpected namespace %q", namespace)
		}
	}
	for _, year := range years {
		yearNamespace := YearNamespace(year)
		yearEdgeWeights := namespaceSourceEdgeWeights[yearNamespace]
		if len(yearEdgeWeights) != len(sourceEdgeWeights) {
			return fmt.Errorf("namespace %s has %d edges, source has %d", yearNamespace, len(yearEdgeWeights), len(sourceEdgeWeights))
		}
		for edge, weight := range sourceEdgeWeights {
			if yearEdgeWeights[edge] != weight {
				return fmt.Errorf("namespace %s weighs edge %v %d, source %d", yearNamespace, edge, yearEdgeWeights[edge], weight)
			}
		}
	}
	return nil
}
