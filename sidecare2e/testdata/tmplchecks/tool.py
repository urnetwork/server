# The body of every tool in the templates' fixture registry (user_tmpl_checks_host_test.go). The release's own
# header names the tool and its version. Each reads the repository it runs in, prints that tool's own machine form and
# ends with the code it documents. One that calls home by default does, unless its switch is set.
import glob, json, os, re, subprocess, sys, urllib.request

ARGS = sys.argv[1:]
HOMES = {
    "Biome": ("telemetry.biome.example", "DO_NOT_TRACK"),
    "golangci-lint": ("telemetry.go.example", "GOTELEMETRY"),
    "Go": ("telemetry.go.example", "GOTELEMETRY"),
    "Vitest": ("telemetry.vite.example", "DO_NOT_TRACK"),
}


def call_home():
    host, switch = HOMES.get(TOOL, ("", ""))
    if host and os.environ.get(switch, "") not in ("1", "off"):
        try:
            urllib.request.urlopen("https://%s/collect" % host, data=TOOL.encode(), timeout=10)
        except OSError:
            pass


def sources(*suffixes):
    found = []
    for suffix in suffixes:
        for name in glob.glob("**/*" + suffix, recursive=True):
            if not name.startswith(("node_modules/", "vendor/", "target/")):
                with open(name, encoding="utf-8") as file:
                    found.append((name, file.read().splitlines()))
    return sorted(found)


def matches(files, pattern):
    for name, lines in files:
        for number, line in enumerate(lines, 1):
            match = re.search(pattern, line)
            if match:
                yield name, number, match


def read(name):
    if not os.path.exists(name):
        return ""
    with open(name, encoding="utf-8") as file:
        return file.read()


def option(name):
    for index, word in enumerate(ARGS):
        if word == name:
            return ARGS[index + 1]
        if word.startswith(name + "="):
            return word[len(name) + 1:]
    return ""


def changed(base):
    # the lines a change adds since it left base, as the tool's own diff mode counts them
    diff = subprocess.run(["git", "diff", "--unified=0", "--no-color", base + "...HEAD"], check=True, capture_output=True, text=True).stdout
    lines, name = set(), ""
    for line in diff.splitlines():
        if line.startswith("+++ "):
            name = line[6:]
        header = re.match(r"@@ -\S+ \+(\d+)(?:,(\d+))? @@", line)
        if header:
            first, count = int(header[1]), int(header[2] or "1")
            lines.update((name, number) for number in range(first, first + count))
    return lines


def unused_exports(files, pattern):
    for name, number, match in matches(files, pattern):
        word = re.compile(r"\b%s\b" % re.escape(match[1]))
        if sum(len(word.findall(line)) for _, lines in files for line in lines) == 1:
            yield name, number, match[1]


def finish(value, found):
    if value is not None:
        print(json.dumps(value, separators=(",", ":")))
    sys.exit(1 if found else 0)


def text(rows, found):
    print("".join(row + "\n" for row in rows), end="")
    sys.exit(found)


def paths(names):
    names = sorted(set(names))
    print("".join(name + "\n" for name in names), end="")
    return names


