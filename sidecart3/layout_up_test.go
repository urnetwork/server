package sidecart3

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// The stand-in for curl in layoutUp: every cluster answers its quorum health at once, as MinIO's does once a write
// quorum of drives is up, and each host's control port says how many drives that host reaches. T3_SHORT's port refuses
// the first look, and then counts another host's drives as missing for the rest of its first T3_SHORT_LOOKS.
const layoutUpCurl = `#!/bin/sh
for url; do :; done
case "$url" in
*/minio/health/cluster) exit 0 ;;
*/state) ;;
*) exit 22 ;;
esac
host=${url#http://}
host=${host%/state}
drives=$(cat "$T3_DIR/drives-$host" 2>/dev/null) || exit 7
if [ "$host" = "$T3_SHORT" ]; then
  looks=$(($(cat "$T3_DIR/looks" 2>/dev/null || echo 0) + 1))
  echo "$looks" >"$T3_DIR/looks"
  if [ "$looks" -le "$T3_SHORT_LOOKS" ]; then
    [ "$looks" -gt 1 ] || exit 7
    drives=$((drives - 2))
  fi
fi
echo "state $host $drives" >>"$T3_DIR/calls"
printf '{"clockSure":true,"offsetMicro":8,"oldestMs":0,"online":%d,"refusals":0}\n' "$drives"
`

// Runs local/file-cluster-t3/t3.sh up on stand-ins for docker, curl, sleep and go, with the host at control port short
// not reaching another's drives for its first shortLooks looks. Returns what was called, what up said and how it ended.
func layoutUp(t *testing.T, controlPortDrives map[string]int, short string, shortLooks int) (calls []string, output string, status int) {
	t.Helper()
	directory := t.TempDir()
	layoutDirectory := filepath.Join(directory, "server", "local", "file-cluster-t3")
	if err := os.MkdirAll(layoutDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("../local/file-cluster-t3/t3.sh")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		filepath.Join(layoutDirectory, "t3.sh"): string(script),
		filepath.Join(directory, "curl"):        layoutUpCurl,
		filepath.Join(directory, "docker"):      "#!/bin/sh\necho \"docker $*\" >>\"$T3_DIR/calls\"\n",
		filepath.Join(directory, "go"):          "#!/bin/sh\necho \"go $*\" >>\"$T3_DIR/calls\"\n",
		filepath.Join(directory, "sleep"):       "#!/bin/sh\nexit 0\n",
	}
	for controlPort, drives := range controlPortDrives {
		files[filepath.Join(directory, "drives-"+controlPort)] = strconv.Itoa(drives)
	}
	for path, text := range files {
		if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	command := exec.CommandContext(t.Context(), "bash", filepath.Join(layoutDirectory, "t3.sh"), "up")
	command.Env = append(os.Environ(), "T3_DIR="+directory, "T3_SHORT="+short, "T3_SHORT_LOOKS="+strconv.Itoa(shortLooks),
		"GO="+filepath.Join(directory, "go"), "PATH="+directory+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FILECLUSTER_T3_UP_POLLS=5")
	said, err := command.CombinedOutput()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatal(err)
	}
	text, err := os.ReadFile(filepath.Join(directory, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(text)), "\n"), string(said), command.ProcessState.ExitCode()
}

// t3.sh up returns, its buckets made, only once every host of every cluster itself reaches all of its cluster's drives,
// however long after the clusters' quorum health that is, and fails, naming the host, when one never does. The health
// counts the drives as their own hosts report them, so it is 200 while a host that came up first still serves without
// the others' drives: a read through that host answered 503, and meta-1 failed the suite on the drives wipe.sh had
// just made (TestFileClusterReseedStorageLossesOnT3, 2026-12-26).
func TestT3LayoutUpWaitsUntilEveryHostReachesEveryDrive(t *testing.T) {
	data, err := os.ReadFile("../local/file-cluster-t3/hosts.yml")
	if err != nil {
		t.Fatal(err)
	}
	hostsFile, err := server.ParseFileClusterSuiteHostsFile(data)
	if err != nil {
		t.Fatal(err)
	}
	controlPortDrives := map[string]int{}
	for _, entry := range hostsFile.Clusters {
		for _, controlPort := range entry.Hooks {
			controlPortDrives[controlPort] = entry.DrivesPerHost * len(entry.Hooks)
		}
	}
	if len(controlPortDrives) != 12 {
		t.Fatalf("hosts.yml names %d control ports of three clusters of 4 hosts", len(controlPortDrives))
	}

	for short := range controlPortDrives {
		calls, output, status := layoutUp(t, controlPortDrives, short, 3)
		if status != 0 {
			t.Fatalf("up ended %d with %s short of drives for 3 looks:\n%s", status, short, output)
		}
		last := len(calls) - 1
		if !strings.HasPrefix(calls[last], "go run ./local/file-cluster-t3/t3tool buckets ") {
			t.Fatalf("up ended on %q, not on its buckets", calls[last])
		}
		// what each host last said before the buckets were made
		reached := map[string]string{}
		for _, call := range calls[:last] {
			if fields := strings.Fields(call); fields[0] == "state" {
				reached[fields[1]] = fields[2]
			}
		}
		for controlPort, drives := range controlPortDrives {
			if reached[controlPort] != strconv.Itoa(drives) {
				t.Errorf("up made the buckets with %s short: the host at %s last reached %q of its %d drives", short, controlPort, reached[controlPort], drives)
			}
		}

		calls, output, status = layoutUp(t, controlPortDrives, short, 1000)
		if status == 0 || !strings.Contains(output, fmt.Sprintf("%s does not reach its cluster's %d drives", short, controlPortDrives[short])) {
			t.Errorf("up ended %d with %s never reaching every drive:\n%s", status, short, output)
		}
		for _, call := range calls {
			if strings.HasPrefix(call, "go ") {
				t.Errorf("up went on to %q with %s never reaching every drive", call, short)
			}
		}
	}
}
