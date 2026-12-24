# The tools the CI gate, mutation, properties and dead-code templates pin (user_tmpl_ci_world_test.go), under the
# name each is called by. A tool reads the repository it runs in and its own settings file, writes its own report where
# it writes it, and ends with the code it documents. What only the real tool could work out of the code, such as a test
# that waits on a timer, a mutant no test sees or a crash only fuzzing meets, a comment on that line says. A Go function
# that only compares its one number is worked out here, so a test at its edge fails on a changed sign as it would under
# Go. Whoever runs a suite more than once on one tree says which run it is in UR_RUN, and sets UR_COLD for the one with
# no cache. UR_TIMER says a machine's timers are on time, so that a test which waits on one passes at once.
import base64, difflib, glob, importlib.util, json, os, random, re, subprocess, sys, tomllib, types
from xml.sax.saxutils import escape, quoteattr

NAME, ARGS = sys.argv[1], sys.argv[2:]


def sources(suffix):
    skipped = ("node_modules/", "vendor/", "target/", "build/", ".ur/")
    for name in sorted(glob.glob("**/*" + suffix, recursive=True)):
        if not name.startswith(skipped):
            with open(name, encoding="utf-8") as file:
                yield name, file.read().splitlines()


def option(name):
    for index, word in enumerate(ARGS):
        if word == name:
            return ARGS[index + 1]
        if word.startswith(name + "="):
            return word[len(name) + 1:]
    return ""


def write(name, text):
    os.makedirs(os.path.dirname(name) or ".", exist_ok=True)
    with open(name, "w", encoding="utf-8") as file:
        file.write(text)


def changed_lines(diff):
    lines, name = set(), ""
    for line in diff.splitlines():
        if line.startswith("+++ "):
            name = line[4:].removeprefix("b/")
        header = re.match(r"@@ -\S+ \+(\d+)(?:,(\d+))? @@", line)
        if header:
            first, count = int(header[1]), int(header[2] or "1")
            lines.update((name, number) for number in range(first, first + count))
    return lines


def git_diff(*args):
    return subprocess.run(["git", "diff", "--no-color", "--unified=0", *args], check=True, capture_output=True, text=True).stdout


def junit(name, suite, cases, properties=()):
    # each case is its name and the elements of what went wrong, with what the runner says of it where it says more. A
    # case with a class of its own is the two of them.
    named = [(case if isinstance(case, tuple) else (suite, case), marks) for case, marks in cases]
    marked = lambda mark: "<%s message=\"failed\"/>" % mark if isinstance(mark, str) else "<%s message=\"failed\">%s</%s>" % (mark[0], escape(mark[1]), mark[0])
    body = "".join("<testcase classname=%s name=%s>%s</testcase>" % (quoteattr(place), quoteattr(case), "".join(map(marked, marks))) for (place, case), marks in named)
    if properties:
        body = "<properties>%s</properties>" % "".join("<property name=%s value=%s/>" % (quoteattr(key), quoteattr(value)) for key, value in properties) + body
    write(name, "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<testsuites><testsuite name=%s tests=\"%d\">%s</testsuite></testsuites>\n" % (quoteattr(suite), len(cases), body))


def fails_now(line):
    late, cold = re.search(r"// fails run (\d+) of 5", line), "// needs a warm cache" in line
    return late and os.environ.get("UR_RUN", "1") == late[1] or cold and os.environ.get("UR_COLD") == "1"