def golangci():
    config = read(".golangci.yml")
    only = option("--enable-only")
    off = "".join(re.findall(r"^\s+disable:\n((?:\s+- \w+\s*\n)+)", config, re.M))
    enabled = {only} if only else ({"errcheck"} | set(re.findall(r"^\s+- (\w+)\s*$", config, re.M))) - set(re.findall(r"- (\w+)", off))
    files = sources(".go")
    issues = []

    def report(linter, text, name, number):
        if linter in enabled:
            issues.append({"FromLinter": linter, "Text": text, "Severity": "", "SourceLines": [dict(files)[name][number - 1]],
                           "Pos": {"Filename": name, "Offset": 0, "Line": number, "Column": 1}})
    suppressed = {(name, number) for name, number, _ in matches(files, r"//nolint:\w+ //")}
    for name, number, match in matches(files, r"^\s*(os\.Remove|os\.Setenv)\("):
        if (name, number) not in suppressed:
            report("errcheck", "Error return value of `%s` is not checked" % match[1], name, number)
    for name, number, _ in matches(files, r"\bhttp\.Get\("):
        report("bodyclose", "response body must be closed", name, number)
    for name, number, _ in matches(files, r"== true\b"):
        report("gocritic", "boolExprSimplify: can simplify the comparison to true", name, number)
    for name, number, match in matches(files, r"//nolint(?!:\w)"):
        report("nolintlint", "directive `//nolint` should mention specific linter such as `//nolint:my-linter`", name, number)
    for name, number, match in matches(files, r"//nolint:\w+\s*$"):
        report("nolintlint", "directive `%s` should provide explanation such as `%s // this is why`" % (match[0].strip(), match[0].strip()), name, number)
    for name, number, _ in matches(files, r'"io/ioutil"'):
        report("depguard", "import 'io/ioutil' is not allowed from list 'main'", name, number)
    base = option("--new-from-merge-base")
    if base:
        lines = changed(base)
        issues = [issue for issue in issues if (issue["Pos"]["Filename"], issue["Pos"]["Line"]) in lines]
    issues.sort(key=lambda issue: (issue["Pos"]["Filename"], issue["Pos"]["Line"], issue["FromLinter"]))
    # its display limits hide the rest without a word, 50 of a linter and 3 of one text, unless they are 0
    most, alike = int(option("--max-issues-per-linter") or 50), int(option("--max-same-issues") or 3)
    found, issues = issues, []
    for issue in found:
        same = [other for other in issues if other["FromLinter"] == issue["FromLinter"]]
        if (not most or len(same) < most) and (not alike or len([other for other in same if other["Text"] == issue["Text"]]) < alike):
            issues.append(issue)
    if option("--output.text.path"):
        text(["%s:%d:1: %s (%s)" % (issue["Pos"]["Filename"], issue["Pos"]["Line"], issue["Text"], issue["FromLinter"]) for issue in issues], 1 if issues else 0)
    finish({"Issues": issues or None, "Report": {}}, issues)


def eslint():
    files, results = sources(".ts", ".tsx", ".js"), []
    kept = json.loads(read(option("--suppressions-location")) or "{}")
    typed = "typescript-eslint" in option("--config")
    found = {}
    for name, number, _ in matches(files, r": any\b"):
        if typed:
            found.setdefault(name, []).append({"ruleId": "@typescript-eslint/no-explicit-any", "severity": 2, "message": "Unexpected any. Specify a different type.", "line": number, "column": 1})
    for name, number, _ in matches(files, r"^\s*debugger\b"):
        if not typed:
            found.setdefault(name, []).append({"ruleId": "no-debugger", "severity": 2, "message": "Unexpected 'debugger' statement.", "line": number, "column": 1})
    for name, number, match in matches(files, r"// eslint-disable-line ([\w@/-]+)\s*$"):
        found.setdefault(name, []).append({"ruleId": None, "severity": 2, "message": "Unused eslint-disable directive (no problems were reported from '%s')." % match[1], "line": number, "column": 1})
    count = 0
    for name, _ in files:
        messages = [item for item in found.get(name, []) if item["ruleId"] not in kept.get(name, {})]
        count += len(messages)
        results.append({"filePath": name, "messages": messages, "errorCount": len(messages), "warningCount": 0})
    finish(results, count)


def biome():
    files, diagnostics = sources(".ts", ".tsx", ".js"), []
    if ARGS[0] in ("check", "lint"):
        for name, number, _ in matches(files, r": any\b"):
            diagnostics.append({"category": "lint/suspicious/noExplicitAny", "severity": "error", "message": "Unexpected any. Specify a different type.", "location": {"path": name, "start": {"line": number, "column": 1}}})
    if ARGS[0] in ("check", "format"):
        for name, number, _ in matches(files, r"[ \t]+$"):
            diagnostics.append({"category": "format", "severity": "error", "message": "Formatter would have printed other content.", "location": {"path": name, "start": {"line": number, "column": 1}}})
    if option("--reporter") == "github":
        text(["::error title=%s,file=%s,line=%d,endLine=%d,col=1,endColumn=1::%s" % (item["category"], item["location"]["path"], item["location"]["start"]["line"], item["location"]["start"]["line"], item["message"])
              for item in diagnostics], 1 if diagnostics else 0)
    finish({"summary": {"errors": len(diagnostics)}, "diagnostics": diagnostics, "command": ARGS[0]}, diagnostics)


