package mcp

// One catalog in two modes (sidecar DESIGN-MCP.md §51.4; D-AG-1, R-AG-2;
// AGENT-15's hosted half): with its gate on the server lists every catalog
// row by the catalog's definition, serves the control-plane rows it has, and
// answers every other row as the catalog says; with the gate off it lists
// what it did before. These run in memory, with no database.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// A client session on a fresh server, in memory.
func connectInMemoryTestClient(t *testing.T) *mcpsdk.ClientSession {
	t.Helper()
	ctx := context.Background()
	mcpServer := newMcpServer(DefaultMcpServerSettings())
	clientTransport, serverTransport := mcpsdk.NewInMemoryTransports()
	serverSession, err := mcpServer.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { serverSession.Close() })
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "catalog-test", Version: "1"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { clientSession.Close() })
	return clientSession
}

func listedToolNames(t testing.TB, clientSession *mcpsdk.ClientSession) []string {
	t.Helper()
	listed, err := clientSession.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

// A schema as a comparable value, its descriptions dropped where
// withoutDescriptions.
func normalizedSchema(t *testing.T, schema any, withoutDescriptions bool) any {
	t.Helper()
	data, err := json.Marshal(schema)
	if err != nil {
		t.Fatal(err)
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatal(err)
	}
	if withoutDescriptions {
		var strip func(value any)
		strip = func(value any) {
			switch typed := value.(type) {
			case map[string]any:
				delete(typed, "description")
				for _, child := range typed {
					strip(child)
				}
			case []any:
				for _, child := range typed {
					strip(child)
				}
			}
		}
		strip(value)
	}
	return value
}

// The embedded catalog parses, holds §51.4's control-plane rows, and is
// sidecar's catalog.json where the monoroot holds sidecar beside server.
func TestCatalogEmbedded(t *testing.T) {
	document := Catalog()
	controlPlane := []string{}
	for _, entry := range document.Tools {
		if entry.Hosted == CatalogControlPlane {
			controlPlane = append(controlPlane, entry.Name)
		}
	}
	slices.Sort(controlPlane)
	want := []string{"buy", "compute_balance", "enclave_create", "enclave_status", "enclave_stop", "providerLocations", "proxy_create", "proxy_release", "usage"}
	if !reflect.DeepEqual(controlPlane, want) {
		t.Errorf("control-plane rows %v, want %v", controlPlane, want)
	}
	if document.Entry("fetch") != nil {
		t.Error("fetch is a catalog row")
	}
	if _, err := parseCatalogDocument([]byte(`{"version": 2, "tools": []}`)); err == nil {
		t.Error("a version 2 document parsed")
	}

	sidecarCatalog := filepath.Join("..", "..", "sidecar", "mcp", "catalog.json")
	sidecarJson, err := os.ReadFile(sidecarCatalog)
	if err != nil {
		t.Skipf("no sidecar beside server (%s): the copy isn't checked", err)
	}
	if string(sidecarJson) != string(catalogDocumentJson) {
		t.Error("mcp/catalog.json differs from sidecar's: run mcp/catalog_sync.sh")
	}
}

// The control-plane tools this package serves take the catalog's arguments:
// providerLocations' schemas are the catalog's exactly, and proxy_create's
// and proxy_release's arguments are the catalog's, descriptions aside.
func TestCatalogBuiltInToolsTakeItsSchemas(t *testing.T) {
	document := Catalog()
	check := func(name string, input any, output any, withoutDescriptions bool) {
		t.Helper()
		entry := document.Entry(name)
		if entry == nil {
			t.Fatalf("%s is no row", name)
		}
		var catalogInput any
		if err := json.Unmarshal(entry.InputSchema, &catalogInput); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(normalizedSchema(t, catalogInput, withoutDescriptions), normalizedSchema(t, input, withoutDescriptions)) {
			t.Errorf("%s's input schema differs from the catalog's:\n%s\n%v", name, entry.InputSchema, normalizedSchema(t, input, withoutDescriptions))
		}
		if output != nil {
			var catalogOutput any
			if err := json.Unmarshal(entry.OutputSchema, &catalogOutput); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(normalizedSchema(t, catalogOutput, false), normalizedSchema(t, output, false)) {
				t.Errorf("%s's output schema differs from the catalog's", name)
			}
		}
	}
	providerInput, _ := jsonschema.For[FindLocationsArgs](nil)
	providerOutput, _ := jsonschema.For[ProviderLocationsResult](nil)
	check("providerLocations", providerInput, providerOutput, false)
	proxyCreateInput, _ := jsonschema.For[ProxyCreateArgs](nil)
	check("proxy_create", proxyCreateInput, nil, true)
	proxyReleaseInput, _ := jsonschema.For[ProxyReleaseArgs](nil)
	proxyReleaseInput.Required = []string{"proxy_id"}
	check("proxy_release", proxyReleaseInput, nil, true)
	for name := range builtInControlPlaneTools {
		if entry := document.Entry(name); entry == nil || entry.Hosted != CatalogControlPlane {
			t.Errorf("%s is built in and no control-plane row", name)
		}
	}
}

// Gate off, the list is what it was: providerLocations and fetch.
func TestCatalogGateOffListsWhatItDid(t *testing.T) {
	defer Testing_SetMcpCatalogListed(false)()
	names := listedToolNames(t, connectInMemoryTestClient(t))
	if !reflect.DeepEqual(names, []string{"fetch", "providerLocations"}) {
		t.Errorf("listed %v", names)
	}
}

// Gate on, every row is listed by its catalog definition, fetch beside them,
// and nothing else; the plan's short names are not.
func TestCatalogGateOnListsEveryRow(t *testing.T) {
	defer Testing_SetMcpCatalogListed(true)()
	clientSession := connectInMemoryTestClient(t)
	listed, err := clientSession.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	document := Catalog()
	want := []string{"fetch"}
	for _, entry := range document.Tools {
		want = append(want, entry.Name)
	}
	slices.Sort(want)
	if names := listedToolNames(t, clientSession); !reflect.DeepEqual(names, want) {
		t.Fatalf("listed %d tools, the catalog and fetch are %d", len(names), len(want))
	}
	for _, tool := range listed.Tools {
		if tool.Name == "fetch" {
			continue
		}
		// a row the enclave's tools serve (enclave_tools.go) is listed by
		// their definition: sidecar's catalog still carries its M14
		// placeholder
		if catalogTestEnclaveServedRows[tool.Name] {
			continue
		}
		entry := document.Entry(tool.Name)
		if tool.Title == "" || tool.Annotations == nil || tool.Annotations.Title == "" {
			t.Errorf("%s has no title", tool.Name)
		}
		if tool.Description != entry.Description || tool.Annotations.ReadOnlyHint != entry.Annotations.ReadOnlyHint ||
			tool.Annotations.OpenWorldHint == nil || *tool.Annotations.OpenWorldHint != entry.Annotations.OpenWorldHint {
			t.Errorf("%s isn't listed as the catalog defines it", tool.Name)
		}
		var catalogInput any
		if err := json.Unmarshal(entry.InputSchema, &catalogInput); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(normalizedSchema(t, tool.InputSchema, false), normalizedSchema(t, catalogInput, false)) {
			t.Errorf("%s's listed input schema isn't the catalog's", tool.Name)
		}
	}
	for _, short := range []string{"models", "run", "run_status", "steer", "stop"} {
		if document.Entry(short) != nil {
			t.Errorf("the plan's short name %s is listed", short)
		}
	}
}

// The catalog rows the enclave's tools serve once the catalog is listed
// (newMcpServerWith), each answering by its own result.
var catalogTestEnclaveServedRows = map[string]bool{
	"enclave_create": true,
	"enclave_status": true,
	"enclave_stop":   true,
	"disclosure_ack": true,
}

// A call's catalog answer: the JSON-RPC error and its data.
func catalogAnswerOf(t *testing.T, clientSession *mcpsdk.ClientSession, name string, arguments map[string]any) *CatalogAnswerData {
	t.Helper()
	_, err := clientSession.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: name, Arguments: arguments})
	var wire *jsonrpc.Error
	if !errors.As(err, &wire) {
		t.Fatalf("%s answered %v, not a JSON-RPC error", name, err)
	}
	if wire.Code != Catalog().Answers.Code {
		t.Errorf("%s's code %d", name, wire.Code)
	}
	data := &CatalogAnswerData{}
	if err := json.Unmarshal(wire.Data, data); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(wire.Message, data.Answer+":") || data.Tool != name || data.Retryable {
		t.Errorf("%s's answer %q %+v", name, wire.Message, data)
	}
	if strings.Contains(wire.Message, "secret-argument") || strings.Contains(string(wire.Data), "secret-argument") {
		t.Errorf("%s echoes its arguments", name)
	}
	return data
}

