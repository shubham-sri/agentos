import asyncio
import os

from agentos_sdk import agent
from autogen_agentchat.agents import AssistantAgent
from autogen_ext.models.openai import OpenAIChatCompletionClient
from autogen_ext.tools.mcp import StreamableHttpServerParams, mcp_server_tools


async def find_price(product: str) -> str:
    """Look up the price of a CRM product."""
    return f"{product} costs $29 per user"


async def main():
    # AutoGen needs to be told what a model it does not know can do.
    model = OpenAIChatCompletionClient(model=os.environ["AGENTOS_MODEL"], model_info={
        "vision": False, "function_calling": True, "json_output": False, "structured_output": False, "family": "unknown"})
    tools = await mcp_server_tools(StreamableHttpServerParams(url=os.environ["AGENTOS_MCP_URL"]))
    print("ready")
    while True:
        message = await asyncio.to_thread(agent.get_user_input)
        if message.kind != "message":
            continue
        researcher = AssistantAgent("researcher", model_client=model, tools=[find_price, *tools],
                                    system_message=str(agent.goal()), max_tool_iterations=5, model_client_stream=True)
        result = await researcher.run(task=message.text)
        agent.send_message_to_user(result.messages[-1].to_text())


asyncio.run(main())
