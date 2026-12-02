"""Execute the private integration leg after sidecar-e2e.sh attests the stores."""

from collections import Counter, defaultdict
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys


def test_selection(mode):
    inventory = Path(__file__).with_name("scheduled-tests.txt")
    selection = {}
    for line_number, line in enumerate(inventory.read_text(encoding="utf-8").splitlines(), 1):
        fields = line.partition("#")[0].split()
        if not fields:
            continue
        if len(fields) < 3:
            raise ValueError(f"incomplete test inventory row {line_number}")
        cadence, package, *tests = fields
        if (cadence not in {"nightly", "full"} or
                not re.fullmatch(r"[a-z0-9_]+(?:/[a-z0-9_]+)*", package) or
                any(not re.fullmatch(r"Test[A-Z0-9][A-Za-z0-9_]*", name) for name in tests)):
            raise ValueError(f"invalid test inventory row {line_number}")
        if cadence == "nightly" or mode == "full":
            names = selection.setdefault(package, [])
            for test in tests:
                if test in names:
                    raise ValueError(f"duplicate test inventory entry {package} {test}")
                names.append(test)
    if "sidecare2e" not in selection or len(selection) < 2:
        raise ValueError("the inventory requires E2E and Server package tests")
    return selection


def local_module(go):
    result = subprocess.run([go, "mod", "edit", "-json"], check=True, stdout=subprocess.PIPE)
    module = json.loads(result.stdout)
    server = Path.cwd()
    workspace = server.parent
    checkouts = {server}
    for replacement in module.get("Replace") or []:
        target = replacement["New"]
        if target.get("Version"):
            continue
        path = Path(target["Path"])
        absolute = Path(os.path.abspath(path))
        if not path.is_dir() or path.resolve() != absolute:
            raise ValueError(f"Go replacement must resolve to a physical checkout: {path}")
        if absolute != workspace and absolute.is_relative_to(workspace):
            checkout = workspace / absolute.relative_to(workspace).parts[0]
        else:
            checkout = absolute
        checkouts.add(checkout)
    return module["Module"]["Path"], sorted(checkouts)


