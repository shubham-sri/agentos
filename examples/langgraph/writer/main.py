"""A second agent, using a different provider and format."""
import os

from agentos_sdk import agent
from langchain_anthropic import ChatAnthropic
from langgraph.graph import END, START, MessagesState, StateGraph

model = ChatAnthropic(model=os.environ["AGENTOS_MODEL"], max_tokens=1000, streaming=True)


def write(state):
    return {"messages": [model.invoke([("system", f"Your goal: {agent.goal()}"), *state["messages"]])]}


graph = StateGraph(MessagesState).add_node("write", write).add_edge(START, "write").add_edge("write", END).compile()

print("ready")
while True:
    message = agent.receive()
    if message.kind == "message":
        done = graph.invoke({"messages": [("user", f"Write a comparison from: {message.text}")]})
        agent.send_message_to_user(done["messages"][-1].text)
