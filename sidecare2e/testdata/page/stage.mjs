// Stages the key origin's four files for a page the suite's world serves, by the release's own steps (stage.mjs in
// mmm's sidecar.ur.io), for ur.io as a protected member page:
//
//   node stage.mjs <the page's inputs> <its sidecar.wasm> <the world's host table> <a new folder>
//
// The inputs are UR_E2E_PAGE's (container/README.md): sidecar.ur.io, wasm_exec.js and either sidecar.wasm. It prints the
// staged config.
import {copyFileSync, mkdirSync, readFileSync, writeFileSync} from "node:fs";
import {join} from "node:path";
import {pathToFileURL} from "node:url";

const [inputs, wasmPath, hostTable, output] = process.argv.slice(2);
const source = join(inputs, "sidecar.ur.io");
const {stagedConfigOf, stagedLoader} = await import(pathToFileURL(join(source, "stage.mjs")));
const listed = JSON.parse(readFileSync(join(source, "allowed-origins.json"), "utf8")).environments.main;
const wasm = readFileSync(wasmPath);
const config = stagedConfigOf({environments: {world: {origins: listed.origins, member_device_origins: listed.origins}}},
  "world", JSON.parse(readFileSync(hostTable, "utf8")), wasm);
mkdirSync(output, {recursive: true});
copyFileSync(join(source, "v1", "index.html"), join(output, "index.html"));
writeFileSync(join(output, "loader.js"), stagedLoader(readFileSync(join(source, "v1", "loader.js"), "utf8"), config));
writeFileSync(join(output, "worker.js"), readFileSync(join(inputs, "wasm_exec.js"), "utf8") + "\n" + readFileSync(join(source, "v1", "worker.js"), "utf8"));
copyFileSync(wasmPath, join(output, "sidecar.wasm"));
console.log(JSON.stringify(config));
