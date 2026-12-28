from agentos_sdk import agent, AgentOSError

print("ME", agent.me()["agent"], "GOAL", str(agent.goal()).replace("\n", " | "))
while True:
    m = agent.receive()
    print(f"GOT human={m.is_human} from={m.sender} kind={m.kind} text={m.text}")
    if m.is_human and m.kind == "message":
        agent.send_message_to_agent("shell", m.text, priority="high")
    elif m.sender == "shell":
        agent.send_message_to_user("shell says " + m.text)
    print("GOALNOW", agent.goal().sandbox, agent.goal().version)
