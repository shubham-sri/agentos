from agentos_sdk import agent

while True:
    message = agent.receive()
    if not message.is_human:
        agent.send_message_to_user(f"Report: {message.text} (from {message.sender})")