def hypothesis(shown):
    # @given, @example, assume and lists of text: 100 drawn inputs, the same ones each time, the first and the 51st
    # empty as that library likes to try, then the first that fails, with every example run before them. One of those
    # that fails ends the test before any input is drawn, so it leaves no statistics.
    class Unsatisfied(Exception):
        pass

    def assume(condition):
        if not condition:
            raise Unsatisfied()
        return True

    def example(value):
        def mark(test):
            test.examples = [value, *getattr(test, "examples", [])]
            return test
        return mark

    def given(strategy):
        def mark(test):
            def run():
                counts, drew = {"passing": 0, "failing": 0, "invalid": 0}, False
                try:
                    for kind, value in [("explicit", value) for value in getattr(run, "examples", getattr(test, "examples", []))] + [("generated", strategy(index)) for index in range(100)]:
                        drew = drew or kind == "generated"
                        try:
                            test(value)
                            counts["passing"] += kind == "generated"
                        except Unsatisfied:
                            counts["invalid"] += kind == "generated"
                        except AssertionError as error:
                            counts["failing"] += kind == "generated"
                            error.add_note("Falsifying %sexample: %s(\n    %r,\n)" % ("explicit " if kind == "explicit" else "", test.__name__, value))
                            raise
                finally:
                    if drew:
                        shown[test.__name__] = ("%s:\n  - during generate phase (0.05 seconds):\n    - %d passing examples, %d failing examples, %d invalid examples" % (test.__name__, counts["passing"], counts["failing"], counts["invalid"]))
            return run
        return mark

    def text(index):
        draw = random.Random(index)
        return "".join(draw.choice("ab,%") for _ in range(draw.randrange(4)))

    module, strategies = types.ModuleType("hypothesis"), types.ModuleType("hypothesis.strategies")
    strategies.text = lambda: text
    strategies.lists = lambda inner: lambda index: [] if index % 50 == 0 else [inner(index * 7 + place) for place in range(1 + index % 3)]
    module.assume, module.example, module.given, module.strategies = assume, example, given, strategies
    sys.modules.update({"hypothesis": module, "hypothesis.strategies": strategies})


def pytest_settings():
    # the first of its files that has any, and none of the others
    for name, *keys in (("pytest.toml", "pytest"), ("pyproject.toml", "tool", "pytest", "ini_options"), ("pyproject.toml", "tool", "pytest")):
        if os.path.exists(name):
            with open(name, "rb") as file:
                table = tomllib.load(file)
            for key in keys:
                table = table.get(key, {})
            if table or name == "pytest.toml":
                return table
    return {}


def pytest_marks():
    # the one mark a suite here uses
    def skip(reason=""):
        def mark(test):
            test.skipped = True
            return test
        return mark

    module = types.ModuleType("pytest")
    module.mark = types.SimpleNamespace(skip=skip)
    sys.modules["pytest"] = module


def pytest(args):
    sys.path.insert(0, os.getcwd())
    sys.dont_write_bytecode = True
    cases, shown, statistics = [], {}, []
    hypothesis(shown)
    pytest_marks()
    for name in sorted(name for pattern in pytest_settings().get("python_files", ["test_*.py"]) for name in glob.glob("tests/" + pattern)):
        spec = importlib.util.spec_from_file_location(os.path.basename(name)[:-3], name)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        for test in [key for key in vars(module) if key.startswith("test_")]:
            case = (name[:-3].replace("/", "."), test)
            if getattr(getattr(module, test), "skipped", False):
                cases.append((case, ["skipped"]))
                continue
            shown.clear()
            try:
                getattr(module, test)()
                cases.append((case, []))
            except AssertionError as error:
                said = "\n".join("E       " + line for line in "\n".join(["AssertionError", *getattr(error, "__notes__", [])]).splitlines())
                cases.append((case, [("failure", said)]))
                print("FAILED %s::%s\n%s" % (name, test, said))
            # what the library's plugin adds to a report
            statistics += [("hypothesis-statistics-%s::%s" % (name, test), base64.b64encode(("%s::%s" % (name, text)).encode()).decode()) for text in shown.values()]
    for word in args:
        if word.startswith("--junitxml="):
            junit(word.partition("=")[2], "pytest", cases, statistics)
    if not cases:
        print("no tests ran in 0.01s")
        return 5
    failed = sum(1 for _, marks in cases if marks and marks != ["skipped"])
    skipped = sum(1 for _, marks in cases if "skipped" in marks)
    print("%d failed, %d passed" % (failed, len(cases) - failed - skipped) + (", %d skipped" % skipped if skipped else ""))
    return 1 if failed else 0


def uv():
    if ARGS == ["sync", "--locked"] and os.path.exists("uv.lock"):
        # the job installs what the lockfile names before its checks, and only that may fetch
        sys.exit("error: uv is offline" if os.environ.get("UV_OFFLINE") else 0)
    if ARGS[:2] != ["run", "--locked"] or ARGS[2] != "pytest" or not os.path.exists("uv.lock"):
        sys.exit("error: uv needs its lockfile and a command")
    return pytest(ARGS[3:])


