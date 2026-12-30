#!/usr/bin/env -S python3 -I -B
"""Runs sidecar-e2e.sh in throwaway Linux containers with no network, one per shard, from binaries built on this host.

  worker.py smoke|nightly|full log-directory [--shards N] [--jobs N] [--leg LEG] [--test CASE]... [--variant V] [--seed S]
"""

import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
import fcntl
import hashlib
import io
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import subprocess
import sys
import tarfile
import tempfile
import threading
import time


CONTAINER = Path(__file__).resolve().parent
SERVER = CONTAINER.parents[1]
sys.path.insert(0, str(CONTAINER.parent))
import run as runner  # noqa: E402  the plan is run.py's own, on both sides of the container
from suite_source import SuiteSource  # noqa: E402


HOST_TABLES = CONTAINER.parent / "testdata"
MODEL_BUILD = HOST_TABLES / "native_model/build.sh"
MODEL_ENVIRONMENT = "UR_SITE3_UR"
MAIL_BUILD = HOST_TABLES / "terminalmail/build.sh"
MAIL_ENVIRONMENT = "UR_S5_NATIVE_BINARY"
GO_APPS_BUILD = HOST_TABLES / "go_apps/build.sh"
GO_APPS_ENVIRONMENT = "UR_WASM1_UR"
UNLOCK_ENVIRONMENT = "UR_E2E_UNLOCK_PASSWORD"
DEFAULT_HOST_TABLE = "store5"
HOST_TABLE_WORDS = "requires binaries built with a host table"  # what a test says that was built without one
# The worker is arm64 unless UR_E2E_GOARCH names the architecture of the host that runs it.
PLATFORM = {"GOOS": "linux", "GOARCH": os.environ.get("UR_E2E_GOARCH") or "arm64", "CGO_ENABLED": "0"}
PAGE_PLATFORM = {"GOOS": "js", "GOARCH": "wasm", "CGO_ENABLED": "0"}
GO_FLAGS = "-mod=readonly -trimpath"
LINK_FLAGS = "-s -w"
# These take most of a build's time and memory, which --unoptimized trades for slower tests.
# They take -N alone. With -l their copy of a generic function (crypto/hkdf.Expand) lets an argument escape that the other
# packages keep on their stack; the linker keeps one copy for all, and a grown stack then leaves it a stale pointer.
LARGE_PACKAGES = ("sidecar", "sdk", "server/controller", "server/model", "server/monitor", "server/sidecare2e")
# A build tag whose files import a module inside a sibling checkout that the server's go.mod does not require.
NESTED_MODULES = {"sidecar_page_console": "sdk/js"}
SUITE = "./sidecare2e"
# Documents and vendored code that no test reads would only fill the worker's memory.
SIDECAR_SKIPPED = re.compile(r"\.go$|^(design|research_notes|handoff|third_party|native|skills)/|^[^/]*\.md$")
AUTHORITIES = {"{{ env:BRINGYOUR_POSTGRES_HOSTNAME }}:5432": "127.0.0.1:55432",
               "{{ env:BRINGYOUR_REDIS_HOSTNAME }}:6379": "127.0.0.1:56379"}
# The container's own Postgres, which no other process reaches and which ends with it.
STORE_ADMIN, STORE_ADMIN_PASSWORD = "postgres", "private-fixture"
FIXTURE_ENVIRONMENT = {
    "WARP_TEST_ENV_USE_PORTABLE_RESOURCES": "1",
    "WARP_TEST_ENV_ALLOW_UNMANAGED_PORTABLE_SERVICES": "1",
    "WARP_TEST_ENV_PORTABLE_ROOT": "/work/portable",
    "WARP_TEST_ENV_PORTABLE_POSTGRES_AUTHORITY": "127.0.0.1:55432",
    "WARP_TEST_ENV_PORTABLE_REDIS_AUTHORITY": "127.0.0.1:56379",
    "BRINGYOUR_POSTGRES_HOSTNAME": "127.0.0.1",
    "BRINGYOUR_REDIS_HOSTNAME": "127.0.0.1",
    # Its administrator, who makes the read-only role that a monitor signs in with.
    "STMONITOR_TEST_ADMIN_URL": f"postgres://{STORE_ADMIN}:{STORE_ADMIN_PASSWORD}@127.0.0.1:55432/postgres?sslmode=disable",
    "UR_S12_PUBLIC_SDK": "1",
    "SIDECAR_CHROMIUM": "/usr/bin/chromium-headless-shell",
    "SIDECAR_CHROMIUM_NO_SANDBOX": "1",
    "UR_WEB1_CHROMIUM_EXECUTABLE": "/usr/bin/chromium-headless-shell",
    "UR_WEB1_CHROMIUM_NODE": "/usr/local/bin/node",
    "SIDECAR_E2E_PREBUILT": "/binaries/manifest.json",
    "HOME": "/home/worker",
    "TMPDIR": "/work/tmp",
    "PATH": "/work/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/usr/lib/postgresql/18/bin",
}
STOP_SECONDS = 60
# What a site's index.html and its pages load. Its videos, documents and other languages would only fill the worker's memory.
SITE_PARTS = ("index.html", "favicon.svg", "assets", "fonts", "images")
SITE_BUNDLE, SITE_ENVIRONMENT = "site.tar", "UR_SITE_BUNDLE"
# The folder of ur.io's scripts beside the server checkout, and those a release's test runs.
RELEASE_REPOSITORY = "mmm"
RELEASE_SCRIPTS = SERVER.parent / RELEASE_REPOSITORY / "ur.io/astro/public/app"
RELEASE_SCRIPT_NAMES = ("install.sh", "uninstall.sh", "uninstall.ps1")


class Settings(argparse.Namespace):
    image = "sidecar-test-e2e-worker:2"
    memory = "9g"
    data_size = "4g"
    work_size = "3g"
    # Time a container has beyond its shard's wall to start its stores and hand over its receipts.
    margin_minutes = 10
    unoptimized = False


def say(words):
    print(f"worker: {words}", file=sys.stderr, flush=True)


def output(command, **options):
    return subprocess.run(command, check=True, stdout=subprocess.PIPE, text=True, **options).stdout


def quote(value):
    return "'" + str(value).replace("'", "'\\''") + "'"


def sha256(path):
    digest = hashlib.sha256()
    with open(path, "rb") as stream:
        while block := stream.read(1 << 20):
            digest.update(block)
    return digest.hexdigest()


