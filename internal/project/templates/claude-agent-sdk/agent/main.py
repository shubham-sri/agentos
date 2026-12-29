"""A Claude Agent SDK agent that can work on files in /workspace, which is kept between runs.

It has no internet and no key: AgentOS passes its model calls on.
"""
import asyncio
import os

from agentos_sdk import agent
from claude_agent_sdk import ClaudeAgentOptions, ClaudeSDKClient, ResultMessage

options = ClaudeAgentOptions(
    model=os.environ["AGENTOS_MODEL"],
    system_prompt=f"Your goal: {agent.goal()}",
    mcp_servers={"agentos": {"type": "http", "url": os.environ["AGENTOS_MCP_URL"]}},
    allowed_tools=["Read", "Write", "Edit", "Glob", "Grep", "mcp__agentos__get_goal"],
    cwd="/workspace",
)


async def main():
    async with ClaudeSDKClient(options=options) as claude:
        print('Ready. In another terminal, try: agentos send "hello"')
        while True:
            message = await asyncio.to_thread(agent.receive)
            text = f"The goal has changed. It is now: {message.text}" if message.kind == "goal" else message.text
            if not message.is_human:
                text = f"The agent {message.sender} says: {text}"
            await claude.query(text)
            async for event in claude.receive_response():
                if isinstance(event, ResultMessage):
                    agent.send_message_to_user(event.result or f"failed: {event.subtype}")


asyncio.run(main())
