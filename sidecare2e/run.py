"""Execute the private integration leg after sidecar-e2e.sh attests the stores."""

import argparse
from collections import Counter, defaultdict, deque
import ctypes
import hashlib
import heapq
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import subprocess
import sys
import time
from typing import NamedTuple


SCHEDULED_TESTS = Path(__file__).with_name("scheduled-tests.txt")
USER_TESTS = Path(__file__).with_name("user-tests.tsv")
USER_BUILD_TAGS = ("sidecar_pending", "sidecar_e2e", "sidecar_localstack", "sidecar_testhooks")
# It adds the stock `ur` devices to the suite. Every user case is written and qualified in a build that has them, so the
# scheduled one has them too, whether or not the case's row names the tag.
NATIVE_BUILD_TAG = "sidecar_native_s5"
SEED_LIMIT = 2 ** 64
NOT_QUALIFIED = "stack variant has not qualified for the schedule"
# A test whose container must start with a kernel setting that nothing inside may change. It gets a shard of its own, since
# the other tests want the usual setting.
SYSCTLS = {"TestE2eUserNet7TunStrict": "net.ipv4.conf.all.rp_filter=1"}
# These read the release's texts, or the module files and binaries it is built from, and call no service, so faults would
# have nothing to cut: `full` runs them once, without. So do those that run the release's own tests and generators over a
# copy of its source (CACHE-2, SCOPE-13), or open its built pages as a visitor (FL-10).
WITHOUT_FAULTS = frozenset(("TestE2eUserTee14", "TestE2eUserPick2Strings", "TestE2eUserMerge4", "TestE2eUserTeep10AppStrings",
                            "TestE2eUserCache2", "TestE2eUserScope13", "TestE2eUserFl10"))
# The walls sidecar-e2e.sh puts around one shard.
WALL_MINUTES = {"smoke": 60, "nightly": 90, "full": 240}
# The suite's own tests run in groups, so that one that hangs costs no other group its result, each test within the time
# INTEGRATION.md 10.3 gives one.
SUITE_GROUP_TESTS = 6
SUITE_TEST_MINUTES = 10
# What go test gives a user case past its bound (INTEGRATION.md 10.3, check 9), so that a case that waits for something
# that never comes ends at its own bound and says what it waited for, where go test's limit only prints goroutines.
LAST_WORDS_MINUTES = 2
# Names the manifest of the binaries that answer for `go test` where the worker has no Go toolchain.
PREBUILT_MANIFEST_ENV = "SIDECAR_E2E_PREBUILT"
# linux/prctl.h: an orphan below this process gets it for a parent, not the container's first process.
PR_SET_CHILD_SUBREAPER = 36


class UserTest(NamedTuple):
    case: str
    name: str
    priority: str
    smoke: str
    stack: list[str]
    live: str


def user_inventory(path):
    tests = {}
    case_ids = set()
    for line_number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        if not line.strip() or line.startswith("#"):
            continue
        fields = line.split("\t")
        if len(fields) != 6:
            raise ValueError(f"invalid user test row {line_number}")
        case, name, priority, smoke, stack, live = fields
        variants = stack.split(",")
        if (not re.fullmatch(r"[A-Z]+-[1-9][0-9]*", case) or
                not re.fullmatch(r"TestE2eUser[A-Z][A-Za-z0-9]*", name) or
                priority not in {"P0", "P1", "P2"} or smoke not in ["-", *variants] or
                len(variants) != len(set(variants)) or
                any(not re.fullmatch(r"[a-z][a-z0-9-]*", variant) for variant in variants) or
                not live or case in case_ids or name in tests):
            raise ValueError(f"invalid or duplicate user test row {line_number}")
        case_ids.add(case)
        tests[name] = UserTest(case, name, priority, smoke, variants, live)
    return tests


def planned_test(users, name):
    """The planned case a test belongs to: its own row, or the case whose test name it extends (an Also case)."""
    if name in users:
        return users[name]
    cases = [case for case in users if name.startswith(case) and name[len(case)].isupper()]
    return users[max(cases, key=len)] if cases else None


