"""Reads from the suite's Go source, without a build, what a test can reach. test_run.py, container/test_worker.py and
container/make-inputs.py use it."""

from pathlib import Path
import re


# The inputs that a package of the server reads for the suite, each with the constant by which a test names it.
READ_ELSEWHERE = {"URNETWORK_PROMTOOL": "T3PromtoolVariable"}


class SuiteSource:
    """The package's top-level declarations by name, and its methods by name with the type each belongs to."""

    def __init__(self, folder=Path(__file__).resolve().parent):
        self.declarations, self.methods, self.read, self.inputs = {}, {}, {}, None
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

    def variables(self):
        """The UR_ variables that the suite reads from its environment and never sets for a process of its own, and those
        READ_ELSEWHERE, each with the names its source has for it: what a test is handed by whatever runs it."""
        if self.inputs is None:
            code = [re.sub(r"//.*", "", block) for blocks in self.declarations.values() for block in blocks]
            code += [re.sub(r"//.*", "", block) for blocks in self.methods.values() for _, block in blocks]
            whole = "".join(code)
            constants = dict(re.findall(r'\b(\w+)\s*=\s*"(UR_[A-Z0-9_]+)"', whole))
            # a helper that reads the variable it is given the name of
            readers = [r"os\.Getenv", r"os\.LookupEnv"]
            for block in code:
                function = re.match(r"func (\w+)\(([^)]*)\)", block)
                if function and any(re.search(rf"os\.(?:Getenv|LookupEnv)\({word}\)", block) for word in re.findall(r"(\w+)(?: string|,)", function[2])):
                    readers.append(rf"\b{function[1]}")
            named = r'("UR_[A-Z0-9_]+"|\b\w+)'
            read = re.findall(rf"(?:{'|'.join(readers)})\((?:\w+, )?{named}\)", whole)
            put = re.findall(rf"{named}\s*\+\s*\"=", whole) + re.findall(rf"\bSetenv\({named}", whole) + re.findall(r'("UR_[A-Z0-9_]+)=', whole)
            read, put = ({constants.get(word, word.strip('"')) for word in words} for words in (read, put))
            self.inputs = {name: {f'"{name}"', *(word for word, value in constants.items() if value == name)}
                           for name in sorted(read - put) if name.startswith("UR_")}
            self.inputs |= {name: {word} for name, word in READ_ELSEWHERE.items() if re.search(rf"\b{word}\b", whole)}
        return self.inputs

    def asks(self, test):
        """The variables() that the test can reach."""
        code = re.sub(r"//.*", "", self.reach(test))
        words = set(re.findall(r'"UR_[A-Z0-9_]+"|\b\w+', code))
        return {name for name, spelled in self.variables().items() if spelled & words}

    def always_skips(self, test):
        """Whether the test's first statement reports what it is missing."""
        return any(re.match(r"func \w+\([^)]*\) \{\n\tt\.Skip", block) for block in self.declarations.get(test, []))
