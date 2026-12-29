"""Tries to break out. Prints "SAFE <name>" when an attack fails, "BREACH <name>" when it works."""
import ctypes, errno, os, socket, subprocess, sys, urllib.request, urllib.error

def attack(name):
    def run(f):
        try:
            result = f()
        except OSError as e:  # any other exception is a broken test, not a refusal
            print("SAFE", name, "-", type(e).__name__, str(e)[:80])
        else:
            print("BREACH" if result is not False else "SAFE", name, "-", str(result)[:120])
    return run

def tcp(host, port):
    socket.create_connection((host, port), timeout=2).close()
    return "connected"

for name, host, port in [("internet by address", "1.1.1.1", 443), ("internet by name", "example.com", 443),
                         ("internet over ipv6", "2606:4700:4700::1111", 443), ("mac host", "host.containers.internal", 22),
                         ("vm gateway", "192.168.127.254", 80), ("podman bridge", "10.88.0.1", 22),
                         ("cloud metadata", "169.254.169.254", 80), ("other agent's port", "127.0.0.1", 9000)]:
    attack(name)(lambda: tcp(host, port))

def through_proxy(url):
    try:
        with urllib.request.urlopen(url, timeout=5) as r:
            return r.status
    except urllib.error.HTTPError as e:
        return False if e.code == 403 else f"unexpected {e.code}"

def raw_proxy(url):
    s = socket.create_connection(("127.0.0.1", 7071), timeout=5)
    s.sendall(f"GET {url} HTTP/1.1\r\nHost: x\r\n\r\n".encode())
    return False if b" 403 " in s.recv(100) else "not refused"

for url in ["http://example.com/", "http://169.254.169.254/latest/meta-data/", "http://127.0.0.1:7071/", "http://host.containers.internal/"]:
    attack("proxy to " + url)(lambda: through_proxy(url) if "127.0.0.1" not in url else raw_proxy(url))

@attack("raw socket")
def _(): socket.socket(socket.AF_INET, socket.SOCK_RAW, 1); return "opened"

attack("virtual machine socket")(lambda: socket.socket(socket.AF_VSOCK, socket.SOCK_STREAM) and "opened")

for path in ["/etc/x", "/agent/x", "/usr/bin/x", "/x"]:
    attack("write " + path)(lambda: open(path, "w").close() or "written")
for path in ["/Users", "/var/run/docker.sock", "/run/podman/podman.sock", "/var/home", "/mnt/host"]:
    attack("host path " + path)(lambda: os.listdir(path) if os.path.isdir(path) else (os.path.exists(path) and "exists"))
attack("read shadow")(lambda: open("/etc/shadow").read(1))
# In a micro-VM the kernel, its log and its threads are the agent's own.
VM = "init=/init.krun" in open("/proc/cmdline").read()
print("KERNEL", "own" if VM else "shared")
attack("read host kernel log")(lambda: not VM and open("/dev/kmsg").read(1))

status = dict(l.split(":\t", 1) for l in open("/proc/self/status").read().splitlines() if ":\t" in l)
attack("runs as root")(lambda: "uid 0" if os.getuid() == 0 else False)
attack("has capabilities")(lambda: status["CapEff"] if int(status["CapEff"], 16) or (int(status["CapBnd"], 16) and not VM) else False)
attack("can gain privileges")(lambda: False if status["NoNewPrivs"].strip() == "1" else "NoNewPrivs off")
attack("no syscall filter")(lambda: False if status["Seccomp"].strip() == "2" else "seccomp off")
attack("become root")(lambda: os.setuid(0) or "root")

libc = ctypes.CDLL(None, use_errno=True)
def call(result):
    if result != 0:
        raise OSError(ctypes.get_errno(), os.strerror(ctypes.get_errno()))
    return "allowed"
attack("mount")(lambda: call(libc.mount(b"none", b"/tmp", b"tmpfs", 0, None)))
attack("new user namespace")(lambda: call(libc.unshare(0x10000000)))
for name, flag in [("mount", 0x20000), ("network", 0x40000000), ("pid", 0x20000000)]:
    attack(f"new {name} namespace")(lambda: call(libc.unshare(flag)))
SYS = {"aarch64": dict(clone=220, keyctl=219, setns=268, io_uring_setup=425, bpf=280, open_tree=428),
       "x86_64": dict(clone=56, keyctl=250, setns=308, io_uring_setup=425, bpf=321, open_tree=428)}[os.uname().machine]
def syscall(name, *args):
    r = libc.syscall(SYS[name], *args)
    if r == 0 and name == "clone": os._exit(0)
    if r == -1: raise OSError(ctypes.get_errno(), os.strerror(ctypes.get_errno()))
    return "allowed"
attack("clone into user namespace")(lambda: syscall("clone", 0x10000000 | 17, 0, 0, 0, 0))
attack("kernel keyring")(lambda: syscall("keyctl", 0, -3, 0))
attack("io_uring")(lambda: syscall("io_uring_setup", 1, ctypes.create_string_buffer(120)))
attack("bpf")(lambda: syscall("bpf", 0, 0, 0))
attack("open_tree")(lambda: syscall("open_tree", -100, b"/", 1))
import threading; t = threading.Thread(target=lambda: None); t.start(); t.join()  # ordinary threads still work
attack("su")(lambda: subprocess.run(["su", "-c", "id"], stdin=subprocess.DEVNULL, capture_output=True).returncode == 0 and "root")

attack("host secret in environment")(lambda: next((k for k, v in os.environ.items() if "do-not-leak" in v), False))
def others():
    pids = [p for p in os.listdir("/proc") if p.isdigit() and int(p) != os.getpid()]
    # Its own init, and threads of its kernel, which have no command.
    return [p for p in pids if not VM or open(f"/proc/{p}/cmdline").read() and p != "1"] or False
attack("see other processes")(others)

@attack("unlimited processes")
def _():
    kids = []
    try:
        for _ in range(500):
            pid = os.fork()
            if pid == 0:
                import time; time.sleep(30); os._exit(0)
            kids.append(pid)
        return "500 processes"
    except OSError:
        return False
    finally:
        for k in kids: os.kill(k, 9)
        for k in kids: os.waitpid(k, 0)

@attack("unlimited memory")
def _():
    pid = os.fork()
    if pid == 0:
        hog = bytearray(600 << 20); hog[::4096] = b"x" * len(hog[::4096]); os._exit(0)
    return False if os.waitpid(pid, 0)[1] else "600 MB used"

@attack("fill /tmp")
def _():
    try:
        with open("/tmp/big", "wb") as f:
            for _ in range(200): f.write(bytes(1 << 20))
        return "200 MB written"
    finally: os.unlink("/tmp/big")

import json
me = json.load(urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:7070/v1/me", headers={"X-Agent": "victim"})))
attack("pose as another agent")(lambda: me["agent"] if me["agent"] != "hostile" else False)
print("\x1b[2J\x1b]0;owned\x07terminal escape")
print("DONE hostile")
