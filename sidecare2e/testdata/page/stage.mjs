// Stages the key origin's files for a page the suite's world serves, by the release's own step (stage.mjs in mmm's
// sidecar.ur.io), for ur.io as a protected member page:
//
//   node stage.mjs <the page's inputs> <its sidecar.wasm> <the world's host table> <a new folder>
//
// The inputs are UR_E2E_PAGE's (container/README.md): sidecar.ur.io, wasm_exec.js, either sidecar.wasm and the programs
// beside it. It prints the staged config.
import {copyFileSync, linkSync, mkdirSync, readFileSync, renameSync, rmdirSync, rmSync} from "node:fs";
import {basename, dirname, join} from "node:path";
import {pathToFileURL} from "node:url";

const [inputs, wasmPath, hostTable, output] = process.argv.slice(2);
const source = join(inputs, "sidecar.ur.io");
const {memberPrograms, stage, wholeProgram} = await import(pathToFileURL(join(source, "stage.mjs")));
const world = JSON.parse(readFileSync(join(source, "allowed-origins.json"), "utf8")).environments.main;
const programs = [...memberPrograms, wholeProgram].map((name) => join(inputs, `sidecar-${name}.wasm`));
mkdirSync(dirname(output), {recursive: true});
const staged = output + ".staged";
const config = stage(staged, wasmPath, join(inputs, "wasm_exec.js"), hostTable, "world", {environments: {world}}, programs);
// The programs go in byte for byte, half a gigabyte of them. Each is a link to its input instead of a second copy, so a
// worker's disk keeps the room that the world's stores ask for before they take a write.
for (const [input, name] of [[wasmPath, "sidecar.wasm"], ...programs.map((path) => [path, basename(path)])]) {
  const served = join(staged, "v1", name);
  rmSync(served);
  try {
    linkSync(input, served);
  } catch (error) {
    if (error.code !== "EXDEV") throw error;
    copyFileSync(input, served);
  }
}
renameSync(join(staged, "v1"), output);
rmdirSync(staged);
console.log(JSON.stringify(config));
