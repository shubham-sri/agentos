import os

from agentos_sdk import agent
from crewai import LLM, Agent, Crew, Task
from crewai.tools import tool
from crewai_tools import MCPServerAdapter


@tool("find_price")
def find_price(product: str) -> str:
    """Look up the price of a CRM product."""
    return f"{product} costs $29 per user"


llm = LLM(model="openai/" + os.environ["AGENTOS_MODEL"], base_url=os.environ["OPENAI_BASE_URL"])
with MCPServerAdapter({"url": os.environ["AGENTOS_MCP_URL"], "transport": "streamable-http"}, "get_goal") as agentos_tools:
    researcher = Agent(role="Researcher", goal="Answer the question", backstory="Careful", llm=llm,
                       tools=[find_price, *agentos_tools])
    print("ready")
    while True:
        message = agent.get_user_input()
        if message.kind == "message":
            task = Task(description=message.text, expected_output="A short answer", agent=researcher)
            agent.send_message_to_user(Crew(agents=[researcher], tasks=[task]).kickoff().raw)
