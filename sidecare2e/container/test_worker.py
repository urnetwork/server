"""Checks of the container driver, its go stand-in and make-inputs.py that need neither Docker nor a build."""

import hashlib
import importlib.machinery
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import worker  # noqa: E402
from suite_source import SuiteSource  # noqa: E402  worker puts the suite's folder in the path


# the constant that names a scripted desktop's ur to its case (user_site_desktop_test.go)
MODEL_WORDS = "userSite3DeskBinaryEnv"


def program(name):
    """One of this folder's programs whose file has no module's name."""
    loader = importlib.machinery.SourceFileLoader(re.sub(r"\W", "_", name), str(worker.CONTAINER / name))
    module = importlib.util.module_from_spec(importlib.util.spec_from_loader(loader.name, loader))
    loader.exec_module(module)
    return module


make_inputs = program("make-inputs.py")
REVISION = worker.revision


def scheduled_tests():
    users = worker.runner.user_inventory(worker.runner.USER_TESTS)
    selection, qualified = worker.runner.test_selection("full", users)
    return {name for name, _ in qualified} | {name for (package, _), tests in selection.items() if package == "sidecare2e"
                                              for name in tests}


def phase(name, minutes=5, **fields):
    return {"package": "example.test/sidecare2e", "required": [name], "minutes": minutes, "command": ["go"], **fields}


