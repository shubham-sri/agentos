"""Your agent. Any Python code or framework works here.

Files you want to keep go in /workspace. Add packages to requirements.txt.
"""
from agentos_sdk import agent

print("My goal:", agent.goal())
print('Waiting. In another terminal, try: agentos send "hello"')

while True:
    message = agent.receive()
    count = agent.load_state("count", 0) + 1
    agent.save_state("count", count)
    if message.kind == "goal":
        agent.send_message_to_user(f"Understood. My goal is now: {message.text}")
    else:
        agent.send_message_to_user(f"Message {count}, from {message.sender}: {message.text}")
