package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Names whose value is a client detail: an address, a hash of one (a peppered
// hash of an ipv4 address is reversible over the address space), a WireGuard
// peer's key, the SNI or the User-Agent.
var logClientDetailNames = map[string]bool{
	"RemoteAddr":            true,
	"ClientAddress":         true,
	"clientAddress":         true,
	"userAddr":              true,
	"clientIpHash":          true,
	"clientIpHashHex":       true,
	"ClientIpHash":          true,
	"ClientIpHashForAddr":   true,
	"IpHash":                true,
	"IpHashHex":             true,
	"clientAddressHash":     true,
	"clientAddressHashHex":  true,
	"ClientAddressHashPort": true,
	"proxyCallerHash":       true,
	"ClientPublicKey":       true,
	"ServerName":            true,
	"UserAgent":             true,
}

// The methods that write a log line, on glog, glog.V(n) or a logger.
var logClientDetailMethods = map[string]bool{
	"Info": true, "Infof": true, "Infoln": true, "InfoDepth": true, "InfoDepthf": true,
	"Warning": true, "Warningf": true, "Warningln": true, "WarningDepthf": true,
	"Error": true, "Errorf": true, "Errorln": true, "ErrorDepthf": true,
	"Fatal": true, "Fatalf": true, "Fatalln": true, "Exit": true, "Exitf": true,
	"Printf": true, "Println": true, "Print": true,
}

// Receivers whose same-named methods do not log.
var logClientDetailNonLoggers = map[string]bool{
	"fmt": true, "errors": true, "xerrors": true, "http": true,
}

// No log call in the module's sources formats a client detail: not an
// address, not a hash of one, not a peer's key, the SNI or the User-Agent
// (owner 2026-12-01: no logs, full stop). The module's files are the ones git
// lists, as the dashboard inventory reads them (grafana_test.go).
func TestLogCallsFormatNoClientDetails(t *testing.T) {
	command := exec.Command("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*.go")
	command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	output, err := command.Output()
	if err != nil {
		t.Fatalf("list the module's files: %v", err)
	}
	fileCount := 0
	callCount := 0
	for _, path := range strings.Split(string(output), "\x00") {
		if path == "" || strings.HasSuffix(path, "_test.go") ||
			strings.HasPrefix(path, "third_party/") || strings.Contains(path, "/testdata/") ||
			strings.HasPrefix(path, "vendor/") || strings.Contains(path, "/vendor/") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		fileCount += 1
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || !logClientDetailMethods[selector.Sel.Name] {
				return true
			}
			if receiver, ok := selector.X.(*ast.Ident); ok && logClientDetailNonLoggers[receiver.Name] {
				return true
			}
			callCount += 1
			for _, arg := range call.Args {
				// an identifier, alone or as a selector's name
				ast.Inspect(arg, func(argNode ast.Node) bool {
					if ident, ok := argNode.(*ast.Ident); ok && logClientDetailNames[ident.Name] {
						t.Errorf("%s: a log call formats %s", path, ident.Name)
					}
					return true
				})
			}
			return true
		})
	}
	if fileCount == 0 || callCount == 0 {
		t.Fatalf("read %d files and %d log calls, so this pins nothing", fileCount, callCount)
	}
}
