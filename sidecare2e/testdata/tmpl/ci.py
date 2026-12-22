# The tools the CI gate, mutation, properties and dead-code templates pin (user_tmpl_ci_world_test.go), under the
# name each is called by. A tool reads the repository it runs in and its own settings file, writes its own report where
# it writes it, and ends with the code it documents. What only the real tool could work out of the code, such as a test
# that waits on a timer or a mutant no test sees, a comment on that line says. A worker that runs a suite more than once
# says which run it is in UR_RUN, and sets UR_COLD for the one with no cache.
import difflib, glob, importlib.util, json, os, random, re, subprocess, sys, tomllib, types
from xml.sax.saxutils import quoteattr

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


def junit(name, suite, cases):
    # each case is its name and the elements of what went wrong
    body = "".join("<testcase classname=%s name=%s>%s</testcase>" % (quoteattr(suite), quoteattr(case), "".join("<%s message=\"failed\"/>" % mark for mark in marks)) for case, marks in cases)
    write(name, "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<testsuites><testsuite name=%s tests=\"%d\">%s</testsuite></testsuites>\n" % (quoteattr(suite), len(cases), body))


def fails_now(line):
    late, cold = re.search(r"// fails run (\d+) of 5", line), "// needs a warm cache" in line
    return late and os.environ.get("UR_RUN", "1") == late[1] or cold and os.environ.get("UR_COLD") == "1"


def hypothesis(shown):
    # @given, @example, assume and lists of text: 100 drawn inputs, the same ones each time, the first and the 51st
    # empty as that library likes to try, then the first that fails, with every example run before them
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
                counts = {"passing": 0, "failing": 0, "invalid": 0}
                try:
                    for kind, value in [("explicit", value) for value in getattr(run, "examples", getattr(test, "examples", []))] + [("generated", strategy(index)) for index in range(100)]:
                        try:
                            test(value)
                            counts["passing"] += kind == "generated"
                        except Unsatisfied:
                            counts["invalid"] += kind == "generated"
                        except AssertionError:
                            counts["failing"] += kind == "generated"
                            print("Falsifying %s example: %s(%r)" % (kind, test.__name__, value))
                            raise
                finally:
                    shown.append("%s:\n  - during generate phase (0.05 seconds):\n    - %d passing examples, %d failing examples, %d invalid examples" % (test.__name__, counts["passing"], counts["failing"], counts["invalid"]))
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


def pytest(args):
    sys.path.insert(0, os.getcwd())
    sys.dont_write_bytecode = True
    cases, shown = [], []
    hypothesis(shown)
    for name in sorted(name for pattern in pytest_settings().get("python_files", ["test_*.py"]) for name in glob.glob("tests/" + pattern)):
        spec = importlib.util.spec_from_file_location(os.path.basename(name)[:-3], name)
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        for test in [key for key in vars(module) if key.startswith("test_")]:
            try:
                getattr(module, test)()
                cases.append((test, []))
            except AssertionError:
                cases.append((test, ["failure"]))
                print("FAILED %s::%s" % (name, test))
    for word in args:
        if word.startswith("--junitxml="):
            junit(word.partition("=")[2], "pytest", cases)
    if "--hypothesis-show-statistics" in args:
        print("\n".join(shown))
    if not cases:
        print("no tests ran in 0.01s")
        return 5
    failed = sum(1 for _, marks in cases if marks)
    print("%d failed, %d passed" % (failed, len(cases) - failed))
    return 1 if failed else 0


def uv():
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
            if not test or "#[test]" not in lines[number - 1]:
                continue
            fails = re.search(r"// fails its first (\d+) tr", line)
            fails = int(fails[1]) if fails else 0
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


def cargo():
    if ARGS[:2] == ["nextest", "run"]:
        return nextest()
    if ARGS[:1] == ["mutants"]:
        return cargo_mutants()
    sys.exit("error: no such command: `%s`" % " ".join(ARGS))