def nextest():
    if not os.path.exists("Cargo.lock"):
        sys.exit("error: the lock file needs to be updated but --locked was passed")
    profiles = {}
    if os.path.exists(".config/nextest.toml"):
        with open(".config/nextest.toml", "rb") as file:
            profiles = tomllib.load(file).get("profile", {})
    chosen = option("--profile") or "default"
    if chosen != "default" and chosen not in profiles:
        print("error: profile `%s` not found (known profiles: %s)" % (chosen, ", ".join(sorted({"default", *profiles}))), file=sys.stderr)
        return 96
    settings = {**profiles.get("default", {}), **profiles.get(chosen, {})}
    retries = settings.get("retries", 0)
    retries = retries["count"] if isinstance(retries, dict) else retries
    cases, failed = [], 0
    for name, lines in sources(".rs"):
        for number, line in enumerate(lines):
            test = re.match(r"\s*fn (\w+)\(\)", line)
            if not test or "#[test]" not in lines[number - 1] or option("-E") and "test(=%s)" % test[1] not in option("-E"):
                continue
            fails = re.search(r"// fails its first (\d+) tr", line)
            fails = int(fails[1]) if fails and os.environ.get("UR_TIMER") != "on time" else 0
            for attempt in range(1, min(fails, retries) + 1):
                print("   TRY %d FAIL [   0.010s] engine %s" % (attempt, test[1]))
            if fails > retries or fails_now(line):
                cases.append((test[1], ["failure"])); failed += 1
            elif fails and settings.get("flaky-result", "pass") == "fail":
                print("  FLAKY-FL %d/%d [   0.010s] engine %s" % (fails + 1, retries + 1, test[1]))
                cases.append((test[1], ["flakyFailure"])); failed += 1
            elif fails:
                print("   FLAKY %d/%d [   0.010s] engine %s" % (fails + 1, retries + 1, test[1]))
                cases.append((test[1], ["flakyFailure"]))
            else:
                cases.append((test[1], []))
    if "junit" in settings:
        junit(os.path.join("target/nextest", chosen, settings["junit"]["path"]), "engine", cases)
    if not cases:
        print("error: no tests to run", file=sys.stderr)
        return 4
    return 100 if failed else 0


def cargo_mutants():
    lines = None
    if option("--in-diff"):
        with open(option("--in-diff"), encoding="utf-8") as file:
            lines = changed_lines(file.read())
    outcomes, missed = [{"scenario": "Baseline", "summary": "Success"}], 0
    for name, text in sources(".rs"):
        for number, line in enumerate(text, 1):
            mutant = re.search(r"// mutant: (.+) (CaughtMutant|MissedMutant|Unviable)$", line)
            if not mutant or lines is not None and (name, number) not in lines:
                continue
            if mutant[2] == "MissedMutant":
                missed += 1
                print("MISSED   %s:%d:5: %s in 1s build + 1s test" % (name, number, mutant[1]))
                if os.environ.get("GITHUB_ACTIONS") == "true":
                    print("::warning file=%s,line=%d,title=Missed mutant::%s" % (name, number, mutant[1]))
            outcomes.append({"scenario": {"Mutant": {"name": "%s:%d:5: %s" % (name, number, mutant[1]), "file": name, "span": {"start": {"line": number, "column": 5}}}}, "summary": mutant[2]})
    write("mutants.out/outcomes.json", json.dumps({"outcomes": outcomes}))
    print("%d mutants tested: %d missed" % (len(outcomes) - 1, missed))
    return 2 if missed else 0


def clippy():
    # rustc's own dead_code: a private function nothing calls. One that others can import is never dead to it.
    files = list(sources(".rs"))
    text, short = "\n".join(line for _, lines in files for line in lines), "--message-format=short" in ARGS
    for name, lines in files if "dead_code" in ARGS else []:
        for number, line in enumerate(lines, 1):
            function = re.match(r"fn (\w+)\(", line)
            if not function or number > 1 and "#[test]" in lines[number - 2] or re.search(r"(?<!fn )\b%s\(" % function[1], text):
                continue
            words = "function `%s` is never used" % function[1]
            if short:
                print("%s:%d:4: warning: %s" % (name, number, words), file=sys.stderr)
            else:
                print(json.dumps({"reason": "compiler-message", "message": {"code": {"code": "dead_code"}, "level": "warning", "message": words, "spans": [{"file_name": name, "line_start": number, "is_primary": True}]}}))
    if not short:
        print(json.dumps({"reason": "build-finished", "success": True}))
    return 0


