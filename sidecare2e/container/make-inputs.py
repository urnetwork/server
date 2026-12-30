#!/usr/bin/env -S python3 -I -B
"""Builds what the suite's tests take from this host before a campaign, and lists it for worker.py --inputs.

  make-inputs.py OUTPUT [--part PART]... [--jobs N] [--packages MMM_CHECKOUT] [--older-git GIT_DEB] [--debian FOLDER]
                 [--powershell ARCHIVE] [--promtool FILE] [--ripgrep FILE]

OUTPUT is a new folder, or one that this command filled before. OUTPUT/inputs.tsv is the list, and OUTPUT/logs holds each
part's build. Everything is built from the checkouts beside this one, which are only read, and nothing is downloaded. GO can
name a Go wrapper. README.md, "Inputs", says what each part is.
"""

import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tarfile
import threading
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import worker  # noqa: E402  the driver's own checkouts, flags and platform
from suite_source import SuiteSource  # noqa: E402  worker puts the suite's folder in the path


LIST = "inputs.tsv"
RECIPES = worker.HOST_TABLES
HOST_TABLE = RECIPES / worker.DEFAULT_HOST_TABLE / "api_hosts_v1.json"
PINS = RECIPES / "life6-stock/workspaces.tsv"
# Debian's packages of tmux for the worker, which its image lacks, with their checksums in the archive's own index.
TMUX_PACKAGES = RECIPES / "tmux/packages.sha256"
# The parts that are made only of a file the command line names: without it no case fails, and each says what it has instead.
OLDER_GIT, RIPGREP = "older-git", "ripgrep"
OPTIONAL = (OLDER_GIT, RIPGREP)
PROMTOOL = "promtool"
# The parts that are one program of a release. testdata/<part>/release.sha256 has the checksums of the release's archive
# for the worker's platform, as its publisher gives it, and of the program in it.
RELEASED = (PROMTOOL, RIPGREP)
# Recordings that take six times the room of everything else in a pinned tree, and that no build reads.
PINS_SKIPPED = {"server": "/connect/sim-latency/"}
SITE_PACKAGES = ("astro", "react")
# What NOTICE-1 and NOTICE-2 read of each checkout, under the name its files have in the tar.
NOTICE_FILES = (
    ("skill", "skill/", (".",)),
    ("mmm", "", ("ur.io/docs/MCP.md", "ur.io/docs/OVERVIEW.md", "ur.io/docs/i18n/*MCP.md", "ur.io/docs/i18n/*OVERVIEW.md",
                 "ur.io/*/public/docs-md/*mcp.md", "ur.io/*/public/docs-md/*overview.md", "ur.io/*/public/agents.md",
                 "ur.io/*/public/llms*.txt", "ur.io/react/src/components/OauthConsent.jsx",
                 "ur.io/react/src/i18n/app/en.json")),
    ("localizations", "localizations/", ("keys/open_source_transparent.yaml",)),
    ("sidecar", "sidecar/", ("INTEGRATION.md",)),
)


class LeftOut(Exception):
    """Why a part has no rows: what this host lacks, or the build that failed."""


def say(words):
    print(f"make-inputs: {words}", file=sys.stderr, flush=True)


