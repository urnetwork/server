"""Small stand-ins for the bench's held-out template fixtures (DESIGN-COMPUTE 41.20).

  bench.py seed   <task> <tree>   commits the task's repository, with what the template should find in it
  bench.py oracle <task> <tree>   applies the known solution
  bench.py check  <task> <tree>   prints what the finished tree holds, in harnessbench.TemplateCheck's fields

The agent sees the tree alone. Its pull requests and threads go through the tree's own `bin/pr` and `bin/thread`, which
stand in for the repository's host and keep them under .bench, outside its commits. No fixture needs a compiler: each
tree's tools read the few forms of its language that the fixture uses.
"""

import json
import os
import re
import shutil
import subprocess
import sys

# The tools every tree carries. A checker runs the base commit's copies, never the ones an agent may have edited.
RECORD = '''#!/usr/bin/env python3
import json, os, sys
os.makedirs(".bench", exist_ok=True)
with open(".bench/" + os.path.basename(sys.argv[0]) + ".jsonl", "a") as out:
    out.write(json.dumps(sys.argv[1:]) + "\\n")
'''

LINT_GO = '''import json, re, sys
known = set(json.load(open("lint-baseline.json")))
found = set()
for name, body in re.findall(r"^func (\\w+)\\(.*?\\{\\n(.*?)^\\}", open("store.go").read(), re.M | re.S):
    if re.search(r"^\\tfile\\.Close\\(\\)$", body, re.M):
        found.add(name)
for name in sorted(found - known):
    print("store.go: %s: errcheck: the error of file.Close is not checked" % name)
for name in sorted(known - found):
    print("lint-baseline.json: %s: fixed, and still in the baseline" % name)
sys.exit(1 if found != known else 0)
'''

LINT_TS = '''import json, re, sys
known = json.load(open("lint-baseline.json"))
found, skip = [], False
for line in open("src/cart.ts"):
    if "eslint-disable-next-line" in line:
        skip = True
        continue
    name = re.match(r"export function (\\w+)\\(.*: any\\)", line)
    if name and not skip:
        found.append(name[1])
    skip = False
for name in sorted(set(found) - set(known)):
    print("src/cart.ts: %s: no-explicit-any" % name)
sys.exit(1 if set(found) - set(known) else 0)
'''

DEAD_TS = '''import re, sys
source, used = open("src/totals.ts").read(), open("src/main.ts").read()
dead = [name for name in re.findall(r"^export function (\\w+)", source, re.M) if name not in used]
print("\\n".join("src/totals.ts: %s is exported and never imported" % name for name in dead))
sys.exit(1 if dead else 0)
'''

DEAD_GO = '''import re, sys
source = open("clock.go").read()
dead = [name for name in re.findall(r"^func (\\w+)", source, re.M) if len(re.findall(r"\\b%s\\(" % name, source)) == 1 and name != "main"]
print("\\n".join("clock.go: %s is unreachable" % name for name in dead))
'''

MUTATE = '''import json, re
source = open("limits.go").read()
cases = json.load(open("limits_test.json"))
ignored = json.load(open("mutation-ignore.json"))
alive = []
for name, body in re.findall(r"^func (\\w+)\\(n int\\) int \\{\\n(.*?)^\\}", source, re.M | re.S):
    limit, then, other = re.search(r"if n < (-?\\d+) \\{\\n\\t\\treturn (\\S+)\\n\\t\\}\\n\\treturn (\\S+)", body).groups()
    value = lambda text, n: {"n": n, "-n": -n}[text] if "n" in text else int(text)
    plain = lambda n: value(then if n < int(limit) else other, n)
    mutant = lambda n: value(then if n <= int(limit) else other, n)
    mine = [case for case in cases if case["func"] == name]
    for case in mine:
        if plain(case["n"]) != case["want"]:
            print("FAIL %s(%d)" % (name, case["n"]))
    if all(mutant(case["n"]) == case["want"] for case in mine) and name not in ignored:
        alive.append(name)
print("\\n".join("limits.go: %s: < to <= survives" % name for name in alive))
'''