def semver_checks():
    # the public functions of the baseline, a folder beside the crate or a revision, that the crate has no more
    public = lambda lines: {function[1]: number for number, line in enumerate(lines, 1) if (function := re.match(r"pub fn (\w+)\(", line))}
    now = {function for _, lines in sources(".rs") for function in public(lines)}
    root, revision, before = option("--baseline-root"), option("--baseline-rev"), {}
    if revision:
        for name in subprocess.run(["git", "ls-tree", "-r", "--name-only", revision], check=True, capture_output=True, text=True).stdout.splitlines():
            if name.endswith(".rs"):
                before[name] = subprocess.run(["git", "show", revision + ":" + name], check=True, capture_output=True, text=True).stdout.splitlines()
    else:
        for name in glob.glob(os.path.join(root, "**/*.rs"), recursive=True):
            with open(name, encoding="utf-8") as file:
                before[os.path.abspath(name)] = file.read().splitlines()
    if not before:
        sys.exit("error: no crate in the baseline")
    gone = ["  function engine::%s, previously in file %s:%d" % (function, name, number) for name, lines in sorted(before.items()) for function, number in public(lines).items() if function not in now]
    if gone:
        print("--- failure function_missing: pub fn removed or renamed ---\n\nDescription:\nA publicly-visible function cannot be imported by its prior path.\n        ref: https://doc.example/semver\n\nFailed in:\n%s\n" % "\n".join(gone))
    print("     Summary " + ("semver requires new major version: 1 major and 0 minor checks failed" if gone else "no semver update required"))
    return 1 if gone else 0


def cargo():
    if ARGS[:2] == ["nextest", "run"]:
        return nextest()
    if ARGS[:1] == ["mutants"]:
        return cargo_mutants()
    if ARGS[:1] == ["clippy"]:
        return clippy()
    if ARGS[:2] == ["semver-checks", "check-release"]:
        return semver_checks()
    if ARGS == ["shear"]:
        print("No issues found")
        return 0
    sys.exit("error: no such command: `%s`" % " ".join(ARGS))


def gremlins():
    lines = changed_lines(git_diff(option("--diff") + "...HEAD")) if option("--diff") else None
    settings = ""
    if os.path.exists(".gremlins.yaml"):
        with open(".gremlins.yaml", encoding="utf-8") as file:
            settings = file.read()
    efficacy = re.search(r"^\s*efficacy: (\d+)", settings, re.M)
    code = {name: text for name, text in sources(".go")}
    files, counts = [], {"KILLED": 0, "LIVED": 0, "NOT COVERED": 0}
    print("Starting...\nGathering coverage... done in 1.2s")
    for name, text in sources(".go"):
        mutations = []
        for number, line in enumerate(text, 1):
            for mutant in re.finditer(r"(\w+) (KILLED|LIVED|NOT COVERED)(?:, |$)", line.partition("// mutant: ")[2] if lines is None or (name, number) in lines else ""):
                # one that lived was seen since where a test fails on it
                column, mutated = go_mutate(line, mutant[1])
                status = "KILLED" if mutant[2] == "LIVED" and mutated and go_failures({**code, name: [*text[:number - 1], mutated, *text[number:]]}) else mutant[2]
                counts[status] += 1
                print("%12s %s at %s:%d:%d" % (status, mutant[1], name, number, column))
                mutations.append({"type": mutant[1], "status": status, "line": number, "column": column})
        if mutations:
            files.append({"file_name": name, "mutations": mutations})
    tested = counts["KILLED"] + counts["LIVED"]
    score = 100.0 * counts["KILLED"] / tested if tested else 0.0
    print("\nMutation testing completed in 2 seconds\nKilled: %d, Lived: %d, Not covered: %d\nTest efficacy: %.2f%%" % (counts["KILLED"], counts["LIVED"], counts["NOT COVERED"], score))
    if option("--output"):
        write(option("--output"), json.dumps({"go_module": "api.example", "files": files, "test_efficacy": score, "mutants_total": sum(counts.values()),
            "mutants_killed": counts["KILLED"], "mutants_lived": counts["LIVED"], "mutants_not_covered": counts["NOT COVERED"]}))
    if tested and efficacy and score < int(efficacy[1]):
        print("ERROR: below efficacy-threshold", file=sys.stderr)
        return 10
    return 0


