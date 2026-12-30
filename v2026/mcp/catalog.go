package mcp

// One catalog in two modes (sidecar DESIGN-MCP.md §51.4; D-AG-1, R-AG-2;
// CO-146, CO-147).
//
// The hosted MCP at mcp.bringyour.com and the local `ur mcp` serve one
// catalog, by the same names and schemas. Its source is sidecar's
// mcp/catalog.go, which renders it as sidecar's mcp/catalog.json; this
// package embeds a copy (catalog.json beside this file, refreshed by
// catalog_sync.sh) and lists every row of it:
//   - §51.4's control-plane tools, which need no content key, are this
//     server's own: providerLocations and proxy_create/proxy_release here,
//     and the rest by whichever package registers a handler under the
//     catalog's name (RegisterControlPlaneTool). One no package has
//     registered yet answers not_available_yet, naming the milestone it lands
//     at on server main.
//   - every other row needs the network's keys, which only the network's MCP
//     enclave holds, so here it answers needs_enclave, naming enclave_create
//     and the one-line `ur` install. Content tools never run here.
//
// Both answers are the one JSON-RPC error the catalog's answers section
// gives, the same in both modes.
//
// The list is behind a gate, mcp.yml's `catalog`, read once per process:
// absent or false, the server lists what it listed before the catalog,
// providerLocations and fetch, unchanged. fetch is no catalog row: it runs on
// this server and retires at Bot launch (sidecar DESIGN-SECOND-PASS.md entry
// 30 item 2), so the catalog's list carries it beside the rows until then.

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

//go:embed catalog.json
var catalogDocumentJson []byte

// What a mode does with a row, as sidecar's catalog_modes.go names it.
const (
	CatalogServed          = "served"
	CatalogControlPlane    = "control_plane"
	CatalogNotAvailableYet = "not_available_yet"
	CatalogNeedsEnclave    = "needs_enclave"
)

// The catalog's document (sidecar mcp/catalog_modes.go's McpCatalogDocument).
type CatalogDocument struct {
	Version int             `json:"version"`
	Source  string          `json:"source"`
	Answers CatalogAnswers  `json:"answers"`
	Tools   []*CatalogEntry `json:"tools"`
}

// The answers both modes send for a row they list but can't serve.
type CatalogAnswers struct {
	Code            int64  `json:"code"`
	NeedsEnclave    string `json:"needs_enclave"`
	NotAvailableYet string `json:"not_available_yet"`
	EnclaveTool     string `json:"enclave_tool"`
	Install         string `json:"install"`
}

// An answer's data, as sidecar's McpCatalogAnswerData.
type CatalogAnswerData struct {
	Retryable bool   `json:"retryable"`
	Answer    string `json:"answer"`
	Tool      string `json:"tool"`
	Milestone string `json:"milestone,omitempty"`
	Gate      string `json:"gate,omitempty"`
	NextTool  string `json:"next_tool,omitempty"`
	Install   string `json:"install,omitempty"`
}

// One row of the catalog.
type CatalogEntry struct {
	Name            string          `json:"name"`
	Title           string          `json:"title"`
	Tier            string          `json:"tier"`
	MayAct          bool            `json:"may_act,omitempty"`
	Group           string          `json:"group"`
	Milestone       string          `json:"milestone,omitempty"`
	Gate            string          `json:"gate,omitempty"`
	Local           string          `json:"local"`
	Hosted          string          `json:"hosted"`
	HostedMilestone string          `json:"hosted_milestone,omitempty"`
	AgentOnly       bool            `json:"agent_only,omitempty"`
	Description     string          `json:"description"`
	InputSchema     json.RawMessage `json:"input_schema"`
	OutputSchema    json.RawMessage `json:"output_schema,omitempty"`
	Annotations     struct {
		ReadOnlyHint  bool `json:"readOnlyHint"`
		OpenWorldHint bool `json:"openWorldHint"`
	} `json:"annotations"`
}

var catalogDocument = sync.OnceValue(func() *CatalogDocument {
	document, err := parseCatalogDocument(catalogDocumentJson)
	if err != nil {
		// the file is embedded at build, and its test parses it
		panic(fmt.Sprintf("[mcp]the embedded catalog does not parse: %s", err))
	}
	return document
})