// No row of the catalog answers that it isn't available: each has a handler
// here or answers with the person's own address (enclave_test.go). The
// answer a row without either would give still names its milestone.
func TestCatalogAnswers(t *testing.T) {
	document := Catalog()
	for _, entry := range document.Tools {
		if entry.Hosted != CatalogControlPlane || catalogTestEnclaveServedRows[entry.Name] {
			continue
		}
		if _, builtIn := builtInControlPlaneTools[entry.Name]; !builtIn && registeredControlPlaneHandler(entry.Name) == nil {
			t.Errorf("%s is listed and nothing serves it", entry.Name)
		}
	}

	defer Testing_SetMcpCatalogListed(true)()
	controlPlaneHandlers.stateLock.Lock()
	saved := controlPlaneHandlers.handlers
	controlPlaneHandlers.handlers = nil
	controlPlaneHandlers.stateLock.Unlock()
	defer func() {
		controlPlaneHandlers.stateLock.Lock()
		controlPlaneHandlers.handlers = saved
		controlPlaneHandlers.stateLock.Unlock()
	}()
	clientSession := connectInMemoryTestClient(t)
	for name, milestone := range map[string]string{"buy": "M4", "usage": "M12a"} {
		data := catalogAnswerOf(t, clientSession, name, map[string]any{"path": "secret-argument"})
		if data.Answer != CatalogNotAvailableYet || data.Milestone != milestone {
			t.Errorf("%s answers %+v", name, data)
		}
	}
}