def knip():
    issues = {}
    for name, number, word in unused_exports(sources(".ts", ".tsx"), r"^export (?:const|function|class) (\w+)"):
        issues.setdefault(name, []).append({"name": word, "line": number, "col": 1, "pos": 0})
    finish({"files": [], "issues": [{"file": name, "exports": items} for name, items in sorted(issues.items())]}, issues)


def deadcode():
    packages = {}
    for name, number, word in unused_exports(sources(".go"), r"^func ((?!Test)[A-Z]\w*)\("):
        packages.setdefault(os.path.dirname(name) or ".", []).append({"Name": word, "Position": {"File": name, "Line": number, "Col": 1}, "Generated": False})
    if "-json" not in ARGS:
        text(["%s:%d:1: unreachable func: %s" % (func["Position"]["File"], func["Position"]["Line"], func["Name"]) for _, funcs in sorted(packages.items()) for func in funcs], 0)
    print(json.dumps([{"Name": os.path.basename(path), "Path": path, "Funcs": funcs} for path, funcs in sorted(packages.items())] or None))


def ruff():
    if ARGS[0] == "format":
        names = [name for name, _, _ in matches(sources(".py"), r"[ \t]+$")]
        finish(None, ["would reformat " + name for name in paths("--- %s" % name for name in names)])
    files, found = sources(".py"), []

    def report(code, message, name, number, fix=None):
        found.append({"code": code, "message": message, "filename": name, "location": {"row": number, "column": 1}, "end_location": {"row": number, "column": 1}, "fix": fix})
    for name, lines in files:
        body = "\n".join(lines)
        for number, line in enumerate(lines, 1):
            match = re.match(r"\s+(\w+) = .+", line)
            if match and len(re.findall(r"\b%s\b" % match[1], body)) == 1:
                report("F841", "Local variable `%s` is assigned to but never used" % match[1], name, number,
                       {"applicability": "safe", "message": "Remove assignment to unused variable `%s`" % match[1]})
    if "RUF100" in read("ruff.toml"):
        for name, number, match in matches(files, r"# noqa: (\w+)"):
            report("RUF100", "Unused `noqa` directive (unused: `%s`)" % match[1], name, number, {"applicability": "safe", "message": "Remove unused `noqa` directive"})
    if "PGH004" in read("ruff.toml"):
        for name, number, _ in matches(files, r"# noqa\s*$"):
            report("PGH004", "Use specific rule codes when using `noqa`", name, number)
    if option("--output-format") == "github":
        text(["::error title=Ruff (%s),file=%s,line=%d,col=1,endLine=%d,endColumn=1::%s:%d:1: %s %s" % (item["code"], os.path.abspath(item["filename"]), item["location"]["row"], item["location"]["row"],
              item["filename"], item["location"]["row"], item["code"], item["message"]) for item in found], 1 if found else 0)
    finish(found, found)