NEED_VALUES = {
    "host-table": r"[a-z0-9-]+",
    "js-program": r"[A-Z][A-Z0-9_]*=[a-z][a-z0-9_/-]*",
    "module-test": r"[a-z][a-z0-9_/-]*",
    "test-binary": r"[A-Z][A-Z0-9_]*=[a-z][a-z0-9_/-]*",
    "release-ur": r"[a-z0-9-]+",
    "model-ur": r"[a-z0-9-]+",
    "mail-ur": r"[a-z0-9-]+",
    "go-ur": r"[a-z0-9-]+",
    "program": r"[A-Z][A-Z0-9_]*=[a-z][a-z0-9_/-]*",
    "source": r"[a-z][a-z0-9_/.-]*(\*\.go)?",
    "site": r"[a-z][a-z0-9_/.-]*",
    "variable": r"[A-Z][A-Z0-9_]*=.+",
    "lan-address": r"[0-9]{1,3}(\.[0-9]{1,3}){3}",
    "tun": r"/dev/net/tun",
    "cgroup": r"[a-z][a-z0-9-]*\.service",
    "unlock": r"polkit",
}


def read_needs(path=CONTAINER / "needs.tsv"):
    needs = {}
    for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        if not line.strip() or line.startswith("#"):
            continue
        name, need, value, tags = (line.split("\t") + [""])[:4]
        if (not re.fullmatch(r"Test[A-Za-z0-9]+", name) or need not in NEED_VALUES or
                not re.fullmatch(NEED_VALUES[need], value) or ".." in value.split("/")):
            raise ValueError(f"invalid need at row {number}")
        needs.setdefault(name, []).append((need, value, tags))
    return needs


def with_default_host_tables(needs, plan, qualified):
    """needs, with the store worlds' host table for every planned test whose source asks for one and whose row names none.
    The hosted form of a case with variants is a world of its own, which takes the stock table."""
    elsewhere = {name for name, variant in qualified if variant != "hosted"}
    suite, given = SuiteSource(), {}
    for name in sorted({name for phase in plan if "command" in phase for name in phase["required"]} & elsewhere):
        if all(need != "host-table" for need, _, _ in needs.get(name, [])) and HOST_TABLE_WORDS in suite.reach(name):
            given[name] = [*needs.get(name, []), ("host-table", DEFAULT_HOST_TABLE, "")]
    return {**needs, **given}