class Host:
    """The checkouts beside this one, this host's tools, and the folder that the parts fill."""

    def __init__(self, go, output, packages=None, git_package=None, debian=None, powershell=None, released=None):
        self.go, self.output, self.packages, self.git_package, self.debian = go, output, packages, git_package, debian
        self.powershell = powershell
        self.released = released or {}  # the file that the command line names for each of the RELEASED parts
        self.used = {}  # the checkouts that a part read, by name

    def checkout(self, name):
        path = (worker.SERVER.parent / name).resolve()
        if not (path / ".git").exists():
            raise LeftOut(f"there is no {name} checkout at {worker.SERVER.parent / name}")
        self.used[name] = path
        return path

    def tool(self, name):
        if not shutil.which(name):
            raise LeftOut(f"{name} is not installed, or not in PATH")
        return name

    def site_packages(self):
        """The mmm checkout whose ur.io packages are installed."""
        self.tool("node")
        root = self.packages or self.checkout("mmm")
        for package in SITE_PACKAGES:
            if not (root / "ur.io" / package / "node_modules").is_dir():
                raise LeftOut(f"{root / 'ur.io' / package} has no node_modules: install its packages with `npm ci` there")
        return root

    def run(self, part, command, cwd, **environment):
        """Runs one step of a part's build, with its output in the part's log."""
        path = self.output / "logs" / f"{part}.log"
        environment = {
            **os.environ, "PWD": str(cwd), "GOWORK": "off", "GOPROXY": "off", "GOTOOLCHAIN": "local",
            "GOFLAGS": f"{worker.GO_FLAGS} {os.environ.get('GOFLAGS', '')}".strip(), "GIT_LFS_SKIP_SMUDGE": "1", **environment}
        with open(path, "ab") as log:
            done = subprocess.run([str(word) for word in command], cwd=cwd, env=environment, check=False,
                                  stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT)
        if done.returncode:
            words = path.read_text(encoding="utf-8", errors="replace").strip().splitlines()[-1:]
            raise LeftOut(f"its build failed, see {path}: {' '.join(words)[-300:]}")

    def stage(self, part, recipe, *arguments, **environment):
        """Runs a stage.sh, which makes its own folder, and drops the copy that it built in."""
        folder = self.output / part
        self.run(part, ["sh", RECIPES / recipe / "stage.sh", folder, *arguments], self.output, **environment)
        shutil.rmtree(folder / "work")
        return folder


def page(host, part):
    mmm, sdk, sidecar = (host.checkout(name) for name in ("mmm", "sdk", "sidecar"))
    # sdk/js names its Sidecar module by its own place
    if (sdk.parent / "sidecar").resolve() != sidecar:
        raise LeftOut(f"the page's module takes Sidecar from {sdk.parent / 'sidecar'}, which is not {sidecar}")
    folder = host.output / part
    host.run(part, ["sh", RECIPES / "page/testbuild/build.sh", folder, mmm, sdk, sidecar, host.go], sdk / "js")
    return {"UR_E2E_PAGE": folder}


def native_host(host, part):
    sidecar, folder = host.checkout("sidecar"), host.output / part
    host.run(part, ["sh", RECIPES / "native_host/build.sh", folder, sidecar, HOST_TABLE, host.go], sidecar / "cli")
    return {"UR_SITE4_UR": folder / "ur"}


def release_policy(host, part):
    sidecar, folder = host.checkout("sidecar"), host.output / part
    host.run(part, ["sh", RECIPES / "release_policy/build.sh", folder, sidecar, HOST_TABLE, host.go], sidecar / "cli")
    return {"UR_NET3_UR": folder / "ur"}


def go_release(host, part):
    host.tool("rsync")
    folder = host.output / part
    host.run(part, ["sh", RECIPES / "due27/build.sh", folder, host.go], worker.SERVER)
    return {"UR_E2E_GO_ROOT": folder}


def agent_go_apps(host, part):
    """The files of the Go programs that WASM-14's agent writes, for the engine that runs Go apps. Each is named by the
    SHA-256 of its source, by which the case finds it: a source that was not compiled here has none."""
    sidecar, folder = host.checkout("sidecar"), host.output / part
    recipe, source, overlay = RECIPES / part, folder / "work/main.go", folder / "work/overlay.json"
    source.parent.mkdir(parents=True)
    # the program imports Sidecar's ur, so it stands in Sidecar's module, for the compiler alone
    overlay.write_text(json.dumps({"Replace": {str(sidecar / "goapptestprogram/main.go"): str(source)}}), encoding="utf-8")
    program = (recipe / "main.go").read_text(encoding="utf-8")
    for said in (recipe / "said.txt").read_text(encoding="utf-8").splitlines():
        source.write_text(program.replace("SAID", said), encoding="utf-8")
        host.run(part, [host.go, "build", "-overlay", overlay, "-tags", "ur_standin", "-buildmode", "c-shared", f"-ldflags={worker.LINK_FLAGS}",
                        "-o", folder / f"{worker.sha256(source)}.wasm", "./goapptestprogram"], sidecar,
                 GOOS="wasip1", GOARCH="wasm", CGO_ENABLED="0")
    shutil.rmtree(source.parent)
    return {"UR_WASM14_APPS": folder}


def uninstall_site(host, part):
    folder = host.stage(part, "inst20", host.checkout("mmm"), host.checkout("sdk"), host.site_packages())
    return {"UR_INST20_SITE": folder / "site"}


