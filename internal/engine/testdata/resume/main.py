from agentos_sdk import agent
runs = agent.load_state("runs", 0) + 1
agent.save_state("runs", runs)
m = agent.receive(timeout=20 if runs < 3 else 2)
print("RUN", runs, "TEXT", m and m.text, flush=True)
if runs == 1:
    raise SystemExit(3)  # crash halfway through the message
print("NEXT", agent.receive(timeout=1))
