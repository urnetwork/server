// The browser's files for the page host (host.mjs, worker.mjs), over a folder of the test's: a folder the person picks
// (showDirectoryPicker), and the key origin's private file system, which outlives a Worker as the browser's does. A
// file's handles follow the browser's rules that the page's code depends on: one open FileSystemSyncAccessHandle a file,
// a writable's file in place once it is closed, and a move that replaces. sdk/js/test/fake_opfs.mjs holds the rest.
import {closeSync, fstatSync, ftruncateSync, mkdirSync, openSync, readFileSync, readSync, readdirSync, renameSync, rmSync, rmdirSync, statSync, statfsSync, unlinkSync, writeFileSync, writeSync} from "node:fs";
import {join} from "node:path";

const domError = (name) => new DOMException("the browser's files: " + name, name);

// Node's error as the browser's.
function browserError(error) {
  const names = {ENOENT: "NotFoundError", ENOTDIR: "TypeMismatchError", EISDIR: "TypeMismatchError", ENOTEMPTY: "InvalidModificationError", ENOSPC: "QuotaExceededError"};
  return names[error?.code] ? domError(names[error.code]) : error;
}

// A file's bytes as the browser hands them out. Node clones no Blob that a file backs, so this one holds them.
const blobOf = (path) => new Blob([readFileSync(path)]);

const statOf = (path) => {
  try {
    return statSync(path);
  } catch (error) {
    throw browserError(error);
  }
};

function checkName(name) {
  if (typeof name !== "string" || name === "" || name === "." || name === ".." || /[/\\]/.test(name)) throw new TypeError("Name is not allowed.");
}

// The files with an open sync access handle, by path. One Worker holds the origin's at a time.
const open = new Set();

class SyncAccessHandle {
  constructor(path) {
    this.path = path;
    this.file = openSync(path, "r+");
    open.add(path);
  }
  read(buffer, {at = 0} = {}) { return readSync(this.file, buffer, 0, buffer.byteLength, at); }
  write(buffer, {at = 0} = {}) { return writeSync(this.file, buffer, 0, buffer.byteLength, at); }
  truncate(size) { ftruncateSync(this.file, size); }
  getSize() { return fstatSync(this.file).size; }
  // the test's Workers end, not its machine, so what is written stands
  flush() { fstatSync(this.file); }
  close() {
    if (this.file === null) return;
    closeSync(this.file);
    this.file = null;
    open.delete(this.path);
  }
}

export class FileHandle {
  constructor(folder, name) { Object.assign(this, {kind: "file", folder, name}); }
  get path() { return join(this.folder, this.name); }

  async getFile() {
    if (!statOf(this.path).isFile()) throw domError("TypeMismatchError");
    return blobOf(this.path);
  }

  async createSyncAccessHandle() {
    statOf(this.path);
    if (open.has(this.path)) throw domError("NoModificationAllowedError");
    return new SyncAccessHandle(this.path);
  }

  // The person's folder: the file stands once the writable is closed, and an abort leaves what was there.
  async createWritable() {
    const {path} = this;
    const aside = path + ".crswap";
    writeFileSync(aside, "");
    return {
      async write(data) { writeFileSync(aside, data instanceof Blob ? Buffer.from(await data.arrayBuffer()) : data, {flag: "a"}); },
      async close() { renameSync(aside, path); },
      async abort() { unlinkSync(aside); },
    };
  }

  // move(name), move(directory) or move(directory, name)
  async move(first, second) {
    const folder = first instanceof DirectoryHandle ? first.path : this.folder;
    const name = first instanceof DirectoryHandle ? second ?? this.name : first;
    checkName(name);
    if (open.has(this.path) || open.has(join(folder, name))) throw domError("NoModificationAllowedError");
    try {
      renameSync(this.path, join(folder, name));
    } catch (error) {
      throw browserError(error);
    }
    Object.assign(this, {folder, name});
  }
}

export class DirectoryHandle {
  constructor(path, name = "") { Object.assign(this, {kind: "directory", path, name}); }

  async getFileHandle(name, {create = false} = {}) {
    checkName(name);
    const path = join(this.path, name);
    if (create) {
      try {
        writeFileSync(path, "", {flag: "a"});
      } catch (error) {
        throw browserError(error);
      }
    }
    if (!statOf(path).isFile()) throw domError("TypeMismatchError");
    return new FileHandle(this.path, name);
  }

  async getDirectoryHandle(name, {create = false} = {}) {
    checkName(name);
    const path = join(this.path, name);
    if (create) {
      try {
        mkdirSync(path);
      } catch (error) {
        if (error.code !== "EEXIST") throw browserError(error);
      }
    }
    if (!statOf(path).isDirectory()) throw domError("TypeMismatchError");
    return new DirectoryHandle(path, name);
  }

  async removeEntry(name, {recursive = false} = {}) {
    checkName(name);
    const path = join(this.path, name);
    const directory = statOf(path).isDirectory();
    if (Array.from(open).some((held) => held === path || held.startsWith(path + "/"))) throw domError("NoModificationAllowedError");
    try {
      if (directory && recursive) rmSync(path, {recursive: true});
      else if (directory) rmdirSync(path);
      else unlinkSync(path);
    } catch (error) {
      throw browserError(error);
    }
  }

  async *values() {
    let entries;
    try {
      entries = readdirSync(this.path, {withFileTypes: true});
    } catch (error) {
      throw browserError(error);
    }
    for (const entry of entries) {
      yield entry.isDirectory() ? new DirectoryHandle(join(this.path, entry.name), entry.name) : new FileHandle(this.path, entry.name);
    }
  }

  async *entries() {
    for await (const handle of this.values()) yield [handle.name, handle];
  }
}

// The files below folder as an <input type="file" webkitdirectory> picks them, or with plain each by its name alone.
export function pick(folder, plain) {
  const picked = [];
  for (const entry of readdirSync(folder, {withFileTypes: true, recursive: true})) {
    if (!entry.isFile()) continue;
    const path = join(entry.parentPath, entry.name);
    const file = blobOf(path);
    Object.defineProperty(file, "name", {value: entry.name});
    Object.defineProperty(file, "webkitRelativePath", {value: plain ? "" : "picked" + path.slice(folder.length)});
    picked.push(file);
  }
  return picked;
}

// navigator.storage of a script at an origin whose private file system is folder. Blocked is the person's setting that
// refuses the origin its storage.
export function originStorage(folder, blocked) {
  const refuse = () => { throw domError("SecurityError"); };
  return {
    getDirectory: async () => {
      if (blocked) refuse();
      mkdirSync(folder, {recursive: true});
      return new DirectoryHandle(folder);
    },
    estimate: async () => {
      if (blocked) refuse();
      mkdirSync(folder, {recursive: true});
      const room = statfsSync(folder);
      const usage = readdirSync(folder, {withFileTypes: true, recursive: true})
        .reduce((sum, entry) => sum + (entry.isFile() ? statSync(join(entry.parentPath, entry.name), {throwIfNoEntry: false})?.size ?? 0 : 0), 0);
      return {quota: usage + room.bavail * room.bsize, usage};
    },
    persisted: async () => !blocked,
    persist: async () => !blocked,
  };
}
