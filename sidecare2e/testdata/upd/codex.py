#!/usr/bin/python3 -I
"""Codex on a test's computer, where its person has not set ur up in it (UPD-10): its agent runs one command line in its
own shell, and no hook tells ur's daemon of it. Ends as the command did."""
import subprocess, sys

# as Codex titles its process, whatever file it was started from
with open("/proc/self/comm", "w") as file:
    file.write("codex")

sys.exit(subprocess.run(["/bin/sh", "-c", sys.argv[1]], stdin=subprocess.DEVNULL, start_new_session=True).returncode)
