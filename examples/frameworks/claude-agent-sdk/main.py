import asyncio
import os

from agentos_sdk import agent
from claude_agent_sdk import ClaudeAgentOptions, ResultMessage, create_sdk_mcp_server, query, tool


@tool("find_price", "Look up the price of a CRM product", {"product": str})
async def find_price(args):
    return {"content": [{"type": "text", "text": f"{args['product']} costs $29 per user"}]}


options = ClaudeAgentOptions(
    model="claude-haiku-5-5",
    system_prompt=str(agent.goal()),
    mcp_servers={"crm": create_sdk_mcp_server("crm", tools=[find_price]),
                 "agentos": {"type": "http", "url": os.environ["AGENTOS_MCP_URL"]}},
    allowed_tools=["mcp__crm__find_price", "mcp__agentos__get_goal"],
    cwd="/workspace",
)


async def main():
    print("ready")
    while True:
        message = await asyncio.to_thread(agent.get_user_input)
        if message.kind != "message":
            continue
        async for event in query(prompt=message.text, options=options):
            if isinstance(event, ResultMessage):
                agent.send_message_to_user(event.result or f"failed: {event.subtype}")


asyncio.run(main())