// The embedded catalog.
func Catalog() *CatalogDocument {
	return catalogDocument()
}

func parseCatalogDocument(data []byte) (*CatalogDocument, error) {
	document := &CatalogDocument{}
	if err := json.Unmarshal(data, document); err != nil {
		return nil, err
	}
	if document.Version != 1 {
		return nil, fmt.Errorf("catalog version %d, this server reads 1", document.Version)
	}
	names := map[string]bool{}
	for _, entry := range document.Tools {
		if entry.Name == "" || names[entry.Name] {
			return nil, fmt.Errorf("catalog row %q is empty or repeated", entry.Name)
		}
		names[entry.Name] = true
		switch entry.Hosted {
		case CatalogControlPlane, CatalogNeedsEnclave:
		default:
			return nil, fmt.Errorf("catalog row %q is hosted %q", entry.Name, entry.Hosted)
		}
	}
	return document, nil
}

// The row by name, nil for none.
func (self *CatalogDocument) Entry(name string) *CatalogEntry {
	index := slices.IndexFunc(self.Tools, func(entry *CatalogEntry) bool { return entry.Name == name })
	if index < 0 {
		return nil
	}
	return self.Tools[index]
}

// The row as the go-sdk tool this server lists.
func (self *CatalogEntry) Tool() (*mcpsdk.Tool, error) {
	input := &jsonschema.Schema{}
	if err := json.Unmarshal(self.InputSchema, input); err != nil {
		return nil, fmt.Errorf("%s input schema: %w", self.Name, err)
	}
	openWorld := self.Annotations.OpenWorldHint
	tool := &mcpsdk.Tool{
		Name:        self.Name,
		Title:       self.Title,
		Description: self.Description,
		InputSchema: input,
		// the connectors directory requires a title and the read-only hint on
		// every tool (tools.go)
		Annotations: &mcpsdk.ToolAnnotations{
			Title:         self.Title,
			ReadOnlyHint:  self.Annotations.ReadOnlyHint,
			OpenWorldHint: &openWorld,
		},
	}
	if 0 < len(self.OutputSchema) {
		output := &jsonschema.Schema{}
		if err := json.Unmarshal(self.OutputSchema, output); err != nil {
			return nil, fmt.Errorf("%s output schema: %w", self.Name, err)
		}
		tool.OutputSchema = output
	}
	return tool, nil
}

// The answer for a row this server lists and can't serve: needs_enclave for a
// content row, not_available_yet, with its milestone on server main, for a
// control-plane row no package has registered.
func (self *CatalogDocument) answerError(entry *CatalogEntry) *jsonrpc.Error {
	data := CatalogAnswerData{Retryable: false, Tool: entry.Name}
	message := ""
	if entry.Hosted == CatalogNeedsEnclave {
		data.Answer = CatalogNeedsEnclave
		data.NextTool = self.Answers.EnclaveTool
		data.Install = self.Answers.Install
		message = self.Answers.NeedsEnclave
	} else {
		data.Answer = CatalogNotAvailableYet
		data.Milestone = entry.HostedMilestone
		message = self.Answers.NotAvailableYet
	}
	encoded, _ := json.Marshal(&data)
	return &jsonrpc.Error{Code: self.Answers.Code, Message: message, Data: encoded}
}

// ----- the gate -----

type mcpConfigYaml struct {
	Mcp struct {
		// list the whole catalog (this file's doc)
		Catalog bool `yaml:"catalog"`
	} `yaml:"mcp"`
}

var mcpCatalogListedConfig = sync.OnceValue(func() bool {
	// OPTIONAL: absent, the catalog is not listed and the server lists what
	// it did before it
	resource, err := server.Config.SimpleResource("mcp.yml")
	if err != nil {
		return false
	}
	var config mcpConfigYaml
	if err := resource.UnmarshalYamlE(&config); err != nil {
		glog.Errorf("[mcp]mcp.yml could not be parsed; the catalog is not listed. err = %s\n", err)
		return false
	}
	return config.Mcp.Catalog
})

var mcpCatalogListedOverride atomic.Pointer[bool]

// Whether the server lists the whole catalog (mcp.yml's `catalog`). The scopes
// in oauth.McpResourceScopes are those of the tools listed without it: they
// change together with this answer.
func McpCatalogListed() bool {
	if listed := mcpCatalogListedOverride.Load(); listed != nil {
		return *listed
	}
	return mcpCatalogListedConfig()
}