def build_site(folder, site):
    """The web site in the checkout folder site, built as it ships, in one tar of what its pages load. None where this
    host has no such checkout or its packages are not installed: its cases then report that they did not run."""
    if not (site / "node_modules").is_dir():
        say(f"{site} has no node_modules: the cases that open it will not run")
        return None
    built = folder / "site"
    done = subprocess.run(["npx", "--no-install", "vite", "build", "--outDir", str(built), "--emptyOutDir"], cwd=site,
                          text=True, check=False, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    if done.returncode:
        raise ValueError(f"the site's build failed in {site}\n{done.stdout[-6000:]}")
    with tarfile.open(folder / SITE_BUNDLE, "w") as archive:
        for name in SITE_PARTS:
            if (built / name).exists():
                archive.add(built / name, name)
    shutil.rmtree(built)
    say(f"built {SITE_BUNDLE}")
    return folder / SITE_BUNDLE


def read_inputs(path):
    """Artifacts that this host made before the campaign: exact Go test, variable, and an absolute path or a plain value."""
    inputs = {}
    for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        if not line.strip() or line.startswith("#"):
            continue
        words = line.split("\t")
        if len(words) != 3 or not re.fullmatch(r"Test[A-Za-z0-9]+", words[0]) or not re.fullmatch(r"[A-Z][A-Z0-9_]*", words[1]):
            raise ValueError(f"invalid input at row {number} of {path}")
        name, variable, value = words
        # Path drops the `/./`, so this looks for the place the variable will name.
        if value.startswith("/") and not Path(value).exists():
            raise ValueError(f"no input {value} for {name}")
        inputs.setdefault(name, {})[variable] = value
    return inputs


def checkouts(go):
    """The server module's go.mod, and each sibling checkout its replacements reach, by the folder name they use."""
    module = json.loads(output([go, "mod", "edit", "-json"], cwd=SERVER))
    paths = {"server": SERVER}
    for replacement in module.get("Replace") or []:
        if not replacement["New"].get("Version"):
            target = Path(os.path.normpath(SERVER / replacement["New"]["Path"]))
            if target.is_relative_to(SERVER.parent) and target != SERVER.parent:
                name = target.relative_to(SERVER.parent).parts[0]
                paths[name] = (SERVER.parent / name).resolve()
            else:
                raise ValueError(f"the worker cannot place the replacement {replacement['New']['Path']}")
    return module, paths


def served_checkouts(plan, needs):
    """The checkouts beside the server's that its go.mod does not name and the plan's cases read: a web site's, the one
    that holds ur.io's scripts, and that of a single file."""
    names = {RELEASE_REPOSITORY if need == "release-ur" else value.partition("/")[0] for phase in plan if "command" in phase
             for name in phase["required"] for need, value, _ in needs.get(name, []) if need in ("site", "release-ur", "source")}
    return {name: (SERVER.parent / name).resolve() for name in sorted(names) if (SERVER.parent / name).is_dir()}


def revision(path):
    """A checkout's commit, and whether its files are the commit's."""
    def git(*words):
        return output(["git", "--no-optional-locks", "-C", str(path), *words]).strip()

    return git("rev-parse", "HEAD"), "modified" if git("status", "--porcelain") else "clean"


def listed_files(path, *patterns):
    names = output(["git", "--no-optional-locks", "-C", str(path), "ls-files", "-z", "--cached", "--others",
                    "--exclude-standard", "--", *patterns])
    return [name for name in sorted(set(names.split("\0"))) if name and (path / name).is_file()]


class Build:
    """What the plan's phases run, cross-compiled once each, with the manifest the go stand-in answers from."""

    def __init__(self, go, folder, module, paths, needs, inputs=None, unoptimized=False):
        self.go, self.folder, self.module, self.paths, self.needs = go, folder, module, paths, needs
        self.given = inputs or {}
        self.go_flags = " ".join([GO_FLAGS, *(f"'-gcflags=github.com/urnetwork/{name}=-N'" for name in LARGE_PACKAGES
                                              if unoptimized)])
        self.manifest = {"go_version": output([go, "version"]).split()[2], "platform": f"linux/{PLATFORM['GOARCH']}", "go_flags": self.go_flags,
                         "link_flags": LINK_FLAGS, "tests": [], "inputs": {}}
        self.files = {}  # served name: path on this host
        self.hosts = []
        self.phase_files = {}  # phase key: the served names its shard needs
        self.sources = set()  # the single files that the cases read, as <repository>/<path>
        self.compiled = {}
        self.site = None  # the web site the cases open, once built or found missing
        self.password = None  # of the worker's account, where a case asks for it
        (folder / "go.mod.json").write_text(json.dumps(module, indent=2) + "\n")
        self.files["go.mod.json"] = folder / "go.mod.json"
        self.compile("test2json", SERVER, "build", "cmd/test2json")
        self.common = set(self.files)

    def compile(self, name, directory, *words, overlay=None, modfile=None, target=PLATFORM):
        """Runs one go build to a named file. The last word is the package, and the first the go command."""
        if name in self.compiled:
            return self.compiled[name]
        source_words = [*(["-overlay", str(overlay)] if overlay else []), *(["-modfile", str(modfile)] if modfile else [])]
        command = [self.go, words[0], *source_words, *words[1:-1], "-o", str(self.folder / name), words[-1]]
        built = self.make(name, command, directory, target)
        with (self.folder / name).open("rb") as program:
            # Go writes the archive of a package that is no program without a word, and no case could run that.
            if program.read(8) == b"!<arch>\n":
                raise ValueError(f"{name} is no program: {words[-1]} in {directory} is a library")
        for source in json.loads(overlay.read_text())["Replace"].values() if overlay else []:
            # Go passes over an overlay that names no file of the build.
            if Path(source).read_bytes() not in (self.folder / name).read_bytes():
                raise ValueError(f"{name} was built without {source}")
        return built

    def make(self, name, command, directory, target):
        """Runs the command that writes a named file of the build."""
        (self.folder / name).parent.mkdir(parents=True, exist_ok=True)
        # Go takes a folder's name from PWD, and an overlay replaces nothing under a checkout's other name.
        environment = {**os.environ, "PWD": str(directory), "GOWORK": "off", "GOFLAGS": self.go_flags, **target}
        done = subprocess.run(command, cwd=directory, env=environment, text=True, check=False,
                              stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        if done.returncode:
            raise ValueError(f"build failed: {' '.join(command)}\n{done.stdout[-6000:]}")
        say(f"built {name}")
        self.files[name] = self.folder / name
        self.compiled[name] = {"file": name, "sha256": sha256(self.folder / name)}
        return self.compiled[name]

    def test_binary(self, repository, path, tags, table=""):
        words = [path.replace("/", ".") or repository, hashlib.sha256(tags.encode()).hexdigest()[:8], table]
        return self.compile("-".join(filter(None, words)) + ".test", self.paths[repository], "test", "-c", "-vet=off",
                            f"-ldflags={LINK_FLAGS}", "-tags", tags, f"./{path}" if path else ".", overlay=self.overlay(table),
                            modfile=self.module_file(tags) if repository == "server" else None)

    def module_file(self, tags):
        """The server's go.mod with the nested modules the tags reach, and what only those modules require."""
        nested = [directory for tag, directory in NESTED_MODULES.items() if tag in tags.split(",")]
        if not nested:
            return None
        text, sums = (SERVER / "go.mod").read_text(encoding="utf-8"), (SERVER / "go.sum").read_text(encoding="utf-8").splitlines()
        required = {need["Path"] for need in self.module["Require"]}
        for directory in nested:
            repository, _, path = directory.partition("/")
            root = self.paths[repository] / path
            module = json.loads(output([self.go, "mod", "edit", "-json"], cwd=root))
            name = module["Module"]["Path"]
            text += f"\nrequire {name} v0.0.0\n\nreplace {name} => ../{directory}\n"
            for need in module["Require"]:
                if need["Path"] not in required:
                    required.add(need["Path"])
                    text += f"\nrequire {need['Path']} {need['Version']}\n"
            sums += (root / "go.sum").read_text(encoding="utf-8").splitlines()
        path = self.folder / ("-".join(directory.replace("/", ".") for directory in nested) + ".mod")
        path.write_text(text, encoding="utf-8")
        path.with_suffix(".sum").write_text("\n".join(sorted(set(sums))) + "\n", encoding="utf-8")
        return path

    def command_line(self, table=""):
        # Its file is named ur in every build: ur knows its own steps in a harness's files, and git's helper finds it, by
        # that name. The program is the folder cli/ur, for cli is a library (owner decision 1226).
        return self.compile("/".join(filter(None, [table, "ur"])), self.paths["sidecar"] / "cli", "build",
                            f"-ldflags={LINK_FLAGS}", "./ur", overlay=self.overlay(table))

    def release_command_line(self, table):
        """The `ur` a test stamps into any release of its own. Sidecar's releaseur builds it for the worker, and itself
        runs on this host."""
        name = "-".join(filter(None, ["release-ur", table]))
        if name in self.compiled:
            return self.compiled[name]
        sidecar = self.paths["sidecar"]
        command = [self.go, "run", "./sidecartest/cmd/releaseur", "-source", str(sidecar), "-output", str(self.folder / name),
                   "-goos", PLATFORM["GOOS"], "-goarch", PLATFORM["GOARCH"], "-go", self.go]
        if table:
            command += ["-replace", f"api_hosts_v1.json={HOST_TABLES / table / 'api_hosts_v1.json'}"]
        return self.make(name, command, sidecar, {})

    def model_command_line(self, table):
        """The `ur` of a desktop whose local model a case scripts, as the script beside its model builds it."""
        return self.scripted_command_line("model-ur", MODEL_BUILD, table)

    def mail_command_line(self, table):
        """The `ur` that asks a case's own DNS for its mail to the internet, as the script beside those settings builds it."""
        return self.scripted_command_line("mail-ur", MAIL_BUILD, table)

    def go_apps_command_line(self, table):
        """The `ur` that builds Go apps, with the compiler inside as a release has it."""
        return self.scripted_command_line("go-ur", GO_APPS_BUILD, table)

    def scripted_command_line(self, kind, script, table):
        name = f"{kind}-{table}/ur"
        if name in self.compiled:
            return self.compiled[name]
        # the script replaces files under the checkout's own name, so its go command must start there
        sidecar, table = self.paths["sidecar"].resolve(), HOST_TABLES / table / "api_hosts_v1.json"
        built = self.make(name, ["sh", str(script), str((self.folder / name).parent), str(sidecar), str(table), self.go],
                          sidecar / "cli", PLATFORM)
        if table.read_bytes() not in (self.folder / name).read_bytes():
            raise ValueError(f"{name} was built without {table}")
        return built

    def program(self, repository, path):
        """A program of a checkout for the worker, built in the module that holds it."""
        root = directory = self.paths[repository]
        for part in Path(path).parts:
            directory = directory / part
            if (directory / "go.mod").is_file():
                root = directory
        package = (self.paths[repository] / path).relative_to(root)
        return self.compile(f"program/{repository}/{path}", root, "build", f"-ldflags={LINK_FLAGS}", f"./{package}")

    def unlock(self):
        """What lets the worker's own account be asked for its password, which this campaign makes up: ur's root helper
        with its polkit files, and Sidecar's stand-ins for the system bus and polkit (unlock.sh). Every served name."""
        if self.password is None:
            self.password = secrets.token_hex(12)
            helper = self.paths["sidecar"] / "cli/ur-unlock"
            for name, where in (("ur-unlock", helper), ("unlockstand", self.paths["sidecar"] / "sidecartest/cmd/unlockstand")):
                self.compile(f"unlock/{name}", where, "build", f"-ldflags={LINK_FLAGS}", ".")
            for path in (helper / "network.ur.unlock.policy", helper / "network.ur.Unlock1.service", CONTAINER / "unlock.sh"):
                self.files[f"unlock/{path.name}"] = path
            self.files["unlock/password"] = self.folder / "unlock/password"
            self.files["unlock/password"].write_text(self.password + "\n", encoding="utf-8")
        return {name for name in self.files if name.startswith("unlock/")}

    def release_scripts(self):
        """ur.io's scripts, served beside the release's `ur`, where a test that installs or removes one reads them."""
        found = {name: RELEASE_SCRIPTS / name for name in RELEASE_SCRIPT_NAMES if (RELEASE_SCRIPTS / name).is_file()}
        self.files.update(found)
        return set(found)

    def overlay(self, table):
        """Puts one of the suite's host tables in the place of Sidecar's."""
        if not table:
            return None
        path = self.folder / f"{table}.overlay.json"
        path.write_text(json.dumps({"Replace": {str(self.paths["sidecar"] / "api_hosts_v1.json"):
                                                str(HOST_TABLES / table / "api_hosts_v1.json")}}))
        return path

    def page_guest(self, repository, path):
        """The page Worker's Go build, which computetest's own tests ask the go command for."""
        source = self.paths[repository] / path / "page_world.go"
        if not source.is_file():
            return set()
        if "page" not in self.manifest:
            embedded = re.search(r"//go:embed (\S+)\nvar pageWorkerSource", source.read_text(encoding="utf-8"))
            page = self.folder / "page"
            page.mkdir(exist_ok=True)
            shutil.copy(source.parent / embedded[1], page / "main.go")
            self.files["page.go.txt"] = page / "main.go"
            self.manifest["page"] = {"source": "page.go.txt",
                                     **self.compile("page.wasm", page, "build", str(page / "main.go"), target=PAGE_PLATFORM)}
        return {"page.go.txt", "page.wasm", self.node_runtime()}

    def node_runtime(self):
        """What the toolchain gives Node to run a js/wasm build, where the go stand-in's GOROOT says it is."""
        if "goroot/lib/wasm" not in self.files:
            self.files["goroot/lib/wasm"] = Path(output([self.go, "env", "GOROOT"]).strip()) / "lib/wasm"
        return "goroot/lib/wasm"

    def js_program(self, repository, path, tags):
        """A program of a checkout built for a page, which a case runs in Node or in a browser. One that is a module of its
        own (sdk/js) is built in its folder."""
        words = ["-tags", tags] if tags else []
        folder, package = self.paths[repository], f"./{path}"
        if (folder / path / "go.mod").is_file():
            folder, package = folder / path, "."
        return self.compile("-".join(filter(None, [path.replace("/", "."), tags.replace(",", ".")])) + ".wasm", folder,
                            "build", f"-ldflags={LINK_FLAGS}", *words, package, target=PAGE_PLATFORM)

    def site_bundle(self, value):
        """The web site in the folder value beside the server checkout, built on its first use. The suite has one.
        None where this host cannot build it."""
        if self.site is None:
            path = build_site(self.folder, (SERVER.parent / value).resolve())
            self.site = (value, {"file": SITE_BUNDLE, "sha256": sha256(path)} if path else None)
            if path:
                self.files[SITE_BUNDLE] = path
        if self.site[0] != value:
            raise ValueError(f"the worker serves one web site, {self.site[0]}, not {value} too")
        return self.site[1]

    def answer(self, package, import_path, directory, tags, built, table="", ur=None):
        """The manifest's entry for one `go test` command, made on its first use."""
        for entry in self.manifest["tests"]:
            if (entry["package"], entry["tags"], entry["host_table"]) == (package, tags, table):
                return entry
        self.manifest["tests"].append({"package": package, "import_path": import_path, "directory": directory, "tags": tags,
                                       "host_table": table, "only": [], "ur": ur, **built})
        return self.manifest["tests"][-1]

    def add(self, phase):
        package, tags = phase["command"][-1], phase["command"][phase["command"].index("-tags") + 1]
        path = package.removeprefix("./")
        wanted = [(name, *need) for name in phase["required"] for need in self.needs.get(name, [])]
        tables = {next((value for need, value, _ in self.needs.get(name, []) if need == "host-table"), "")
                  for name in phase["required"]}
        if len(tables) > 1:
            raise ValueError(f"one phase needs the host tables {sorted(tables)}: {' '.join(phase['required'])}")
        table = tables.pop()
        if table and table not in (entry["host_table"] for entry in self.manifest["tests"]):
            self.hosts.append((HOST_TABLES / table / "hosts").read_text(encoding="utf-8"))
        ur = self.command_line(table) if package == SUITE else None
        entry = self.answer(package, f"{self.module['Module']['Path']}/{path}", f"server/{path}", tags,
                            self.test_binary("server", path, tags, table), table, ur)
        if table:
            entry["only"] = sorted({*entry["only"], *phase["required"]})
        names = {entry["file"]} | ({ur["file"]} if ur else set())
        for name in phase["required"]:
            for variable, value in self.given.get(name, {}).items():
                names |= self.give(name, variable, value)
        for name, need, value, need_tags in wanted:
            if need == "host-table":
                continue
            if need == "site":
                bundle = self.site_bundle(value)
                if bundle:
                    names.add(bundle["file"])
                    self.manifest["inputs"].setdefault(name, {})[SITE_ENVIRONMENT] = bundle
                continue
            if need == "release-ur":
                built = self.release_command_line(value)
                self.manifest["inputs"].setdefault(name, {})["UR_E2E_RELEASE_UR"] = built
                names |= {built["file"]} | self.release_scripts()
                continue
            if need == "model-ur":
                built = self.model_command_line(value)
                self.manifest["inputs"].setdefault(name, {})[MODEL_ENVIRONMENT] = built
                names.add(built["file"])
                continue
            if need == "mail-ur":
                built = self.mail_command_line(value)
                self.manifest["inputs"].setdefault(name, {})[MAIL_ENVIRONMENT] = built
                names.add(built["file"])
                continue
            if need == "go-ur":
                built = self.go_apps_command_line(value)
                self.manifest["inputs"].setdefault(name, {})[GO_APPS_ENVIRONMENT] = built
                names.add(built["file"])
                continue
            if need == "unlock":
                # entry.sh gives the worker's account the password, and runs who asks for it
                names |= self.unlock()
                self.manifest["inputs"].setdefault(name, {})[UNLOCK_ENVIRONMENT] = {"value": self.password}
                continue
            if need == "variable":
                variable, _, text = value.partition("=")
                self.manifest["inputs"].setdefault(name, {})[variable] = {"value": text}
                continue
            if need == "lan-address":
                # entry.sh gives the shard's loopback device every address served under this folder
                served = f"lan-address/{value}"
                self.files[served] = self.folder / served
                self.files[served].parent.mkdir(exist_ok=True)
                self.files[served].write_text(value + "\n", encoding="utf-8")
                self.manifest["inputs"].setdefault(name, {})["UR_E2E_LAN_ADDRESS"] = {"value": value}
                names.add(served)
                continue
            if need == "tun":
                # entry.sh leaves the worker the right to make a tunnel device where this file is served
                served = "tun/device"
                self.files[served] = self.folder / served
                self.files[served].parent.mkdir(exist_ok=True)
                self.files[served].write_text(value + "\n", encoding="utf-8")
                names.add(served)
                continue
            if need == "cgroup":
                # entry.sh runs the worker in this unit of the shard's own cgroups and delegates it, as systemd does
                served = "cgroup/unit"
                self.files[served] = self.folder / served
                self.files[served].parent.mkdir(exist_ok=True)
                self.files[served].write_text(value + "\n", encoding="utf-8")
                names.add(served)
                continue
            if need == "source":
                repository, checkout, path = self.sibling(value)
                files = [path] if (checkout / path).is_file() else []
                if path.endswith("*.go"):
                    files = [file for file in listed_files(checkout, f":(glob){path}") if not file.endswith("_test.go")]
                if not files:
                    raise ValueError(f"{name} reads {value}, which is not in the checkout")
                self.sources.update(f"{repository}/{file}" for file in files)
                continue
            variable, _, target = value.rpartition("=")
            repository, _, target_path = self.sibling(target)
            if need == "js-program":
                built = self.js_program(repository, target_path, need_tags)
                self.manifest["inputs"].setdefault(name, {})[variable] = built
                names |= {built["file"], self.node_runtime()}
                continue
            if need == "program":
                built = self.program(repository, target_path)
                self.manifest["inputs"].setdefault(name, {})[variable] = built
                names.add(built["file"])
                continue
            built = self.test_binary(repository, target_path, need_tags)
            names.add(built["file"])
            if need == "test-binary":
                self.manifest["inputs"].setdefault(name, {})[variable] = built
            else:
                import_path = f"github.com/urnetwork/{target}"
                self.answer(import_path, import_path, target, need_tags, built)
                names |= self.page_guest(repository, target_path)
        self.phase_files[phase_key(phase)] = names

    def sibling(self, value):
        """A `<repository>/<path>` value as the repository's name, its checkout and the path inside it."""
        repository, _, path = value.partition("/")
        if repository not in self.paths:
            raise ValueError(f"no checkout holds {value}")
        return repository, self.paths[repository], path

    def give(self, name, variable, value):
        """Hands a test an artifact this host made: a file with its checksum, a folder, a place inside a folder that goes
        with it (`/made/release/./site`), or a plain value. Tests that are given one path share its copy, which none can write."""
        if not value.startswith("/"):
            self.manifest["inputs"].setdefault(name, {})[variable] = {"value": value}
            return set()
        given, _, inside = value.partition("/./")
        path = Path(given).resolve()
        served = f"inputs/{hashlib.sha256(str(path).encode()).hexdigest()[:12]}/{path.name}"
        self.files[served] = path
        self.manifest["inputs"].setdefault(name, {})[variable] = (
            {"folder": f"{served}/{inside}".rstrip("/")} if path.is_dir() else {"file": served, "sha256": sha256(path)})
        return {served}

    def shard_files(self, phases):
        names = self.common.union(*(self.phase_files[phase_key(phase)] for phase in phases if "command" in phase))
        return {name: self.files[name] for name in sorted(names)}


def local_stack_password(sidecar):
    compose = (sidecar / "local/docker-compose.yml").read_text(encoding="utf-8")
    return re.search(r"MINIO_ROOT_PASSWORD:\s*\"?([^\"\s]+)", compose)[1]


def yaml_scalar(path, name):
    return re.search(rf'^{name}:\s*"([^"]*)"', path.read_text(encoding="utf-8"), re.M)[1]


def add_bytes(archive, name, data, mode=0o644):
    entry = tarfile.TarInfo(name)
    entry.size, entry.mode, entry.mtime = len(data), mode, int(time.time())
    archive.addfile(entry, io.BytesIO(data))


def add_text(archive, name, text, mode=0o644):
    add_bytes(archive, name, text.encode(), mode)


def add_folder(archive, name, mode=0o755):
    entry = tarfile.TarInfo(name)
    entry.type, entry.mode = tarfile.DIRTYPE, mode
    archive.addfile(entry)


def executable(entry):
    entry.mode = 0o755
    return entry


def readable(entry):
    entry.mode = 0o755 if entry.isdir() or entry.mode & 0o100 else 0o644
    return entry


def write_sources(path, campaign):
    """What every shard of a campaign gets: its scripts, private fixture resources, and sources without Go code."""
    paths, module = campaign["paths"], campaign["module"]
    resources = SERVER / "local/testdata"
    database = resources / "vault/local/pg.yml"
    stores = {"POSTGRES_USER": STORE_ADMIN, "POSTGRES_PASSWORD": STORE_ADMIN_PASSWORD, "POSTGRES_DB": "postgres",
              "APP_DB_USER": yaml_scalar(database, "user"), "APP_DB_PASSWORD": yaml_scalar(database, "password"),
              "APP_DB_NAME": yaml_scalar(database, "db"), "MINIO_ROOT_USER": "sidecar-local-test",
              "MINIO_ROOT_PASSWORD": local_stack_password(paths["sidecar"])}

    with tarfile.open(path, "w") as archive:
        archive.add(CONTAINER / "entry.sh", "work/entry.sh", filter=executable)
        archive.add(CONTAINER / "go", "work/bin/go", filter=executable)
        archive.add(CONTAINER / "nc", "work/bin/nc", filter=executable)
        add_text(archive, "work/hosts", "".join([(CONTAINER / "hosts").read_text(), *campaign["build"].hosts]))
        add_text(archive, "work/stores.env", "".join(f"{name}={quote(value)}\n" for name, value in stores.items()), 0o600)
        add_text(archive, "work/fixture-env.sh", "".join(f"export {name}={quote(value)}\n"
                                                        for name, value in FIXTURE_ENVIRONMENT.items()))
        add_folder(archive, "work/portable", 0o700)
        # The checked-in synthetic resources, on this worker's stores. The maintenance role connects as the owner does.
        fixtures = {name: (resources / name).read_bytes() for name in listed_files(resources, ".")}
        fixtures["vault/local/pg_maintenance.yml"] = fixtures["vault/local/pg.yml"]
        for name, data in fixtures.items():
            for authority, address in AUTHORITIES.items():
                data = data.replace(authority.encode(), address.encode())
            add_bytes(archive, f"work/portable/{name}", data, 0o600)

        add_text(archive, "work/src/pins.tsv", "".join(f"{name}\t{revision}\t{state}\n"
                                                      for name, (revision, state) in campaign["revisions"].items()))
        for replacement in module.get("Replace") or []:
            if not replacement["New"].get("Version"):
                add_folder(archive, "work/src/" + os.path.normpath(f"server/{replacement['New']['Path']}"))
        # A test runs in its package's folder, which has no other file here when the package is only Go code.
        for directory in sorted({entry["directory"] for entry in campaign["build"].manifest["tests"]}):
            add_folder(archive, f"work/src/{directory}")
        packages = sorted({phase["command"][-1].removeprefix("./") for phase in campaign["plan"] if "command" in phase})
        for name in listed_files(SERVER, "sidecar-e2e.sh", "test-env.sh", "go.mod", "local", "sidecare2e", *packages):
            if not name.endswith(".go"):
                archive.add(SERVER / name, f"work/src/server/{name}", filter=readable)
        for name in listed_files(paths["sidecar"], "."):
            if not SIDECAR_SKIPPED.search(name):
                archive.add(paths["sidecar"] / name, f"work/src/sidecar/{name}", filter=readable)

        for name in sorted(campaign["build"].sources):
            repository, _, path = name.partition("/")
            archive.add(paths[repository] / path, f"work/src/{name}", filter=readable)


def write_input(stream, settings, campaign, shard, files):
    """One shard's input: the campaign's sources, the shard's command, and the binaries its phases run."""
    with tarfile.open(fileobj=stream, mode="w|") as archive:
        with tarfile.open(campaign["sources"]) as sources:
            for entry in sources:
                archive.addfile(entry, sources.extractfile(entry) if entry.isreg() else None)
        words = [settings.mode, "/work/fixture-env.sh", "/receipts/runs", *campaign["selection"], "--shard", shard,
                 "--seed", campaign["seed"]]
        add_text(archive, "work/run.sh", "set -u\numask 077\nmkdir -p /work/tmp\ncd /work/src/server\n"
                 f"exec bash ./sidecar-e2e.sh {' '.join(map(quote, words))}\n")
        add_text(archive, "binaries/manifest.json", json.dumps(campaign["build"].manifest, indent=2) + "\n")
        for name, path in files.items():
            archive.add(path, f"binaries/{name}", filter=lambda entry: entry if entry.issym() else readable(entry))


def network_rights(files):
    """What `docker run` needs for entry.sh to give loopback an address, or the tests a tunnel device of their own. The
    tests' own user holds no capability but NET_ADMIN over the shard's own network, which leads nowhere, beside a tunnel."""
    tun = "tun/device" in files
    rights = ["--cap-add", "NET_ADMIN"] if tun or any(name.startswith("lan-address/") for name in files) else []
    return rights + (["--device", "/dev/net/tun"] if tun else [])


def cgroup_rights(files):
    """What `docker run` needs for entry.sh to delegate a unit of the shard's own cgroups to the tests' user."""
    return ["--security-opt", "writable-cgroups=true"] if "cgroup/unit" in files else []


def sysctls(phases):
    """The kernel setting a shard's container starts with, where all its phases ask for one (run.py's SYSCTLS)."""
    wanted = {phase.get("sysctl") for phase in phases}
    return ["--sysctl", wanted.pop()] if len(wanted) == 1 and None not in wanted else []


def free_memory_percent():
    if sys.platform == "darwin":
        match = re.search(r"free percentage: ([0-9]+)%", output(["memory_pressure"]))
        return int(match[1]) if match else 0
    values = dict(re.findall(r"^(\w+):\s+([0-9]+)", Path("/proc/meminfo").read_text(), re.M))
    return 100 * int(values["MemAvailable"]) // int(values["MemTotal"])


def take_slot(settings, stopping):
    """A place among everything that starts workers on this host. The slots folder holds their number and locks."""
    while not stopping.is_set():
        if free_memory_percent() >= settings.min_free:
            if not settings.slots:
                return None
            for index in range(int((settings.slots / "slots").read_text())):
                handle = open(settings.slots / "locks" / f"slot{index}", "a+", encoding="utf-8")
                try:
                    fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except OSError:
                    handle.close()
                    continue
                handle.seek(0)
                handle.truncate()
                handle.write(f"{os.getpid()} worker.py-{settings.mode} {time.strftime('%H:%M:%S')}\n")
                handle.flush()
                return handle
        stopping.wait(3)
    return None


def run_shard(settings, campaign, index, count, stopping):
    shard = f"{index}/{count}"
    phases = runner.shard_plan(campaign["plan"], (index, count))
    files = campaign["build"].shard_files(phases)
    folder = campaign["folder"] / f"shard-{index:02d}"
    folder.mkdir()
    slot = take_slot(settings, stopping)
    if stopping.is_set():
        return {"shard": shard, "exit": None, "seconds": 0}
    name = f"sidecar-test-e2e-{campaign['folder'].name.lower()}-{index}"
    say(f"shard {shard} started in {name}")
    started = time.monotonic()
    command = [
        "docker", "run", "-i", "--name", name, "--label", f"sidecar-e2e-worker={campaign['folder'].name}", "--init",
        "--network", "none", *network_rights(files), *cgroup_rights(files), *sysctls(phases),
        "--memory", settings.memory, "--memory-swap", settings.memory,
        "--shm-size", "512m", "--ulimit", "nofile=262144:262144", "--tmpfs", f"/data:size={settings.data_size},mode=755",
        "--tmpfs", f"/work:exec,size={settings.work_size},mode=755", "--entrypoint", "/bin/bash", campaign["image"],
        "-c", "tar -xf - -C / --no-same-owner && exec /bin/bash /work/entry.sh"]
    status = None
    try:
        with (folder / "worker.log").open("wb") as log:
            process = subprocess.Popen(command, stdin=subprocess.PIPE, stdout=log, stderr=subprocess.STDOUT,
                                       start_new_session=True)
            try:
                write_input(process.stdin, settings, campaign, shard, files)
                process.stdin.close()
            except (OSError, ValueError) as error:
                # The container ends on its cut input, and this shard's phases have no result.
                say(f"shard {shard} did not get its input: {error}")
                subprocess.run(["docker", "kill", name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
            deadline = started + 60 * (runner.WALL_MINUTES[settings.mode] + settings.margin_minutes)
            while (status := process.poll()) is None:
                if stopping.wait(1) or time.monotonic() > deadline:
                    subprocess.run(["docker", "stop", "--time", str(STOP_SECONDS), name], stdout=subprocess.DEVNULL,
                                   stderr=subprocess.DEVNULL, check=False)
                    status = process.wait()
                    break
        subprocess.run(["docker", "cp", f"{name}:/receipts/.", str(folder)], stdout=subprocess.DEVNULL, check=False)
    finally:
        subprocess.run(["docker", "rm", "--force", "--volumes", name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
        if slot:
            # The driver goes on to other shards, and its line would still name it as the holder.
            slot.truncate(0)
            slot.close()
    seconds = round(time.monotonic() - started, 1)
    say(f"shard {shard} exit {status} in {seconds}s")
    return {"shard": shard, "exit": status, "seconds": seconds}


def phase_key(phase):
    return (phase["package"], tuple(phase["required"]), phase.get("variant"), phase.get("seed"))


def collect(campaign, count):
    """Every planned phase's outcome, in the plan's order. A phase its shard never reached is a failure of its own."""
    outcomes = {}
    for index in range(1, count + 1):
        for path in sorted((campaign["folder"] / f"shard-{index:02d}").glob("runs/*/results.jsonl")):
            for line in path.read_text(encoding="utf-8").splitlines():
                outcome = json.loads(line)
                key = phase_key(outcome)
                if key in outcomes:
                    raise ValueError(f"two shards ran {key}")
                outcomes[key] = {**outcome, "shard": f"{index}/{count}"}
    rows = []
    for phase in campaign["plan"]:
        outcome = outcomes.pop(phase_key(phase), None)
        if outcome is None:
            outcome = {"package": phase["package"], "required": phase["required"], "status": "no result",
                       "required_for_exit": True, "problems": ["its shard ended before this phase had a result"],
                       **{key: phase[key] for key in ("case", "leg", "variant", "seed", "chaos") if key in phase}}
        rows.append(outcome)
    if outcomes:
        raise ValueError(f"the shards ran phases outside the plan: {sorted(outcomes)}")
    return rows


def label(outcome):
    names = " ".join(outcome["required"])
    if "case" in outcome:
        return f"{outcome['case']} {outcome['variant']} seed {outcome['seed']} {names}"
    return f"{outcome['package']} {names}"


def summary(rows, shards):
    lines = []
    for status in ("fail", "no result", "not run", "pass"):
        for outcome in rows:
            if outcome["status"] == status:
                reason = "" if status == "pass" else "; ".join(outcome["problems"])[:600]
                seconds = f" {outcome['seconds']}s" if "seconds" in outcome else ""
                lines.append(f"{status.upper():9} {label(outcome)}{seconds}{': ' if reason else ''}{reason}")
    counts = Counter(outcome["status"] for outcome in rows)
    lines.append(f"{counts['pass']} phases passed, {counts['fail']} failed, {counts['not run']} not run, "
                 f"{counts['no result']} without a result, in {len(shards)} shards")
    return lines


def shard_count(plan, mode):
    """The fewest shards whose phases fit the mode's wall at their own time limits, with some for each kind of container."""
    count = len(runner.container_kinds(plan))
    while max(sum(map(runner.phase_minutes, shard)) for shard in runner.shard_plans(plan, count)) > runner.WALL_MINUTES[mode]:
        count += 1
    return count


def options_from_cli():
    parser = argparse.ArgumentParser(prog="worker.py", description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    runner.add_plan_arguments(parser)
    parser.add_argument("--shards", type=int, help="default: the fewest that fit the mode's wall at the tests' time limits")
    parser.add_argument("--jobs", type=int, default=4, help="shards that run side by side (default 4)")
    parser.add_argument("--slots", type=Path, help="a folder with a `slots` count and `locks`, shared by this host's workers")
    parser.add_argument("--min-free", type=int, default=0, help="percent of memory free before a shard may start")
    parser.add_argument("--binaries", type=Path, help="where to keep the built binaries (default: in the log directory)")
    parser.add_argument("--inputs", type=Path, help="a file of artifacts this host made for tests that need them (README.md)")
    parser.add_argument("--unoptimized", action="store_true",
                        help="build the large packages without optimization: a quicker build, and slower tests")
    parser.add_argument("--plan-only", action="store_true", help="print the shards and stop")
    for name in ("image", "memory", "data_size", "work_size"):
        parser.add_argument("--" + name.replace("_", "-"), default=getattr(Settings, name))
    settings = parser.parse_args(namespace=Settings())
    if settings.mode == "smoke" and settings.leg == "live":
        parser.error("smoke runs on the stack leg")
    if settings.jobs < 1 or (settings.shards is not None and settings.shards < 1):
        parser.error("expected at least one shard and one job")
    return settings


def main(settings):
    os.umask(0o077)
    go = os.environ.get("GO") or "go"
    module, paths = checkouts(go)
    users = runner.user_inventory(runner.USER_TESTS)
    selection, qualified = runner.test_selection(settings.mode, users)
    seed = settings.seed if settings.seed is not None else secrets.randbits(64)
    plan = runner.campaign_plan(settings, go, module["Module"]["Path"], users, selection, qualified, seed)
    if not plan:
        raise ValueError("the selection has no tests")
    count = settings.shards or shard_count(plan, settings.mode)
    if count < (kinds := len(runner.container_kinds(plan))):
        raise ValueError(f"a test of this selection needs a container of its own: give --shards {kinds} or more")
    shards = [index for index in range(1, count + 1) if runner.shard_plan(plan, (index, count))]
    if settings.plan_only:
        for index in shards:
            phases = runner.shard_plan(plan, (index, count))
            print(f"shard {index}/{count}: {sum(map(runner.phase_minutes, phases))} minutes at the limits")
            for phase in phases:
                if "command" in phase:
                    print(f"  {phase['minutes']:4} {phase.get('case', '-')} {phase.get('variant', '-')} {' '.join(phase['required'])}")
        print(f"{sum('command' in phase for phase in plan)} phases to run, "
              f"{sum('unavailable' in phase for phase in plan)} not run, seed {seed}")
        return 0

    settings.run_dir.mkdir(parents=True, exist_ok=True)
    root = settings.run_dir.resolve()
    folder = Path(tempfile.mkdtemp(prefix=f"{time.strftime('%Y%m%dT%H%M%SZ', time.gmtime())}-{settings.mode}-", dir=root))
    say(f"{settings.mode} logs in {folder}")
    image = output(["docker", "image", "inspect", "--format", "{{.Id}}", settings.image]).strip()
    needs = with_default_host_tables(read_needs(), plan, qualified)
    paths.update(served_checkouts(plan, needs))
    tips = {name: revision(path) for name, path in sorted(paths.items())}
    build_folder = settings.binaries or root / "binaries"
    build_folder.mkdir(parents=True, exist_ok=True)
    with open(build_folder / ".lock", "w", encoding="utf-8") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        build = Build(go, build_folder.resolve(), module, paths, needs,
                      read_inputs(settings.inputs) if settings.inputs else None, settings.unoptimized)
        for phase in plan:
            if "command" in phase:
                build.add(phase)
        # Another campaign may rebuild while this one runs. This one's shards all read the files its own build made.
        pinned = folder / "binaries"
        for name, path in build.files.items():
            if path.is_file() and not name.startswith("inputs/"):
                target = pinned / name
                target.parent.mkdir(parents=True, exist_ok=True)
                try:
                    os.link(path, target)
                except OSError:
                    shutil.copy2(path, target)
                build.files[name] = target
    chosen = [word for name, values in (("leg", [settings.leg]), ("test", settings.test or []), ("variant", [settings.variant]))
              for value in values if value for word in (f"--{name}", value)]
    campaign = {"folder": folder, "plan": plan, "paths": paths, "module": module, "revisions": tips,
                "build": build, "seed": str(seed), "selection": chosen, "image": image, "sources": folder / "binaries/sources.tar"}
    # Later shards start long after the first, and all of them read the sources that the binaries were built from.
    write_sources(campaign["sources"], campaign)
    changed = [name for name, path in sorted(paths.items()) if revision(path) != tips[name]]
    if changed:
        raise ValueError(f"{', '.join(changed)} changed during the build: run again")
    receipt = {"mode": settings.mode, "leg": settings.leg or "stack", "selection": chosen, "seed": str(seed),
               "started": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "image": {"name": settings.image, "id": image},
               "sources": {name: {"revision": revision, "modified": state != "clean"} for name, (revision, state) in tips.items()},
               "worker_sha256": {path.name: sha256(path) for path in sorted(CONTAINER.iterdir()) if path.is_file()},
               "prebuilt": build.manifest, "shards": []}

    stopping = threading.Event()
    for number in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM):
        signal.signal(number, lambda *_: stopping.set())
    with ThreadPoolExecutor(settings.jobs) as pool:
        results = [pool.submit(run_shard, settings, campaign, index, count, stopping) for index in shards]
        receipt["shards"] = [result.result() for result in results]
    shutil.rmtree(folder / "binaries")

    rows = collect(campaign, count)
    (folder / "results.jsonl").write_text("".join(json.dumps(row) + "\n" for row in rows), encoding="utf-8")
    lines = summary(rows, shards)
    (folder / "summary.txt").write_text("\n".join(lines) + "\n", encoding="utf-8")
    receipt["statuses"] = dict(Counter(row["status"] for row in rows))
    passed = all(shard["exit"] == 0 for shard in receipt["shards"]) and not any(
        row["required_for_exit"] and row["status"] != "pass" for row in rows)
    receipt["passed"] = passed
    (folder / "campaign.json").write_text(json.dumps(receipt, indent=2) + "\n", encoding="utf-8")
    unscheduled = sum(row["status"] == "not run" and not row["required_for_exit"] for row in rows)
    print("\n".join(line for line in lines if not line.endswith(runner.NOT_QUALIFIED)))
    if unscheduled:
        print(f"{unscheduled} variants have not qualified for the schedule: {folder}/summary.txt names them")
    say(f"{settings.mode} {'passed' if passed else 'failed'}, logs in {folder}")
    return 143 if stopping.is_set() else int(not passed)


if __name__ == "__main__":
    try:
        sys.exit(main(options_from_cli()))
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        sys.exit(f"worker: {error}")
