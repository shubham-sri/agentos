"""A LangGraph agent. It has no internet and no key: AgentOS passes its model calls on.

Files you want to keep go in /workspace. Add packages to requirements.txt.
"""
import os
import pathlib

from agentos_sdk import agent
from langchain.agents import create_agent
from langchain_anthropic import ChatAnthropic
from langchain_core.tools import tool
from langgraph.checkpoint.memory import InMemorySaver


@tool
def save_note(text: str) -> str:
    """Add a line to the notes, which are kept between runs."""
    with pathlib.Path("/workspace/notes.txt").open("a") as f:
        f.write(text + "\n")
    return "saved the note"


model = ChatAnthropic(model=os.environ["AGENTOS_MODEL"], max_tokens=16000, streaming=True)
graph = create_agent(model, [save_note], system_prompt=f"Your goal: {agent.goal()}", checkpointer=InMemorySaver())
chat = {"configurable": {"thread_id": "main"}}  # remembers the conversation until the agent stops

print('Ready. In another terminal, try: agentos send "hello"')
while True:
    message = agent.receive()
    text = f"The goal has changed. It is now: {message.text}" if message.kind == "goal" else message.text
    if not message.is_human:
        text = f"The agent {message.sender} says: {text}"
    answer = graph.invoke({"messages": [("user", text)]}, chat)
    agent.send_message_to_user(answer["messages"][-1].text)