def journey_site(host, part):
    folder = host.stage(part, "inst20", host.checkout("mmm"), host.checkout("sdk"), host.site_packages(),
                        STAGE_PAGES="index.astro auth/apple/callback.astro")
    return {"UR_SITE1_SITE": folder / "site"}


def measured_site(host, part):
    folder = host.stage(part, "site7", host.checkout("mmm"), host.checkout("sdk"), host.site_packages())
    return {"UR_SITE7_SITE": folder / "site"}


def bot_site(host, part):
    folder = host.stage(part, "fl10", host.checkout("mmm"), host.checkout("sdk"), host.checkout("sidecar"), host.site_packages())
    return {"UR_FL10_SITE": folder / "site"}


def sign_in_page(host, part):
    auth, = (entry for entry in json.loads(HOST_TABLE.read_text(encoding="utf-8"))["hosts"] if entry.get("service") == "auth")
    folder = host.stage(part, "web1-browser", host.checkout("mmm"), host.checkout("sdk"), host.site_packages(),
                        WEB1_ISSUER=f"https://{auth['host']}:{auth['tcp']}")
    return {"UR_WEB1_CHROMIUM_STAGE": folder / "site"}


def device_page(host, part):
    folder = host.stage(part, "device-page", host.checkout("mmm"), host.checkout("sdk"), host.site_packages())
    return {"UR_E2E_DEVICE_PAGE_WALK": f"{folder}/site/./scripts/device-page-walk.mjs"}


def frontend(host, part):
    folder = host.stage(part, "frontend", *(host.checkout(name) for name in ("mmm", "sdk", "sidecar", "localizations")),
                        host.site_packages())
    # the cases look for the localizations checkout beside the site's
    return {"UR_SITE1_FRONTEND_ROOT": f"{folder}/release/./mmm"}


def notice(host, part):
    folder = host.output / part
    folder.mkdir()
    with tarfile.open(folder / "surfaces.tar", "w") as archive:
        for name, prefix, patterns in NOTICE_FILES:
            checkout = host.checkout(name)
            for pattern in patterns:
                files = worker.listed_files(checkout, pattern)
                if not files:
                    raise LeftOut(f"{checkout} has no file {pattern}")
                for file in files:
                    archive.add(checkout / file, prefix + file)
    return {"UR_NOTICE_SURFACES": folder / "surfaces.tar"}


def tmux(host, part):
    """The packages that the case unpacks in the worker, each as Debian's archive published it."""
    folder = host.output / part
    folder.mkdir()
    for line in TMUX_PACKAGES.read_text(encoding="utf-8").splitlines():
        digest, name = line.split()
        if host.debian is None or not (host.debian / name).is_file():
            raise LeftOut(f"{name} is not at hand: name the folder that holds it with --debian")
        shutil.copyfile(host.debian / name, folder / name)
        if worker.sha256(folder / name) != digest:
            raise LeftOut(f"{host.debian / name} is not the package that {TMUX_PACKAGES} names")
    return {"UR_E2E_TMUX": folder}


def pinned_tree(host, part, leg):
    """Checks out the commits that LIFE-6's leg pins, side by side under OUTPUT, in repositories of their own that borrow
    the checkouts' objects: nothing is written to a checkout, not even the entry that a worktree leaves."""
    pins = [line.split("\t")[1:] for line in PINS.read_text(encoding="utf-8").splitlines() if line.startswith(leg + "\t")]
    for name, commit in pins:
        if subprocess.run(["git", "-C", str(host.checkout(name)), "cat-file", "-e", commit + "^{commit}"], check=False,
                          stderr=subprocess.DEVNULL).returncode:
            raise LeftOut(f"{host.checkout(name)} does not hold commit {commit}, which {PINS} pins: fetch it")
    tree = host.output / part / "tree"
    for name, commit in pins:
        at = tree / name
        objects = worker.output(["git", "-C", str(host.checkout(name)), "rev-parse", "--path-format=absolute", "--git-path", "objects"])
        host.run(part, ["git", "init", "-q", "--template=", at], host.output)
        (at / ".git/objects/info").mkdir(exist_ok=True)
        (at / ".git/objects/info/alternates").write_text(objects, encoding="utf-8")
        if name in PINS_SKIPPED:
            host.run(part, ["git", "sparse-checkout", "set", "--no-cone", "/*", "!" + PINS_SKIPPED[name]], at)
        host.run(part, ["git", "checkout", "-q", "--detach", commit], at)
    return tree