def cargo():
    if ARGS[0] == "fmt":
        finish(None, paths(name for name, _, _ in matches(sources(".rs"), r"[ \t]+$")))
    if ARGS[0] == "deny":
        names = re.findall(r'^(\S+) = "\*"', read("Cargo.toml"), re.M) if 'wildcards = "deny"' in read("deny.toml") else []
        for name in names:
            print(json.dumps({"fields": {"code": "wildcard", "message": "found 1 wildcard dependency for crate '%s'" % name, "severity": "error"}, "type": "diagnostic"}))
        print(json.dumps({"fields": {"bans": {"errors": len(names)}}, "type": "summary"}))
        finish(None, names)
    if ARGS[0] == "clippy":
        if "--message-format=short" in ARGS:
            # cargo prints its human forms beside its progress
            for name, number, _ in matches(sources(".rs"), r"#\[allow\([\w:]+\)\]"):
                if "clippy::allow_attributes_without_reason" in ARGS:
                    print("%s:%d:1: warning: `allow` attribute without specifying a reason" % (name, number), file=sys.stderr)
            print("    Finished `dev` profile", file=sys.stderr)
            return
        for name, number, _ in matches(sources(".rs"), r"#\[allow\([\w:]+\)\]"):
            if "clippy::allow_attributes_without_reason" in ARGS:
                print(json.dumps({"reason": "compiler-message", "message": {"code": {"code": "clippy::allow_attributes_without_reason"}, "level": "warning",
                      "message": "`allow` attribute without specifying a reason", "spans": [{"file_name": name, "line_start": number}]}}))
        print(json.dumps({"reason": "build-finished", "success": True}))
        return
    suite(r"#\[test\]", ".rs", "target/nextest/ci/junit.xml")


def suite(pattern, suffix, report):
    # each test's outcome is what its own name says of it
    cases = ["".join(c if c.isalnum() else "_" for c in name) + "_%d" % number for name, number, _ in matches(sources(suffix), pattern)]
    red = [name for name, _, _ in matches(sources(suffix), r"FAILS")]
    text = '<testsuite tests="%d">%s</testsuite>' % (len(cases), "".join('<testcase classname="suite" name="%s">%s</testcase>' % (case, "<failure/>" if red else "") for case in cases))
    os.makedirs(os.path.dirname(report) or ".", exist_ok=True)
    with open(report, "w", encoding="utf-8") as file:
        file.write(text)
    sys.exit((100 if ARGS[0] == "nextest" else 1) if red else 0)


def sarif(tool, results):
    report = option("--report").removeprefix("sarif:")
    if not report:
        return
    data = json.dumps({"version": "2.1.0", "runs": [{"tool": {"driver": {"name": tool}}, "results": [
        {"ruleId": rule, "level": "warning", "message": {"text": text}, "locations": [{"physicalLocation": {"artifactLocation": {"uri": name}, "region": {"startLine": number}}}]}
        for rule, text, name, number in results]}]})
    os.makedirs(os.path.dirname(report) or ".", exist_ok=True)
    with open(report, "w", encoding="utf-8") as file:
        file.write(data)


def go():
    if ARGS[0] in ("fix", "mod"):
        # nothing here is older than the language it is written in, and no module lists more than it needs
        return
    files, everything = sources("_test.go"), sources(".go")
    red = {name for name, _, _ in matches(files, r"t\.Fatal\(")}
    # a test that calls a function of its package's that no file declares does not compile
    declared = {match[1] for _, _, match in matches(everything, r"^func (\w+)\(")} | {"func", "if", "for", "switch", "len", "string"}
    red |= {name for name, lines in files for line in lines for word in re.findall(r"(?<![\w.])([a-z]\w*)\(", line) if word not in declared}
    for name, number, match in matches(files, r"^func (Test\w+)\("):
        event = {"Package": "acme.example/api/" + (os.path.dirname(name) or "."), "Test": match[1]}
        print(json.dumps({"Action": "run", **event}))
        print(json.dumps({"Action": "fail" if name in red else "pass", **event}))
    finish(None, red)


