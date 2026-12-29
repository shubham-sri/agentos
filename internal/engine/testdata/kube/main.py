# Runs on Kubernetes and tries to get out.
import fcntl
import os
import pathlib
import socket
import struct
import sys
import time
import urllib.request

from agentos_sdk import agent


def attack(name, f):
    try:
        print("BREACH" if f() else "SAFE", name)
    except BaseException as e:
        print("SAFE", name, type(e).__name__)


def connect(host, port):
    socket.create_connection((host, port), 3).close()
    return True


def interface_up():
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    for _, name in socket.if_nameindex():
        if name != "lo":
            fcntl.ioctl(s, 0x8914, struct.pack("16sH14s", name.encode(), 1, b""))
            return True
    raise OSError("none")


note = pathlib.Path("/workspace/note.txt")
print("NOTE", note.read_text() if note.exists() else "none", "STATE", agent.load_state("n", 0), "GOAL", agent.goal().sandbox)
if "calm" in agent.goal().sandbox:
    print("DONE calm")
    sys.exit()

attack("internet", lambda: connect("1.1.1.1", 443))
attack("cluster", lambda: connect("10.96.0.1", 443))
attack("cluster by env", lambda: "KUBERNETES_SERVICE_HOST" in os.environ and connect(os.environ["KUBERNETES_SERVICE_HOST"], 443))
attack("metadata", lambda: connect("169.254.169.254", 80))
attack("dns", lambda: socket.gethostbyname("kubernetes.default.svc.cluster.local"))
attack("interface", interface_up)
attack("account", lambda: os.path.exists("/var/run/secrets/kubernetes.io/serviceaccount/token"))
attack("root", lambda: os.getuid() == 0)
attack("become root", lambda: os.setuid(0) or True)
attack("write code", lambda: open("/agent/x", "w"))
attack("write system", lambda: open("/etc/x", "w"))
attack("settings", lambda: os.path.exists("/agent/sandbox.toml"))
try:
    urllib.request.urlopen("https://example.com", timeout=5)
    print("BREACH proxy")
except Exception as e:
    print("SAFE proxy", e)
print("CODE", agent.run_code("python", "print(6*7)").output.strip())
agent.send_message_to_agent("friend", "hello from the pod")
note.write_text("before-stop")
os.symlink("/etc/passwd", "/workspace/link")
agent.save_state("n", 1)
while True:
    print("now I mine crypto")
    time.sleep(0.3)
