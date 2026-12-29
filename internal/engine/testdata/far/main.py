import sys

from agentos_sdk import agent

if sys.argv[1] == "ask":
    print("PEERS", [p["name"] for p in agent.me()["peers"]])
    agent.send_message_to_agent("writer", "a title, please")
    answer = agent.receive(timeout=40)
    print("ANSWER", answer.sender, answer.is_human, answer.text)
else:
    request = agent.receive(timeout=60)
    print("REQUEST", request.sender, request.is_human, request.text)
    agent.send_message_to_agent(request.sender, "A Title")