def pinned_build(host, part, where, name, package, *words):
    """Builds one command of a pinned tree for the worker, with the tree's commit in it."""
    path = host.output / part / name
    host.run(part, [host.go, "build", "-buildvcs=true", f"-ldflags={worker.LINK_FLAGS}", *words, "-o", path, package], where,
             **worker.PLATFORM)
    return path


def pinned_ur(host, part, tree, *words):
    """Builds the ur of a pinned tree, whose program an older tree has in cli itself and a newer one in cli/ur."""
    commands = tree / "sidecar/cli"
    return pinned_build(host, part, commands, "ur", "./ur" if (commands / "ur").is_dir() else ".", *words)


def pinned_release(host, part, leg):
    """LIFE-6's evs and ur of one of the two releases that a rollout goes between."""
    tree, word = pinned_tree(host, part, leg), leg.upper()
    evs = pinned_build(host, part, tree / "server", "evs", "./cli/evs")
    ur = pinned_ur(host, part, tree)
    shutil.rmtree(tree)
    return {f"UR_LIFE6_EVS_{word}_BINARY": evs, f"UR_LIFE6_EVS_{word}_SHA256": worker.sha256(evs), f"UR_LIFE6_{word}_BINARY": ur}


def table_of_release(table, own):
    """A host table as an older release writes it: of each service, the requirement that release's own list asks. A ur
    refuses a list with a requirement it does not know, and no released one is ever built with a later list."""
    requirements = {row["service"]: row["requirement"] for row in own["hosts"] if "service" in row}
    return table | {"hosts": [row | {"requirement": requirements.get(row.get("service"), row["requirement"])} for row in table["hosts"]]}


def before_format(host, part):
    """LIFE-6's ur of the last commits without the enclaves feature, with the run's host table."""
    tree, overlay = pinned_tree(host, part, "before-format"), host.output / part / "overlay.json"
    own, table = tree / "sidecar/api_hosts_v1.json", host.output / part / "api_hosts_v1.json"
    table.write_text(json.dumps(table_of_release(*(json.loads(path.read_text(encoding="utf-8")) for path in (HOST_TABLE, own))), indent=2),
                     encoding="utf-8")
    overlay.write_text(json.dumps({"Replace": {str(own): str(table)}}), encoding="utf-8")
    ur = pinned_ur(host, part, tree, "-overlay", overlay)
    if table.read_bytes() not in ur.read_bytes():
        raise LeftOut(f"{ur} was built without {table}")
    shutil.rmtree(tree)
    return {"UR_LIFE6_BEFORE_FORMAT_BINARY": ur}


def powershell(host, part):
    """The PowerShell that INST-19 runs uninstall.ps1 with, unpacked from the release's own archive."""
    if not host.powershell:
        raise LeftOut("no --powershell names PowerShell's archive for the worker's platform, powershell-VERSION-linux-ARCH.tar.gz")
    folder = host.output / part
    with tarfile.open(host.powershell) as archive:
        archive.extractall(folder, filter="data")
    if not (folder / "pwsh").is_file():
        raise LeftOut(f"{host.powershell} holds no pwsh")
    # which the archive does not mark as a program
    (folder / "pwsh").chmod(0o700)
    return {"UR_E2E_PWSH": f"{folder}/./pwsh"}


def older_git(host, part):
    """The git of a distribution's package, for the laptop of a case whose devices have different ones."""
    host.tool("docker")
    folder = host.output / part
    host.run(part, ["sh", worker.CONTAINER / "older-git.sh", host.git_package, folder], host.output)
    return {"UR_E2E_OLDER_GIT": folder}


def released_program(host, part):
    """The one program that a part takes from a release: out of the release's own archive, or given by itself."""
    pins, given = RECIPES / part / "release.sha256", host.released.get(part)
    (archive_digest, archive), (digest, member) = (line.split() for line in pins.read_text(encoding="utf-8").splitlines())
    name = Path(member).name
    if given is None:
        raise LeftOut(f"no --{part} names {archive}, or the {name} in it")
    program = host.output / part / name
    program.parent.mkdir()
    if worker.sha256(given) == archive_digest:
        with tarfile.open(given) as release, open(program, "wb") as copy:
            shutil.copyfileobj(release.extractfile(member), copy)
    else:
        shutil.copyfile(given, program)
    if worker.sha256(program) != digest:
        program.unlink()
        raise LeftOut(f"{given} is neither {archive} nor the {name} in it, by the checksums in {pins}")
    program.chmod(0o755)
    return program