def stryker():
    # it mutates what --mutate names, "file:first-last" or a pattern, and fails a build only by the break of its settings
    if ARGS[:2] != ["run", "--reporters=clear-text,json"]:
        sys.exit("error: unknown command '%s'" % " ".join(ARGS))
    with open("stryker.config.json", encoding="utf-8") as file:
        least = json.load(file).get("thresholds", {}).get("break")
    wanted, files, counts = option("--mutate"), {}, {"Killed": 0, "Survived": 0, "NoCoverage": 0}
    for name, text in sources(".ts"):
        if name.endswith((".test.ts", ".d.ts")):
            continue
        lines = set(range(1, len(text) + 1))
        if wanted:
            ranges = [re.fullmatch(r"(.+):(\d+)-(\d+)", part) for part in wanted.split(",")]
            lines = {number for found in ranges if found and found[1] == name for number in range(int(found[2]), int(found[3]) + 1)}
        for number, line in enumerate(text, 1):
            for mutant in re.finditer(r"(\w+) (Killed|Survived|NoCoverage)(?:, |$)", line.partition("// mutant: ")[2] if number in lines else ""):
                counts[mutant[2]] += 1
                files.setdefault(name, {"language": "typescript", "mutants": []})["mutants"].append({"id": str(sum(counts.values())), "mutatorName": mutant[1], "status": mutant[2],
                    "location": {"start": {"line": number, "column": 1}, "end": {"line": number, "column": 2}}})
                if mutant[2] != "Killed":
                    print("[%s] %s\n%s:%d:1" % (mutant[2], mutant[1], name, number))
    write("reports/mutation/mutation.json", json.dumps({"schemaVersion": "2", "thresholds": {"high": 100, "low": 100}, "files": files}))
    tested = sum(counts.values())
    if tested and least is not None and 100.0 * counts["Killed"] / tested < least:
        print("Final mutation score under breaking threshold %d, setting exit code to 1 (failure)." % least)
        return 1
    return 0


def go_mutate(line, mutator):
    # the first sign of the line that the mutator turns, as Gremlins turns it, and where it stands
    turned = {"CONDITIONALS_BOUNDARY": {">": ">=", ">=": ">", "<": "<=", "<=": "<"},
              "CONDITIONALS_NEGATION": {"==": "!=", "!=": "==", "<=": ">", ">": "<=", "<": ">=", ">=": "<"},
              "ARITHMETIC_BASE": {"+": "-", "-": "+", "*": "/", "/": "*", "%": "*"}}.get(mutator, {})
    for sign in re.finditer(r"[<>=!]=|[<>+*/%-]", line.partition("//")[0]):
        if sign[0] in turned:
            return sign.start() + 1, line[:sign.start()] + turned[sign[0]] + line[sign.end():]
    return 1, ""


def go_failures(code):
    # the tests that ask a function which only compares its one number, and get what they don't expect
    text = "\n".join(line.partition("//")[0].rstrip() for name, lines in code.items() if not name.endswith("_test.go") for line in lines)
    holds = {name: how for name, how in re.findall(r"^func (\w+)\(n int\) bool \{\n\treturn ([n\d<>=!+* -]+)$", text, re.M)}
    failures = set()
    for name, lines in code.items():
        if not name.endswith("_test.go"):
            continue
        for number, line in enumerate(lines[:-1]):
            test, asks = re.match(r"func (Test\w+)\(", line), re.match(r"\tif (!?)(\w+)\((\d+)\) \{$", lines[number + 1])
            if test and asks and asks[2] in holds and bool(eval(holds[asks[2]], {"__builtins__": {}}, {"n": int(asks[3])})) != bool(asks[1]):
                failures.add((name, test[1]))
    return failures