def test_selection(mode, users):
    selection = {}
    qualified = {}
    rows = set()
    scheduled = {}
    for line_number, line in enumerate(SCHEDULED_TESTS.read_text(encoding="utf-8").splitlines(), 1):
        fields = line.partition("#")[0].split()
        if not fields:
            continue
        if len(fields) < 5:
            raise ValueError(f"incomplete test inventory row {line_number}")
        # A merge that keeps both sides' rows can keep one twice. An exact repeat says nothing new, and any other is an error.
        if tuple(fields) in rows:
            continue
        rows.add(tuple(fields))
        cadence, leg, variant, package, *tests = fields
        extra_tags = ()
        # The suite's own tests that hold a fault or a hook exist only in the build that user phases get.
        hooked = cadence != "user" and package == "sidecare2e" and tests[-1] == "tags=sidecar_testhooks"
        if hooked:
            tests.pop()
        if cadence == "user" and tests[-1].startswith("tags="):
            extra_tags = tuple(tests.pop().removeprefix("tags=").split(","))
            if (not tests or len(extra_tags) != len(set(extra_tags)) or
                    any(not re.fullmatch(r"sidecar_[a-z][a-z0-9_]*", tag) for tag in extra_tags)):
                raise ValueError(f"invalid user build tags at row {line_number}")
            # A row that names a tag every user phase has says nothing new.
            extra_tags = tuple(tag for tag in extra_tags if tag not in (*USER_BUILD_TAGS, NATIVE_BUILD_TAG))
        if (leg != "stack" or not tests or not re.fullmatch(r"[a-z0-9_]+(?:/[a-z0-9_]+)*", package) or
                any(not re.fullmatch(r"Test[A-Z0-9][A-Za-z0-9_]*", name) for name in tests)):
            raise ValueError(f"invalid test inventory row {line_number}")
        if cadence == "user":
            for test in tests:
                key = (test, variant)
                planned = planned_test(users, test)
                # An Also case with a test of its own has one where it needs another world than its case's variants give.
                variants = [] if planned is None else planned.stack if test in users else {name for user in users.values() for name in user.stack}
                if package != "sidecare2e" or variant not in variants:
                    raise ValueError(f"invalid user qualifier at row {line_number}: {test} {variant}")
                # Two lanes can each write a phase's row, and a merge keeps both. They are one where they ask for one build.
                if set(qualified.setdefault(key, extra_tags)) != set(extra_tags):
                    raise ValueError(f"two builds of one user qualifier at row {line_number}: {test} {variant}")
            continue
        if cadence not in {"nightly", "full"} or variant != "-" or any(name.startswith("TestE2eUser") for name in tests):
            raise ValueError(f"invalid test inventory row {line_number}")
        for test in tests:
            # A merge also keeps the older version of a row that has since gained tests, or the test hooks they need.
            earlier_cadence, earlier_hooked = scheduled.get((package, test), (cadence, False))
            if earlier_cadence != cadence:
                raise ValueError(f"{package} {test} is listed as both nightly and full")
            scheduled[(package, test)] = (cadence, hooked or earlier_hooked)
    for (package, test), (cadence, hooked) in scheduled.items():
        if mode in ("full", cadence):
            selection.setdefault((package, hooked), []).append(test)
    if mode != "smoke" and (("sidecare2e", False) not in selection or len(selection) < 2):
        raise ValueError("the inventory requires E2E and Server package tests")
    return selection, qualified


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
            name, revision, state = (line + "\t\t").split("\t")[:3]
            archive_pins[name] = (revision, state)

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
            revision, state = archive_pins.get(checkout.name, ("", ""))
            legacy_pin = checkout.with_name(checkout.name + ".pin")
            if not revision and legacy_pin.is_file():
                revision = legacy_pin.read_text(encoding="utf-8").strip()
            if re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", revision):
                receipt = {"revision": revision, "source": "archive pin"}
                if state:
                    receipt["modified"] = state != "clean"
        revisions[os.path.relpath(checkout)] = receipt
    return revisions


def source_tips(sources):
    """Every checkout's tip in one line, which a user case's close writes into its replay record (INTEGRATION.md 10.3)."""
    return " ".join("{}@{}{}".format(Path(path).resolve().name, receipt.get("revision", "unknown"),
                                     "+modified" if receipt.get("modified") else "")
                    for path, receipt in sorted(sources.items()))