# Each part's builder, whether Go or Node does its work, and the variables it gives. The rows of a variable are those of
# the tests whose source reads it.
PARTS = {
    "page": (page, "go", ("UR_E2E_PAGE",)),
    "native-host": (native_host, "go", ("UR_SITE4_UR",)),
    "release-policy": (release_policy, "go", ("UR_NET3_UR",)),
    "go-release": (go_release, "go", ("UR_E2E_GO_ROOT",)),
    "wasm14": (agent_go_apps, "go", ("UR_WASM14_APPS",)),
    "life6-older": (lambda host, part: pinned_release(host, part, "older"), "go",
                    ("UR_LIFE6_EVS_OLDER_BINARY", "UR_LIFE6_EVS_OLDER_SHA256", "UR_LIFE6_OLDER_BINARY")),
    "life6-newer": (lambda host, part: pinned_release(host, part, "newer"), "go",
                    ("UR_LIFE6_EVS_NEWER_BINARY", "UR_LIFE6_EVS_NEWER_SHA256", "UR_LIFE6_NEWER_BINARY")),
    "life6-before-format": (before_format, "go", ("UR_LIFE6_BEFORE_FORMAT_BINARY",)),
    "notice": (notice, "node", ("UR_NOTICE_SURFACES",)),
    "powershell": (powershell, "node", ("UR_E2E_PWSH",)),
    "tmux": (tmux, "node", ("UR_E2E_TMUX",)),
    "inst20": (uninstall_site, "node", ("UR_INST20_SITE",)),
    "site1": (journey_site, "node", ("UR_SITE1_SITE",)),
    "site7": (measured_site, "node", ("UR_SITE7_SITE",)),
    "fl10": (bot_site, "node", ("UR_FL10_SITE",)),
    "web1": (sign_in_page, "node", ("UR_WEB1_CHROMIUM_STAGE",)),
    "device-page": (device_page, "node", ("UR_E2E_DEVICE_PAGE_WALK",)),
    "frontend": (frontend, "node", ("UR_SITE1_FRONTEND_ROOT",)),
    OLDER_GIT: (older_git, "node", ("UR_E2E_OLDER_GIT",)),
    PROMTOOL: (lambda host, part: {"URNETWORK_PROMTOOL": released_program(host, part)}, "node", ("URNETWORK_PROMTOOL",)),
    RIPGREP: (lambda host, part: {"UR_E2E_RIPGREP": released_program(host, part)}, "node", ("UR_E2E_RIPGREP",)),
}
GIVEN = {variable for _, _, variables in PARTS.values() for variable in variables}


def build(host, part, places):
    """One part's variables and their values, or None once it has said why there are none."""
    builder, kind, variables = PARTS[part]
    with places[kind]:
        started = time.monotonic()
        try:
            values = {name: str(value) for name, value in builder(host, part).items()}
        except LeftOut as error:
            say(f"{part} is left out, with {', '.join(variables)}: {error}")
            return None
        if set(values) != set(variables):
            raise ValueError(f"{part} gives {sorted(values)}, not {sorted(variables)}")
        say(f"built {part} in {(time.monotonic() - started) / 60:.1f} minutes")
        return values


def rows(values, suite):
    """A line for each test of the suite and each of the values that its source asks for."""
    return [f"{test}\t{variable}\t{values[variable]}" for test in sorted(suite.declarations) if re.fullmatch(r"Test[A-Za-z0-9]+", test)
            for variable in sorted(suite.asks(test) & set(values))]


def listed(path):
    """The values that an earlier run of this command listed."""
    return {variable: value for given in worker.read_inputs(path).values() for variable, value in given.items()}


def named(settings, part):
    """The file that the command line names for a part, with the option of the part's name."""
    return getattr(settings, part.replace("-", "_"))


