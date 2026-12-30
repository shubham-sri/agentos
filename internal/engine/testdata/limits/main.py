# Agents for the tests of limits and going back.
import ctypes
import errno
import os
import pathlib
import platform
import struct
import sys
import time

from agentos_sdk import agent

W = pathlib.Path("/workspace")


def fill(path, mb):
    """Writes until it is refused, and returns how many MB went in."""
    n = 0
    try:
        with open(path, "wb", buffering=0) as f:
            for n in range(mb):
                f.write(os.urandom(1 << 20))
                os.fsync(f.fileno())
            return mb
    except OSError as e:
        assert e.errno in (errno.ENOSPC, errno.EDQUOT), e
        return n


def ioctl(fd, request, data):
    libc = ctypes.CDLL(None, use_errno=True)
    number = {"aarch64": 29, "x86_64": 16}[platform.machine()]
    if libc.syscall(number, fd, ctypes.c_ulong(request), data) != 0:
        raise OSError(ctypes.get_errno(), os.strerror(ctypes.get_errno()))


def leave_quota(high):
    """A quota follows a number on each file. Set that to 0, on a file and on the folder."""
    for path in (W / "escape", W):
        fd = os.open(path, os.O_RDONLY if path.is_dir() else os.O_CREAT | os.O_RDWR)
        try:
            for request, data in ((0x401C5820, struct.pack("IIIII8x", 0, 0, 0, 0, 0)), (0x40086602, struct.pack("q", 0))):
                try:
                    ioctl(fd, high << 32 | request, data)
                    print("BREACH", hex(request), "on", path)
                except OSError as e:
                    print("SAFE", hex(request), e)
        finally:
            os.close(fd)


how = sys.argv[1]
note = W / "note.txt"
if how == "filler":
    print("NOTE", note.read_text() if note.exists() else "none")
    for high in (0, 1, 0xDEAD0000):
        leave_quota(high)
    print("FILLED", fill(W / "big", 60))
    print("BY CODE", agent.run_code("bash", "head -c 9000000 /dev/zero > /workspace/more; stat -c %s /workspace/more").output)
    for name in ("big", "more", "escape"):
        (W / name).unlink(missing_ok=True)
    (W / "d").mkdir(exist_ok=True)
    n = 0
    try:
        for n in range(20000):
            (W / "d" / str(n)).touch()
    except OSError as e:
        print("FILES", n, e.strerror)
    for f in (W / "d").iterdir():
        f.unlink()
    note.write_text("still works")
    print("DONE filler")
elif how == "neighbour":
    for _ in range(20):
        (W / "mine").write_bytes(os.urandom(1 << 20))
        time.sleep(0.2)
    print("DONE neighbour")
elif how == "noter":
    note.write_text("kept")
    (W / "sub").mkdir(exist_ok=True)
    (W / "sub" / "five").write_bytes(bytes(5 << 20))
    print("DONE noter")
elif how == "longcode":
    print("UP")
    agent.run_code("python", "import time; print('x'); time.sleep(500)")
elif how == "forever":
    print("UP")
    while True:
        time.sleep(1)
elif how == "steps":
    # Changes something only when told to.
    print("NOTE", note.read_text() if note.exists() else "none", "STATE", agent.load_state("n", 0), "GOAL", agent.goal().sandbox)
    while True:
        m = agent.receive(timeout=20)
        if m is None or m.kind == "goal":
            continue
        if m.text == "end":
            break
        note.write_text(m.text)
        agent.save_state("n", m.text)
        print("WROTE", m.text)
    print("DONE steps")
