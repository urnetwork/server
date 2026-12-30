import json
import os
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from run import SCHEDULED_TESTS, SEED_LIMIT, SUITE_GROUP_TESTS, USER_TESTS, WALL_MINUTES, WITHOUT_FAULTS, campaign_plan, package_plan, phase_minutes, run_package, shard_plan
from run import source_revisions, source_tips
from run import test_selection as select_tests
from run import test_worlds as suite_worlds
from run import planned_test, user_inventory, user_plan, verify_events
from suite_source import SuiteSource


class UserQualificationTest(unittest.TestCase):
    package = "example.test/sidecare2e"
    name = "TestE2eUserFind1"
    qualification = {"case": "FIND-1", "leg": "stack", "variant": "hosted", "seed": "42", "chaos": True}

    def event(self, action, **fields):
        return {"Package": self.package, "Action": action, **fields}

    def marker(self, **changes):
        observed = {**self.qualification, "faults": 1, **changes}
        return self.event("output", Test=self.name,
                          Output="    qualification_test.go:6: SIDECAR_E2E_QUALIFICATION " + json.dumps(observed) + "\n")

    def verify(self, output, after_pass=False, qualification=True):
        events = [self.event("start"), self.event("run", Test=self.name)]
        terminal = self.event("pass", Test=self.name)
        events.extend([terminal, *output] if after_pass else [*output, terminal])
        events.append(self.event("pass"))
        with tempfile.TemporaryDirectory() as directory:
            log = Path(directory) / "events.jsonl"
            log.write_text("\n".join(map(json.dumps, events)), encoding="utf-8")
            _, _, problems, observed = verify_events(log, self.package, [self.name],
                                                       self.qualification if qualification else None)
        if problems or not qualification:
            self.assertIsNone(observed)
        else:
            self.assertEqual({**self.qualification, "faults": 1}, observed)
        return problems

    def test_accepts_only_one_matching_test_receipt(self):
        self.assertEqual([], self.verify([self.marker()]))
        self.assertTrue(self.verify([]))
        self.assertTrue(self.verify([self.marker(), self.marker()]))
        self.assertTrue(self.verify([self.marker()], after_pass=True))
        self.assertTrue(self.verify([{**self.marker(), "Test": self.name + "/unrelated"}]))

    def test_checks_observed_variant_seed_and_chaos(self):
        for changes in ({"variant": "store"}, {"seed": "43"}, {"chaos": False}, {"chaos": 1}, {"faults": 0}):
            with self.subTest(changes=changes):
                self.assertTrue(self.verify([self.marker(**changes)]))

    def test_existing_package_phase_needs_no_user_receipt(self):
        self.assertEqual([], self.verify([], qualification=False))

    def test_rejects_malformed_receipts_and_later_subtests(self):
        marker = self.marker()
        empty = {**marker, "Output": "    qualification_test.go:6: SIDECAR_E2E_QUALIFICATION\n"}
        duplicate_key = {**marker, "Output": marker["Output"].replace('"variant":', '"variant": "store", "variant":')}
        child = self.name + "/hosted"
        self.assertTrue(self.verify([marker, empty]))
        self.assertTrue(self.verify([duplicate_key]))
        self.assertTrue(self.verify([marker, self.event("run", Test=child), self.event("pass", Test=child)]))

    def test_rejects_subtest_events_without_their_parent(self):
        child = self.name + "/hosted/reader"
        events = [self.event("run", Test=child), self.event("pass", Test=child), self.marker()]
        self.assertTrue(any("outside the parent test run" in problem for problem in self.verify(events)))

    def test_scheduled_phase_gets_the_recorded_seed(self):
        phases = package_plan("go", "example.test", {("sidecare2e", False): [self.name]}, 42)
        self.assertEqual({"SIDECAR_E2E_SEED": "42"}, phases[0]["environment"])

    def test_the_suites_tests_run_in_groups_with_time_for_each(self):
        tests = [f"TestE2eWorld{index}" for index in range(2 * SUITE_GROUP_TESTS + 1)]
        phases = package_plan("go", "example.test", {("sidecare2e", False): tests, ("sidecare2e", True): ["TestE2eWorldGitHost"],
                                                     ("api", False): ["TestRoutes"]}, 42)
        self.assertEqual([*tests, "TestE2eWorldGitHost", "TestRoutes"], [name for phase in phases for name in phase["required"]])
        self.assertEqual([60, 60, 10, 10, 10], [phase["minutes"] for phase in phases])
        self.assertEqual(len(phases), len({phase["log_prefix"] for phase in phases}))
        self.assertTrue(all(phase["minutes"] <= min(WALL_MINUTES["nightly"], WALL_MINUTES["full"]) for phase in phases))

    def test_no_process_shares_the_ur_that_asks_a_cases_own_dns(self):
        internet = [name for name, world in suite_worlds().items() if world[2]]
        inside = ["TestE2eTerminalInviteLetsAPersonIn", "TestE2eTerminalMailInsideTheNetworkOnPro"]
        self.assertLess(1, len(internet))
        tests = [inside[0], *internet, inside[1]]
        phases = package_plan("go", "example.test", {("sidecare2e", True): tests}, 42)
        self.assertEqual([inside, internet], [phase["required"] for phase in phases])

    def test_a_replay_names_cases_and_package_tests_and_nothing_it_lacks(self):
        users = user_inventory(USER_TESTS)
        selection = {("sidecare2e", False): ["TestE2eWorldSmoke", "TestE2eBlogger"], ("api", False): ["TestSidecarSyncRoutes"]}
        qualified = {("TestE2eUserWeb1", "hosted"): (), ("TestE2eUserFind1", "hosted"): (), ("TestE2eUserFind1Again", "hosted"): ()}

        def names(*tests, leg=None):
            options = SimpleNamespace(mode="nightly", leg=leg, test=list(tests), variant=None)
            return [name for phase in campaign_plan(options, "go", "example.test", users, selection, qualified, 42)
                    if "command" in phase for name in phase["required"]]

        self.assertEqual(["TestE2eBlogger", "TestE2eUserWeb1"], names("WEB-1", "TestE2eBlogger"))
        self.assertEqual({"TestE2eUserFind1", "TestE2eUserFind1Again"}, set(names("FIND-1")))
        self.assertEqual(["TestE2eUserFind1Again"], names("TestE2eUserFind1Again", leg="stack"))
        for tests, leg in ((("WEB-1", "WEB-99"), None), (("TestE2eBlogger",), "stack")):
            with self.subTest(tests=tests), self.assertRaisesRegex(ValueError, tests[-1]):
                names(*tests, leg=leg)

    def test_full_user_plan_shards_every_variant_and_seed_once(self):
        users = user_inventory(USER_TESTS)
        variants = {(test.name, variant): () for test in users.values() for variant in test.stack}
        options = SimpleNamespace(mode="full", leg="stack", test=None, variant=None)
        last_seed = SEED_LIMIT - 1
        plan = user_plan(options, "go", "example.test", users, variants, last_seed)

        shards = [shard_plan(plan, (index, 17)) for index in range(1, 18)]
        phases = [phase for shard in shards for phase in shard]
        expected = {(name, variant, str(seed)) for name, variant in variants
                    for seed in ((last_seed,) if name in WITHOUT_FAULTS else (last_seed, 0, 1))}
        observed = {(phase["required"][0], phase["variant"], phase["seed"]) for phase in phases}
        self.assertEqual(expected, observed)
        self.assertEqual(len(expected), len(phases))
        self.assertEqual(len(phases), len({phase["log_prefix"] for phase in phases}))
        for phase in phases:
            self.assertEqual({
                "SIDECAR_E2E_LEG": "stack",
                "SIDECAR_E2E_VARIANT": phase["variant"],
                "SIDECAR_E2E_SEED": phase["seed"],
                "SIDECAR_E2E_CHAOS": "0" if phase["required"][0] in WITHOUT_FAULTS else "1",
            }, phase["environment"])

    def test_a_case_ends_at_its_bound_before_go_test_ends_it(self):
        users = user_inventory(USER_TESTS)
        variants = {(test.name, variant): () for test in users.values() for variant in test.stack}
        options = SimpleNamespace(mode="nightly", leg="stack", test=["NET-4", "FIND-1"], variant="hosted")
        for phase in user_plan(options, "go", "example.test", users, variants, 42):
            bound = 5 if planned_test(users, phase["required"][0]).priority == "P0" else 10
            self.assertEqual(bound, phase["minutes"])
            command = phase["command"]
            self.assertEqual(f"{bound + 2}m", command[command.index("-timeout") + 1])
        for seconds, said in ((299.9, []), (301.2, [f"{self.name} took 301 seconds, past its bound of 5 minutes"])):
            events = [self.event("start"), self.event("run", Test=self.name),
                      self.event("pass", Test=self.name, Elapsed=seconds), self.event("pass", Elapsed=seconds + 9)]
            with self.subTest(seconds=seconds), tempfile.TemporaryDirectory() as directory:
                log = Path(directory) / "events.jsonl"
                log.write_text("\n".join(map(json.dumps, events)), encoding="utf-8")
                self.assertEqual(said, verify_events(log, self.package, [self.name], bound_minutes=5)[2])

    def test_tagged_user_qualifier_affects_only_its_variant(self):
        users = user_inventory(USER_TESTS)
        baseline = "sidecar_pending,sidecar_e2e,sidecar_localstack,sidecar_testhooks,sidecar_native_s5"
        with tempfile.TemporaryDirectory() as directory:
            schedule = Path(directory) / "scheduled-tests.txt"
            schedule.write_text(
                "nightly stack - sidecare2e TestE2eWorldSmoke\n"
                "nightly stack - controller TestSidecarSyncVersionsAndCore\n"
                "user stack hosted sidecare2e TestE2eUserWeb1 tags=sidecar_native_s5,sidecar_page_console\n"
                # A tag that every user phase has already changes nothing.
                "user stack hosted sidecare2e TestE2eUserFind1 tags=sidecar_testhooks\n", encoding="utf-8")
            with patch("run.SCHEDULED_TESTS", schedule):
                for mode, seeds in (("smoke", ("42",)), ("nightly", ("42",)), ("full", ("42", "43", "44"))):
                    with self.subTest(mode=mode):
                        _, qualified = select_tests(mode, users)
                        options = SimpleNamespace(mode=mode, leg="stack", test=["WEB-1"], variant="hosted")
                        phases = user_plan(options, "go", "example.test", users, qualified, 42)
                        self.assertEqual(list(seeds), [phase["seed"] for phase in phases])
                        for phase in phases:
                            self.assertEqual(["TestE2eUserWeb1"], phase["required"])
                            self.assertEqual(baseline + ",sidecar_page_console", phase["command"][7])
                        options.test = ["FIND-1"]
                        control = user_plan(options, "go", "example.test", users, qualified, 42)
                        self.assertTrue(control)
                        self.assertTrue(all(phase["command"][7] == baseline for phase in control))

                options = SimpleNamespace(mode="nightly", leg="stack", test=["WEB-1"], variant="store")
                _, qualified = select_tests(options.mode, users)
                store, = user_plan(options, "go", "example.test", users, qualified, 42)
                self.assertIn("unavailable", store)
                self.assertNotIn("command", store)

    def test_an_also_case_runs_under_its_planned_case(self):
        users = user_inventory(USER_TESTS)
        with tempfile.TemporaryDirectory() as directory:
            schedule = Path(directory) / "scheduled-tests.txt"
            with patch("run.SCHEDULED_TESTS", schedule):
                schedule.write_text("user stack hosted sidecare2e TestE2eUserBot1\n"
                                    "user stack hosted sidecare2e TestE2eUserBot1LostPhone\n"
                                    "user stack default sidecare2e TestE2eUserBot10LostPhone\n", encoding="utf-8")
                _, qualified = select_tests("smoke", users)
                options = SimpleNamespace(mode="nightly", leg="stack", test=None, variant=None)
                phases = [phase for phase in user_plan(options, "go", "example.test", users, qualified, 42) if "command" in phase]
                self.assertEqual({("BOT-1", "TestE2eUserBot1"), ("BOT-1", "TestE2eUserBot1LostPhone"),
                                  ("BOT-10", "TestE2eUserBot10LostPhone")},
                                 {(phase["case"], phase["required"][0]) for phase in phases})
                options = SimpleNamespace(mode="smoke", leg=None, test=None, variant=None)
                smoke = [phase["required"][0] for phase in user_plan(options, "go", "example.test", users, qualified, 42)]
                self.assertIn("TestE2eUserBot1", smoke)
                self.assertNotIn("TestE2eUserBot1LostPhone", smoke)
                # its own world may be a variant its case is not planned on, but no variant that no case knows
                schedule.write_text("user stack island sidecare2e TestE2eUserStore3LargeFileAtHome\n", encoding="utf-8")
                self.assertEqual({("TestE2eUserStore3LargeFileAtHome", "island"): ()}, select_tests("smoke", users)[1])
                for row in ("island sidecare2e TestE2eUserStore3", "iland sidecare2e TestE2eUserStore3LargeFileAtHome"):
                    schedule.write_text(f"user stack {row}\n", encoding="utf-8")
                    with self.subTest(row=row), self.assertRaises(ValueError):
                        select_tests("smoke", users)
                for name in ("TestE2eUserBot1lostphone", "TestE2eUserBot1_LostPhone", "TestE2eUserUnplanned1"):
                    schedule.write_text(f"user stack hosted sidecare2e {name}\n", encoding="utf-8")
                    with self.subTest(name=name), self.assertRaises(ValueError):
                        select_tests("smoke", users)

    def test_the_checked_in_schedule_is_valid(self):
        users = user_inventory(USER_TESTS)
        for mode in WALL_MINUTES:
            with self.subTest(mode=mode):
                self.assertTrue(select_tests(mode, users)[1])

    def test_a_phase_that_cannot_run_takes_none_of_a_shards_time(self):
        plan = [{"minutes": 10, "unavailable": "no"}, {"minutes": 10}, {"minutes": 10, "unavailable": "no"}, {"minutes": 5},
                {"minutes": 5}]
        shards = [shard_plan(plan, (index, 2)) for index in (1, 2)]
        self.assertEqual([10, 10], [sum(map(phase_minutes, shard)) for shard in shards])
        self.assertEqual(len(plan), sum(map(len, shards)))

    def test_a_skip_or_a_failure_names_its_reason(self):
        for action, output, reason in (
                ("skip", "    user_enclave_test.go:9: requires a cloud account\n", "skipped: requires a cloud account"),
                ("fail", "    user_shop_test.go:9: the shop opened\n    user_shop_test.go:15: the order was placed\n"
                         "    user_shop_test.go:20: no reply reached the shop\n    user_shop_test.go:98: the shop closed\n"
                         "    user_shop_test.go:99: SIDECAR_E2E_CLOSE {}\n",
                 "failed: the order was placed | no reply reached the shop | the shop closed"),
                ("fail", "panic: the world did not close\n", "failed: panic: the world did not close")):
            events = [self.event("start"), self.event("run", Test=self.name),
                      *(self.event("output", Test=self.name, Output=line) for line in output.splitlines(keepends=True)),
                      self.event("output", Test=self.name, Output=f"--- {action.upper()}: {self.name} (0.00s)\n"),
                      self.event(action, Test=self.name), self.event("pass")]
            with self.subTest(reason=reason), tempfile.TemporaryDirectory() as directory:
                log = Path(directory) / "events.jsonl"
                log.write_text("\n".join(map(json.dumps, events)), encoding="utf-8")
                _, _, problems, _ = verify_events(log, self.package, [self.name])
                self.assertEqual(f"{self.name} {reason}", problems[0])

    def test_every_scheduled_test_exists_in_the_build_its_row_gets(self):
        """Go passes a run whose named test is not in the build, so a wrong row would only show as `not run`."""
        users = user_inventory(USER_TESTS)
        selection, qualified = select_tests("full", users)
        options = SimpleNamespace(mode="full", leg=None, test=None, variant=None)
        server, held, missing = USER_TESTS.parent.parent, {}, []
        for phase in campaign_plan(options, "go", "example.test", users, selection, qualified, 42):
            if "command" not in phase or phase.get("seed") not in (None, "42"):
                continue
            package, tags = phase["command"][-1], {"linux", "arm64", *phase["command"][phase["command"].index("-tags") + 1].split(",")}
            if (package, frozenset(tags)) not in held:
                names = held[(package, frozenset(tags))] = set()
                for path in (server / package).glob("*_test.go"):
                    source = path.read_text(encoding="utf-8")
                    build = re.search(r"^//go:build (.*)$", source.partition("\npackage ")[0], re.M)
                    rule = re.sub(r"\w+", lambda word: str(word[0] in tags), build[1]) if build else "True"
                    if eval(rule.replace("&&", " and ").replace("||", " or ").replace("!", " not "), {}):  # noqa: S307
                        names.update(re.findall(r"^func (Test\w+)\(", source, re.M))
            missing += [f"{package} {name}" for name in phase["required"] if name not in held[(package, frozenset(tags))]]
        self.assertEqual([], missing)

    def test_every_test_is_planned_or_says_why_not(self):
        """A test without a row runs in no campaign, so nobody learns when it breaks: 137 were so once, and four whole cases
        that only user-tests.tsv named. One that cannot run has a line `# Not scheduled: <test>, for <reason>.` in
        scheduled-tests.txt, or `<test> on <variant>` where its other variants do."""
        users = user_inventory(USER_TESTS)
        selection, qualified = select_tests("full", users)
        scheduled = {name for name, _ in qualified}.union(*(names for (package, _), names in selection.items() if package == "sidecare2e"))
        # A file for the build without sidecar_e2e is a test of the server's plain `go test ./...`, and no campaign's.
        sources = [source for path in USER_TESTS.parent.glob("*_test.go")
                   if not (source := path.read_text(encoding="utf-8")).startswith("//go:build !sidecar_e2e\n")]
        written = {name for source in sources for name in re.findall(r"^func (Test\w+)\(\w+ \*testing\.T\)", source, re.M)}
        text = SCHEDULED_TESTS.read_text(encoding="utf-8")
        reasons = re.findall(r"^# Not scheduled: (\w+)(?: on (\w+))?, for \S.*\.$", text, re.M)
        self.assertEqual(len(re.findall(r"^# *Not scheduled", text, re.M)), len(set(reasons)), "a line that this check cannot read, or two alike")
        excepted = {name for name, variant in reasons if not variant}
        self.assertEqual([], sorted(written - scheduled - excepted))
        self.assertEqual([], sorted(excepted & scheduled | excepted - written))
        planned = {(user.name, variant) for user in users.values() if user.name not in excepted for variant in user.stack}
        self.assertEqual([], sorted(planned ^ {pair for pair in qualified if pair[0] in users} ^ {pair for pair in reasons if pair[1]}))

    def test_every_smoke_case_has_its_row(self):
        """Merges lost FIND-1's hosted row once, and the smoke then only said `not run`."""
        users = user_inventory(USER_TESTS)
        qualified = select_tests("smoke", users)[1]
        self.assertEqual([], [f"{user.name} {user.smoke}" for user in users.values()
                              if user.smoke != "-" and (user.name, user.smoke) not in qualified])

    def test_the_build_without_test_hooks_asks_for_none(self):
        """A lane builds the suite with the hooks alone, so one call in a file both builds share stops every scheduled run.
        What package server has in every build of its own, by a file with no build line, is no hook."""
        shared = [path for path in USER_TESTS.parent.glob("*_test.go")
                  if "sidecar_testhooks" not in re.search(r"^//go:build .*", path.read_text(encoding="utf-8"), re.M)[0]]
        built = [source for path in USER_TESTS.parent.parent.glob("*.go") if not path.name.endswith("_test.go")
                 and not re.search(r"^//go:build ", (source := path.read_text(encoding="utf-8")).partition("\npackage ")[0], re.M)]
        always = {f"server.{name}" for source in built for name in re.findall(r"^func (\w+ForTest)\(", source, re.M)}
        self.assertIn("server.UseIpDbFileForTest", always)
        self.assertEqual([], [f"{path.name} {name}" for path in shared
                              for name in re.findall(r"((?:\w+\.)?\w+ForTest)\(", path.read_text(encoding="utf-8")) if name not in always])

    def test_every_scheduled_case_can_print_the_receipt_its_row_needs(self):
        """A case that passes without its receipt, or with one that names no planned case, fails in every scheduled run."""
        users = user_inventory(USER_TESTS)
        suite, silent, longer = SuiteSource(), [], []
        for name in sorted({name for name, _ in select_tests("full", users)[1]}):
            source, case = suite.reach(name), planned_test(users, name).case
            if not suite.always_skips(name) and "SIDECAR_E2E_QUALIFICATION" not in source:
                silent.append(f"{case} {name}")
            # The plan knows SCOPE-6 alone, so a receipt of "SCOPE-6-uninstall" is refused.
            if ("userCaseOf(" not in source and 'strings.Cut(self.name, " ")' not in source and
                    ('QUALIFICATION {"case":%q' in source or "QUALIFICATION %s" in source) and
                    re.search(rf'\(t, "{case}[- ][a-z]', source)):
                longer.append(f"{case} {name}")
        self.assertEqual([], silent)
        self.assertEqual([], longer)

    def test_only_a_case_that_calls_no_service_reports_no_fault(self):
        """The weekly pass refuses a case that met no fault, and these two reporters always say 0. LIFE-5's loss past an
        erasure came in with one after every other case had a fault of its own."""
        users, suite = user_inventory(USER_TESTS), SuiteSource()
        self.assertEqual([], [name for name in sorted({name for name, _ in select_tests("full", users)[1]} - WITHOUT_FAULTS)
                              if re.search(r"\breportUser(Case|Gate)\(t", suite.reach(name))])

    def test_a_failure_names_the_error_that_go_marked(self):
        lines = (("    user_pay_test.go:70: the refund arrived\n", {}),
                 ("    user_pay_test.go:80: the case's own process: exit status 1\n", {"OutputType": "error"}),
                 ("            user_pay_test.go:95: the charge opened\n", {"OutputType": "error-continue"}),
                 ("            user_pay_test.go:96: the charge stayed open\n", {"OutputType": "error-continue"}),
                 ("            user_pay_test.go:97: the case ended\n", {"OutputType": "error-continue"}),
                 *((f"    user_pay_test.go:88: check {number} failed\n", {"OutputType": "error"}) for number in range(1, 4)),
                 ("    user_pay_test.go:90: the world closed\n", {}))
        events = [self.event("start"), self.event("run", Test=self.name),
                  *(self.event("output", Test=self.name, Output=line, **marks) for line, marks in lines),
                  self.event("fail", Test=self.name), self.event("fail")]
        with tempfile.TemporaryDirectory() as directory:
            log = Path(directory) / "events.jsonl"
            log.write_text("\n".join(map(json.dumps, events)), encoding="utf-8")
            _, _, problems, _ = verify_events(log, self.package, [self.name])
        self.assertEqual(f"{self.name} failed: the case's own process: exit status 1 | check 1 failed | check 2 failed | "
                         "the charge stayed open | the case ended", problems[0])

    def test_a_row_whose_tests_script_a_models_router_asks_for_the_test_hooks(self):
        """Without them the scripted model has no router, and its test fails at that line whatever the product does."""
        suite, bare = SuiteSource(), []
        for line in SCHEDULED_TESTS.read_text(encoding="utf-8").splitlines():
            words = line.split()
            # a user row's build always has the hooks
            if not words or words[0] not in ("nightly", "full") or words[3] != "sidecare2e" or words[-1].startswith("tags=") and "sidecar_testhooks" in words[-1]:
                continue
            bare += [name for name in words[4:] if name.startswith("Test") and re.search(r"\.Router\(", re.sub(r"//.*", "", suite.reach(name)))]
        self.assertEqual([], bare, "their row in scheduled-tests.txt needs tags=sidecar_testhooks")

    def test_the_launcher_keeps_the_walls_shards_are_planned_for(self):
        launcher = USER_TESTS.parent.parent / "sidecar-e2e.sh"
        units = {"m": 1, "h": 60}
        walls = {mode: int(count) * units[unit] for mode, count, unit in
                 re.findall(r"^ +(\w+)\) deadline=([0-9]+)([mh]) ;;$", launcher.read_text(encoding="utf-8"), re.M)}
        self.assertEqual(WALL_MINUTES, walls)

    def test_an_archive_pin_keeps_the_state_of_its_checkout(self):
        with tempfile.TemporaryDirectory() as directory:
            workspace = Path(directory).resolve()
            for name in ("server", "connect", "sdk", "sidecar"):
                (workspace / name).mkdir()
            revision = "a" * 40
            (workspace / "pins.tsv").write_text(f"connect\t{revision}\tclean\nsdk\t{revision}\tmodified\n"
                                                f"sidecar\t{revision}\n", encoding="utf-8")
            checkouts = [workspace / name for name in ("connect", "sdk", "sidecar")]
            with patch("run.Path.cwd", return_value=workspace / "server"):
                receipts = {Path(path).name: receipt for path, receipt in source_revisions(checkouts).items()}
        pin = {"revision": revision, "source": "archive pin"}
        self.assertEqual({"connect": {**pin, "modified": False}, "sdk": {**pin, "modified": True}, "sidecar": pin}, receipts)

    def test_gives_each_test_the_repo_tips_it_replays_from(self):
        tips = source_tips({"/work/server": {"revision": "a" * 40, "source": "git", "modified": True},
                            "/work/sidecar": {"revision": "b" * 40, "source": "archive pin"}, "/work/connect": {}})
        self.assertEqual("connect@unknown server@{}+modified sidecar@{}".format("a" * 40, "b" * 40), tips)
        phase = {"log_prefix": "tips", "package": self.package, "required": [], "environment": {"SIDECAR_E2E_SEED": "42"},
                 "command": [sys.executable, "-c", "import os; print(os.environ['SIDECAR_E2E_TIPS'], os.environ['SIDECAR_E2E_SEED'])"]}
        with tempfile.TemporaryDirectory() as directory:
            run_package(Path(directory), phase, tips)
            self.assertEqual(tips + " 42\n", (Path(directory) / "tips.jsonl").read_text(encoding="utf-8"))

    @unittest.skipUnless(sys.platform == "linux", "only Linux gives a process its descendants' orphans")
    def test_a_phase_leaves_nothing_running_for_the_next(self):
        # the runner in a process of its own, since what it adopts and ends is all below it. The phase dies as a test
        # binary does at its timeout: at once, with a daemon in a session of its own that has a child too
        daemon = "import subprocess, sys; subprocess.run([sys.executable, '-c', 'import time; time.sleep(600)', 'below'])"
        dies = ("import os, subprocess, sys; subprocess.Popen([sys.executable, '-c', {!r}, 'daemon'], start_new_session=True); "
                "os._exit(2)").format(daemon)
        runner = """
import json, sys, tempfile
from pathlib import Path
from run import adopt_orphans, processes_below, run_package
import os
adopt_orphans()
with tempfile.TemporaryDirectory() as directory:
    outcomes = [run_package(Path(directory), {"log_prefix": "phase", "package": "p", "required": [], "command": [sys.executable, "-c", code]}, "")
                for code in (sys.argv[1], "pass")]
print(json.dumps([[outcome.get("left_running") for outcome in outcomes], processes_below(os.getpid())]))
"""
        ended = subprocess.run([sys.executable, "-c", runner, dies], check=True, stdout=subprocess.PIPE, text=True, timeout=60,
                               cwd=Path(__file__).parent, env={**os.environ, "PYTHONPATH": str(Path(__file__).parent)})
        (left, after), running = json.loads(ended.stdout)
        self.assertTrue(left and all(command.endswith((" daemon", " below")) for command in left), left)
        self.assertEqual((None, {}), (after, running))

    def test_an_exact_repeat_is_one_row_and_a_contradiction_is_refused(self):
        users = user_inventory(USER_TESTS)
        user = "nightly stack - sidecare2e TestE2eWorldSmoke\nuser stack hosted sidecare2e TestE2eUserWeb1"
        package = "nightly stack - evshost TestHostReadyWithEverySeam"
        with tempfile.TemporaryDirectory() as directory:
            schedule = Path(directory) / "scheduled-tests.txt"
            with patch("run.SCHEDULED_TESTS", schedule):
                schedule.write_text(f"{user}\n{package}\n", encoding="utf-8")
                once = select_tests("full", users)
                schedule.write_text(f"{user}\n{package}\n{user}  # again\n{package}\n", encoding="utf-8")
                self.assertEqual(once, select_tests("full", users))
                schedule.write_text(f"{user}\n{package}\n{package} TestHostRunsAsItsBlockConfigsFormat\n", encoding="utf-8")
                self.assertEqual(["TestHostReadyWithEverySeam", "TestHostRunsAsItsBlockConfigsFormat"],
                                 select_tests("nightly", users)[0][("evshost", False)])
                suite = "nightly stack - sidecare2e TestE2eOutsidePartiesTeam"
                for rows in ((suite, f"{suite} tags=sidecar_testhooks"), (f"{suite} tags=sidecar_testhooks", suite)):
                    schedule.write_text("\n".join((user, package, *rows)), encoding="utf-8")
                    with self.subTest(rows=rows):
                        selection = select_tests("nightly", users)[0]
                        self.assertEqual(["TestE2eWorldSmoke"], selection[("sidecare2e", False)])
                        self.assertEqual(["TestE2eOutsidePartiesTeam"], selection[("sidecare2e", True)])
                # Two lanes' rows of one phase: with a tag that every user phase has, and in a row with another test.
                web = user.splitlines()[1]
                schedule.write_text(f"{user}\n{package}\n{web} tags=sidecar_native_s5\n{web} TestE2eUserWeb1Again\n", encoding="utf-8")
                self.assertEqual({**once[1], ("TestE2eUserWeb1Again", "hosted"): ()}, select_tests("full", users)[1])
                for row in (f"{web} tags=sidecar_page_console", package.replace("nightly", "full")):
                    schedule.write_text(f"{user}\n{package}\n{row}\n", encoding="utf-8")
                    with self.subTest(row=row), self.assertRaises(ValueError):
                        select_tests("full", users)

    def test_rejects_malformed_user_tag_qualifiers(self):
        users = user_inventory(USER_TESTS)
        prefix = "user stack hosted sidecare2e TestE2eUserWeb1 "
        with tempfile.TemporaryDirectory() as directory:
            schedule = Path(directory) / "scheduled-tests.txt"
            with patch("run.SCHEDULED_TESTS", schedule):
                for row in (prefix + "tags=", prefix + "tags=sidecar_native_s5,", prefix + "tags=-overlay",
                            prefix + "tags=sidecar_native_s5,sidecar_native_s5",
                            prefix + "tags=sidecar_native_s5 tags=sidecar_page_console",
                            prefix + "tags=sidecar_native_s5\n" + prefix + "tags=sidecar_other",
                            "nightly stack - sidecare2e TestE2eWorldSmoke tags=sidecar_native_s5"):
                    with self.subTest(row=row):
                        schedule.write_text(row + "\n", encoding="utf-8")
                        with self.assertRaises(ValueError):
                            select_tests("smoke", users)
                schedule.write_text(prefix + "TestE2eUserFind1 tags=sidecar_page_console\n", encoding="utf-8")
                self.assertEqual({(test, "hosted"): ("sidecar_page_console",) for test in ("TestE2eUserWeb1", "TestE2eUserFind1")},
                                 select_tests("smoke", users)[1])


if __name__ == "__main__":
    unittest.main()
