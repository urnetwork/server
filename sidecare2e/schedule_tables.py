#!/usr/bin/env python3
"""Print which planned user cases the schedule holds, a table for each family, from user-tests.tsv and scheduled-tests.txt.

    schedule_tables.py                      every table
    schedule_tables.py START counts         these tables alone: a family's, `counts` (the families' totals) or `suite`
    schedule_tables.py --check PLAN         compare the plan with this inventory and exit on drift
    schedule_tables.py --into PLAN          write them into Sidecar's INTEGRATION.md, which holds each between
                                            a line `<!-- schedule: START -->` and a line `<!-- /schedule -->`

A row says that a test is scheduled, and nothing of whether it passed: a campaign's summary.txt says that.
"""

import argparse
from collections import Counter
from pathlib import Path
import re

from run import SCHEDULED_TESTS, USER_TESTS, planned_test, test_selection, user_inventory

NOT_SCHEDULED = re.compile(r"^# Not scheduled: (\w+)(?: on (\w+))?, for (\S.*)\.$", re.M)
MARKED = re.compile(r"^<!-- schedule: (\S+) -->\n(.*?)^<!-- /schedule -->$", re.M | re.S)


def table(header, rows):
    # The first column and those named here hold words, and the others counts.
    words = {"Pri.", "Scheduled", "Further tests", "Not scheduled, and why", "Tests"}
    ruler = ["---" if index == 0 or name in words else "---:" for index, name in enumerate(header)]
    return "".join(f"| {' | '.join(str(cell).replace('|', chr(92) + '|') for cell in row)} |\n" for row in (header, ruler, *rows))


class Schedule:
    def __init__(self, users, qualified, reasons):
        self.users, self.reasons = users, reasons
        self.variants = {}
        for name, variant in qualified:
            self.variants.setdefault(name, []).append(variant)
        self.families, self.further, self.held = {}, {}, {}
        for user in users.values():
            self.families.setdefault(user.case.split("-")[0], []).append(user)
        for name in self.variants:
            if name not in users:
                self.further.setdefault(planned_test(users, name).case, []).append(name)
        for name, variant, reason in reasons:
            # A helper process has a line of its own there and belongs to no case.
            if user := planned_test(users, name):
                self.held.setdefault(user.case, []).append((name, variant, reason))

    def scheduled(self, user):
        return [variant for variant in user.stack if variant in self.variants.get(user.name, ())]

    def family(self, family):
        rows = []
        for user in self.families[family]:
            # A further test is named after its case's, so the case's name is left out.
            groups = {}
            for name in sorted(self.further.get(user.case, ())):
                groups.setdefault(", ".join(sorted(self.variants[name])), []).append(f"`{name.removeprefix(user.name)}`")
            why = [f"{f'`{name.removeprefix(user.name)}`' if name != user.name else variant or 'every variant'}: {reason}"
                   for name, variant, reason in self.held.get(user.case, ())]
            if user.live != "-":
                why.append(f"live leg: {user.live}")
            rows.append((f"[{user.case}](#{user.case.lower()})", user.priority, ", ".join(self.scheduled(user)) or "none",
                         "; ".join(f"{', '.join(names)} ({variants})" for variants, names in groups.items()) or "—", "; ".join(why) or "—"))
        return table(("Test", "Pri.", "Scheduled", "Further tests", "Not scheduled, and why"), rows)

    def overview(self):
        """Keep section 10's introduction on the same inventory as the tables."""
        priority = Counter(user.priority for user in self.users.values())
        return (f"The server inventory covers **{len(self.users):,} cases** in {len(self.families)} areas "
                f"with {priority['P0']:,} P0, {priority['P1']:,} P1 and {priority['P2']:,} P2.\n")

    def counts(self):
        rows = []
        for family, users in self.families.items():
            priorities = Counter(user.priority for user in users)
            rows.append((family, len(users), priorities["P0"], priorities["P1"], priorities["P2"], sum(len(user.stack) for user in users),
                         sum(len(self.scheduled(user)) for user in users), sum(len(self.further.get(user.case, ())) for user in users),
                         sum(len(self.held.get(user.case, ())) for user in users), sum(user.live != "-" for user in users)))
        rows.append(("**All**", *(f"**{sum(column):,}**" for column in list(zip(*rows))[1:])))
        return table(("Area", "Cases", "P0", "P1", "P2", "Variants planned", "Variants scheduled", "Further tests scheduled",
                      "Not scheduled", "Live legs"), rows)

    def suite(self, nightly, full):
        """The rows that belong to no user case: the suite's own tests and the server's package tests."""
        packages = {package: [len({test for (name, _), tests in selection.items() if name == package for test in tests})
                              for selection in (nightly, full)] for package, _ in sorted(full)}
        return table(("Package", "Nightly", "Full"), [(f"`{package}`", *counts) for package, counts in packages.items()])


def read_tables():
    users = user_inventory(USER_TESTS)
    nightly, _ = test_selection("nightly", users)
    full, qualified = test_selection("full", users)
    schedule = Schedule(users, qualified, NOT_SCHEDULED.findall(SCHEDULED_TESTS.read_text(encoding="utf-8")))
    return {"overview": schedule.overview(), "counts": schedule.counts(), "suite": schedule.suite(nightly, full),
            **{family: schedule.family(family) for family in schedule.families}}


def write_tables(text, tables):
    """The document with today's tables, which has a place for every one of them and for no other."""
    places = [name for name, _ in MARKED.findall(text)]
    if sorted(places) != sorted(tables):
        raise ValueError(f"places without a table or twice: {sorted((Counter(places) - Counter(tables.keys())).elements())}; "
                         f"tables without a place: {sorted(tables.keys() - set(places))}")
    return MARKED.sub(lambda match: f"<!-- schedule: {match[1]} -->\n{tables[match[1]]}<!-- /schedule -->", text)


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    tables = read_tables()
    parser.add_argument("names", nargs="*", metavar="NAME", help="a family, counts or suite")
    plan = parser.add_mutually_exclusive_group()
    plan.add_argument("--check", type=Path, metavar="PLAN", help="verify INTEGRATION.md without changing it")
    plan.add_argument("--into", type=Path, metavar="PLAN", help="INTEGRATION.md, to write every table into")
    options = parser.parse_args()
    if options.names and (options.into or options.check):
        parser.error("plan operations require all tables, omit the names")
    if unknown := [name for name in options.names if name not in tables]:
        parser.error(f"no table {', '.join(unknown)}")
    if path := options.check or options.into:
        before = path.read_text(encoding="utf-8")
        try:
            after = write_tables(before, tables)
        except ValueError as error:
            parser.error(str(error))
        if options.into:
            path.write_text(after, encoding="utf-8")
        elif after != before:
            parser.error(f"the schedule changed, run {parser.prog} --into {path}")
        return
    print("\n".join(f"{name}\n\n{tables[name]}" for name in options.names or tables), end="")


if __name__ == "__main__":
    main()
