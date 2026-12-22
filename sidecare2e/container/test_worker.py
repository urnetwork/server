"""Checks of the container driver and its go stand-in that need neither Docker nor a build."""

import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import worker  # noqa: E402


def phase(name, minutes=5, **fields):
    return {"package": "example.test/sidecare2e", "required": [name], "minutes": minutes, "command": ["go"], **fields}


class DriverTest(unittest.TestCase):
    def test_shards_fit_the_wall_at_the_phases_own_limits(self):
        plan = [phase(f"Test{index}", 10) for index in range(19)] + [{**phase("Test19", 10), "unavailable": "no"}] * 40
        self.assertEqual(3, worker.shard_count(plan, "nightly"))
        self.assertEqual(4, worker.shard_count(plan, "smoke"))
        self.assertEqual(1, worker.shard_count(plan, "full"))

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

    def test_a_site_reaches_the_worker_only_where_it_was_built(self):
        with tempfile.TemporaryDirectory() as directory:
            folder = Path(directory).resolve()
            self.assertIsNone(worker.build_site(folder, str(folder / "absent")))
            site, tools = folder / "site-source", folder / "tools"
            (site / "node_modules").mkdir(parents=True)
            tools.mkdir()
            # Stands in for npx: the folder after --outDir gets a page, and a video no case needs.
            npx = tools / "npx"
            npx.write_text('#!/bin/sh\nmkdir -p "$5/assets" "$5/videos"\necho page >"$5/index.html"\n'
                           'echo script >"$5/assets/a.js"\necho film >"$5/videos/v"\n', encoding="utf-8")
            npx.chmod(0o755)
            with mock.patch.dict(os.environ, {"PATH": f"{tools}:{os.environ['PATH']}"}):
                bundle = worker.build_site(folder, str(site))
            with tarfile.open(bundle) as archive:
                self.assertEqual({"index.html", "assets", "assets/a.js"}, set(archive.getnames()))

    def test_the_workers_input_holds_private_authorities_and_no_go_source(self):
        with tempfile.TemporaryDirectory() as directory:
            sidecar = Path(directory).resolve() / "sidecar"
            (sidecar / "local").mkdir(parents=True)
            (sidecar / "local/docker-compose.yml").write_text('MINIO_ROOT_PASSWORD: "synthetic"\n', encoding="utf-8")
            (sidecar / "go.mod").write_text("module example.test/sidecar\n", encoding="utf-8")
            (sidecar / "engine.go").write_text("package sidecar\n", encoding="utf-8")
            subprocess.run(["git", "init", "--quiet", str(sidecar)], check=True)
            stream = io.BytesIO()
            campaign = {"paths": {"server": worker.SERVER, "sidecar": sidecar}, "hosts": ["127.0.0.1 table.example\n"],
                        "module": {"Replace": [{"New": {"Path": "../sidecar"}}, {"New": {"Path": "./third_party/pgx"}}]},
                        "revisions": {"sidecar": ("a" * 40, "modified")}, "plan": [phase("TestE2eUserStart2")],
                        "selection": ["--test", "START-2"], "seed": "7", "manifest": {"tests": []}, "files": {}}
            site = Path(directory) / "site.tar"
            site.write_bytes(b"synthetic")
            campaign["plan"][0]["command"] = ["go", "test", "./sidecare2e"]
            settings = SimpleNamespace(mode="nightly")
            worker.write_input(stream, settings, campaign, "2/3")
            stream.seek(0)
            with tarfile.open(fileobj=stream) as archive:
                self.assertNotIn(worker.SITE_ENVIRONMENT, archive.extractfile("work/fixture-env.sh").read().decode())
            stream, campaign["files"] = io.BytesIO(), {"site.tar": site}
            worker.write_input(stream, settings, campaign, "2/3")
            stream.seek(0)
            with tarfile.open(fileobj=stream) as archive:
                names = archive.getnames()

                def text(name):
                    return archive.extractfile(name).read().decode()

                self.assertFalse([name for name in names if name.endswith(".go")])
                self.assertIn("work/src/server/sidecare2e/run.py", names)
                self.assertIn("work/src/server/third_party/pgx", names)
                self.assertIn("127.0.0.1 table.example", text("work/hosts"))
                self.assertEqual(f"sidecar\t{'a' * 40}\tmodified\n", text("work/src/pins.tsv"))
                self.assertIn("'nightly' '/work/fixture-env.sh' '/receipts/runs' '--test' 'START-2' '--shard' '2/3' '--seed' '7'",
                              text("work/run.sh"))
                self.assertIn(f"export {worker.SITE_ENVIRONMENT}='/binaries/site.tar'", text("work/fixture-env.sh"))
                self.assertIn("binaries/site.tar", names)
                self.assertEqual(0o700, archive.getmember("work/portable").mode)
                for name in ("pg.yml", "pg_maintenance.yml"):
                    self.assertIn('authority: "127.0.0.1:55432"', text(f"work/portable/vault/local/{name}"))
                self.assertIn('authority: "127.0.0.1:56379"', text("work/portable/vault/local/redis.yml"))


class GoStandInTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.folder = Path(directory.name)
        self.manifest = {"go_version": "go1.27.5", "platform": "linux/arm64", "tests": []}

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
