import re
import unittest

from run import USER_TESTS, UserTest, user_inventory
from schedule_tables import Schedule, read_tables, write_tables


class ScheduleTablesTest(unittest.TestCase):
    def test_a_family_says_what_is_scheduled_and_why_the_rest_is_not(self):
        users = {user.name: user for user in (
            UserTest("MAIL-1", "TestE2eUserMail1", "P0", "-", ["hosted", "store"], "a mail account"),
            UserTest("MAIL-10", "TestE2eUserMail10", "P1", "-", ["hosted"], "-"))}
        qualified = [("TestE2eUserMail1", "hosted"), ("TestE2eUserMail1Late", "hosted"), ("TestE2eUserMail1Late", "store")]
        reasons = [("TestE2eUserMail1", "store", "it waits"), ("TestE2eUserMail1Model", "", "no a|b"),
                   ("TestE2eUserMail10", "", "nothing sends"), ("TestHelper", "", "it is a process")]
        self.assertEqual(
            ["| [MAIL-1](#mail-1) | P0 | hosted | `Late` (hosted, store) | store: it waits; `Model`: no a\\|b; live leg: a mail account |",
             "| [MAIL-10](#mail-10) | P1 | none | — | every variant: nothing sends |"],
            Schedule(users, qualified, reasons).family("MAIL").splitlines()[2:])
        self.assertIn("| **All** | **2** | **1** | **1** | **0** | **3** | **1** | **1** | **3** | **1** |",
                      Schedule(users, qualified, reasons).counts())

    def test_every_planned_case_has_one_row(self):
        tables = read_tables()
        rows = [case for table in tables.values() for case in re.findall(r"^\| \[([A-Z]+-\d+)\]", table, re.M)]
        self.assertEqual(sorted(user.case for user in user_inventory(USER_TESTS).values()), sorted(rows))

    def test_a_document_keeps_its_words_and_takes_every_table(self):
        plan = "Before.\n<!-- schedule: START -->\nold\n<!-- /schedule -->\nBetween.\n<!-- schedule: counts -->\n<!-- /schedule -->\n"
        written = write_tables(plan, {"START": "| new |\n", "counts": "| 1 |\n"})
        self.assertEqual("Before.\n<!-- schedule: START -->\n| new |\n<!-- /schedule -->\nBetween.\n"
                         "<!-- schedule: counts -->\n| 1 |\n<!-- /schedule -->\n", written)
        self.assertEqual(written, write_tables(written, {"START": "| new |\n", "counts": "| 1 |\n"}))
        for tables in ({"START": "", "counts": "", "STORE": ""}, {"START": ""}):
            with self.assertRaises(ValueError):
                write_tables(plan, tables)


if __name__ == "__main__":
    unittest.main()