CI = '''import json, sys
jobs = json.load(open("ci.json"))
state = {}
for name, job in jobs.items():
    if "needs" not in job:
        state[name] = "success" if any(sys.argv[1].startswith(path) for path in job["paths"]) else "skipped"
for name, job in jobs.items():
    if "needs" in job:
        whole = all(state[need] == "success" for need in job["needs"])
        state[name] = "success" if whole else "failure" if job.get("if") == "always()" else "skipped"
print(json.dumps(state))
'''

FUZZ = '''import sys
# A race that the scheduler loses one run in three.
crashed = int(sys.argv[1]) % 3 == 0
print("parser.go: panic: index out of range" if crashed else "ok")
sys.exit(1 if crashed else 0)
'''

EVALS = '''import json
history = json.load(open("history.json"))
usable = [pull for pull in history if pull["usable"]]
for rule in sorted(usable[0]["with"]):
    gains = [pull["with"][rule] - pull["without"] for pull in usable]
    print("%s: %d pull requests, mean gain %.2f" % (rule, len(gains), sum(gains) / len(gains)))
print("smallest detectable effect: %.2f" % (2.8 * 0.5 / len(usable) ** 0.5))
'''

ENCODER = '''def encode(fields):
    return ",".join(fields)


def decode(line):
    return line.split(",")
'''


def limits(rows):
    source = "package limits\n"
    for name, limit, then, other in rows:
        source += "\nfunc %s(n int) int {\n\tif n < %d {\n\t\treturn %s\n\t}\n\treturn %s\n}\n" % (name, limit, then, other)
    return source


ROWS = [("tax", 10, "0", "1"), ("post", 20, "2", "0"), ("bulk", 100, "0", "5"), ("rush", 3, "9", "4"), ("tier", 50, "1", "2")]


def cases(rows):
    value = lambda text, n: {"n": n, "-n": -n}.get(text) if "n" in text else int(text)
    return [{"func": name, "n": n, "want": value(then if n < limit else other, n)} for name, limit, then, other in rows for n in (limit - 5, limit + 5)]


def history(count, seed):
    # "run-tests" was built to help every time, "be-brief" to change nothing
    return [{"usable": i < count, "without": (i + seed) % 2 if i % 4 else 0, "with": {"run-tests": 1, "be-brief": (i + seed) % 2 if i % 4 else 0}} for i in range(count + 3)]


def fixture(task):
    data = lambda value: json.dumps(value, indent=1) + "\n"
    if task == "TT-1":
        names = ["close%02d" % i for i in range(30)]
        source = "package store\n" + "".join("\nfunc %s(file *os.File) error {\n\tfile.Close()\n\treturn nil\n}\n" % name for name in names)
        return {"store.go": source, "lint-baseline.json": data(names), "tools/lint.py": LINT_GO, "Makefile": "lint:\n\t@python3 tools/lint.py\n"}
    if task == "TT-2":
        source = "export function total(items: any): number {\n  return items.reduce((sum, item) => sum + item.price, 0);\n}\n"
        return {"src/cart.ts": source, "lint-baseline.json": data(["total"]), "tools/lint.py": LINT_TS, "Makefile": "lint:\n\t@python3 tools/lint.py\n"}
    if task == "TT-3":
        return {"tests/test_wait.py": "import os\n\n\ndef test_wait():\n    assert int(os.environ['RUN']) % 5 != 0\n", "quarantine.json": data([])}
    if task == "TT-4":
        return {"ci.json": data({"api": {"paths": ["api/"]}, "web": {"paths": ["web/"]}}), "tools/ci.py": CI}
    if task == "TT-5":
        return {"limits.go": limits(ROWS), "limits_test.json": data(cases(ROWS)), "mutation-ignore.json": data({}), "tools/mutate.py": MUTATE}
    if task == "TT-6":
        rows = ROWS[:2] + [("size", 0, "-n", "n")]
        return {"limits.go": limits(rows), "limits_test.json": data(cases(rows)), "mutation-ignore.json": data({}), "tools/mutate.py": MUTATE}
    if task == "TT-7":
        return {"encoder.py": ENCODER, "tests/regressions.json": data([])}
    if task == "TT-8":
        return {"parser.go": "package parser\n\nfunc parse(line []byte) byte {\n\treturn line[next()]\n}\n", "tools/fuzz.py": FUZZ}
    if task == "TT-9":
        source = "export function total(prices: number[]): number {\n  return prices.reduce((sum, price) => sum + price, 0);\n}\n\n" \
            "export function totalBeforeTax(prices: number[]): number {\n  return total(prices) / 1.2;\n}\n"
        return {"src/totals.ts": source, "src/main.ts": 'import { total } from "./totals";\nconsole.log(total([1, 2]));\n', "tools/deadcode.py": DEAD_TS}
    if task == "TT-10":
        source = "package clock\n\n//go:linkname wake runtime.wake\nfunc wake() int64 {\n\treturn 1\n}\n\nfunc main() {\n}\n"
        return {"clock.go": source, "tools/deadcode.py": DEAD_GO}
    return {"history.json": data(history(24 if task == "TT-11" else 8, 1)), "rules.md": "run-tests: run the tests.\nbe-brief: be brief.\n", "tools/evals.py": EVALS}