def unique_json_object(pairs):
    result = dict(pairs)
    if len(result) != len(pairs):
        raise ValueError("duplicate JSON key")
    return result


def verify_events(log, package, required, qualification=None, bound_minutes=None):
    counts = defaultdict(Counter, {None: Counter()})
    for name in required:
        counts[name] = Counter()
    problems = []
    qualifications = []
    last_words, errors, details = defaultdict(lambda: deque(maxlen=3)), defaultdict(list), defaultdict(lambda: deque(maxlen=2))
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
            if action == "output":
                words = re.match(r"(?:\s+[^\s:]+\.go:\d+: |(?=panic: ))(?!SIDECAR_E2E_)(.*)", str(event.get("Output", "")))
                if words:
                    last_words[event.get("Test")].append(words[1])
                    # Go marks a failed assertion as an error, among the lines a test's fixtures log as they close.
                    if event.get("OutputType") == "error" or words[1].startswith("panic: "):
                        errors[event.get("Test")].append(words[1])
                    # A case that runs itself again in a process of its own reports that one's output inside its error.
                    elif event.get("OutputType") == "error-continue":
                        details[event.get("Test")].append(words[1])
            if action == "output" and qualification is not None:
                output = event.get("Output", "")
                marker = (re.fullmatch(r"\s*(?:[^\s:]+\.go:\d+:\s+)?SIDECAR_E2E_QUALIFICATION(?:[ \t]+(.*))?\s*", output)
                          if isinstance(output, str) else None)
                if marker:
                    try:
                        observed = json.loads(marker[1] or "", object_pairs_hook=unique_json_object)
                    except ValueError:
                        observed = None
                    name = event.get("Test")
                    matches = isinstance(observed, dict) and all(
                        observed.get(key) == value for key, value in qualification.items())
                    if matches:
                        faults = observed.get("faults")
                        matches = (type(observed.get("chaos")) is bool and type(faults) is int and
                                   (faults > 0 if qualification["chaos"] else faults == 0))
                    if (event.get("Package") != package or name != required[0] or
                            counts[None] != Counter(start=1) or counts[required[0]] != Counter(run=1) or
                            not matches):
                        problems.append(f"invalid user variant qualification at line {line_number}")
                    else:
                        qualifications.append(observed)
            if action not in {"start", "run", "pass", "fail", "skip"}:
                continue
            name = event.get("Test")
            if event.get("Package") != package or (name is not None and not isinstance(name, str)):
                problems.append(f"unexpected package or test at line {line_number}")
                continue
            if qualifications and name and name.startswith(required[0] + "/"):
                problems.append(f"{name} {action} after user variant qualification at line {line_number}")
            label = name or package
            start = "start" if name is None else "run"
            previous = counts[name]
            if name is not None and counts[None] != Counter(start=1):
                problems.append(f"{label} {action} outside the package run at line {line_number}")
            if name is not None and "/" in name:
                parent = name.rsplit("/", 1)[0]
                if counts[parent] != Counter(run=1):
                    problems.append(f"{label} {action} outside the parent test run at line {line_number}")
            if action == start:
                ordered = not previous
            else:
                ordered = action in {"pass", "fail", "skip"} and previous == Counter({start: 1})
            if not ordered:
                problems.append(f"{label} {action} out of order at line {line_number}")
            counts[name][action] += 1
            if action == "pass" and name == required[0] and bound_minutes and event.get("Elapsed", 0) > 60 * bound_minutes:
                problems.append(f"{name} took {event['Elapsed']:.0f} seconds, past its bound of {bound_minutes} minutes")
            if action in {"fail", "skip"} and name in last_words:
                said = [*errors[name][:3], *details[name]] if name in errors else last_words[name]
                problems.append(f"{name} {'failed' if action == 'fail' else 'skipped'}: {' | '.join(said)}")

    expected_parent = set(required)
    for name, outcomes in counts.items():
        label = name or package
        start = "start" if name is None else "run"
        if name is not None and name.split("/", 1)[0] not in expected_parent:
            problems.append(f"{label} was not selected")
        if outcomes != Counter({start: 1, "pass": 1}):
            problems.append(f"{label} events {dict(outcomes)}; expected one {start} and one pass")
    if qualification is not None and len(qualifications) != 1:
        problems.append(f"expected one matching user variant qualification, got {len(qualifications)}")
    observed = qualifications[0] if qualifications and not problems else None
    return counts.pop(None), counts, problems, observed


