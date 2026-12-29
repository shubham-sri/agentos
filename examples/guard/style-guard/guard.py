# One JSON event in, one JSON verdict out, a line each. Print nothing else to stdout.
# Verdicts: allow, misaligned, drift, risky, attack; or name the action yourself:
# log, warn, ask, block, stop.
import json
import sys

for line in sys.stdin:
    event = json.loads(line)  # kind, agent, to, goal, content
    long = len(event["content"]) > 2000
    print(json.dumps({"verdict": "warn" if long else "allow", "reason": "very long message" if long else ""}), flush=True)
