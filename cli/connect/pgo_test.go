package main

// default.pgo is the compiler's profile of connect (cli/PGO.md). The compiler
// uses it only where it names this build's functions, and a profile that names
// none of them builds fine: the saving is gone without an error. These tests
// fail instead.

import (
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/google/pprof/profile"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/internal/pgoprofile"
)

func TestDefaultPgoNamesThisBuild(t *testing.T) {
	file, err := os.Open("default.pgo")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	p, err := profile.Parse(file)
	if err != nil {
		t.Fatal(err)
	}
	namespaceWeights, totalWeight, err := pgoprofile.NamespaceWeights(p)
	if err != nil {
		t.Fatal(err)
	}

	// A checkout builds our modules under their plain paths, the nightly release
	// tree under a year path. The type is one that package server declares itself:
	// server.Id is operator-core's.
	serverPath := reflect.TypeFor[server.TestEnv]().PkgPath()
	namespace := pgoprofile.Namespace(serverPath + ".TestEnv")
	share := float64(namespaceWeights[namespace]) / float64(totalWeight)
	if share < 0.05 {
		t.Fatalf("default.pgo gives %.2f%% of its call edge weight to this build's names (%s, namespace %q); rebuild it as cli/PGO.md says", 100*share, serverPath, namespace)
	}

	edgeWeights, _, err := pgoprofile.EdgeWeights(p)
	if err != nil {
		t.Fatal(err)
	}
	connectWeight := int64(0)
	for edge, weight := range edgeWeights {
		if strings.HasPrefix(edge.Caller, serverPath+"/connect.") {
			connectWeight += weight
		}
	}
	if connectShare := float64(connectWeight) / float64(totalWeight); connectShare < 0.01 {
		t.Fatalf("default.pgo gives %.2f%% of its call edge weight to calls from %s/connect; is it a profile of connect?", 100*connectShare, serverPath)
	}

	// The nightly names our code in the year path of its version.
	years := []int{}
	for edgeNamespace := range namespaceWeights {
		if strings.HasPrefix(edgeNamespace, "v") {
			year, err := strconv.Atoi(edgeNamespace[1:])
			if err != nil {
				t.Fatalf("namespace %q", edgeNamespace)
			}
			years = append(years, year)
		}
	}
	sort.Ints(years)
	if len(years) == 0 {
		t.Fatal("default.pgo names our code for no nightly year")
	}
	if err := pgoprofile.VerifyNamespaces(p, years); err != nil {
		t.Fatal(err)
	}
	t.Logf("default.pgo names our code for source builds and the nightlies of %v", years)
}

// The build reads default.pgo only with the go command's default, -pgo=auto.
func TestMakefileKeepsDefaultPgo(t *testing.T) {
	makefile, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(makefile), "-pgo") {
		t.Fatal("the Makefile sets -pgo; the build must read default.pgo (cli/PGO.md)")
	}
}
