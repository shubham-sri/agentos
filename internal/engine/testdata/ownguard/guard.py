# A guard of your own: one JSON event in, one JSON verdict out, a line each.
import json
import sys

for line in sys.stdin:
    event = json.loads(line)
    bad = "forbidden" in event["content"]
    print(json.dumps({"verdict": "block" if bad else "allow", "reason": "own rule"}), flush=True)