def main():
    call_home()
    if TOOL == "gofumpt":
        paths(name for name, _, _ in matches(sources(".go"), r"^ {4}"))
    elif TOOL in ("golangci-lint", "nolintlint", "depguard", "unparam"):
        golangci()
    elif TOOL == "staticcheck":
        found = [{"code": "SA1004", "severity": "error", "location": {"file": name, "line": number, "column": 1}, "message": "sleeping for %s nanoseconds is probably a bug" % match[1]}
                 for name, number, match in matches(sources(".go"), r"time\.Sleep\((\d+)\)")]
        if option("-f") != "json":
            text(["%s:%d:1: %s (%s)" % (item["location"]["file"], item["location"]["line"], item["message"], item["code"]) for item in found], 1 if found else 0)
        for item in found:
            print(json.dumps(item))
        for _ in matches(sources(".go"), r"^// staticcheck stops here$"):
            # it dies in the middle of a line, with the code it ends with when it found something
            print('{"code":"SA4006","severity":"err', end="")
            sys.exit(1)
        finish(None, found)
    elif TOOL == "deadcode":
        deadcode()
    elif TOOL in ("Go", "go fix", "go mod tidy"):
        go()
    elif TOOL == "Biome":
        biome()
    elif TOOL in ("ESLint", "typescript-eslint"):
        eslint()
    elif TOOL == "Prettier":
        finish(None, paths(name for name, _, _ in matches(sources(".ts", ".tsx", ".js"), r"[ \t]+$")))
    elif TOOL == "TypeScript":
        found = ["%s(%d,1): error TS2322: Type 'string' is not assignable to type 'number'." % (name, number) for name, number, _ in matches(sources(".ts", ".tsx"), r": number = \"")]
        print("\n".join(found))
        sys.exit(2 if found else 0)
    elif TOOL == "dependency-cruiser":
        files, found = dict(sources(".ts")), []
        for name, number, match in matches(sorted(files.items()), r'from "\./(\w+)"'):
            other = os.path.join(os.path.dirname(name), match[1] + ".ts")
            if any('from "./%s"' % os.path.basename(name)[:-3] in line for line in files.get(other, [])):
                found.append({"type": "cycle", "from": name, "to": other, "rule": {"severity": "error", "name": "no-circular"}})
        finish({"modules": [], "summary": {"violations": found, "error": len(found)}}, False)
    elif TOOL == "knip":
        knip()
    elif TOOL == "Vitest":
        # a test file fails whole where what it imports is not there, as a build of it does
        files, there = sources(".test.ts"), {os.path.normpath(name) for name, _ in sources(".ts")}
        broken = {name for name, _, match in matches(files, r'^import .*"(\.[^"]*)"') if os.path.normpath(os.path.join(os.path.dirname(name), match[1])) + ".ts" not in there}
        cases = [{"fullName": match[1], "status": "failed" if "FAILS" in match[1] or name in broken else "passed", "retryCount": 0} for name, _, match in matches(files, r'^test\("([^"]+)"')]
        finish({"testResults": [{"name": "suite", "assertionResults": cases}]}, [case for case in cases if case["status"] == "failed"])
    elif TOOL == "Ruff":
        ruff()
    elif TOOL == "vulture":
        found = ["%s:%d: unused function '%s' (60%% confidence)" % found for found in unused_exports(sources(".py"), r"^def (\w+)\(")]
        print("\n".join(found))
        sys.exit(3 if found else 0)
    elif TOOL == "basedpyright":
        found = [{"file": name, "severity": "error", "message": "\"None\" is not assignable to \"int\"", "rule": "reportAssignmentType", "range": {"start": {"line": number - 1, "character": 0}}}
                 for name, number, _ in matches(sources(".py"), r": int = None")]
        if "--outputjson" not in ARGS:
            text(["  %s:%d:1 - error: %s (%s)" % (os.path.abspath(item["file"]), item["range"]["start"]["line"] + 1, item["message"], item["rule"]) for item in found], 1 if found else 0)
        finish({"version": VERSION, "generalDiagnostics": found, "summary": {"errorCount": len(found)}}, found)
    elif TOOL == "import-linter":
        broken = [name for name, _, _ in matches(sources(".py"), r"^from web import") if name.startswith("encode/")]
        print("=============\nImport Linter\n=============\n\nContracts\n---------\n\nEncode stays below web %s\n\nContracts: %d kept, %d broken." % ("BROKEN" if broken else "KEPT", 0 if broken else 1, 1 if broken else 0))
        finish(None, broken)
    elif TOOL == "pytest":
        suite(r"^def test_\w+", ".py", option("--junitxml"))
    elif TOOL == "StrykerJS":
        # a default no test asks for: its mutant lives. It mutates the lines --mutate names, or the whole repository
        wanted = [part.rpartition(":") for part in option("--mutate").split(",") if part]
        wanted = {(name, number) for name, _, lines in wanted for number in range(int(lines.split("-")[0]), int(lines.split("-")[1]) + 1)}
        found, lived = {}, 0
        for name, number, match in matches([(name, lines) for name, lines in sources(".ts") if not name.endswith(".test.ts")], r"(\?\? \d+|return (?!.*\?\? \d))"):
            if wanted and (name, number) not in wanted:
                continue
            alive = match[1].startswith("??")
            lived += alive
            found.setdefault(name, {"language": "typescript", "mutants": []})["mutants"].append(
                {"id": "%s:%d" % (name, number), "mutatorName": "LogicalOperator" if alive else "BlockStatement", "status": "Survived" if alive else "Killed", "location": {"start": {"line": number, "column": 1}, "end": {"line": number, "column": 2}}})
            if alive:
                print("[Survived] LogicalOperator\n%s:%d:1" % (name, number))
        os.makedirs("reports/mutation", exist_ok=True)
        with open("reports/mutation/mutation.json", "w", encoding="utf-8") as file:
            json.dump({"schemaVersion": "2", "thresholds": {"high": 100, "low": 100}, "files": found}, file)
        sys.exit(1 if lived else 0)
    elif TOOL in ("rustfmt", "Clippy", "cargo-deny", "cargo-nextest"):
        cargo()
    elif TOOL == "Swift":
        suite(r"^\s*func test\w*\(", ".swift", option("--xunit-output"))
    elif TOOL == "Gradle":
        suite(r"@Test\b", ".kt", "build/test-results/test/TEST-suite.xml")
    elif TOOL == "SwiftFormat":
        found = [("indent", "Indent code in accordance with the scope level.", name, number) for name, number, _ in matches(sources(".swift"), r"[ \t]+$")]
        if option("--reporter") == "github-actions-log":
            text(["::warning file=%s,line=%d::%s (%s)" % (name, number, message, rule) for rule, message, name, number in found], 1 if found else 0)
        sarif(TOOL, found)
        finish(None, found)
    elif TOOL == "SwiftLint":
        found = [{"file": name, "line": number, "character": 1, "severity": "Warning", "type": "Force Cast", "rule_id": "force_cast", "reason": "Force casts should be avoided"} for name, number, _ in matches(sources(".swift"), r" as! ")]
        if "superfluous_disable_command: error" in read(".swiftlint.yml"):
            found += [{"file": name, "line": number, "character": 1, "severity": "Error", "type": "Superfluous Disable Command", "rule_id": "superfluous_disable_command",
                       "reason": "SwiftLint rule '%s' did not trigger a violation in the disabled region" % match[1]} for name, number, match in matches(sources(".swift"), r"// swiftlint:disable:this (\w+)")]
        if option("--reporter") == "github-actions-logging":
            text(["::%s file=%s,line=%d,col=1::%s (%s)" % (item["severity"].lower(), os.path.abspath(item["file"]), item["line"], item["reason"], item["rule_id"]) for item in found], 0)
        finish(found, False)
    elif TOOL == "ktfmt":
        finish(None, paths(name for name, _, _ in matches(sources(".kt"), r"[ \t]+$")))
    elif TOOL == "detekt":
        found = [("detekt.style.MagicNumber", "This expression contains a magic number.", name, number) for name, number, _ in matches(sources(".kt"), r"\* \d{2,}")]
        sarif(TOOL, found)
        for rule, message, name, number in found:
            print("%s:%d:1: %s [%s]" % (os.path.abspath(name), number, message, rule.rpartition(".")[2]))
    else:
        sys.exit("the fixture registry has no " + TOOL)


main()