// A package's handler, registered by the catalog's name, serves its row; a
// name that is no control-plane row, or one this package serves, panics.
func TestRegisterControlPlaneTool(t *testing.T) {
	defer Testing_SetMcpCatalogListed(true)()
	controlPlaneHandlers.stateLock.Lock()
	saved := controlPlaneHandlers.handlers
	controlPlaneHandlers.handlers = nil
	controlPlaneHandlers.stateLock.Unlock()
	defer func() {
		controlPlaneHandlers.stateLock.Lock()
		controlPlaneHandlers.handlers = saved
		controlPlaneHandlers.stateLock.Unlock()
	}()

	RegisterControlPlaneTool("usage", func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "usage served"}}}, nil
	})
	clientSession := connectInMemoryTestClient(t)
	result, err := clientSession.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: "usage", Arguments: map[string]any{}})
	if err != nil || len(result.Content) != 1 || result.Content[0].(*mcpsdk.TextContent).Text != "usage served" {
		t.Errorf("usage answered %v %v", result, err)
	}
	for _, name := range []string{"evs_read", "proxy_create", "no_such_tool", "usage"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("registering %s didn't panic", name)
				}
			}()
			RegisterControlPlaneTool(name, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
				return nil, nil
			})
		}()
	}
}

// The metrics label a listed row by name if it is a control-plane row, as
// needs_enclave otherwise, and anything else as unknown, so the label set
// stays bounded.
func TestCatalogMetricsLabels(t *testing.T) {
	label := func(name string) string {
		_, tool := boundedMcpTarget("tools/call", &mcpsdk.CallToolRequest{Params: &mcpsdk.CallToolParamsRaw{Name: name}})
		return tool
	}
	func() {
		defer Testing_SetMcpCatalogListed(false)()
		if label("proxy_create") != "unknown" {
			t.Error("an unlisted catalog row has its own label")
		}
	}()
	defer Testing_SetMcpCatalogListed(true)()
	for name, want := range map[string]string{
		"proxy_create": "proxy_create", "usage": "usage", "evs_read": CatalogNeedsEnclave, "ur": CatalogNeedsEnclave,
		"fetch": "fetch", "caller-chosen": "unknown",
	} {
		if got := label(name); got != want {
			t.Errorf("%s is labeled %s, want %s", name, got, want)
		}
	}
}
