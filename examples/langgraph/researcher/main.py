"""An ordinary LangGraph agent. It reaches its model and the other agent through AgentOS."""
import os

from agentos_sdk import agent
from langchain.agents import create_agent
from langchain_core.tools import tool
from langchain_openai import ChatOpenAI

PRICES = {"clinicdesk": "$29 per user, booking and reminders", "carebase": "$45 per user, booking, billing and records"}


@tool
def find_price(product: str) -> str:
    """Look up the price and features of a CRM product."""
    return PRICES.get(product.lower(), f"nothing known about {product}")


@tool
def ask_writer(findings: str) -> str:
    """Hand findings to the writer agent."""
    agent.send_message_to_agent("writer", findings)
    return "the writer has the findings"


graph = create_agent(ChatOpenAI(model=os.environ["AGENTOS_MODEL"], streaming=True), [find_price, ask_writer],
                     system_prompt=f"Your goal: {agent.goal()}")

print("ready")
while True:
    message = agent.receive()
    if not message.is_human or message.kind != "message":
        continue
    answer = graph.invoke({"messages": [("user", message.text)]})["messages"][-1].text
    agent.send_message_to_user(answer)
