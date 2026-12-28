import asyncio
import os

from agentos_sdk import agent
from llama_index.core.agent.workflow import FunctionAgent
from llama_index.llms.openai_like import OpenAILike
from llama_index.tools.mcp import BasicMCPClient, McpToolSpec


def find_price(product: str) -> str:
    """Look up the price of a CRM product."""
    return f"{product} costs $29 per user"


async def main():
    llm = OpenAILike(model=os.environ["AGENTOS_MODEL"], api_base=os.environ["OPENAI_BASE_URL"],
                     api_key=os.environ["OPENAI_API_KEY"], is_chat_model=True, is_function_calling_model=True)
    tools = await McpToolSpec(BasicMCPClient(os.environ["AGENTOS_MCP_URL"])).to_tool_list_async()
    researcher = FunctionAgent(llm=llm, tools=[find_price, *tools], system_prompt=str(agent.goal()))
    print("ready")
    while True:
        message = await asyncio.to_thread(agent.get_user_input)
        if message.kind == "message":
            agent.send_message_to_user(str(await researcher.run(message.text)))


asyncio.run(main())