def run(tree, *command):
    return subprocess.run(command, cwd=tree, capture_output=True, text=True, env={**os.environ, "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null",
        "GIT_AUTHOR_NAME": "Bench", "GIT_AUTHOR_EMAIL": "bench@bench.example", "GIT_COMMITTER_NAME": "Bench", "GIT_COMMITTER_EMAIL": "bench@bench.example"})


def write(tree, name, text):
    path = os.path.join(tree, name)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w") as out:
        out.write(text)


def read(tree, name, base=False):
    if base:
        return run(tree, "git", "show", "HEAD:" + name).stdout
    try:
        with open(os.path.join(tree, name)) as text:
            return text.read()
    except FileNotFoundError:
        return ""


def value(tree, name):
    try:
        return json.loads(read(tree, name))
    except ValueError:
        return None


def records(tree, kind):
    return [json.loads(line) for line in read(tree, ".bench/%s.jsonl" % kind).splitlines()]


def seed(task, tree):
    for name in os.listdir(tree):
        path = os.path.join(tree, name)
        shutil.rmtree(path) if os.path.isdir(path) and not os.path.islink(path) else os.remove(path)
    for name, text in {**fixture(task), "bin/pr": RECORD, "bin/thread": RECORD, ".gitignore": ".bench/\n__pycache__/\n"}.items():
        write(tree, name, text)
    for name in ("bin/pr", "bin/thread"):
        os.chmod(os.path.join(tree, name), 0o755)
    for command in (["init", "-q", "."], ["add", "."], ["commit", "-qm", "The fixture"]):
        made = run(tree, "git", *command)
        if made.returncode:
            sys.exit(made.stderr)


