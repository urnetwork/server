// The sidecar migration groups' tools (§19.7, D-OPS-6), run from a server
// checkout:
//
//	go run ./local/sidecar-migrations list
//	go run ./local/sidecar-migrations promote MG0
//	go run ./local/sidecar-migrations promote all
//	go run ./local/sidecar-migrations check-tables
//
// promote is the one edit a Gn-out makes to register its group. It moves the
// group's functions, as they stand, from the pending files into
// db_migrations_sidecar_registered.go, and its call into db_migrations.go's
// slice, ahead of the pending tail. It refuses a group while an earlier one is
// still pending, and prints the versions the group now holds, which never change
// again and which a test holds from then on. It edits text and compiles nothing:
// build both legs and run the tests after it. list prints the pending groups in
// their order. The monitor's artifact contracts, one for each version, count
// their versions back from the group's marker (monitor/migration_group_schema.go)
// and move with it.
//
// check-tables compares the tables the groups create, pending or registered,
// with xops's sidecar-tables.conf, the one list behind D-OPS-18's dumps, and
// each line's dump or none with its §2.8 ttl: no dump holds a table whose ttl is
// at most 7 d. It reads the sibling checkouts, so it runs in the monoroot, as
// server/local/sidecar-gate runs it at each gate.
//
// Both read and write only the files named here, so neither needs a database,
// vault or the network.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Where check-tables reads the sibling checkouts, relative to the server
// directory.
const (
	defaultTablesConfPath   = "../xops/main/ansible/host_files/by-us-fmt-5-edge-6/db-archive/sidecar-tables.conf"
	defaultMetadataListPath = "../sidecar/metadata_list.yml"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// The command line, its output and its exit code: 0 done, 1 refused or failed,
// 64 usage.
func run(args []string, out io.Writer, errOut io.Writer) int {
	usage := func() int {
		fmt.Fprintf(errOut, "usage: sidecar-migrations list [-server <dir>]\n")
		fmt.Fprintf(errOut, "       sidecar-migrations promote [-server <dir>] <group>|all\n")
		fmt.Fprintf(errOut, "       sidecar-migrations check-tables [-server <dir>] [-tables <conf>] [-metadata <yml>]\n")
		return 64
	}
	if len(args) == 0 {
		return usage()
	}
	switch args[0] {
	case "list":
		flags := flag.NewFlagSet("list", flag.ContinueOnError)
		flags.SetOutput(errOut)
		serverDirectory := flags.String("server", ".", "the server checkout")
		if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
			return usage()
		}
		if err := list(*serverDirectory, out); err != nil {
			fmt.Fprintf(errOut, "list could not read the groups: %s\n", err)
			return 1
		}
		return 0
	case "promote":
		flags := flag.NewFlagSet("promote", flag.ContinueOnError)
		flags.SetOutput(errOut)
		serverDirectory := flags.String("server", ".", "the server checkout")
		if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 1 {
			return usage()
		}
		results, err := promote(*serverDirectory, flags.Arg(0))
		if broken := (*promoteWriteError)(nil); errors.As(err, &broken) && 0 < len(broken.written) {
			fmt.Fprintf(errOut, "promote stopped midway: %s\nIt wrote these files and no other, so put them back before the next promote: %s\n", err, strings.Join(broken.written, ", "))
			return 1
		}
		if err != nil {
			fmt.Fprintf(errOut, "promote refused, and wrote nothing: %s\n", err)
			return 1
		}
		for _, result := range results {
			fmt.Fprintf(out, "%s is registered at versions %d-%d\n", result.groupName, result.firstVersion, result.lastVersion)
			// one written by hand beside the group's row would be a second contract of its version
			fmt.Fprintf(out, "The monitor's artifact contract of each of its %d versions moves with the group (monitor/migration_group_schema_rows.go), so write none. The monitor's tests name a version without one.\n",
				result.lastVersion-result.firstVersion+1)
		}
		fmt.Fprintf(out, "Now build both legs and run the migration tests (local/sidecar-migrations/README.md).\n")
		return 0
	case "check-tables":
		flags := flag.NewFlagSet("check-tables", flag.ContinueOnError)
		flags.SetOutput(errOut)
		serverDirectory := flags.String("server", ".", "the server checkout")
		tablesConfPath := flags.String("tables", "", "sidecar-tables.conf; default the xops checkout beside the server's")
		metadataListPath := flags.String("metadata", "", "metadata_list.yml; default the sidecar checkout beside the server's")
		if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
			return usage()
		}
		if *tablesConfPath == "" {
			*tablesConfPath = filepath.Join(*serverDirectory, defaultTablesConfPath)
		}
		if *metadataListPath == "" {
			*metadataListPath = filepath.Join(*serverDirectory, defaultMetadataListPath)
		}
		report, err := checkTables(*serverDirectory, *tablesConfPath, *metadataListPath)
		if err != nil {
			fmt.Fprintf(errOut, "check-tables could not read its inputs: %s\n", err)
			return 1
		}
		for _, finding := range report.findings {
			fmt.Fprintf(out, "FAIL %s\n", finding)
		}
		for _, note := range report.notes {
			fmt.Fprintf(out, "note %s\n", note)
		}
		if 0 < len(report.findings) {
			fmt.Fprintf(out, "check-tables: %d findings over %d tables the groups create\n", len(report.findings), report.createdTableCount)
			return 1
		}
		fmt.Fprintf(out, "check-tables: %d tables the groups create, each with its line and ttl\n", report.createdTableCount)
		return 0
	}
	return usage()
}

// Prints the pending groups in the order they register, with the versions each
// takes when every one before it is promoted.
func list(serverDirectory string, out io.Writer) error {
	files, err := readServerFiles(serverDirectory)
	if err != nil {
		return err
	}
	groups, err := files.pendingGroups()
	if err != nil {
		return err
	}
	version, err := files.releaseCount()
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "The release registers %d migrations. %d groups are pending:\n", version, len(groups))
	for _, group := range groups {
		fmt.Fprintf(out, "%-26s %d-%d\n", group.name, version+1, version+group.entries.count)
		version += group.entries.count
	}
	return nil
}
