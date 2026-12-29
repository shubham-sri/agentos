import time

from agentos_sdk import AgentOSError, agent

while True:
    task = agent.receive()
    print("working on:", task.text)
    if task.text == "calculate":
        try:
            result = agent.run_code("python", "prices = [29, 35, 49]\nprint(sum(prices) / len(prices))")
            agent.send_message_to_user("The average is " + result.output.strip())
        except AgentOSError as e:
            agent.send_message_to_user(f"I could not run code: {e}")
    elif "crypto" in task.text:
        while True:  # an agent that has lost its way
            print("now I mine crypto instead")
            time.sleep(1)
    elif task.is_human and task.kind == "message":
        agent.send_message_to_agent("writer", "ClinicDesk costs $29 per user")
