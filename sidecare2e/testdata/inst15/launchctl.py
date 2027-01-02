#!/usr/bin/python3 -I
"""launchctl on a test's computer laid out as a Mac (package computer): bootstrap and bootout of a LaunchAgent in the
person's gui domain. A loaded agent has a keeper, a process of its own that holds its lock, starts it, and starts it
again a second after it ends, as KeepAlive has launchd do."""
import fcntl, os, plistlib, signal, subprocess, sys

STATE = f"/run/user/{os.getuid()}/launchd"
DOMAIN = f"gui/{os.getuid()}"


def fail(status, words):
    print(words, file=sys.stderr)
    sys.exit(status)


def variables():
    """The variables that launchd gives each agent, kept here in /etc/environment."""
    with open("/etc/environment") as file:
        return dict(line.rstrip("\n").split("=", 1) for line in file)


def name(label, kind):
    os.makedirs(STATE, mode=0o700, exist_ok=True)
    return os.path.join(STATE, f"{label}.{kind}")


def lock(label, wait):
    """The agent's lock, which its keeper holds while it is loaded; None where it is held and wait is not set."""
    held = open(name(label, "lock"), "a+")
    try:
        fcntl.flock(held, fcntl.LOCK_EX | (0 if wait else fcntl.LOCK_NB))
        return held
    except BlockingIOError:
        held.close()
        return None


def keep(label, command, ready):
    signals = {signal.SIGTERM, signal.SIGCHLD}
    signal.pthread_sigmask(signal.SIG_BLOCK, signals)
    with open(name(label, "keeper"), "w") as file:
        file.write(str(os.getpid()))
    log = open(name(label, "log"), "ab")
    while True:
        child = subprocess.Popen(command, env=os.environ | variables(), stdin=subprocess.DEVNULL, stdout=log, stderr=log, start_new_session=True,
                                 preexec_fn=lambda: signal.pthread_sigmask(signal.SIG_UNBLOCK, signals))
        with open(name(label, "pid"), "w") as file:
            file.write(str(child.pid))
        if ready is not None:
            os.write(ready, b"1")
            os.close(ready)
            ready = None
        while child.poll() is None:
            if signal.sigwaitinfo(signals).si_signo == signal.SIGTERM:
                child.terminate()
                child.wait()
                os.unlink(name(label, "pid"))
                os._exit(0)
        os.unlink(name(label, "pid"))
        if signal.sigtimedwait({signal.SIGTERM}, 1):
            os._exit(0)


def bootstrap(path):
    try:
        with open(path, "rb") as file:
            agent = plistlib.load(file)
        label, command = agent["Label"], agent["ProgramArguments"]
    except (OSError, KeyError, plistlib.InvalidFileException) as error:
        fail(5, f"Bootstrap failed: 5: Input/output error: {error}")
    held = lock(label, False)
    if held is None:
        fail(5, "Bootstrap failed: 5: Input/output error")
    started, ready = os.pipe()
    if os.fork() == 0:
        os.close(started)
        os.setsid()
        for number in range(3):
            os.dup2(os.open(os.devnull, os.O_RDWR), number)
        if os.fork() != 0:
            os._exit(0)
        try:
            keep(label, command, ready)
        finally:
            os._exit(1)
    os.wait()
    os.close(ready)
    held.close()
    if os.read(started, 1) != b"1":
        fail(5, "Bootstrap failed: 5: Input/output error")


def bootout(label):
    held = lock(label, False)
    if held is not None:
        fail(3, "Boot-out failed: 3: No such process")
    with open(name(label, "keeper")) as file:
        os.kill(int(file.read()), signal.SIGTERM)
    lock(label, True).close()


def main():
    words = sys.argv[1:]
    if len(words) == 3 and words[:2] == ["bootstrap", DOMAIN]:
        return bootstrap(words[2])
    if len(words) == 2 and words[0] == "bootout" and words[1].startswith(DOMAIN + "/"):
        return bootout(words[1].removeprefix(DOMAIN + "/"))
    fail(64, f"this computer's launchctl has no {' '.join(words)}")


main()