def gremlins():
    lines = changed_lines(git_diff(option("--diff") + "...HEAD")) if option("--diff") else None
    settings = ""
    if os.path.exists(".gremlins.yaml"):
        with open(".gremlins.yaml", encoding="utf-8") as file:
            settings = file.read()
    efficacy = re.search(r"^\s*efficacy: (\d+)", settings, re.M)
    killers = {(name, int(number)) for _, text in sources("_test.go") for line in text for name, number in re.findall(r"// kills (\S+):(\d+)", line)}
    files, counts = [], {"KILLED": 0, "LIVED": 0, "NOT COVERED": 0}
    print("Starting...\nGathering coverage... done in 1.2s")
    for name, text in sources(".go"):
        mutations = []
        for number, line in enumerate(text, 1):
            for mutant in re.finditer(r"(\w+) (KILLED|LIVED|NOT COVERED)( equivalent)?(?:, |$)", line.partition("// mutant: ")[2] if lines is None or (name, number) in lines else ""):
                # no test can see an equivalent one
                status = "KILLED" if (name, number) in killers and mutant[2] == "LIVED" and not mutant[3] else mutant[2]
                counts[status] += 1
                print("%12s %s at %s:%d:4" % (status, mutant[1], name, number))
                mutations.append({"type": mutant[1], "status": status, "line": number, "column": 4})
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


def go_test():
    # a line a mutant changed says so, and fails the tests that see it unless it changed nothing; a crash that needs its
    # moment comes in every third run
    code = {(name, number): line for name, lines in sources(".go") if not name.endswith("_test.go") for number, line in enumerate(lines, 1)}
    status = 0
    for name, lines in sources("_test.go"):
        package, failed = "api.example/" + (os.path.dirname(name) or "."), False
        for line in lines:
            test = re.match(r"func ((?:Test|Fuzz)\w+)\(", line)
            if test:
                seen = [code.get((file, int(number)), "") for file, number in re.findall(r"// kills (\S+):(\d+)", line)]
                crash = any("// crashes %s 1 in 3" % test[1] in other for other in code.values()) and int(os.environ.get("UR_RUN", "1")) % 3 == 1
                fails = "// fails" in line and "// fails run" not in line or fails_now(line) or crash or any(other.endswith("// mutated") for other in seen)
                failed = failed or fails
                print(json.dumps({"Action": "run", "Package": package, "Test": test[1]}))
                print(json.dumps({"Action": "fail" if fails else "pass", "Package": package, "Test": test[1], "Elapsed": 0.01}))
        print(json.dumps({"Action": "fail" if failed else "pass", "Package": package, "Elapsed": 0.02}))
        status = status or int(failed)
    return status


def go_fuzz():
    # its coverage stops growing in the sixth minute; each time it finds the crash it keeps the input, and is started again
    target, minutes = re.fullmatch(r"\^(\w+)\$", option("-fuzz")), re.fullmatch(r"(\d+)m", option("-fuzztime"))
    if not target or not minutes:
        sys.exit("go test -fuzz has no end without -fuzztime")
    crash = [re.search(r"// crashes %s 1 in 3, (\d+) hits" % target[1], line) for _, lines in sources(".go") for line in lines]
    for hit in range(sum(int(found[1]) for found in crash if found)):
        print("    Failing input written to testdata/fuzz/%s/%016x" % (target[1], hit + 1))
    for minute in range(int(minutes[1]) + 1):
        grown = min(minute, 6)
        print("fuzz: elapsed: %dm0s, execs: %d (1353/sec), new interesting: %d (total: %d)" % (minute, minute * 81180, grown, 41 + grown))
    return 1 if any(crash) else 0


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
        return go_fuzz()
    if ARGS[:2] == ["fix", "-diff"]:
        return go_fix()
    sys.exit("go %s: unknown command" % " ".join(ARGS))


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


sys.exit({"uv": uv, "cargo": cargo, "gremlins": gremlins, "go": go, "deadcode": deadcode, "knip": knip, "vitest": vitest, "stryker": stryker, "gradle": gradle}[NAME]())