class DriverTest(unittest.TestCase):
    def test_shards_fit_the_wall_at_the_phases_own_limits(self):
        plan = [phase(f"Test{index}", 10) for index in range(19)] + [{**phase("Test19", 10), "unavailable": "no"}] * 40
        self.assertEqual(3, worker.shard_count(plan, "nightly"))
        self.assertEqual(4, worker.shard_count(plan, "smoke"))
        self.assertEqual(1, worker.shard_count(plan, "full"))

    def test_a_kernel_setting_has_a_shard_of_its_own(self):
        strict = phase("TestStrict", sysctl="net.ipv4.conf.all.rp_filter=1")
        plan = [phase("TestA"), strict, phase("TestB"), phase("TestC")]
        self.assertEqual(2, worker.shard_count(plan, "nightly"))
        for count in (2, 3):
            shards = [worker.runner.shard_plan(plan, (index, count)) for index in range(1, count + 1)]
            self.assertEqual([strict], shards[-1])
            self.assertEqual(["TestA", "TestB", "TestC"], sorted(row["required"][0] for shard in shards[:-1] for row in shard))
            self.assertEqual(["--sysctl", "net.ipv4.conf.all.rp_filter=1"], worker.sysctls(shards[-1]))
            self.assertEqual([], worker.sysctls(shards[0]))
        self.assertEqual([strict], worker.runner.shard_plan([strict], (1, 1)))
        self.assertEqual([], worker.sysctls(plan))

    def test_the_cases_that_answer_an_unlock_share_a_container_with_no_other(self):
        """Every other case runs on a computer without polkit, and its ur says so."""
        plan = [phase("TestA", 40), phase("TestAsks", 40, unlock=True), phase("TestStrict", sysctl="x=1"), phase("TestB", 40),
                phase("TestAsksToo", 40, unlock=True)]
        self.assertEqual(5, worker.shard_count(plan, "smoke"))
        for count in range(3, 9):
            shards = worker.runner.shard_plans(plan, count)
            self.assertEqual(count, len(shards))
            self.assertEqual(sorted(row["required"][0] for row in plan), sorted(row["required"][0] for shard in shards for row in shard))
            self.assertTrue(all(len(worker.runner.container_kinds(shard)) < 2 for shard in shards))
        # the plan marks them, by their rows in needs.tsv, and no group of the suite's own tests holds another beside them
        settings = SimpleNamespace(mode="full", leg=None, test=None, variant=None)
        users = worker.runner.user_inventory(worker.runner.USER_TESTS)
        needs = worker.read_needs()
        asking = {name for name, rows in needs.items() if any(need == "unlock" for need, _, _ in rows)}
        marked = [row for row in worker.runner.campaign_plan(settings, "go", "m", users, *worker.runner.test_selection("full", users), 1)
                  if "unlock" in row]
        self.assertEqual(sorted(asking), sorted(name for row in marked for name in row["required"]))

    def test_a_phase_its_shard_never_reached_is_a_failure(self):
        plan = [phase("TestE2eUserStart2", case="START-2", leg="stack", variant="hosted", seed="7", chaos=False),
                phase("TestE2eUserStore1", case="STORE-1", leg="stack", variant="hosted", seed="7", chaos=False)]
        with tempfile.TemporaryDirectory() as directory:
            run = Path(directory) / "shard-01/runs/one"
            run.mkdir(parents=True)
            done = {**plan[0], "status": "pass", "required_for_exit": True, "problems": [], "seconds": 3.0}
            (run / "results.jsonl").write_text(json.dumps(done) + "\n", encoding="utf-8")
            campaign = {"folder": Path(directory), "plan": plan}
            rows = worker.collect(campaign, 1)
            self.assertEqual(["pass", "no result"], [row["status"] for row in rows])
            self.assertTrue(rows[1]["required_for_exit"])
            self.assertIn("1 phases passed, 0 failed, 0 not run, 1 without a result, in 1 shards", worker.summary(rows, [1]))
            (run / "results.jsonl").write_text((json.dumps(done) + "\n") * 2, encoding="utf-8")
            with self.assertRaises(ValueError):
                worker.collect(campaign, 1)
            campaign["plan"] = plan[1:]
            (run / "results.jsonl").write_text(json.dumps(done) + "\n", encoding="utf-8")
            with self.assertRaises(ValueError):
                worker.collect(campaign, 1)

    def test_every_need_names_a_test_and_a_file_that_exist(self):
        sources = "".join(path.read_text(encoding="utf-8") for path in (worker.SERVER / "sidecare2e").glob("*_test.go"))
        for name, needs in worker.read_needs().items():
            self.assertIn(f"func {name}(", sources)
            for need, value, _ in needs:
                if need == "host-table":
                    for file in ("api_hosts_v1.json", "hosts"):
                        self.assertTrue((worker.SERVER / "sidecare2e/testdata" / value / file).is_file())

    def test_a_host_table_asks_of_each_service_what_sidecars_own_does(self):
        """`ur status` reads its rung from the table's requirements, so a table left behind shows a person another rung."""
        def rows(path):
            return {row["service"]: row for row in json.loads(path.read_text(encoding="utf-8"))["hosts"] if "service" in row}
        own = rows(worker.SERVER.parent / "sidecar/api_hosts_v1.json")
        tables = {path.parent.name: rows(path) for path in worker.HOST_TABLES.glob("*/api_hosts_v1.json")}
        self.assertIn(worker.DEFAULT_HOST_TABLE, tables)
        for name, table in tables.items():
            with self.subTest(table=name):
                self.assertEqual({service: row["requirement"] for service, row in own.items()},
                                 {service: row["requirement"] for service, row in table.items()})
        self.assertEqual({service: row["need"] for service, row in own.items()},
                         {service: row["need"] for service, row in tables[worker.DEFAULT_HOST_TABLE].items()})

    def test_an_older_release_gets_the_host_table_with_its_own_requirements(self):
        """Its ur refuses a list that names a requirement of a later one, and then runs no sidecar (LIFE-6)."""
        own = {"version": 1, "hosts": [{"host": "evs.example", "service": "evs", "requirement": "required"}, {"host": "ct.example", "requirement": "tls"}]}
        table = {"version": 1, "user_root": "ur.example", "hosts": [
            {"host": "evs.local", "service": "evs", "requirement": "hosted-store"}, {"host": "ct.local", "requirement": "tls"}]}
        self.assertEqual({"version": 1, "user_root": "ur.example", "hosts": [
            {"host": "evs.local", "service": "evs", "requirement": "required"}, {"host": "ct.local", "requirement": "tls"}]},
            make_inputs.table_of_release(table, own))
        self.assertEqual("hosted-store", table["hosts"][0]["requirement"])

    def test_every_scheduled_test_declares_what_its_source_asks_the_worker_for(self):
        """Without its row a test finds no artifact, and then skips or fails for a reason that is not its own."""
        needs, suite, undeclared = worker.read_needs(), SuiteSource(), []
        asks = {"release-ur": r"computetest\.FindFakeReleaseUr\b", "model-ur": rf"\b{MODEL_WORDS}\b", "mail-ur": r"\buserTerminalSettings\{[^}]*\binternet: true",
                "go-ur": r"\buserGoCompilerEnv\b",
                "site": rf'"{worker.SITE_ENVIRONMENT}"', "source": r"harnessbench\.AuditRelease\(|\.\./\.\./factury/", "js-program": "requires a program built for a page",
                "module-test": r'\{"test", "-count=1", "-json"|"go", "test", "-count=1", "-json"'}
        for name in sorted(scheduled_tests()):
            source = suite.reach(name)
            declared = {need for need, _, _ in needs.get(name, [])}
            undeclared += [f"{name} {need}" for need, words in asks.items() if need not in declared and re.search(words, source)]
        self.assertEqual([], undeclared)

    def test_make_inputs_gives_every_input_that_a_scheduled_test_asks_for(self):
        """The list of inputs was written by hand once. A day later it missed fourteen tests, and each was not run."""
        suite, needs = SuiteSource(), worker.read_needs()
        for name in make_inputs.GIVEN:
            self.assertIn(name, suite.variables(), "no test asks for it, or the suite sets it itself")
        # set by hand by whoever looks for the cause of a stall, and unset in every pass
        diagnostic = {"UR_E2E_APPROVE_STACKS"}
        # for a runner with a real Go alone: here the go stand-in answers a case's build of the paired ur with the driver's own
        prebuilt = {"UR_E2E_PAIRED_UR"}
        # set by a script of the suite that a person runs for a half of the case that no container has: BOUNCE-1 beside a real Postfix
        by_script = {"UR_BOUNCE1_DIR": "bounce1-private.sh"}
        for name, script in by_script.items():
            self.assertRegex((worker.CONTAINER.parent / script).read_text(encoding="utf-8"), rf"(?m)^export {name}=")
        everywhere = {*worker.FIXTURE_ENVIRONMENT, *program("go").UR_VARIABLES, *make_inputs.GIVEN, *diagnostic, *prebuilt, *by_script}
        built = {"release-ur": "UR_E2E_RELEASE_UR", "model-ur": worker.MODEL_ENVIRONMENT, "site": worker.SITE_ENVIRONMENT,
                 "go-ur": worker.GO_APPS_ENVIRONMENT,
                 "unlock": worker.UNLOCK_ENVIRONMENT,
                 "lan-address": "UR_E2E_LAN_ADDRESS"}
        missing = []
        for name in sorted(scheduled_tests()):
            given = {built.get(need) or value.partition("=")[0] for need, value, _ in needs.get(name, [])}
            missing += [f"{name} {variable}" for variable in sorted(suite.asks(name) - everywhere - given)]
        self.assertEqual([], missing, "make-inputs.py has no part for these, and needs.tsv no row")

    def test_the_released_programs_are_those_that_the_cases_and_the_server_pin(self):
        """A pin that moved in one place alone would hand a case a program that it refuses, or hold it to another version."""
        pins = {part: (worker.HOST_TABLES / part / "release.sha256").read_text(encoding="utf-8") for part in make_inputs.RELEASED}
        suite, dashboard = SuiteSource(), (worker.SERVER / "monitort3/dashboard.go").read_text(encoding="utf-8")
        self.assertIn('T3PromtoolVariable = "URNETWORK_PROMTOOL"', dashboard)
        version = re.search(r'PromtoolVersion:\s*"([^"]+)"', dashboard)[1]
        digest, archive = pins[make_inputs.PROMTOOL].split()[:2]
        self.assertEqual(f"prometheus-{version}.linux-arm64.tar.gz", archive)
        self.assertIn(f"platform=linux-arm64; archive_sha={digest} ", (worker.SERVER / "grafana/promtool.sh").read_text(encoding="utf-8"))
        version = re.search(r'userFindRgReference = "ripgrep ([^"]+)"', "".join(suite.declarations["userFindRgReference"]))[1]
        self.assertEqual(f"ripgrep-{version}-aarch64-unknown-linux-gnu.tar.gz", pins[make_inputs.RIPGREP].split()[1])
        # and each reaches the tests that ask for it, but not the one that does without
        self.assertIn("URNETWORK_PROMTOOL", suite.asks("TestE2eUserOvr7"))
        self.assertNotIn("URNETWORK_PROMTOOL", suite.asks("TestE2eUserOvr7Counters"))
        for test in ("TestE2eUserFind3", "TestE2eUserFind3Flags", "TestE2eUserFind4", "TestE2eUserFile8"):
            self.assertIn("UR_E2E_RIPGREP", suite.asks(test), test)

    def test_a_test_that_asks_for_a_host_table_gets_the_store_worlds_without_a_row(self):
        """New store tests landed almost every hour without their row, and each then skipped in the next campaign."""
        plan = [phase(name) for name in ("TestE2eStore", "TestE2eHosted", "TestE2eOwnTable", "TestE2eNone")]
        plan.append({"required": ["TestE2eNotPlanned"], "unavailable": "no"})
        needs = {"TestE2eStore": [("release-ur", "store5", "")], "TestE2eOwnTable": [("host-table", "web1-browser", "")]}
        qualified = {("TestE2eStore", "store"): (), ("TestE2eStore", "hosted"): (), ("TestE2eHosted", "hosted"): (),
                     ("TestE2eOwnTable", "default"): (), ("TestE2eNone", "store"): (), ("TestE2eNotPlanned", "store"): ()}
        sources = SimpleNamespace(reach=lambda name: "" if name == "TestE2eNone" else f't.Skipf("{worker.HOST_TABLE_WORDS} ...")')
        with mock.patch.object(worker, "SuiteSource", lambda: sources):
            self.assertEqual({**needs, "TestE2eStore": [("release-ur", "store5", ""), ("host-table", "store5", "")]},
                             worker.with_default_host_tables(needs, plan, qualified))
        self.assertIn(worker.HOST_TABLE_WORDS, SuiteSource().reach("TestE2eUserHome3IslandsMoveIn"))

    def test_a_hosted_test_that_asks_for_a_host_table_has_its_row(self):
        """Two hosted tests skipped in a whole campaign for want of a row, as the runner gives a hosted world none by itself."""
        # These read past the words on their way to a world that takes the stock table, and pass with it.
        stock = {"TestE2eUserBw13Members", "TestE2eUserStart4ReplacesWhatThePhoneHeld", "TestE2eUserStart5ForkedLog",
                 "TestE2eUserStart5Team", "TestE2eUserTeam8", "TestE2eUserTeam8HostedAuditCursorRoleRevocation",
                 "TestE2eUserTeam8HostedAuditRecovery"}
        needs, suite, variants = worker.read_needs(), SuiteSource(), {}
        for line in (worker.CONTAINER.parent / "scheduled-tests.txt").read_text(encoding="utf-8").splitlines():
            if row := re.match(r"user \S+ (\S+) sidecare2e (\S+)", line):
                variants.setdefault(row[2], set()).add(row[1])
        asks = {name for name, served in variants.items() if served == {"hosted"} and worker.HOST_TABLE_WORDS in suite.reach(name)
                and all(need != "host-table" for need, _, _ in needs.get(name, []))}
        self.assertEqual(stock, asks, "give the test a host-table row in needs.tsv, or name it here once it has passed without")

    def test_the_receipt_holds_every_checkout_the_phases_read(self):
        """ur.io's scripts came from another branch than the test once, and nothing in the campaign's receipt said so."""
        needs = {"TestE2eOne": [("host-table", "store5", "")], "TestE2eSite": [("site", "mmm/site", "")],
                 "TestE2eRelease": [("release-ur", "store5", "")], "TestE2eText": [("source", "factury/release/text.json", "")]}
        with tempfile.TemporaryDirectory() as directory:
            checkout = Path(directory).resolve() / "mmm"
            checkout.mkdir()
            with mock.patch.object(worker, "SERVER", checkout.parent / "server"):
                self.assertEqual({}, worker.served_checkouts([phase("TestE2eOne"), {"required": ["TestE2eSite"]}], needs))
                for name in ("TestE2eSite", "TestE2eRelease"):
                    self.assertEqual({"mmm": checkout}, worker.served_checkouts([phase(name)], needs))
                (checkout.parent / "factury").mkdir()
                self.assertEqual({"factury": checkout.parent / "factury"}, worker.served_checkouts([phase("TestE2eText")], needs))

    def test_one_phase_takes_one_host_table(self):
        build = worker.Build.__new__(worker.Build)
        build.needs = {"TestE2eOne": [("host-table", "store5", "")]}
        with self.assertRaisesRegex(ValueError, "TestE2eOne TestE2eOther"):
            build.add({"command": ["go", "test", "-tags", "x", "./sidecare2e"], "required": ["TestE2eOne", "TestE2eOther"]})

    def test_a_site_reaches_the_worker_only_where_it_was_built(self):
        with tempfile.TemporaryDirectory() as directory:
            folder = Path(directory).resolve()
            self.assertIsNone(worker.build_site(folder, folder / "absent"))
            site, tools = folder / "site-source", folder / "tools"
            (site / "node_modules").mkdir(parents=True)
            tools.mkdir()
            # Stands in for npx: the folder after --outDir gets a page, and a video no case needs.
            npx = tools / "npx"
            npx.write_text('#!/bin/sh\nmkdir -p "$5/assets" "$5/videos"\necho page >"$5/index.html"\n'
                           'echo script >"$5/assets/a.js"\necho film >"$5/videos/v"\n', encoding="utf-8")
            npx.chmod(0o755)
            with mock.patch.dict(os.environ, {"PATH": f"{tools}:{os.environ['PATH']}"}):
                bundle = worker.build_site(folder, site)
            with tarfile.open(bundle) as archive:
                self.assertEqual({"index.html", "assets", "assets/a.js"}, set(archive.getnames()))

    def test_every_shard_gets_the_campaigns_own_sources_with_private_authorities(self):
        with tempfile.TemporaryDirectory() as directory:
            sidecar = Path(directory).resolve() / "sidecar"
            (sidecar / "local").mkdir(parents=True)
            (sidecar / "local/docker-compose.yml").write_text('MINIO_ROOT_PASSWORD: "synthetic"\n', encoding="utf-8")
            (sidecar / "go.mod").write_text("module example.test/sidecar\n", encoding="utf-8")
            (sidecar / "engine.go").write_text("package sidecar\n", encoding="utf-8")
            subprocess.run(["git", "init", "--quiet", str(sidecar)], check=True)
            stream = io.BytesIO()
            build = SimpleNamespace(hosts=["127.0.0.1 table.example\n"], manifest={"tests": [{"directory": "server/evshost"}]},
                                    sources={"sidecar/engine.go"})
            campaign = {"paths": {"server": worker.SERVER, "sidecar": sidecar}, "build": build,
                        "module": {"Replace": [{"New": {"Path": "../sidecar"}}, {"New": {"Path": "./third_party/pgx"}}]},
                        "revisions": {"sidecar": ("a" * 40, "modified")}, "plan": [phase("TestE2eUserStart2")],
                        "selection": ["--test", "START-2"], "seed": "7"}
            campaign["plan"][0]["command"] = ["go", "test", "./sidecare2e"]
            settings = SimpleNamespace(mode="nightly")
            campaign["sources"] = Path(directory) / "sources.tar"
            worker.write_sources(campaign["sources"], campaign)
            (sidecar / "local/docker-compose.yml").write_text("changed later\n", encoding="utf-8")
            worker.write_input(stream, settings, campaign, "2/3", {})
            stream.seek(0)
            with tarfile.open(fileobj=stream) as archive:
                names = archive.getnames()

                def text(name):
                    return archive.extractfile(name).read().decode()

                self.assertEqual(["work/src/sidecar/engine.go"], [name for name in names if name.endswith(".go")])
                self.assertIn("synthetic", text("work/src/sidecar/local/docker-compose.yml"))
                self.assertIn("work/src/server/sidecare2e/run.py", names)
                self.assertIn("work/src/server/third_party/pgx", names)
                self.assertTrue(archive.getmember("work/src/server/evshost").isdir())
                self.assertIn("127.0.0.1 table.example", text("work/hosts"))
                self.assertEqual(f"sidecar\t{'a' * 40}\tmodified\n", text("work/src/pins.tsv"))
                self.assertIn("'nightly' '/work/fixture-env.sh' '/receipts/runs' '--test' 'START-2' '--shard' '2/3' '--seed' '7'",
                              text("work/run.sh"))
                self.assertEqual(0o700, archive.getmember("work/portable").mode)
                for name in ("pg.yml", "pg_maintenance.yml"):
                    self.assertIn('authority: "127.0.0.1:55432"', text(f"work/portable/vault/local/{name}"))
                self.assertIn('authority: "127.0.0.1:56379"', text("work/portable/vault/local/redis.yml"))


class MakeInputsTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name).resolve()
        (self.root / "server").mkdir()
        self.output, self.built = self.root / "made", []
        self.lack = None  # what the second part says it lacks

        def one(host, part):
            self.built.append(part)
            (host.output / part).mkdir()
            return {"UR_ONE": host.output / part, "UR_DIGEST": f"abc{len(self.built)}"}

        def other(host, part):
            if self.lack:
                raise make_inputs.LeftOut(self.lack)
            (host.output / part).mkdir()
            return {"UR_OTHER": f"{host.output / part}/./."}

        def given(host, part):
            (host.output / part).write_bytes(host.git_package.read_bytes())
            return {"UR_GIT": host.output / part}

        def released(host, part):
            (host.output / part).write_bytes(host.released[part].read_bytes())
            return {"UR_RG": host.output / part}

        asks = {"TestE2eA": {"UR_ONE", "UR_DIGEST"}, "TestE2eB": {"UR_OTHER", "UR_ELSEWHERE", "UR_GIT", "UR_RG"}, "testHelper": {"UR_ONE"}}
        suite = SimpleNamespace(declarations=asks, asks=asks.get)
        for target, name, value in ((make_inputs, "SuiteSource", lambda: suite), (worker, "SERVER", self.root / "server"),
                                    (worker, "revision", lambda path: ("c0ffee", "clean")), (make_inputs, "say", lambda words: None),
                                    (make_inputs, "PARTS", {"one": (one, "go", ("UR_ONE", "UR_DIGEST")), "other": (other, "node", ("UR_OTHER",)),
                                                            make_inputs.OLDER_GIT: (given, "node", ("UR_GIT",)),
                                                            make_inputs.RIPGREP: (released, "node", ("UR_RG",))})):
            patch = mock.patch.object(target, name, value)
            patch.start()
            self.addCleanup(patch.stop)

    def make(self, *parts, older_git=None, ripgrep=None):
        return make_inputs.main(SimpleNamespace(output=self.output, part=list(parts), jobs=1, packages=None, older_git=older_git, debian=None,
                                                powershell=None, promtool=None, ripgrep=ripgrep))

    def test_each_test_gets_a_row_for_what_its_source_asks_for(self):
        (self.root / "server/.git").mkdir()
        self.assertEqual(0, self.make())
        self.assertEqual({"TestE2eA": {"UR_ONE": f"{self.output}/one", "UR_DIGEST": "abc1"}, "TestE2eB": {"UR_OTHER": f"{self.output}/other/./."}},
                         worker.read_inputs(self.output / "inputs.tsv"))
        self.assertIn("# server\tc0ffee clean\n", (self.output / "inputs.tsv").read_text(encoding="utf-8"))

    def test_a_part_this_host_cannot_build_is_left_out_and_can_be_built_later(self):
        (self.root / "server/.git").mkdir()
        self.lack = "no node_modules"
        self.assertEqual(1, self.make())
        self.assertEqual({"TestE2eA"}, set(worker.read_inputs(self.output / "inputs.tsv")))
        self.lack = None
        self.assertEqual(0, self.make("other"))
        rows = worker.read_inputs(self.output / "inputs.tsv")
        self.assertEqual({"TestE2eA", "TestE2eB"}, set(rows))
        self.assertEqual((["one"], "abc1"), (self.built, rows["TestE2eA"]["UR_DIGEST"]))

    def test_powershell_is_unpacked_from_the_archive_that_is_named(self):
        self.output.mkdir()
        with self.assertRaisesRegex(make_inputs.LeftOut, "no --powershell names"):
            make_inputs.powershell(make_inputs.Host("go", self.output), "powershell")
        archive = self.root / "powershell-7.0.0-linux-arm64.tar.gz"
        with tarfile.open(archive, "w:gz") as packed:
            for name, data in (("./pwsh", b"program"), ("./Modules/one.psd1", b"module")):
                entry = tarfile.TarInfo(name)
                entry.size, entry.mode = len(data), 0o644
                packed.addfile(entry, io.BytesIO(data))
        host = make_inputs.Host("go", self.output, powershell=archive)
        self.assertEqual({"UR_E2E_PWSH": f"{self.output}/powershell/./pwsh"}, make_inputs.powershell(host, "powershell"))
        self.assertTrue(os.access(self.output / "powershell/pwsh", os.X_OK))
        self.assertEqual(b"module", (self.output / "powershell/Modules/one.psd1").read_bytes())

    def test_tmux_is_the_packages_that_debian_published(self):
        """A package of another version or a cut-off copy would let the case speak of a tmux that nobody runs."""
        debian, pins = self.root / "debian", self.root / "packages.sha256"
        debian.mkdir()
        (debian / "tmux.deb").write_bytes(b"tmux")
        pins.write_text(f"{worker.sha256(debian / 'tmux.deb')}  tmux.deb\n", encoding="utf-8")
        self.output.mkdir()
        with mock.patch.object(make_inputs, "TMUX_PACKAGES", pins):
            given = make_inputs.tmux(make_inputs.Host("go", self.output, debian=debian), "tmux")
            self.assertEqual({"UR_E2E_TMUX": self.output / "tmux"}, given)
            self.assertEqual(b"tmux", (self.output / "tmux/tmux.deb").read_bytes())
            with self.assertRaisesRegex(make_inputs.LeftOut, "tmux.deb is not at hand"):
                make_inputs.tmux(make_inputs.Host("go", self.output), "without")
            (debian / "tmux.deb").write_bytes(b"tmu")
            with self.assertRaisesRegex(make_inputs.LeftOut, "is not the package"):
                make_inputs.tmux(make_inputs.Host("go", self.output, debian=debian), "cut")

    def test_each_go_program_of_an_agent_is_compiled_into_the_file_that_its_source_names(self):
        """The case looks a file up by its source alone, so one compiled from another source would run in its place."""
        sidecar, go = self.root / "sidecar", self.root / "go"
        (sidecar / ".git").mkdir(parents=True)
        self.output.mkdir()
        (self.output / "logs").mkdir()
        # what it "compiles" is the source that the overlay puts into Sidecar's module, and what it was compiled for
        go.write_text(f"""#!{sys.executable} -IB
import json, os, sys
words = dict(zip(sys.argv, sys.argv[1:]))
with open(words["-overlay"], encoding="utf-8") as overlay, open(words["-o"], "w", encoding="utf-8") as built:
    [(place, source)] = json.load(overlay)["Replace"].items()
    built.write("\\n".join([os.path.relpath(place, os.getcwd()), sys.argv[-1], os.environ["GOOS"], os.environ["GOARCH"], open(source, encoding="utf-8").read()]))
""", encoding="utf-8")
        go.chmod(0o755)
        given = make_inputs.agent_go_apps(make_inputs.Host(str(go), self.output), "wasm14")
        self.assertEqual({"UR_WASM14_APPS": self.output / "wasm14"}, given)
        recipe, files = worker.HOST_TABLES / "wasm14", {}
        program = (recipe / "main.go").read_text(encoding="utf-8")
        self.assertEqual(1, program.count("SAID"))
        for said in (recipe / "said.txt").read_text(encoding="utf-8").splitlines():
            source = program.replace("SAID", said)
            files[hashlib.sha256(source.encode()).hexdigest() + ".wasm"] = f"goapptestprogram/main.go\n./goapptestprogram\nwasip1\nwasm\n{source}"
        self.assertEqual(2, len(files))
        self.assertEqual(files, {path.name: path.read_text(encoding="utf-8") for path in (self.output / "wasm14").iterdir()})
        self.assertIn("UR_WASM14_APPS", SuiteSource().asks("TestE2eUserWasm14"))

    def test_an_older_git_is_made_only_of_the_package_it_is_given_and_stays(self):
        (self.root / "server/.git").mkdir()
        self.assertEqual(0, self.make())
        self.assertNotIn("UR_GIT", worker.read_inputs(self.output / "inputs.tsv")["TestE2eB"])
        package = self.root / "git.deb"
        package.write_text("an older git", encoding="utf-8")
        self.assertEqual(0, self.make(make_inputs.OLDER_GIT, older_git=package))
        self.assertEqual(0, self.make())
        given = worker.read_inputs(self.output / "inputs.tsv")["TestE2eB"]["UR_GIT"]
        self.assertEqual("an older git", Path(given).read_text(encoding="utf-8"))

    def test_a_ripgrep_is_made_only_of_the_file_it_is_given_and_stays(self):
        (self.root / "server/.git").mkdir()
        self.assertEqual(0, self.make())
        self.assertNotIn("UR_RG", worker.read_inputs(self.output / "inputs.tsv")["TestE2eB"])
        program = self.root / "rg"
        program.write_text("a newer ripgrep", encoding="utf-8")
        self.assertEqual(0, self.make(ripgrep=program))
        self.assertEqual(0, self.make("one"))
        given = worker.read_inputs(self.output / "inputs.tsv")["TestE2eB"]["UR_RG"]
        self.assertEqual("a newer ripgrep", Path(given).read_text(encoding="utf-8"))

    def test_a_released_program_is_the_one_that_its_checksums_name(self):
        """One of another version, or this host's own, would hold a case to what nobody pinned, or not start in the worker."""
        recipes, archive, program = self.root / "recipes", self.root / "a.tar.gz", self.root / "program"
        (recipes / "tool").mkdir(parents=True)
        self.output.mkdir()
        program.write_bytes(b"the pinned program")
        with tarfile.open(archive, "w:gz") as packed:
            for name, data in (("tool-1.0/README", b"words"), ("tool-1.0/tool", program.read_bytes())):
                worker.add_bytes(packed, name, data)
        (recipes / "tool/release.sha256").write_text(f"{worker.sha256(archive)}  tool-1.0.tar.gz\n{worker.sha256(program)}  tool-1.0/tool\n",
                                                     encoding="utf-8")
        with mock.patch.object(make_inputs, "RECIPES", recipes):
            for given in (archive, program):
                made = make_inputs.released_program(make_inputs.Host("go", self.output, released={"tool": given}), "tool")
                self.assertEqual((self.output / "tool/tool", b"the pinned program"), (made, made.read_bytes()))
                self.assertTrue(os.access(made, os.X_OK))
                shutil.rmtree(self.output / "tool")
            with self.assertRaisesRegex(make_inputs.LeftOut, "no --tool names tool-1.0.tar.gz, or the tool in it"):
                make_inputs.released_program(make_inputs.Host("go", self.output), "tool")
            self.assertFalse((self.output / "tool").exists())
            for given in (archive, program):
                given.write_bytes(given.read_bytes()[:-1])
                with self.assertRaisesRegex(make_inputs.LeftOut, "is neither tool-1.0.tar.gz nor the tool in it"):
                    make_inputs.released_program(make_inputs.Host("go", self.output, released={"tool": given}), "tool")
                self.assertEqual([], list((self.output / "tool").iterdir()))
                shutil.rmtree(self.output / "tool")

    def test_a_folder_that_holds_something_else_is_not_touched(self):
        self.output.mkdir()
        (self.output / "one").write_text("mine", encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "neither empty"):
            self.make()
        self.assertEqual("mine", (self.output / "one").read_text(encoding="utf-8"))

    def test_a_pinned_tree_holds_the_pinned_commits_and_leaves_its_checkout_alone(self):
        def git(*words):
            return worker.output(["git", "-C", str(self.root / "server"), "-c", "user.name=Dana", "-c", "user.email=dana@example.com", *words]).strip()

        git("init", "-q")
        commits = []
        for text in ("before", "after"):
            (self.root / "server/file").write_text(text, encoding="utf-8")
            git("add", "file")
            git("commit", "-q", "-m", text)
            commits.append(git("rev-parse", "HEAD"))
        pins = self.root / "pins.tsv"
        pins.write_text(f"older\tserver\t{commits[0]}\nnewer\tserver\t{'0' * 40}\n", encoding="utf-8")
        (self.output / "logs").mkdir(parents=True)
        before = {str(path.relative_to(self.root)) for path in (self.root / "server").rglob("*")}
        host = make_inputs.Host("go", self.output)
        with mock.patch.object(make_inputs, "PINS", pins):
            tree = make_inputs.pinned_tree(host, "life6-older", "older")
            with self.assertRaisesRegex(make_inputs.LeftOut, "does not hold commit 0{40}"):
                make_inputs.pinned_tree(host, "life6-newer", "newer")
        self.assertEqual("before", (tree / "server/file").read_text(encoding="utf-8"))
        self.assertEqual((commits[0], "clean"), REVISION(tree / "server"))
        self.assertEqual(before, {str(path.relative_to(self.root)) for path in (self.root / "server").rglob("*")})