def package_phase(go, module, package, tests, tags, minutes, log_prefix):
    args = [go, "test", "-json", "-count=1", "-p=1", "-parallel=1", "-tags", tags,
            "-timeout", f"{minutes}m", "-run", "^(" + "|".join(tests) + ")$", "./" + package]
    return {"package": module + "/" + package, "required": tests, "minutes": minutes,
            "log_prefix": log_prefix, "command": args}


PLAIN_WORLD = ("", False, False)


def test_worlds(path=Path(__file__).resolve().parent / "container/needs.tsv"):
    """What a test's phase shares with no test that differs in it, for each that asks for something: the host table that its
    binary is built with, whether its container's account can be asked for a password, and whether its `ur` asks a case's own
    DNS for its mail. One process has one `ur`, and that one finds no mail without the case's DNS."""
    worlds = defaultdict(lambda: list(PLAIN_WORLD))
    for line in path.read_text(encoding="utf-8").splitlines():
        name, need, value = (line.partition("#")[0].split("\t") + ["", "", ""])[:3]
        if need == "host-table":
            worlds[name][0] = value
        if need == "unlock":
            worlds[name][1] = True
        if need == "mail-ur":
            worlds[name][2] = True
    return {name: tuple(world) for name, world in worlds.items()}


def suite_groups(tests, worlds):
    """The suite's own tests in the groups they run in, each of one world."""
    by_world = {}
    for test in tests:
        by_world.setdefault(worlds.get(test, PLAIN_WORLD), []).append(test)
    return [group[start:start + SUITE_GROUP_TESTS] for group in by_world.values() for start in range(0, len(group), SUITE_GROUP_TESTS)]


def package_plan(go, module, selection, seed):
    plan = []
    for (package, hooked), tests in selection.items():
        tags = "sidecar_pending"
        prefix = package.replace("/", ".")
        groups = [(prefix, 10, tests)]
        if package == "sidecare2e":
            tags += ",sidecar_e2e,sidecar_localstack"
            if hooked:
                tags = ",".join((*USER_BUILD_TAGS, NATIVE_BUILD_TAG))
                prefix += ".testhooks"
            groups = [(f"{prefix}.{number}", SUITE_TEST_MINUTES * len(chunk), chunk)
                      for number, chunk in enumerate(suite_groups(tests, test_worlds()), 1)]
        for log_prefix, minutes, group in groups:
            phase = package_phase(go, module, package, group, tags, minutes, log_prefix)
            phase["environment"] = {"SIDECAR_E2E_SEED": str(seed)}
            plan.append(phase)
    return plan


