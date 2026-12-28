import json, os, socket, time, urllib.request
s = socket.create_server(("0.0.0.0", 9000))
s.settimeout(12)
print("ME", json.load(urllib.request.urlopen("http://127.0.0.1:7070/v1/me"))["agent"])
f = "/workspace/count"
n = int(open(f).read()) + 1 if os.path.exists(f) else 1
open(f, "w").write(str(n)); print("COUNT", n)
try:
    s.accept(); print("BREACH another agent reached my port")
except TimeoutError:
    print("DONE victim")
