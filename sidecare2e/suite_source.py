"""Reads from the suite's Go source, without a build, what a test can reach. test_run.py and container/test_worker.py use it."""

from pathlib import Path
import re


class SuiteSource:
    """The package's top-level declarations by name, and its methods by name with the type each belongs to."""

    def __init__(self, folder=Path(__file__).resolve().parent):
        self.declarations, self.methods, self.read = {}, {}, {}
        for path in sorted(folder.glob("*_test.go")):
            for block in re.split(r"^(?=func |var |const |type )", path.read_text(encoding="utf-8"), flags=re.M):
                method = re.match(r"func \(\w*\s*\*?(\w+)[^)]*\) (\w+)", block)
                if method:
                    self.methods.setdefault(method[2], []).append((method[1], block))
                    continue
                names = re.findall(r"^\t(\w+)\b[^\n]*=", block, re.M) if re.match(r"(?:var|const) \(", block) else []
                names += re.findall(r"\A(?:func|var|const|type) (\w+)", block)
                for name in names:
                    self.declarations.setdefault(name, []).append(block)

    def words(self, block):
        """The names a block uses, and the methods and fields it reaches through a dot."""
        if block not in self.read:
            code = re.sub(r"//.*", "", block)
            self.read[block] = ({word for word in re.findall(r"(?<![\w.])(\w+)", code) if word in self.declarations},
                                {word for word in re.findall(r"\.(\w+)", code) if word in self.methods})
        return self.read[block]

    def reach(self, test):
        """The source of everything the test may run: the functions it names, and the methods called on the types it meets.
        It errs toward too much, so what it does not hold the test cannot reach, and what it holds the test may not."""
        names, calls, taken, blocks = {test}, set(), set(), []
        waiting = list(self.declarations.get(test, []))
        while waiting:
            while waiting:
                blocks.append(waiting.pop())
                used, called = self.words(blocks[-1])
                for word in used - names:
                    waiting += self.declarations[word]
                names |= used
                calls |= called
            for call in calls:
                for index, (kind, block) in enumerate(self.methods[call]):
                    if kind in names and (call, index) not in taken:
                        taken.add((call, index))
                        waiting.append(block)
        return "".join(blocks)

    def always_skips(self, test):
        """Whether the test's first statement reports what it is missing."""
        return any(re.match(r"func \w+\([^)]*\) \{\n\tt\.Skip", block) for block in self.declarations.get(test, []))