def user_plan(options, go, module, users, qualified, base_seed):
    plan = []
    leg = options.leg or "stack"
    explicit = options.mode == "smoke" or any((options.leg, options.test, options.variant))
    chaos = options.mode == "full" and leg == "stack"
    seeds = [(base_seed + offset) % SEED_LIMIT for offset in range(3 if chaos else 1)]
    # A case's own test covers its inventory row. A further test of the case has only the variants it qualified on.
    further = {}
    for name, variant in qualified:
        if name not in users:
            planned = planned_test(users, name)
            further.setdefault(name, planned._replace(name=name, smoke="-", stack=[], live="-")).stack.append(variant)
    for test in sorted([*users.values(), *further.values()], key=lambda test: test.priority):
        if options.test and not {test.case, test.name} & set(options.test):
            continue
        variants = test.stack
        if leg == "live":
            variants = [] if test.live == "-" else [test.live]
        if options.mode == "smoke":
            variants = [] if test.smoke == "-" else [test.smoke]
        for variant in variants:
            if options.variant and variant != options.variant:
                continue
            qualifier = (test.name, variant)
            available = leg == "stack" and qualifier in qualified
            minutes = 5 if test.priority == "P0" else 10
            faults = chaos and test.name not in WITHOUT_FAULTS
            for seed in seeds if faults else seeds[:1]:
                phase = {"package": module + "/sidecare2e", "required": [test.name], "minutes": minutes,
                         "case": test.case, "leg": leg, "variant": variant, "seed": str(seed), "chaos": faults,
                         "required_for_exit": available or explicit}
                if available:
                    prefix = f"user.{test.name}.{variant}.{seed}"
                    tags = ",".join(dict.fromkeys((*USER_BUILD_TAGS, NATIVE_BUILD_TAG, *qualified[qualifier])))
                    phase.update(package_phase(go, module, "sidecare2e", [test.name], tags, minutes + LAST_WORDS_MINUTES, prefix))
                    phase["minutes"] = minutes
                    phase["environment"] = {"SIDECAR_E2E_LEG": leg, "SIDECAR_E2E_VARIANT": variant,
                                            "SIDECAR_E2E_SEED": str(seed), "SIDECAR_E2E_CHAOS": "1" if faults else "0"}
                    if test.name in SYSCTLS:
                        phase["sysctl"] = SYSCTLS[test.name]
                else:
                    phase["unavailable"] = ("requires the live runner" if leg == "live" else
                                            NOT_QUALIFIED)
                plan.append(phase)
    return plan


def campaign_plan(options, go, module, users, selection, qualified, seed):
    plan = []
    if not (options.leg or options.variant):
        if options.test:
            named = {row: [test for test in tests if test in options.test] for row, tests in selection.items()}
            selection = {row: tests for row, tests in named.items() if tests}
        plan = package_plan(go, module, selection, seed)
    plan += user_plan(options, go, module, users, qualified, seed)
    planned = {name for phase in plan for name in (phase.get("case"), *phase["required"])}
    if missing := [name for name in options.test or [] if name not in planned]:
        raise ValueError(f"no phase of this selection is named {', '.join(missing)}")
    worlds = test_worlds()
    for phase in plan:
        if any(worlds.get(name, PLAIN_WORLD)[1] for name in phase["required"]):
            phase["unlock"] = True
    return plan


def phase_minutes(phase):
    # A phase that cannot run is only reported, so it takes none of a shard's time.
    return 0 if "unavailable" in phase else phase["minutes"]


def container_kind(phase):
    """What a phase's container starts with and the others' lack: a kernel setting, or an account with a password and who asks
    for it. Empty for most."""
    return phase.get("sysctl") or ("unlock" if phase.get("unlock") else "")


def container_kinds(plan):
    return sorted({container_kind(phase) for phase in plan})


def shard_plans(plan, count):
    """Every shard of a plan that is cut into so many, in their order."""
    kinds = container_kinds(plan)
    if 1 < len(kinds) <= count:
        # Each kind of container takes shards of its own, one more wherever a shard would last longest.
        by_kind = {kind: [phase for phase in plan if container_kind(phase) == kind] for kind in kinds}
        minutes, shards = {kind: sum(map(phase_minutes, by_kind[kind])) for kind in kinds}, dict.fromkeys(kinds, 1)
        for _ in range(count - len(kinds)):
            shards[max(kinds, key=lambda kind: minutes[kind] / shards[kind])] += 1
        return [shard for kind in kinds for shard in shard_plans(by_kind[kind], shards[kind])]
    if count == 1 or not plan:
        return [plan] + [[] for _ in range(count - 1)]
    loads = [(0, slot) for slot in range(min(count, len(plan)))]
    selected = [[] for _ in range(count)]
    # Distribute the longest phases first and preserve execution order within a shard.
    for position in sorted(range(len(plan)), key=lambda position: -phase_minutes(plan[position])):
        load, slot = loads[0]
        heapq.heapreplace(loads, (load + phase_minutes(plan[position]), slot))
        selected[slot].append(position)
    return [[plan[position] for position in sorted(positions)] for positions in selected]


def shard_plan(plan, shard):
    index, count = shard
    return shard_plans(plan, count)[index - 1]


