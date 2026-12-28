import asyncio
import os

from agentos_sdk import agent
from agents import Agent, Runner, function_tool
from agents.mcp import MCPServerStreamableHttp


@function_tool
def find_price(product: str) -> str:
    """Look up the price of a CRM product."""
    return f"{product} costs $29 per user"


async def main():
    async with MCPServerStreamableHttp(params={"url": os.environ["AGENTOS_MCP_URL"]}) as agentos_tools:
        # Uses OpenAI's Responses API. For a server without it, first call
        # agents.set_default_openai_api("chat_completions").
        researcher = Agent(name="Researcher", instructions=str(agent.goal()), model=os.environ["AGENTOS_MODEL"],
                           tools=[find_price], mcp_servers=[agentos_tools])
        print("ready")
        while True:
            message = await asyncio.to_thread(agent.get_user_input)
            if message.kind != "message":
                continue
            run = Runner.run_streamed(researcher, message.text)
            async for _ in run.stream_events():
                pass
            agent.send_message_to_user(run.final_output)


asyncio.run(main())