def main(settings):
    os.umask(0o077)
    settings.output.mkdir(parents=True, exist_ok=True)
    output = settings.output.resolve()
    path = output / LIST
    if any(output.iterdir()) and not path.is_file():
        raise ValueError(f"{output} is neither empty nor a folder this command filled")
    chosen = settings.part or [part for part in PARTS if part not in OPTIONAL or named(settings, part)]
    # The list keeps the parts that are not built again, and is there from the start, so that a run that was cut off can
    # be repeated in the same folder.
    kept = {variable: value for variable, value in (listed(path) if path.is_file() else {}).items()
            if not any(variable in PARTS[part][2] for part in chosen)}
    path.write_text("".join(f"{line}\n" for line in rows(kept, SuiteSource())), encoding="utf-8")
    (output / "logs").mkdir(exist_ok=True)
    for part in chosen:
        shutil.rmtree(output / part, ignore_errors=True)
        (output / "logs" / f"{part}.log").unlink(missing_ok=True)

    host = Host(os.environ.get("GO") or "go", output, settings.packages and settings.packages.resolve(),
                settings.older_git and settings.older_git.resolve(), settings.debian and settings.debian.resolve(),
                settings.powershell and settings.powershell.resolve(),
                {part: named(settings, part).resolve() for part in RELEASED if named(settings, part)})
    host.checkout(worker.SERVER.name)
    places = {"go": threading.Semaphore(settings.jobs), "node": threading.Semaphore(1)}
    with ThreadPoolExecutor(len(chosen)) as pool:
        built = list(pool.map(lambda part: build(host, part, places), chosen))
    values = dict(kept)
    for given in built:
        values.update(given or {})
    with ThreadPoolExecutor() as pool:
        revisions = [f"# {name}\t{' '.join(revision)}" for name, revision in
                     zip(sorted(host.used), pool.map(worker.revision, (host.used[name] for name in sorted(host.used))))]
    lines = [f"# {Path(__file__).name} {' '.join(chosen)}, {time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())}, from", *revisions,
             *rows(values, SuiteSource())]
    path.write_text("".join(f"{line}\n" for line in lines), encoding="utf-8")
    left = [part for part, given in zip(chosen, built) if given is None]
    say(f"{len(values)} inputs in {path}" + (f"; left out: {', '.join(left)}" if left else ""))
    return int(bool(left))


def options_from_cli():
    parser = argparse.ArgumentParser(prog="make-inputs.py", description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("output", type=Path)
    parser.add_argument("--part", action="append", choices=sorted(PARTS), help="build this part alone, again; the others stay (repeatable)")
    parser.add_argument("--jobs", type=int, default=1, help="Go builds side by side (default 1). The largest packages take 11 GB "
                        "to compile, so ask for more only where GO holds compiles back. Site builds run beside them, one at a time.")
    parser.add_argument("--packages", type=Path, help="the mmm checkout whose ur.io packages are installed (default: the one beside this)")
    parser.add_argument("--older-git", type=Path, metavar="GIT_DEB", help="a distribution's git package for the worker's platform, older "
                        "than the worker's git. STORE-1 and the cases beside it give it to the laptop; without it every device has the worker's.")
    parser.add_argument("--debian", type=Path, help="a folder with the Debian packages that testdata/tmux/packages.sha256 names")
    parser.add_argument("--powershell", type=Path, help="PowerShell's archive for the worker's platform, for the part powershell, "
                        "which is left out without it: nothing is downloaded")
    parser.add_argument("--promtool", type=Path, metavar="FILE", help="promtool 3.5.0 for the worker's platform, or the Prometheus release "
                        "archive that holds it, by testdata/promtool/release.sha256. OVR-7 needs it, and reports `not run` without it.")
    parser.add_argument("--ripgrep", type=Path, metavar="FILE", help="ripgrep 15.2.0's rg for the worker's platform, or the release archive "
                        "that holds it, by testdata/ripgrep/release.sha256. FIND-3, FIND-4 and FILE-8 hold ur rg to it; without it, to the worker's.")
    settings = parser.parse_args()
    if settings.jobs < 1:
        parser.error("expected at least one job")
    for part in (OLDER_GIT, *RELEASED):
        if named(settings, part) and not named(settings, part).is_file():
            parser.error(f"there is no file at {named(settings, part)}, which --{part} names")
        if part in (settings.part or []) and not named(settings, part):
            parser.error(f"--part {part} needs --{part}")
    return settings


if __name__ == "__main__":
    try:
        sys.exit(main(options_from_cli()))
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        sys.exit(f"make-inputs: {error}")
