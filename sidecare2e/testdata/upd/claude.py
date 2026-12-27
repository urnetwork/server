#!/usr/bin/python3 -I
"""Claude Code on a test's computer (UPD-1): one session, open until its input ends. It reads ur's hooks and server from
its person's own files, starts the server as they name it, and calls one of its tools for each line it is given, or, for a
line that starts with !, runs the rest of it in its own shell (UPD-10). As Claude Code does, it runs no tool whose
PreToolUse hook ended with 2, and hands the model what the hook said. Its id, every hook it ran and every answer is a
line of JSON."""
import json, os, re, subprocess, sys, uuid

# as Claude Code titles its process, whatever file it was started from
with open("/proc/self/comm", "w") as file:
    file.write("claude")

HOME = os.environ["HOME"]
SESSION = str(uuid.uuid4())
TRANSCRIPT = f"{HOME}/.claude/projects/{SESSION}.jsonl"
PROMPT = sys.argv[1] if 1 < len(sys.argv) else "List my repos"

with open(f"{HOME}/.claude/settings.json") as file:
    HOOKS = json.load(file).get("hooks", {})
with open(f"{HOME}/.claude.json") as file:
    SERVER = json.load(file)["mcpServers"]["ur"]


def say(**fields):
    print(json.dumps(fields), flush=True)


def hook(event, tool="", **fields):
    """Runs the event's hooks, and answers what those said that ended with 2, which stops what the event comes before."""
    stops = []
    payload = dict(fields, hook_event_name=event, session_id=SESSION, transcript_path=TRANSCRIPT, cwd=os.getcwd(), permission_mode="default")
    for group in HOOKS.get(event, []):
        matcher = group.get("matcher") or "*"
        if tool and matcher != "*" and not re.fullmatch(matcher, tool):
            continue
        for each in group["hooks"]:
            ended = subprocess.run(["/bin/sh", "-c", each["command"]], input=json.dumps(payload), capture_output=True, text=True)
            say(hook=event, command=each["command"], exit=ended.returncode, complaint=ended.stderr.strip())
            if ended.returncode == 2:
                stops.append(ended.stderr.strip() or "no reason")
    return stops


def ask(method, params):
    ask.number += 1
    send(id=ask.number, method=method, params=params)
    for line in relay.stdout:
        answer = json.loads(line)
        if "method" not in answer and answer.get("id") == ask.number:
            return answer
        if "method" in answer and "id" in answer:
            # this session offers the server nothing of its own
            send(id=answer["id"], error=dict(code=-32601, message="no such method"))
    sys.exit("ur's server ended")


def shell(command, number):
    """The agent's own shell, as Claude Code starts one: a session of its own, with no terminal and nothing to read."""
    call = dict(tool_name="Bash", tool_use_id=f"shell-{number}", tool_input=dict(command=command))
    if stops := hook("PreToolUse", "Bash", **call):
        say(tool="Bash", failed=True, exit=2, text="stopped by a hook: " + "; ".join(stops))
        return
    ended = subprocess.run(["/bin/sh", "-c", command], stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, start_new_session=True)
    say(tool="Bash", exit=ended.returncode, text=ended.stdout)
    hook("PostToolUse", "Bash", tool_response=dict(stdout=ended.stdout, stderr=""), **call)


def send(**fields):
    relay.stdin.write(json.dumps(dict(fields, jsonrpc="2.0")) + "\n")
    relay.stdin.flush()


os.makedirs(os.path.dirname(TRANSCRIPT), mode=0o700, exist_ok=True)
with open(TRANSCRIPT, "w") as file:
    file.write(json.dumps(dict(type="user", message=dict(role="user", content=PROMPT))) + "\n")
say(session=SESSION)
ask.number = 0
hook("SessionStart", source="startup", model="recorded-model")
relay = subprocess.Popen([SERVER["command"], *SERVER.get("args", [])], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, env=dict(os.environ, **SERVER.get("env", {})))
opened = ask("initialize", dict(protocolVersion="2025-06-18", capabilities={}, clientInfo=dict(name="claude-code", version="2.1.40")))
send(method="notifications/initialized", params={})
tools = [tool["name"] for tool in ask("tools/list", {}).get("result", {}).get("tools", [])]
say(server=opened.get("result", {}).get("serverInfo"), relay=relay.pid, tools=tools)
hook("UserPromptSubmit", prompt=PROMPT)
for number, line in enumerate(sys.stdin):
    name = line.strip()
    if name.startswith("!"):
        shell(name[1:], number)
        continue
    call = dict(tool_name=f"mcp__ur__{name}", tool_use_id=f"call-{number}", tool_input={})
    if stops := hook("PreToolUse", call["tool_name"], **call):
        say(tool=name, failed=True, text="stopped by a hook: " + "; ".join(stops))
        continue
    answer = ask("tools/call", dict(name=name, arguments={}))
    result = answer.get("result", {})
    text = "\n".join(part.get("text", "") for part in result.get("content", []))
    say(tool=name, failed=bool(result.get("isError")) or "error" in answer, text=text or json.dumps(answer.get("error")))
    hook("PostToolUse", call["tool_name"], tool_response=text, **call)
hook("Stop", stop_hook_active=False)
hook("SessionEnd", reason="exit")
relay.stdin.close()
say(ended=relay.wait())
