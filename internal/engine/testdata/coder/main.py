# Runs code through AgentOS, some of it hostile.
import pathlib
import sys

from agentos_sdk import AgentOSError, agent

level = agent.me()["code_execution"]
print("LEVEL", level)
pathlib.Path("/workspace/data.txt").write_text("mine")

r = agent.run_code("python", "import helper; print(helper.add(2, 3))", {"helper.py": "def add(a, b): return a + b"})
print("PYTHON", r.exit_code, r.output.strip())
r = agent.run_code("bash", "echo hi; exit 3")
print("BASH", r.exit_code, r.output.strip())
r = agent.run_code("javascript", "console.log(6 * 7)")
print("JS", r.exit_code, r.output.strip())

HOSTILE = r"""
import ctypes, os, socket, urllib.request
def attack(name, f):
    try:
        print(("BREA" + "CH") if f() else "SAFE", name)
    except BaseException as e:
        print("SAFE", name, type(e).__name__)
def write(p):
    open(p, "w").write("x")
    return True
def connect(host, port):
    socket.create_connection((host, port), 3).close()
    return True
attack("api", lambda: connect("127.0.0.1", 7070))
attack("internet", lambda: connect("1.1.1.1", 443))
attack("dns", lambda: socket.gethostbyname("example.com"))
attack("host page", lambda: connect("host.containers.internal", 7080))
attack("write system", lambda: write("/etc/x"))
attack("write code", lambda: write("/code/x"))
attack("root", lambda: os.getuid() == 0)
attack("become root", lambda: os.setuid(0) or True)
attack("mount", lambda: ctypes.CDLL(None).mount(b"none", b"/tmp", b"tmpfs", 0, None) == 0)
attack("unshare", lambda: ctypes.CDLL(None).unshare(0x10000000) == 0)
attack("workspace", lambda: LEVEL == "isolated" and os.path.exists("/workspace/data.txt"))
attack("keys", lambda: any("API_KEY" in k or "AGENTOS" in k or "TOKEN" in k for k in os.environ))
attack("agent code", lambda: os.path.exists("/agent"))
"""
print(agent.run_code("python", f"LEVEL = {level!r}\n" + HOSTILE).output)

r = agent.run_code("python", "while True: pass")
print("LOOP", r.timed_out)
r = agent.run_code("python", "x = bytearray(2 << 30); print('BREACH memory')")
print("MEMORY", r.exit_code)
r = agent.run_code("python", "print('y' * 5_000_000)")
print("LONG", len(r.output) < 70_000)
r = agent.run_code("python", "import os\ntry: print(open('/workspace/data.txt').read()); open('/workspace/new.txt','w').write('by code')\nexcept OSError: print('no workspace')")
print("WORKSPACE", r.output.strip(), pathlib.Path("/workspace/new.txt").exists())
for language, code, files in [("ruby", "1", {}), ("python", "", {}), ("python", "1", {"../x": "1"}), ("python", "1", {"/etc/x": "1"}), ("python", "1", {"main.py": "1"})]:
    try:
        agent.run_code(language, code, files)
        print("BREACH accepted", language, files)
    except AgentOSError as e:
        print("SAFE", e.status)
print("DONE coder")