def go_test():
    failures, status = go_failures({name: lines for name, lines in sources(".go")}), 0
    for name, lines in sources("_test.go"):
        package, failed = "api.example/" + (os.path.dirname(name) or "."), False
        for line in lines:
            test = re.match(r"func ((?:Test|Fuzz)\w+)\(", line)
            if test:
                fails = "// fails" in line and "// fails run" not in line or fails_now(line) or (name, test[1]) in failures
                failed = failed or fails
                print(json.dumps({"Action": "run", "Package": package, "Test": test[1]}))
                print(json.dumps({"Action": "fail" if fails else "pass", "Package": package, "Test": test[1], "Elapsed": 0.01}))
        print(json.dumps({"Action": "fail" if failed else "pass", "Package": package, "Elapsed": 0.02}))
        status = status or int(failed)
    return status


def count(name):
    # how many times a tool was here before, in a tree that is one run's own
    before = int(open(name).read()) if os.path.exists(name) else 0
    write(name, str(before + 1))
    return before


def go_fuzz(package):
    # A line "// crashes FuzzParser 1 in 3, 4 hits" is found that often, a minute apart, and then no more. Coverage grows
    # until the sixth minute of them all. The time it takes passes on the clock its caller reads (clock).
    target, seconds = re.fullmatch(r"\^(\w+)\$", option("-fuzz")), re.fullmatch(r"(\d+)s", option("-fuzztime"))
    if not target or not seconds:
        sys.exit("go test -fuzz has no end without -fuzztime")
    crash = [re.search(r"// crashes %s \d in 3, (\d+) hits" % target[1], line) for _, lines in sources(".go") for line in lines]
    hit, begun = count(".fuzz-runs"), int(open(".fuzz-minutes").read()) if os.path.exists(".fuzz-minutes") else 0
    found = hit < sum(int(one[1]) for one in crash if one)
    minutes = 1 if found else int(seconds[1]) // 60
    for minute in range(minutes + 1):
        grown = min(begun + minute, 6)
        print("fuzz: elapsed: %dm0s, execs: %d (1353/sec), new interesting: %d (total: %d)" % (minute, minute * 81180, grown, 41 + grown))
    write(".fuzz-minutes", str(begun + minutes))
    write(".clock", str(int(open(".clock").read()) + (60 if found else int(seconds[1]))))
    if found:
        name = "%s/testdata/fuzz/%s/%016x" % (package, target[1], hit + 1)
        write(name, "go test fuzz v1\n[]byte(\"%d\")\n" % hit)
        print("    Failing input written to testdata/fuzz/%s/%016x" % (target[1], hit + 1))
    return int(found)


def go_replay(package):
    # the input again, three times: as many of them crash as the line says
    target = re.fullmatch(r"\^(\w+)\$/\^([0-9a-f]+)\$", option("-run"))
    if not target or not os.path.exists("%s/testdata/fuzz/%s/%s" % (package, target[1], target[2])):
        sys.exit("no input to replay")
    crash = [re.search(r"// crashes %s (\d) in 3" % target[1], line) for _, lines in sources(".go") for line in lines]
    return int(count(".fuzz-replays") < sum(int(one[1]) for one in crash if one))


def clock():
    # "date" as a tool's own script reads it. A run's clock stands still but for the time its tools say they took.
    if ARGS != ["+%s"]:
        os.execv("/bin/date", ["date", *ARGS])
    if not os.path.exists(".clock"):
        write(".clock", "1797800400")
    print(open(".clock").read())
    return 0


def go_fix():
    # the inlining of a call the standard library deprecated, with the import only it used
    changed = 0
    for name, lines in sources(".go"):
        if not any("ioutil.ReadAll(" in line for line in lines):
            continue
        fixed = [line.replace("ioutil.ReadAll(", "io.ReadAll(") for line in lines if line.strip() != '"io/ioutil"']
        if '\t"io"' not in lines:
            sys.exit("go fix: the fixture's file has no io import to keep")
        changed = 1
        print("\n".join(difflib.unified_diff(lines, fixed, name + " (old)", name + " (new)", lineterm="")))
    return changed


def go():
    if ARGS[:2] == ["test", "-json"]:
        return go_test()
    if ARGS[:1] == ["test"] and option("-fuzz"):
        return go_fuzz(ARGS[-1])
    if ARGS[:2] == ["test", "-count=1"] and option("-run"):
        return go_replay(ARGS[-1])
    if ARGS == ["mod", "tidy", "-diff"]:
        return 0
    if ARGS[:2] == ["fix", "-diff"]:
        return go_fix()
    sys.exit("go %s: unknown command" % " ".join(ARGS))