def source_revisions(checkouts):
    git_path = shutil.which("git")

    def git(checkout, *args):
        result = subprocess.run([git_path, "--no-optional-locks", "-C", str(checkout), *args],
                                stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
        return result.stdout.strip() if result.returncode == 0 else None

    pin_file = Path.cwd().parent / "pins.tsv"
    archive_pins = {}
    if pin_file.is_file():
        for line in pin_file.read_text(encoding="utf-8").splitlines():
            name, _, revision = line.partition("\t")
            archive_pins[name] = revision

    revisions = {}
    for checkout in checkouts:
        receipt = {}
        if git_path and (checkout / ".git").exists():
            revision = git(checkout, "rev-parse", "--verify", "HEAD")
            if revision:
                receipt = {"revision": revision, "source": "git"}
                status = git(checkout, "status", "--porcelain")
                if status is not None:
                    receipt["modified"] = bool(status)
        else:
            revision = archive_pins.get(checkout.name, "")
            legacy_pin = checkout.with_name(checkout.name + ".pin")
            if not revision and legacy_pin.is_file():
                revision = legacy_pin.read_text(encoding="utf-8").strip()
            if re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", revision):
                receipt = {"revision": revision, "source": "archive pin"}
        revisions[os.path.relpath(checkout)] = receipt
    return revisions


def verify_events(log, package, required):
    counts = defaultdict(Counter, {None: Counter()})
    for name in required:
        counts[name] = Counter()
    problems = []
    with log.open(encoding="utf-8") as stream:
        for line_number, line in enumerate(stream, 1):
            try:
                event = json.loads(line)
            except ValueError:
                problems.append(f"invalid go test JSON at line {line_number}")
                continue
            if not isinstance(event, dict) or not isinstance(event.get("Action"), str):
                problems.append(f"invalid go test event at line {line_number}")
                continue
            action = event["Action"]
            if action not in {"start", "run", "pass", "fail", "skip"}:
                continue
            name = event.get("Test")
            if event.get("Package") != package or (name is not None and not isinstance(name, str)):
                problems.append(f"unexpected package or test at line {line_number}")
                continue
            label = name or package
            start = "start" if name is None else "run"
            previous = counts[name]
            if name is not None and counts[None] != Counter(start=1):
                problems.append(f"{label} {action} outside the package run at line {line_number}")
            if action == start:
                ordered = not previous
            else:
                ordered = action in {"pass", "fail", "skip"} and previous == Counter({start: 1})
            if not ordered:
                problems.append(f"{label} {action} out of order at line {line_number}")
            counts[name][action] += 1

    expected_parent = set(required)
    for name, outcomes in counts.items():
        label = name or package
        start = "start" if name is None else "run"
        if name is not None and name.split("/", 1)[0] not in expected_parent:
            problems.append(f"{label} was not selected")
        if outcomes != Counter({start: 1, "pass": 1}):
            problems.append(f"{label} events {dict(outcomes)}; expected one {start} and one pass")
    return counts.pop(None), counts, problems


def build_plan(mode, go, module, selection):
    plan = []
    for package, tests in selection.items():
        tags = "sidecar_pending"
        timeout = "10m"
        if package == "sidecare2e":
            tags += ",sidecar_e2e,sidecar_localstack"
            timeout = "30m" if mode == "nightly" else "2h"
        args = [go, "test", "-json", "-count=1", "-p=1", "-parallel=1", "-tags", tags,
                "-timeout", timeout, "-run", "^(" + "|".join(tests) + ")$", "./" + package]
        plan.append({"package": module + "/" + package, "required": tests,
                     "log_prefix": package.replace("/", "."), "command": args})
    return plan


def run_package(run_dir, phase):
    prefix = phase["log_prefix"]
    log = run_dir / f"{prefix}.jsonl"
    with log.open("wb") as stdout, (run_dir / f"{prefix}.stderr").open("wb") as stderr:
        result = subprocess.run(phase["command"], stdout=stdout, stderr=stderr, check=False)
    package = phase["package"]
    package_events, tests, problems = verify_events(log, package, phase["required"])
    if result.returncode:
        problems.append(f"go test exited {result.returncode}")
    # Persist empty event counts for a required test that never started.
    return {"package": package, "go_exit": result.returncode, "package_events": package_events,
            "tests": tests, "problems": problems}


def main(mode, run_dir):
    if mode not in {"nightly", "full"} or not os.environ.get("WARP_TEST_ENV_ATTESTED_ADDRS"):
        raise ValueError("run through sidecar-e2e.sh with an attested private stack")
    selection = test_selection(mode)
    go = os.environ.get("GO") or "go"
    module, checkouts = local_module(go)
    plan = build_plan(mode, go, module, selection)
    runner_files = [Path("sidecar-e2e.sh"), Path(__file__), Path(__file__).with_name("scheduled-tests.txt")]
    runner_hashes = {os.path.relpath(path): hashlib.sha256(path.read_bytes()).hexdigest() for path in runner_files}
    receipt = {
        "mode": mode,
        "go_version": subprocess.check_output([go, "version"], text=True).strip(),
        "go_flags": os.environ["GOFLAGS"],
        "go_work": os.environ["GOWORK"],
        "sources": source_revisions(checkouts),
        "runner_sha256": runner_hashes,
        "phases": plan,
    }
    (run_dir / "plan.json").write_text(json.dumps(receipt, indent=2) + "\n", encoding="utf-8")
    failures = 0
    with (run_dir / "results.jsonl").open("w", encoding="utf-8") as results:
        for phase in plan:
            print(f"Running {phase['package']}", flush=True)
            outcome = run_package(run_dir, phase)
            results.write(json.dumps(outcome) + "\n")
            results.flush()
            if outcome["problems"]:
                failures += 1
                for issue in outcome["problems"]:
                    print(f"{phase['package']}: {issue}", flush=True)
        print(f"{len(plan) - failures}/{len(plan)} packages passed their selected tests")
    return int(failures != 0)


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1], Path(sys.argv[2])))
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        sys.exit(f"sidecar-e2e: {error}")