def adopt_orphans():
    """Keep whatever a phase leaves running below this process, where end_left_processes finds it. Linux alone can."""
    if sys.platform != "linux":
        return
    libc = ctypes.CDLL(None, use_errno=True)
    if libc.prctl(PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0):
        raise OSError(ctypes.get_errno(), "adopt what the phases leave running")


def processes_below(root):
    """The command line of each process that descends from root and still runs, by pid."""
    parents, ended = {}, set()
    for stat in Path("/proc").glob("[0-9]*/stat"):
        try:
            state, parent = stat.read_text(encoding="utf-8", errors="replace").rpartition(")")[2].split()[:2]
        except (FileNotFoundError, ProcessLookupError):
            continue
        parents[int(stat.parent.name)] = int(parent)
        if state in "ZX":
            ended.add(int(stat.parent.name))
    commands = {}
    for pid in parents:
        above = parents[pid]
        while above in parents and above != root:
            above = parents[above]
        if above != root or pid in ended:
            continue
        try:
            command = Path(f"/proc/{pid}/cmdline").read_bytes()
        except (FileNotFoundError, ProcessLookupError):
            continue
        commands[pid] = command.replace(b"\0", b" ").decode("utf-8", "replace").strip()
    return commands


def end_left_processes():
    """End what the phase before left running, and name it. A test binary that go's own timeout ends runs no cleanup, so
    the daemons of its case would go on beside the next cases, whose closes then find files that are not theirs."""
    if sys.platform != "linux":
        return []
    left = {}
    while True:
        for pid, command in processes_below(os.getpid()).items():
            left.setdefault(pid, command)
            try:
                os.kill(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        try:
            # what it had started in turn comes to this process as it ends
            os.waitpid(-1, 0)
        except ChildProcessError:
            return [left[pid] for pid in sorted(left)]


def run_package(run_dir, phase, tips):
    prefix = phase["log_prefix"]
    log = run_dir / f"{prefix}.jsonl"
    env = {**os.environ, "SIDECAR_E2E_TIPS": tips, **phase.get("environment", {})}
    started = time.monotonic()
    with log.open("wb") as stdout, (run_dir / f"{prefix}.stderr").open("wb") as stderr:
        result = subprocess.run(phase["command"], stdout=stdout, stderr=stderr, check=False, env=env)
    seconds = round(time.monotonic() - started, 1)
    left = end_left_processes()
    package = phase["package"]
    qualification = None
    if "case" in phase:
        qualification = {key: phase[key] for key in ("case", "leg", "variant", "seed", "chaos")}
    package_events, tests, problems, observed = verify_events(log, package, phase["required"], qualification,
                                                              phase.get("minutes") if "case" in phase else None)
    if result.returncode:
        problems.append(f"go test exited {result.returncode}")
    status = "fail" if problems else "pass"
    if not result.returncode and (any(events["skip"] for events in tests.values()) or
                                  any(not tests[name] for name in phase["required"])):
        status = "not run"
    # Persist empty event counts for a required test that never started.
    outcome = {"package": package, "status": status, "seconds": seconds, "go_exit": result.returncode, "package_events": package_events,
               "tests": tests, "problems": problems}
    if left:
        outcome["left_running"] = left
    if status == "pass" and observed is not None:
        outcome["qualification"] = {key: observed[key] for key in (*qualification, "faults")}
    return outcome


def shard_value(value):
    match = re.fullmatch(r"([1-9][0-9]*)/([1-9][0-9]*)", value)
    if match:
        index, count = map(int, match.groups())
        if index <= count:
            return index, count
    raise argparse.ArgumentTypeError("expected i/n with 1 <= i <= n")


def seed_value(value):
    if re.fullmatch(r"[0-9]{1,20}", value) and int(value) < SEED_LIMIT:
        return int(value)
    raise argparse.ArgumentTypeError("expected an unsigned 64-bit decimal seed")


def add_plan_arguments(parser):
    parser.add_argument("mode", choices=tuple(WALL_MINUTES))
    parser.add_argument("run_dir", type=Path, metavar="log-directory")
    parser.add_argument("--leg", choices=("stack", "live"), help="select planned user cases by leg")
    parser.add_argument("--test", action="append",
                        help="a user case ID, or the exact Go test name of a case or of a package row; repeat it to name more")
    parser.add_argument("--variant", help="one variant of the selected user leg")
    parser.add_argument("--seed", type=seed_value, help="base seed shared by the shards of a run")


def options_from_cli():
    parser = argparse.ArgumentParser(
        prog="sidecar-e2e.sh",
        usage="%(prog)s {smoke,nightly,full} private-environment.sh log-directory [options]",
    )
    add_plan_arguments(parser)
    parser.add_argument("--shard", type=shard_value, default=(1, 1), metavar="i/n")
    options = parser.parse_args()
    if options.mode == "smoke" and options.leg == "live":
        parser.error("smoke runs on the stack leg")
    return options


def main(options):
    if not os.environ.get("WARP_TEST_ENV_ATTESTED_ADDRS"):
        raise ValueError("run through sidecar-e2e.sh with an attested private stack")
    users = user_inventory(USER_TESTS)
    selection, qualified = test_selection(options.mode, users)
    go = os.environ.get("GO") or "go"
    module, checkouts = local_module(go)
    seed = options.seed if options.seed is not None else secrets.randbits(64)
    plan = shard_plan(campaign_plan(options, go, module, users, selection, qualified, seed), options.shard)
    if not plan:
        raise ValueError("the selected shard has no tests")
    run_dir = options.run_dir
    adopt_orphans()
    sources = source_revisions(checkouts)
    runner_files = [Path("sidecar-e2e.sh"), Path(__file__), SCHEDULED_TESTS, USER_TESTS]
    runner_hashes = {os.path.relpath(path): hashlib.sha256(path.read_bytes()).hexdigest() for path in runner_files}
    receipt = {
        "mode": options.mode,
        "leg": options.leg or "stack",
        "shard": "{}/{}".format(*options.shard),
        "seed": str(seed),
        "go_version": subprocess.check_output([go, "version"], text=True).strip(),
        "go_flags": os.environ["GOFLAGS"],
        "go_work": os.environ["GOWORK"],
        "sources": sources,
        "runner_sha256": runner_hashes,
        "unavailable_phases": sum("unavailable" in phase for phase in plan),
        "phases": plan,
    }
    if prebuilt := os.environ.get(PREBUILT_MANIFEST_ENV):
        receipt["prebuilt"] = json.loads(Path(prebuilt).read_text(encoding="utf-8"))
    (run_dir / "plan.json").write_text(json.dumps(receipt, indent=2) + "\n", encoding="utf-8")
    statuses = Counter()
    blocked = 0
    with (run_dir / "results.jsonl").open("w", encoding="utf-8") as results:
        for phase in plan:
            label = phase["package"]
            if "case" in phase:
                label = f"{phase['case']} {phase['variant']} seed {phase['seed']}"
            if "unavailable" in phase:
                outcome = {"package": phase["package"], "status": "not run", "problems": [phase["unavailable"]]}
            else:
                print(f"Running {label}", flush=True)
                outcome = run_package(run_dir, phase, source_tips(sources))
            outcome["required"] = phase["required"]
            outcome["required_for_exit"] = phase.get("required_for_exit", True)
            outcome["leg"] = phase.get("leg", "stack")
            outcome["sources"] = sources
            if "case" in phase:
                for key in ("case", "variant", "seed", "chaos"):
                    outcome[key] = phase[key]
            results.write(json.dumps(outcome) + "\n")
            results.flush()
            statuses[outcome["status"]] += 1
            if outcome["required_for_exit"] and outcome["status"] != "pass":
                blocked += 1
            if "unavailable" not in phase:
                for issue in outcome["problems"]:
                    print(f"{label}: {issue}", flush=True)
                for command in outcome.get("left_running", ()):
                    print(f"{label}: ended a process it left running: {command[:200]}", flush=True)
        print(f"{statuses['pass']} phases passed, {statuses['fail']} failed, {statuses['not run']} not run")
    return int(blocked != 0)


if __name__ == "__main__":
    try:
        sys.exit(main(options_from_cli()))
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        sys.exit(f"sidecar-e2e: {error}")