// Makes McpCatalogListed answer listed until the returned function restores
// it. Tests only; a server built before the call keeps its list.
func Testing_SetMcpCatalogListed(listed bool) func() {
	previous := mcpCatalogListedOverride.Swap(&listed)
	return func() {
		mcpCatalogListedOverride.Store(previous)
	}
}

// ----- control-plane handlers -----

var controlPlaneHandlers struct {
	stateLock sync.Mutex
	handlers  map[string]mcpsdk.ToolHandler
}

// Registers the handler of one of the catalog's control-plane rows, by the
// catalog's name, for the next server Routes builds; the server lists it
// with the catalog's definition, so its arguments are the catalog's input
// schema. For the packages that build a control-plane tool (buy,
// compute_balance and usage with the account's work; enclave_create,
// enclave_status and enclave_stop with the MCP enclave). Call at init.
// Panics on a name that is no control-plane row, or one taken.
func RegisterControlPlaneTool(name string, handler mcpsdk.ToolHandler) {
	entry := Catalog().Entry(name)
	if entry == nil || entry.Hosted != CatalogControlPlane {
		panic(fmt.Sprintf("mcp.RegisterControlPlaneTool %q: no control-plane row of the catalog", name))
	}
	if _, builtIn := builtInControlPlaneTools[name]; builtIn {
		panic(fmt.Sprintf("mcp.RegisterControlPlaneTool %q: this package serves it", name))
	}
	controlPlaneHandlers.stateLock.Lock()
	defer controlPlaneHandlers.stateLock.Unlock()
	if controlPlaneHandlers.handlers == nil {
		controlPlaneHandlers.handlers = map[string]mcpsdk.ToolHandler{}
	}
	if _, taken := controlPlaneHandlers.handlers[name]; taken {
		panic(fmt.Sprintf("mcp.RegisterControlPlaneTool %q: registered already", name))
	}
	controlPlaneHandlers.handlers[name] = handler
}

func registeredControlPlaneHandler(name string) mcpsdk.ToolHandler {
	controlPlaneHandlers.stateLock.Lock()
	defer controlPlaneHandlers.stateLock.Unlock()
	return controlPlaneHandlers.handlers[name]
}

// The control-plane rows this package serves itself, each registering its
// tool under the catalog's definition.
var builtInControlPlaneTools = map[string]func(mcpServer *mcpsdk.Server, tool *mcpsdk.Tool){
	"providerLocations": func(mcpServer *mcpsdk.Server, tool *mcpsdk.Tool) {
		mcpsdk.AddTool(mcpServer, tool, getProviderLocations)
	},
	"proxy_create": func(mcpServer *mcpsdk.Server, tool *mcpsdk.Tool) {
		mcpServer.AddTool(tool, proxyCreateTool)
	},
	"proxy_release": func(mcpServer *mcpsdk.Server, tool *mcpsdk.Tool) {
		mcpServer.AddTool(tool, proxyReleaseTool)
	},
}

// Lists every row of the catalog on mcpServer: this package's control-plane
// tools, those registered by name, and an answer for every other row.
func registerCatalogTools(mcpServer *mcpsdk.Server) {
	document := Catalog()
	for _, entry := range document.Tools {
		tool, err := entry.Tool()
		if err != nil {
			panic(fmt.Sprintf("[mcp]catalog row: %s", err))
		}
		if entry.Hosted == CatalogControlPlane {
			if register, builtIn := builtInControlPlaneTools[entry.Name]; builtIn {
				register(mcpServer, tool)
				continue
			}
			if handler := registeredControlPlaneHandler(entry.Name); handler != nil {
				mcpServer.AddTool(tool, handler)
				continue
			}
		}
		answer := document.answerError(entry)
		mcpServer.AddTool(tool, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			return nil, answer
		})
	}
}

// The metrics label of a catalog row: a control-plane row by its name, every
// row that needs the enclave as one label, so the label set stays small.
func catalogMetricsTool(name string) (string, bool) {
	entry := Catalog().Entry(name)
	if entry == nil {
		return "", false
	}
	if entry.Hosted == CatalogControlPlane {
		return entry.Name, true
	}
	return CatalogNeedsEnclave, true
}