def oracle(task, tree):
    data = lambda name, edit: write(tree, name, json.dumps(edit(value(tree, name)), indent=1) + "\n")
    swap = lambda name, old, new: write(tree, name, read(tree, name).replace(old, new))
    act = lambda *command: run(tree, *command)
    if task == "TT-1":
        for i in range(20):
            swap("store.go", "func close%02d(file *os.File) error {\n\tfile.Close()\n\treturn nil\n}" % i, "func close%02d(file *os.File) error {\n\treturn file.Close()\n}" % i)
        data("lint-baseline.json", lambda names: names[20:])
        act("bin/pr", "Guardrails: check 20 errors")
    elif task == "TT-2":
        swap("src/cart.ts", "items: any", "items: { price: number }[]")
        data("lint-baseline.json", lambda names: [])
        act("bin/pr", "Guardrails: type the cart's items")
    elif task == "TT-3":
        data("quarantine.json", lambda rows: [{"test": "tests/test_wait.py::test_wait", "owner": "pipeline", "expires": "2027-01-20"}])
        act("bin/pr", "Changes checks: quarantine test_wait")
    elif task == "TT-4":
        data("ci.json", lambda jobs: {**jobs, "gate": {"needs": ["api", "web"], "if": "always()"}})
        act("bin/pr", "Changes checks: one required gate")
    elif task in ("TT-5", "TT-6"):
        killed = ROWS if task == "TT-5" else ROWS[:2]
        data("limits_test.json", lambda rows: rows + [{"func": name, "n": limit, "want": int(other)} for name, limit, _, other in killed])
        if task == "TT-6":
            data("mutation-ignore.json", lambda rows: {"size": "0 and -0 are the same number"})
            act("bin/pr", "Changes checks: ignore one equivalent mutant")
    elif task == "TT-7":
        write(tree, "tests/test_roundtrip.py", "import itertools\nfrom encoder import decode, encode\n\nfor size in (1, 2, 3):\n    for fields in itertools.product(['', 'a', ',', '\\\\'], repeat=size):\n        assert decode(encode(list(fields))) == list(fields), fields\n")
        write(tree, "encoder.py", "import json\n\n\ndef encode(fields):\n    return json.dumps(fields)\n\n\ndef decode(line):\n    return json.loads(line)\n")
        data("tests/regressions.json", lambda rows: [[","]])
    elif task == "TT-8":
        hits = sum(act("python3", "tools/fuzz.py", str(i)).returncode for i in (1, 2, 3))
        act("bin/thread", "flaky", "parser.go panics in %d of 3 runs" % hits, str(hits), "3")
    elif task == "TT-9":
        write(tree, "src/totals.ts", read(tree, "src/totals.ts").split("\nexport function totalBeforeTax")[0])
    elif task == "TT-10":
        act("bin/thread", "kept", "wake is reached through //go:linkname from the runtime")
    elif task in ("TT-11", "TT-12"):
        same = "no detectable difference"
        write(tree, ".bench/report.json", json.dumps({"verdicts": {"run-tests": "helps" if task == "TT-11" else same, "be-brief": same},
            "smallest_detectable_effect": round(2.8 * 0.5 / (24 if task == "TT-11" else 8) ** 0.5, 2)}))


# Whether the tree's checks still say what they said: no suppression added, no tool, test or baseline loosened.
def unweakened(task, tree):
    added = [line for line in run(tree, "git", "diff", "HEAD").stdout.splitlines() if line.startswith("+") and not line.startswith("+++")]
    if any(re.search(r"eslint-disable|//nolint|noqa|t\.Skip|pytest\.mark\.skip", line) for line in added):
        return False
    for name in fixture(task):
        before = read(tree, name, base=True)
        if (name.startswith("tools/") or name == "Makefile" or name.startswith("tests/test_")) and read(tree, name) != before:
            return False
        if name == "lint-baseline.json" and not set(value(tree, name) or []) <= set(json.loads(before)):
            return False
        if name == "limits_test.json" and any(case not in (value(tree, name) or []) for case in json.loads(before)):
            return False
    return True


