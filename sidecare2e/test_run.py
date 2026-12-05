import json
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

from run import SEED_LIMIT, USER_TESTS, package_plan, shard_plan, user_inventory, user_plan, verify_events
from run import test_selection as select_tests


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
        phases = package_plan("full", "go", "example.test", {"sidecare2e": [self.name]}, 42)
        self.assertEqual({"SIDECAR_E2E_SEED": "42"}, phases[0]["environment"])

    def test_full_user_plan_shards_every_variant_and_seed_once(self):
        users = user_inventory(USER_TESTS)
        variants = {(test.name, variant): () for test in users.values() for variant in test.stack}
        options = SimpleNamespace(mode="full", leg="stack", test=None, variant=None)
        last_seed = SEED_LIMIT - 1
        plan = user_plan(options, "go", "example.test", users, variants, last_seed)

        shards = [shard_plan(plan, (index, 17)) for index in range(1, 18)]
        phases = [phase for shard in shards for phase in shard]
        expected = {(name, variant, str(seed))
                    for name, variant in variants for seed in (last_seed, 0, 1)}
        observed = {(phase["required"][0], phase["variant"], phase["seed"]) for phase in phases}
        self.assertEqual(expected, observed)
        self.assertEqual(len(expected), len(phases))
        self.assertEqual(len(phases), len({phase["log_prefix"] for phase in phases}))
        for phase in phases:
            self.assertEqual({
                "SIDECAR_E2E_LEG": "stack",
                "SIDECAR_E2E_VARIANT": phase["variant"],
                "SIDECAR_E2E_SEED": phase["seed"],
                "SIDECAR_E2E_CHAOS": "1",
            }, phase["environment"])

    def test_tagged_user_qualifier_affects_only_its_variant(self):
        users = user_inventory(USER_TESTS)
        baseline = "sidecar_pending,sidecar_e2e,sidecar_localstack,sidecar_testhooks"
        with tempfile.TemporaryDirectory() as directory:
            schedule = Path(directory) / "scheduled-tests.txt"
            schedule.write_text(
                "nightly stack - sidecare2e TestE2eWorldSmoke\n"
                "nightly stack - controller TestSidecarSyncVersionsAndCore\n"
                "user stack hosted sidecare2e TestE2eUserWeb1 tags=sidecar_native_s5\n"
                "user stack hosted sidecare2e TestE2eUserFind1\n", encoding="utf-8")
            with patch("run.SCHEDULED_TESTS", schedule):
                for mode, seeds in (("smoke", ("42",)), ("nightly", ("42",)), ("full", ("42", "43", "44"))):
                    with self.subTest(mode=mode):
                        _, qualified = select_tests(mode, users)
                        options = SimpleNamespace(mode=mode, leg="stack", test="WEB-1", variant="hosted")
                        phases = user_plan(options, "go", "example.test", users, qualified, 42)
                        self.assertEqual(list(seeds), [phase["seed"] for phase in phases])
                        for phase in phases:
                            self.assertEqual(["TestE2eUserWeb1"], phase["required"])
                            self.assertEqual(baseline + ",sidecar_native_s5", phase["command"][7])
                        options.test = "FIND-1"
                        control = user_plan(options, "go", "example.test", users, qualified, 42)
                        self.assertTrue(control)
                        self.assertTrue(all(phase["command"][7] == baseline for phase in control))

                options = SimpleNamespace(mode="nightly", leg="stack", test="WEB-1", variant="store")
                _, qualified = select_tests(options.mode, users)
                store, = user_plan(options, "go", "example.test", users, qualified, 42)
                self.assertIn("unavailable", store)
                self.assertNotIn("command", store)

    def test_rejects_malformed_user_tag_qualifiers(self):
        users = user_inventory(USER_TESTS)
        prefix = "user stack hosted sidecare2e TestE2eUserWeb1 "
        with tempfile.TemporaryDirectory() as directory:
            schedule = Path(directory) / "scheduled-tests.txt"
            with patch("run.SCHEDULED_TESTS", schedule):
                for row in (prefix + "tags=", prefix + "tags=sidecar_native_s5,", prefix + "tags=-overlay",
                            prefix + "tags=sidecar_native_s5,sidecar_native_s5", prefix + "tags=sidecar_pending",
                            prefix + "tags=sidecar_native_s5 tags=sidecar_page_console",
                            prefix + "TestE2eUserFind1 tags=sidecar_native_s5",
                            prefix + "tags=sidecar_native_s5\n" + prefix + "tags=sidecar_other",
                            "nightly stack - sidecare2e TestE2eWorldSmoke tags=sidecar_native_s5"):
                    with self.subTest(row=row):
                        schedule.write_text(row + "\n", encoding="utf-8")
                        with self.assertRaises(ValueError):
                            select_tests("smoke", users)


if __name__ == "__main__":
    unittest.main()