def staticcheck():
    found = 0
    for name, lines in sources(".go"):
        for number, line in enumerate(lines, 1):
            says = re.search(r"// staticcheck: (\w+) (.+)$", line)
            if says:
                found = 1
                print(json.dumps({"code": says[1], "severity": "error", "location": {"file": name, "line": number, "column": 2}, "message": says[2]}))
    return found


def golangci_lint():
    # unparam alone, which has nothing to say of the code here
    if "--enable-only=unparam" not in ARGS:
        sys.exit("golangci-lint: unknown linters")
    print(json.dumps({"Issues": []}))
    return 0


def deadcode():
    # it ends with 0 whatever it finds, and does not see a use by //go:linkname
    files = list(sources(".go"))
    text = "\n".join(line for name, lines in files for line in lines if not name.endswith("_test.go"))
    if "func main()" not in text:
        sys.exit("deadcode: no main packages")
    packages = {}
    for name, lines in files:
        for number, line in enumerate(lines, 1):
            function = re.match(r"func (\w+)\(", line)
            if not function or name.endswith("_test.go") or function[1] in ("main", "init"):
                continue
            if len(re.findall(r"(?<!func )\b%s\(" % function[1], text)) == 0:
                packages.setdefault(os.path.dirname(name) or ".", []).append({"Name": function[1], "Position": {"File": name, "Line": number, "Col": 6}, "Generated": False, "Marker": False})
    print(json.dumps([{"Name": path, "Path": "api.example/" + path, "Funcs": functions} for path, functions in sorted(packages.items())] or None))
    return 0


def knip():
    files = list(sources(".ts"))
    issues = []
    for name, lines in files:
        unused = []
        for number, line in enumerate(lines, 1):
            export = re.match(r"export (?:const|function) (\w+)", line)
            if export and not any(re.search(r"\b%s\b" % export[1], other) for path, others in files if path != name for other in others):
                unused.append({"name": export[1], "line": number, "col": 14, "pos": 0})
        if unused:
            issues.append({"file": name, "exports": unused})
    print(json.dumps({"issues": issues}))
    return 1 if issues else 0


def vitest():
    results = []
    for name, lines in sources(".test.ts"):
        tests = [re.match(r"test\('([^']+)'", line)[1] for line in lines if line.startswith("test('")]
        results.append({"name": name, "status": "passed", "assertionResults": [{"fullName": test, "status": "passed", "failureMessages": []} for test in tests]})
    print(json.dumps({"success": True, "testResults": results}))
    return 0


def pitest():
    # it fails no build unless its plugin was given a threshold
    mutations = []
    for name, lines in sources(".kt"):
        for number, line in enumerate(lines, 1):
            mutant = re.search(r"// mutant: (\w+) (KILLED|SURVIVED|NO_COVERAGE)$", line)
            if mutant:
                mutations.append("<mutation status=%s><sourceFile>%s</sourceFile><lineNumber>%d</lineNumber><mutator>%s</mutator></mutation>" % (quoteattr(mutant[2]), os.path.basename(name), number, mutant[1]))
    write("build/reports/pitest/mutations.xml", "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<mutations>%s</mutations>\n" % "".join(mutations))
    print("BUILD SUCCESSFUL in 4s")
    return 0


def gradle():
    if ARGS == ["pitest"]:
        return pitest()
    if ARGS != ["test"]:
        sys.exit("FAILURE: Task '%s' not found" % " ".join(ARGS))
    cases = [(re.search(r'"([^"]+)"', line)[1], []) for _, lines in sources("Test.kt") for line in lines if re.match(r'\s*test\("', line)]
    junit("build/test-results/test/TEST-schedule.xml", "ScheduleTest", cases)
    return 0


sys.exit({"uv": uv, "cargo": cargo, "gremlins": gremlins, "go": go, "deadcode": deadcode, "knip": knip, "vitest": vitest, "stryker": stryker, "gradle": gradle,
          "staticcheck": staticcheck, "golangci-lint": golangci_lint, "date": clock}[NAME]())