class BuildTest(unittest.TestCase):
    """The build's bookkeeping, with a go command that writes its arguments where a binary would go."""

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.folder = Path(directory.name).resolve()
        go = self.folder / "go"
        go.write_text("#!/bin/bash\nif [[ $1 == version ]]; then echo go version go1.27.5 any/any; exit; fi\n"
                      "if [[ $1 == env ]]; then echo /goroot; exit; fi\n"
                      "if [[ $1 == mod ]]; then cat go.mod.json; exit; fi\necho \"$@\" >> \"${0%/go}/commands\"\n"
                      # As Go does, it takes the folder's name from PWD, and a file under another name is not replaced.
                      "table=/dev/null\nif [[ $2 == -overlay && $PWD == \"$(pwd -P)\" ]]; then\n"
                      "  table=$(sed -E 's/.*: \"([^\"]+)\"}}$/\\1/' \"$3\")\nfi\n"
                      "while [[ $1 != -o && $1 != -output ]]; do shift; done\n{ echo \"$PWD $3\"; cat \"$table\"; } > \"$2\"\n",
                      encoding="utf-8")
        go.chmod(0o755)
        sidecar = self.folder / "sidecar"
        (sidecar / "cli").mkdir(parents=True)
        (sidecar / "sidecartest").mkdir()
        (self.folder / "binaries").mkdir()
        needs = {"TestE2eUserStore5": [("host-table", "store5", "")], "TestE2eUserSite2": [("module-test", "sidecar/sidecartest", "a")],
                 "TestE2eUserModel2": [("test-binary", "UR_ENGINE=sidecar", "")],
                 "TestE2eUserInst4": [("host-table", "store5", ""), ("release-ur", "store5", "")]}
        nested = self.folder / "sdk/js"
        nested.mkdir(parents=True)
        (nested / "go.sum").write_text("example.test/only-js v1.0.0 h1:a=\n", encoding="utf-8")
        (nested / "go.mod.json").write_text(json.dumps({"Module": {"Path": "example.test/sdk/js"}, "Require": [
            {"Path": "example.test/both", "Version": "v1.0.0"}, {"Path": "example.test/only-js", "Version": "v1.0.0"}]}),
            encoding="utf-8")
        module = {"Module": {"Path": "example.test/server"}, "Require": [{"Path": "example.test/both", "Version": "v1.0.0"}]}
        self.build = worker.Build(str(go), self.folder / "binaries", module,
                                  {"server": worker.SERVER, "sidecar": sidecar, "sdk": self.folder / "sdk"}, needs)

    def phases(self, *names, tags="t"):
        phases = [phase(name, command=["go", "test", "-tags", tags, "./sidecare2e"]) for name in names]
        for one in phases:
            self.build.add(one)
        return phases

    def test_the_unoptimized_packages_inline_as_the_others_do(self):
        self.assertNotIn("gcflags", self.build.go_flags)
        flags = worker.Build(self.build.go, self.folder / "binaries", self.build.module, self.build.paths, {}, unoptimized=True).go_flags
        self.assertEqual(len(worker.LARGE_PACKAGES), flags.count("=-N'"), flags)
        self.assertNotRegex(flags, r"-l\b")

    def test_a_site_is_built_once_for_the_shards_that_open_it(self):
        self.build.needs |= {name: [("site", "mmm/site", "")] for name in ("TestE2eUserTier18", "TestE2eUserTier20Page")}
        bundle = self.folder / worker.SITE_BUNDLE
        bundle.write_bytes(b"synthetic")
        with mock.patch.object(worker, "build_site", return_value=bundle) as built:
            plain, first, second = self.phases("TestE2eUserStart2", "TestE2eUserTier18", "TestE2eUserTier20Page")
        self.assertEqual(1, built.call_count)
        for one in (first, second):
            self.assertEqual(bundle, self.build.shard_files([one])[worker.SITE_BUNDLE])
            given = self.build.manifest["inputs"][one["required"][0]][worker.SITE_ENVIRONMENT]
            self.assertEqual({"file": worker.SITE_BUNDLE, "sha256": worker.sha256(bundle)}, given)
        self.assertNotIn(worker.SITE_BUNDLE, self.build.shard_files([plain]))

    def test_a_site_this_host_cannot_build_names_nothing_to_its_case(self):
        self.build.needs["TestE2eUserTier18"] = [("site", "mmm/site", "")]
        with mock.patch.object(worker, "build_site", return_value=None):
            one, = self.phases("TestE2eUserTier18")
        self.assertNotIn(worker.SITE_BUNDLE, self.build.shard_files([one]))
        self.assertNotIn("TestE2eUserTier18", self.build.manifest["inputs"])

    def test_each_shard_gets_only_what_its_phases_run(self):
        plain, other, table, module, binary = self.phases(
            "TestE2eUserStart2", "TestE2eUserStart1", "TestE2eUserStore5", "TestE2eUserSite2", "TestE2eUserModel2")
        files = {name: set(self.build.shard_files([one])) - self.build.common for name, one in
                 (("plain", plain), ("other", other), ("table", table), ("module", module), ("binary", binary))}
        tested = {name: [file for file in served if file.startswith("sidecare2e-")] for name, served in files.items()}
        self.assertEqual({"ur", *tested["plain"]}, files["plain"])
        self.assertEqual(files["plain"], files["other"])
        self.assertIn("store5/ur", files["table"])
        self.assertNotIn("ur", files["table"])
        self.assertNotEqual(tested["plain"], tested["table"])
        self.assertEqual(1, len(files["module"] - files["plain"]))
        self.assertEqual({self.build.manifest["inputs"]["TestE2eUserModel2"]["UR_ENGINE"]["file"]}, files["binary"] - files["plain"])
        self.assertEqual({"go.mod.json", "test2json"}, set(self.build.shard_files([{"unavailable": "no"}])))

    def test_a_binary_is_built_once_and_a_host_table_serves_its_tests_alone(self):
        self.phases("TestE2eUserStart2", "TestE2eUserStart1", "TestE2eUserStore5")
        self.phases("TestE2eUserStart2")
        commands = (self.folder / "commands").read_text(encoding="utf-8").splitlines()
        self.assertEqual(len(commands), len(set(commands)))
        self.assertEqual({("", ()), ("store5", ("TestE2eUserStore5",))},
                         {(entry["host_table"], tuple(entry["only"])) for entry in self.build.manifest["tests"]})
        overlay = json.loads((self.folder / "binaries/store5.overlay.json").read_text(encoding="utf-8"))
        self.assertEqual([str(self.folder / "sidecar/api_hosts_v1.json")], list(overlay["Replace"]))
        self.assertEqual(2, sum("-overlay" in command for command in commands))
        self.assertEqual(1, len(self.build.hosts))

    def test_a_host_table_reaches_the_build_whatever_name_the_driver_was_started_under(self):
        alias = self.folder / "alias"
        alias.symlink_to(worker.SERVER)
        with mock.patch.dict(os.environ, {"PWD": str(alias)}):
            self.phases("TestE2eUserStore5")
        table = (worker.HOST_TABLES / "store5/api_hosts_v1.json").read_bytes()
        for path in [self.folder / "binaries/store5/ur", *(self.folder / "binaries").glob("*-store5*")]:
            if path.suffix != ".json":
                self.assertIn(table, path.read_bytes(), path.name)

    def test_a_build_that_passed_over_its_host_table_is_refused(self):
        go = self.folder / "go"
        go.write_text(go.read_text(encoding="utf-8").replace("$2 == -overlay", "$2 == never"), encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "was built without .*store5"):
            self.phases("TestE2eUserStore5")

    def test_ur_is_built_from_its_program_and_a_library_is_refused(self):
        """cli became a library, and go then wrote its archive where ur goes without a word."""
        self.phases("TestE2eUserStart2")
        [command] = [command for command in (self.folder / "commands").read_text(encoding="utf-8").splitlines()
                     if command.split()[-1].endswith("ur")]
        program = worker.SERVER.parent / "sidecar/cli" / command.split()[-1]
        self.assertTrue(any(re.search(r"^package main$", path.read_text(encoding="utf-8"), re.M) for path in program.glob("*.go")), program)
        go = self.folder / "go"
        go.write_text(go.read_text(encoding="utf-8").replace('{ echo "$PWD $3"', "{ echo '!<arch>'"), encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "store5/ur is no program: ./ur in .*cli is a library"):
            self.build.command_line("store5")

    def test_a_release_ur_is_built_by_sidecar_and_named_to_its_test(self):
        scripts = self.folder / "scripts"
        scripts.mkdir()
        for name in ("install.sh", "uninstall.sh", "install.js"):
            (scripts / name).write_text("exit 0\n", encoding="utf-8")
        with mock.patch.object(worker, "RELEASE_SCRIPTS", scripts):
            ordinary, release = self.phases("TestE2eUserStore5", "TestE2eUserInst4")
        self.assertEqual("release-ur-store5", self.build.manifest["inputs"]["TestE2eUserInst4"]["UR_E2E_RELEASE_UR"]["file"])
        files = self.build.shard_files([release])
        self.assertEqual({"release-ur-store5", "install.sh", "uninstall.sh"}, set(files) - set(self.build.shard_files([ordinary])))
        self.assertEqual(scripts / "uninstall.sh", files["uninstall.sh"])
        commands = (self.folder / "commands").read_text(encoding="utf-8").splitlines()
        [command] = [command for command in commands if command.startswith("run ")]
        self.assertIn(f"-replace api_hosts_v1.json={worker.HOST_TABLES}/store5/api_hosts_v1.json", command)
        self.assertIn("-goos linux -goarch arm64", command)

    def test_a_scripted_desktops_ur_is_built_once_by_its_script_and_named_to_its_tests(self):
        self.build.needs |= {name: [("host-table", "store5", ""), ("model-ur", "store5", "")]
                             for name in ("TestE2eUserSite3Desktop", "TestE2eUserHome2PairedAgent")}
        script = self.folder / "build.sh"
        # what build.sh does with its words, without the checkout's sources
        script.write_text('echo "$PWD $*" >> "$1/../built"\ncat "$3" > "$1/ur"\n', encoding="utf-8")
        with mock.patch.object(worker, "MODEL_BUILD", script):
            plain, *scripted = self.phases("TestE2eUserStore5", "TestE2eUserSite3Desktop", "TestE2eUserHome2PairedAgent")
        for one in scripted:
            built = self.build.manifest["inputs"][one["required"][0]][worker.MODEL_ENVIRONMENT]
            self.assertEqual({"file": "model-ur-store5/ur", "sha256": worker.sha256(self.folder / "binaries/model-ur-store5/ur")}, built)
            self.assertEqual({built["file"]}, set(self.build.shard_files([one])) - set(self.build.shard_files([plain])))
        sidecar, table = self.folder / "sidecar", worker.HOST_TABLES / "store5/api_hosts_v1.json"
        self.assertEqual(f"{sidecar}/cli {self.folder}/binaries/model-ur-store5 {sidecar} {table} {self.build.go}\n",
                         (self.folder / "binaries/built").read_text(encoding="utf-8"))

        script.write_text('echo another table > "$1/ur"\n', encoding="utf-8")
        self.build.compiled.clear()
        with mock.patch.object(worker, "MODEL_BUILD", script), self.assertRaisesRegex(ValueError, "was built without .*store5"):
            self.build.model_command_line("store5")

    def test_the_ur_that_mails_the_internet_takes_the_place_of_the_cases_own(self):
        name = "TestE2eTerminalMailWithTheInternetOnPro"
        self.build.needs[name] = [("host-table", "store5", ""), ("mail-ur", "store5", "")]
        script = self.folder / "build.sh"
        script.write_text('cat "$3" > "$1/ur"\n', encoding="utf-8")
        with mock.patch.object(worker, "MAIL_BUILD", script):
            [one] = self.phases(name)
        built = self.build.manifest["inputs"][name][worker.MAIL_ENVIRONMENT]
        self.assertEqual({"file": "mail-ur-store5/ur", "sha256": worker.sha256(self.folder / "binaries/mail-ur-store5/ur")}, built)
        self.assertIn(built["file"], self.build.shard_files([one]))
        # the go stand-in hands a case its own inputs over the names that every ur goes by
        self.assertIn(worker.MAIL_ENVIRONMENT, program("go").UR_VARIABLES)

    def test_the_ur_that_has_the_compiler_is_named_to_the_cases_that_build_a_go_app(self):
        name = "TestE2eUserWasm1"
        self.assertIn(("go-ur", "store5", ""), worker.read_needs()[name])
        self.build.needs[name] = [("host-table", "store5", ""), ("go-ur", "store5", "")]
        script = self.folder / "build.sh"
        script.write_text('cat "$3" > "$1/ur"\n', encoding="utf-8")
        with mock.patch.object(worker, "GO_APPS_BUILD", script):
            [one] = self.phases(name)
        built = self.build.manifest["inputs"][name][worker.GO_APPS_ENVIRONMENT]
        self.assertEqual({"file": "go-ur-store5/ur", "sha256": worker.sha256(self.folder / "binaries/go-ur-store5/ur")}, built)
        self.assertIn(built["file"], self.build.shard_files([one]))

    def test_a_program_is_built_in_the_module_that_holds_it_and_named_to_its_case(self):
        nested = self.build.paths["sidecar"] / "smtpproof"
        (nested / "cmd/check").mkdir(parents=True)
        (nested / "go.mod").write_text("module example.test/smtpproof\n", encoding="utf-8")
        self.build.needs |= {"TestE2eUserMail1": [("program", "UR_CHECK=sidecar/smtpproof/cmd/check", "")],
                             "TestE2eUserMail2": [("program", "UR_TEST=sidecar/sidecartest", "")]}
        plain, one, other = self.phases("TestE2eUserStart2", "TestE2eUserMail1", "TestE2eUserMail2")
        for phase, variable, name, directory, package in (
                (one, "UR_CHECK", "program/sidecar/smtpproof/cmd/check", nested, "./cmd/check"),
                (other, "UR_TEST", "program/sidecar/sidecartest", self.build.paths["sidecar"], "./sidecartest")):
            built = self.build.manifest["inputs"][phase["required"][0]][variable]
            self.assertEqual(name, built["file"])
            self.assertEqual({name}, set(self.build.shard_files([phase])) - set(self.build.shard_files([plain])))
            self.assertEqual(f"{directory} {package}\n", (self.folder / "binaries" / name).read_text(encoding="utf-8"))

    def test_a_case_that_answers_the_unlock_gets_a_password_that_its_campaign_made(self):
        helper = self.build.paths["sidecar"] / "cli/ur-unlock"
        for folder in (helper, self.build.paths["sidecar"] / "sidecartest/cmd/unlockstand"):
            folder.mkdir(parents=True)
        for name in ("network.ur.unlock.policy", "network.ur.Unlock1.service"):
            (helper / name).write_text(name, encoding="utf-8")
        names = ("TestE2eTerminalInviteLetsAPersonIn", "TestE2eTerminalRepositoriesOnPro")
        self.build.needs |= {name: [("unlock", "polkit", "")] for name in names}
        plain, *asked = self.phases("TestE2eUserStart2", *names)
        served = {"unlock/" + name for name in ("ur-unlock", "unlockstand", "network.ur.unlock.policy", "network.ur.Unlock1.service",
                                                "unlock.sh", "password")}
        password = (self.folder / "binaries/unlock/password").read_text(encoding="utf-8").rstrip("\n")
        self.assertRegex(password, r"\A[0-9a-f]{24}\Z")
        for one in asked:
            files = self.build.shard_files([one])
            self.assertEqual(served, set(files) - set(self.build.shard_files([plain])))
            self.assertTrue(all(path.is_file() for name, path in files.items() if name in served))
            self.assertEqual({worker.UNLOCK_ENVIRONMENT: {"value": password}}, self.build.manifest["inputs"][one["required"][0]])
        self.assertNotIn("TestE2eUserStart2", self.build.manifest["inputs"])
        # entry.sh gives the account that password before the runner starts
        self.assertIn("/binaries/unlock/password", (worker.CONTAINER / "entry.sh").read_text(encoding="utf-8"))

    def test_a_program_for_a_page_reaches_its_case_with_nodes_runtime(self):
        self.build.needs["TestE2eUserAttach17"] = [("js-program", "UR_VERIFIER=sidecar/sidecartest", "sidecar_page")]
        plain, page = self.phases("TestE2eUserStart2", "TestE2eUserAttach17")
        built = self.build.manifest["inputs"]["TestE2eUserAttach17"]["UR_VERIFIER"]
        files = self.build.shard_files([page])
        self.assertEqual({built["file"], "goroot/lib/wasm"}, set(files) - set(self.build.shard_files([plain])))
        self.assertEqual(Path("/goroot/lib/wasm"), files["goroot/lib/wasm"])
        commands = (self.folder / "commands").read_text(encoding="utf-8").splitlines()
        [command] = [command for command in commands if command.endswith("./sidecartest") and command.startswith("build ")]
        self.assertIn("-tags sidecar_page", command)

    def test_a_program_for_a_page_that_is_a_module_of_its_own_is_built_in_its_folder(self):
        # the stand-in checkout has the folder without its module
        nested = self.build.paths["sdk"] / "js"
        (nested / "go.mod").write_text("module example.test/sdk/js\n", encoding="utf-8")
        self.build.needs["TestE2eUserSite11"] = [("js-program", "UR_SITE11_SDK=sdk/js", "")]
        self.phases("TestE2eUserSite11")
        self.assertEqual("js.wasm", self.build.manifest["inputs"]["TestE2eUserSite11"]["UR_SITE11_SDK"]["file"])
        commands = (self.folder / "commands").read_text(encoding="utf-8").splitlines()
        self.assertEqual(1, sum(command.startswith("build ") and command.endswith("/js.wasm .") for command in commands), commands)

    def test_a_tag_that_reaches_a_nested_module_adds_it_and_what_it_requires(self):
        self.phases("TestE2eUserStart2")
        self.phases("TestE2eUserSite5", tags="t,sidecar_page_console")
        commands = (self.folder / "commands").read_text(encoding="utf-8").splitlines()
        self.assertEqual(["-modfile" in command for command in commands if "./sidecare2e" in command], [False, True])
        module_file = self.folder / "binaries/sdk.js.mod"
        text = module_file.read_text(encoding="utf-8")
        self.assertTrue(text.startswith((worker.SERVER / "go.mod").read_text(encoding="utf-8")))
        self.assertIn("replace example.test/sdk/js => ../sdk/js", text)
        self.assertIn("require example.test/only-js v1.0.0", text)
        self.assertNotIn("example.test/both", text)
        self.assertIn("example.test/only-js", module_file.with_suffix(".sum").read_text(encoding="utf-8"))

    def test_a_case_with_a_second_machine_has_its_shard_give_the_worker_an_address(self):
        self.build.needs["TestE2eUserIrev12"] = [("lan-address", "192.0.2.7", "")]
        plain, lan = self.phases("TestE2eUserStart2", "TestE2eUserIrev12")
        self.assertEqual({"UR_E2E_LAN_ADDRESS": {"value": "192.0.2.7"}}, self.build.manifest["inputs"]["TestE2eUserIrev12"])
        served = set(self.build.shard_files([lan])) - set(self.build.shard_files([plain]))
        self.assertEqual({"lan-address/192.0.2.7"}, served)
        self.assertEqual(["--cap-add", "NET_ADMIN"], worker.network_rights(self.build.shard_files([lan])))
        self.assertEqual([], worker.network_rights(self.build.shard_files([plain])))
        self.assertEqual("192.0.2.7\n", self.build.shard_files([lan])["lan-address/192.0.2.7"].read_text(encoding="utf-8"))
        table = self.folder / "needs.tsv"
        for value in ("192.0.2.7/24", "192.0.2.7 dev eth0", "lan"):
            table.write_text(f"TestE2eUserIrev12\tlan-address\t{value}\n", encoding="utf-8")
            with self.assertRaises(ValueError):
                worker.read_needs(table)

    def test_a_case_that_runs_a_tunnel_has_its_shard_give_the_worker_the_device_and_the_right(self):
        self.build.needs["TestE2eUserIrev12"] = [("tun", "/dev/net/tun", "")]
        plain, tun = self.phases("TestE2eUserStart2", "TestE2eUserIrev12")
        served = set(self.build.shard_files([tun])) - set(self.build.shard_files([plain]))
        self.assertEqual({"tun/device"}, served)
        self.assertEqual(["--cap-add", "NET_ADMIN", "--device", "/dev/net/tun"], worker.network_rights(self.build.shard_files([tun])))
        self.assertEqual([], worker.network_rights(self.build.shard_files([plain])))
        table = self.folder / "needs.tsv"
        for value in ("/dev/mem", "yes", "/dev/net/tun -v"):
            table.write_text(f"TestE2eUserIrev12\ttun\t{value}\n", encoding="utf-8")
            with self.assertRaises(ValueError):
                worker.read_needs(table)

    def test_a_case_that_bounds_a_program_by_a_cgroup_has_its_shard_run_in_a_delegated_unit(self):
        self.build.needs["TestE2eUserIrev12"] = [("cgroup", "ur.service", "")]
        plain, unit = self.phases("TestE2eUserStart2", "TestE2eUserIrev12")
        served = set(self.build.shard_files([unit])) - set(self.build.shard_files([plain]))
        self.assertEqual({"cgroup/unit"}, served)
        self.assertEqual(["--security-opt", "writable-cgroups=true"], worker.cgroup_rights(self.build.shard_files([unit])))
        self.assertEqual([], worker.cgroup_rights(self.build.shard_files([plain])))
        self.assertEqual([], worker.network_rights(self.build.shard_files([unit])))
        table = self.folder / "needs.tsv"
        for value in ("../ur.service", "ur", "/ur.service", "ur.service x"):
            table.write_text(f"TestE2eUserIrev12\tcgroup\t{value}\n", encoding="utf-8")
            with self.assertRaises(ValueError):
                worker.read_needs(table)

    def test_a_case_that_audits_the_release_gets_every_file_its_folder_ships(self):
        """HSTR-15 audited four files that were listed by hand, and took them for the whole release."""
        checkout = self.build.paths["sidecar"]
        subprocess.run(["git", "init", "-q", str(checkout)], check=True)
        (checkout / "mcp").mkdir(exist_ok=True)
        for name in ("engine.go", "engine_test.go", "mcp/server.go", "notes.md"):
            (checkout / name).write_text("package sidecar\n", encoding="utf-8")
        shipped = {f"sidecar/{path.name}" for path in checkout.glob("*.go") if not path.name.endswith("_test.go")}
        self.build.needs["TestE2eUserHstr15"] = [("source", "sidecar/*.go", "")]
        self.phases("TestE2eUserHstr15")
        self.assertIn("sidecar/engine.go", shipped)
        self.assertEqual(shipped, self.build.sources)
        self.build.needs["TestE2eUserHstr19"] = [("source", "sidecar/mcp/*.go", "")]
        self.phases("TestE2eUserHstr19")
        self.assertEqual(shipped | {"sidecar/mcp/server.go"}, self.build.sources)
        self.build.needs["TestE2eUserIrev11"] = [("source", "sidecar/gone/*.go", "")]
        with self.assertRaisesRegex(ValueError, "not in the checkout"):
            self.phases("TestE2eUserIrev11")

    def test_a_case_gets_the_sources_values_and_artifacts_it_needs_alone(self):
        given = self.folder / "given"
        (given / "site").mkdir(parents=True)
        (given / "older").write_text("evs", encoding="utf-8")
        table = self.folder / "inputs.tsv"
        table.write_text(f"# made here\nTestE2eUserLife6\tUR_OLDER\t{given}/older\nTestE2eUserLife6\tUR_SITE\t{given}/site\n"
                         "TestE2eUserLife6\tUR_DIGEST\tabc\n", encoding="utf-8")
        self.build.given = worker.read_inputs(table)
        (self.build.paths["sidecar"] / "picker.go").write_text("package sidecar\n", encoding="utf-8")
        self.build.needs["TestE2eUserIrev12"] = [("source", "sidecar/picker.go", ""), ("variable", "UR_STORE=postgres://a=b", "")]
        plain, life, _ = self.phases("TestE2eUserStart2", "TestE2eUserLife6", "TestE2eUserIrev12")
        self.assertEqual({"sidecar/picker.go"}, self.build.sources)
        self.assertEqual({"UR_STORE": {"value": "postgres://a=b"}}, self.build.manifest["inputs"]["TestE2eUserIrev12"])
        inputs = self.build.manifest["inputs"]["TestE2eUserLife6"]
        served = {inputs["UR_OLDER"]["file"]: given / "older", inputs["UR_SITE"]["folder"]: given / "site"}
        own = set(self.build.shard_files([life])) - set(self.build.shard_files([plain]))
        self.assertEqual(served, {name: self.build.files[name] for name in own})
        self.assertEqual({"value": "abc"}, inputs["UR_DIGEST"])
        self.assertEqual(worker.sha256(given / "older"), inputs["UR_OLDER"]["sha256"])
        # A case that reads what lies beside its site gets the folder that holds both.
        # Another case that is given the same shares the one copy.
        table.write_text("".join(f"{name}\tUR_SITE\t{given}/./site\n" for name in ("TestE2eUserTee14", "TestE2eUserHstr2")), encoding="utf-8")
        self.build.given = worker.read_inputs(table)
        beside, other = self.phases("TestE2eUserTee14", "TestE2eUserHstr2")
        copy = self.build.manifest["inputs"]["TestE2eUserTee14"]["UR_SITE"]
        self.assertEqual(copy, self.build.manifest["inputs"]["TestE2eUserHstr2"]["UR_SITE"])
        self.assertEqual(given, self.build.shard_files([beside])[copy["folder"].removesuffix("/site")])
        self.assertEqual(self.build.shard_files([beside]), self.build.shard_files([other]))
        table.write_text(f"TestE2eUserTee14\tUR_SITE\t{given}/./gone\n", encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "no input"):
            worker.read_inputs(table)
        self.build.needs["TestE2eUserIrev11"] = [("source", "sidecar/gone.go", "")]
        with self.assertRaisesRegex(ValueError, "not in the checkout"):
            self.phases("TestE2eUserIrev11")
        table.write_text(f"TestE2eUserLife6\tUR_OLDER\t{given}/gone\n", encoding="utf-8")
        with self.assertRaisesRegex(ValueError, "no input"):
            worker.read_inputs(table)


class GoStandInTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.folder = Path(directory.name)
        self.manifest = {"go_version": "go1.27.5", "platform": "linux/arm64", "tests": [], "inputs": {}}

    def go(self, *arguments):
        manifest = self.folder / "manifest.json"
        manifest.write_text(json.dumps(self.manifest), encoding="utf-8")
        return subprocess.run([sys.executable, "-I", "-B", str(worker.CONTAINER / "go"), *arguments], text=True, check=False,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, cwd=self.folder,
                              env={**os.environ, "SIDECAR_E2E_PREBUILT": str(manifest)})

    def add_binary(self, tags, only=(), data=b"binary", sha256=None):
        path = self.folder / f"{len(self.manifest['tests'])}.test"
        path.write_bytes(data)
        self.manifest["tests"].append({"package": "./sidecare2e", "import_path": "example.test/sidecare2e", "tags": tags,
                                       "directory": "server/sidecare2e", "only": list(only), "ur": None, "file": path.name,
                                       "sha256": sha256 or worker.sha256(path)})

    def run_named(self, tags, name="TestE2eUserStart2"):
        return self.go("test", "-json", "-count=1", "-p=1", "-parallel=1", "-tags", tags, "-timeout", "5m", "-run",
                       f"^({name})$", "./sidecare2e")

    def test_answers_its_version_from_the_manifest(self):
        self.assertEqual("go version go1.27.5 linux/arm64\n", self.go("version").stdout)

    def test_refuses_what_it_was_not_built_for(self):
        self.add_binary("sidecar_e2e")
        for command in (("run", "."), ("env", "GOFLAGS"), ("list", "./..."), ("build", "-o", "ur", "."), ("get", "example.test"),
                        ("test", "./sidecare2e"), ("test", "-json", "-race", "-run", "TestX", "./sidecare2e")):
            with self.subTest(command=command):
                self.assertEqual(97, self.go(*command).returncode)
        refused = self.run_named("sidecar_e2e,sidecar_testhooks")
        self.assertEqual(97, refused.returncode)
        self.assertIn("no prebuilt test binary", refused.stderr)

    def test_a_case_that_builds_ur_gets_the_one_built_for_it(self):
        package = self.folder / "src/sidecar/cli/ur"
        package.mkdir(parents=True)
        prebuilt = self.folder / "ur"
        prebuilt.write_bytes(b"ur")
        (self.folder / "manifest.json").write_text(json.dumps(self.manifest), encoding="utf-8")
        text = (worker.CONTAINER / "go").read_text(encoding="utf-8")
        self.assertIn('Path("/work/src")', text)
        (self.folder / "go").write_text(text.replace('Path("/work/src")', f"Path({str(self.folder / 'src')!r})"), encoding="utf-8")
        environment = {**os.environ, "SIDECAR_E2E_PREBUILT": str(self.folder / "manifest.json"),
                       "SIDECAR_E2E_PREBUILT_UR": json.dumps({"file": "ur", "sha256": worker.sha256(prebuilt)})}
        for directory, status in ((package, 0), (package.parent, 97)):
            with self.subTest(directory=directory):
                output = directory / "built"
                result = subprocess.run([sys.executable, "-I", "-B", str(self.folder / "go"), "build", "-o", str(output), "."],
                                        cwd=directory, env=environment, check=False, stderr=subprocess.PIPE)
                self.assertEqual(status, result.returncode, result.stderr)
        self.assertEqual(b"ur", (package / "built").read_bytes())
        self.assertTrue(os.access(package / "built", os.X_OK))

    def test_refuses_a_binary_the_manifest_does_not_name(self):
        self.add_binary("sidecar_e2e", sha256="0" * 64)
        refused = self.run_named("sidecar_e2e")
        self.assertEqual(97, refused.returncode)
        self.assertIn("is not the file the driver built", refused.stderr)

    def test_a_binary_built_for_named_tests_answers_for_them_alone(self):
        # Each wrong digest names the binary the stand-in chose, without running either.
        self.add_binary("sidecar_e2e", sha256="0" * 64)
        self.add_binary("sidecar_e2e", only=["TestE2eUserStore5"], sha256="0" * 64)
        self.assertIn("/0.test", self.run_named("sidecar_e2e").stderr)
        self.assertIn("/1.test", self.run_named("sidecar_e2e", "TestE2eUserStore5").stderr)


if __name__ == "__main__":
    unittest.main()
