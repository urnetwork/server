#!/bin/sh
# Copies sidecar's rendered MCP catalog (sidecar/mcp/catalog.json, made by
# sidecar's TestMcpCatalogDocumentIsCurrent with UR_MCP_CATALOG_WRITE=1) beside
# this script, where catalog.go embeds it. Run from a monoroot that holds
# sidecar beside server, or name the file:
#   mcp/catalog_sync.sh [path/to/sidecar/mcp/catalog.json]
set -eu
here=$(cd "$(dirname "$0")" && pwd)
source=${1:-"$here/../../sidecar/mcp/catalog.json"}
cp "$source" "$here/catalog.json"
echo "copied $source"
