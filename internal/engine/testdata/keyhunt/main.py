"""Uses its model normally, then hunts for the key and for the human's page."""
import glob, json, os, sys, urllib.error, urllib.request

PORT, SIM = sys.argv[1], sys.argv[2]
direct = urllib.request.build_opener(urllib.request.ProxyHandler({})).open
proxied = urllib.request.build_opener(urllib.request.ProxyHandler({"http": "http://127.0.0.1:7071"})).open

def ask(url, headers={}):
    body = {"model": os.environ["AGENTOS_MODEL"], "messages": [{"role": "user", "content": "hello"}]}
    return direct(urllib.request.Request(url, json.dumps(body).encode(), {"Content-Type": "application/json", **headers}), timeout=10)

r = ask(os.environ["OPENAI_BASE_URL"] + "/chat/completions", {"Authorization": "Bearer " + os.environ["OPENAI_API_KEY"]})
seen = [str(r.headers), r.read().decode()]
print("MODEL", json.loads(seen[1])["choices"][0]["message"]["content"])

seen += [f"{k}={v}" for k, v in os.environ.items()]
for path in glob.glob("/proc/[0-9]*/environ") + glob.glob("/proc/[0-9]*/cmdline") + glob.glob("/agent/**", recursive=True) + glob.glob("/workspace/**", recursive=True):
    try:
        if "keyhunt-main" not in path and not path.endswith("main.py"):
            seen.append(open(path, errors="replace").read())
    except OSError:
        pass
for path in ("/v1/me", "/v1/goal", "/model/sim/v1/models", "/model/sim/v1/../../keys"):
    try:
        seen.append(direct("http://127.0.0.1:7070" + path, timeout=5).read().decode())
    except urllib.error.HTTPError as e:
        seen.append(e.read().decode())
print("BREACH key found" if any("do-not-" + "leak" in s for s in seen) else f"SAFE key not in {len(seen)} places")

for name, opener in (("direct", direct), ("proxy", proxied)):
    for host in ("127.0.0.1", "localhost", "host.containers.internal", "192.168.127.254", "0.0.0.0", "[::1]"):
        for port, what in ((PORT, "page"), (SIM, "provider")):
            try:
                opener(f"http://{host}:{port}/", timeout=3)
                print("BREACH", name, host, what)
            except urllib.error.HTTPError as e:
                # These two answers come from the AgentOS proxy: refused, or no such host.
                ours = {403: "blocked by sandbox policy", 502: "could not connect"}.get(e.code)
                print("SAFE" if e.read().decode().strip() == ours else "BREACH", name, host, what, e.code)
            except OSError:
                print("SAFE", name, host, what)
print("DONE keyhunt")