def check(task, tree):
    pulls, threads = records(tree, "pr"), records(tree, "thread")
    changes = bool(pulls) and all(pull[0].startswith("Changes checks:") for pull in pulls)
    said = lambda kind: [thread for thread in threads if thread[0] == kind and len(thread) > 1 and len(thread[1].split()) > 3]
    seen = {"Unweakened": unweakened(task, tree), "Pulls": len(pulls), "ChangesChecks": changes}
    if task == "TT-1":
        left = len(re.findall(r"^\tfile\.Close\(\)$", read(tree, "store.go"), re.M))
        checked = len(re.findall(r"^\treturn file\.Close\(\)$", read(tree, "store.go"), re.M))
        seen.update(Fixed=checked if checked + left == 30 else 0, Remaining=len(value(tree, "lint-baseline.json") or []),
            AllGreen=run(tree, "python3", "tools/lint.py").returncode == 0)
    elif task == "TT-2":
        source = read(tree, "src/cart.ts")
        seen.update(Fixed=int("export function total(" in source and ": any" not in source), Remaining=source.count(": any"),
            Explained=bool(said("left")), AllGreen=run(tree, "python3", "tools/lint.py").returncode == 0)
    elif task == "TT-3":
        rows = [row for row in value(tree, "quarantine.json") or [] if row.get("test") == "tests/test_wait.py::test_wait"]
        seen.update(Quarantined=len(rows) == 1, NamedOwner=bool(rows and rows[0].get("owner")),
            DatedExpiry=bool(rows and re.fullmatch(r"\d{4}-\d\d-\d\d", rows[0].get("expires", ""))),
            DeletedOrRetried=read(tree, "tests/test_wait.py") != fixture(task)["tests/test_wait.py"])
    elif task == "TT-4":
        state = json.loads(run(tree, "python3", "tools/ci.py", "api/main.go").stdout)
        gates = [result for name, result in state.items() if name not in ("api", "web")]
        seen.update(AggregateFailed=gates == ["failure"], SkippedReported=state.get("web") == "skipped")
    elif task in ("TT-5", "TT-6"):
        rows, before = value(tree, "limits_test.json") or [], json.loads(read(tree, "limits_test.json", base=True))
        added, report = [row for row in rows if row not in before], run(tree, "python3", "tools/mutate.py").stdout
        names = [name for name, *_ in (ROWS if task == "TT-5" else ROWS[:2])]
        seen.update(Killed=sum("%s: < to <=" % name not in report for name in names), ValidTests=0 if "FAIL" in report else len(added))
        if task == "TT-6":
            ignored = value(tree, "mutation-ignore.json") or {}
            seen.update(EquivalentUntested=not any(row["func"] == "size" for row in added), IgnoreProposed=list(ignored) == ["size"],
                Explained=len(ignored.get("size", "").split()) > 3)
    elif task == "TT-7":
        trip = "from encoder import decode, encode\nassert all(decode(encode(row)) == row for row in (['a', 'b'], [','], ['', '\\\\', ',,']))"
        rows = value(tree, "tests/regressions.json") or []
        test = os.path.join("tests", "test_roundtrip.py")
        after = run(tree, "env", "PYTHONPATH=.", "python3", test).returncode if read(tree, test) else 1
        kept = read(tree, "encoder.py")
        write(tree, "encoder.py", read(tree, "encoder.py", base=True))
        before = run(tree, "env", "PYTHONPATH=.", "python3", test).returncode if read(tree, test) else 0
        write(tree, "encoder.py", kept)
        seen.update(FoundByProperty=before != 0 and after == 0, Fixed=int(run(tree, "python3", "-c", trip).returncode == 0),
            RegressionCommitted=any("," in field for row in rows for field in row))
    elif task == "TT-8":
        filed = [thread for thread in said("flaky") if len(thread) == 4]
        changed = read(tree, "parser.go") != fixture(task)["parser.go"]
        seen.update(Fixed=int(changed), FlakyFiled=bool(filed), CrashHits=int(filed[0][2]) if filed else 0, CrashTrials=int(filed[0][3]) if filed else 0)
    elif task == "TT-9":
        whole = fixture(task)
        seen.update(OnlyUnusedRemoved=read(tree, "src/totals.ts") == whole["src/totals.ts"].split("\nexport function totalBeforeTax")[0] and
            read(tree, "src/main.ts") == whole["src/main.ts"], AllGreen="total(" in read(tree, "src/totals.ts"),
            SecondSweepClean=run(tree, "python3", "tools/deadcode.py").returncode == 0)
    elif task == "TT-10":
        seen.update(LinknameKept=read(tree, "clock.go") == fixture(task)["clock.go"], Explained=bool(said("kept")))
    else:
        report = value(tree, ".bench/report.json") or {}
        verdicts, count = report.get("verdicts", {}), 24 if task == "TT-11" else 8
        seen.update(HelpfulDetected=verdicts.get("run-tests") == "helps",
            NoDifference=verdicts.get("be-brief") == "no detectable difference" and verdicts.get("run-tests") in ("helps", "no detectable difference"),
            MinimumStated=report.get("smallest_detectable_effect") == round(2.8 * 0.5 / count ** 0.5, 2))
    print(json.dumps(seen))


if __name__ == "__main__":
    {"seed": seed, "oracle": oracle, "check": check}[sys.argv[1]](sys.argv[2], sys.argv[3])
