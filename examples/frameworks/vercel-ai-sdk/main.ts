import { createMCPClient } from "@ai-sdk/mcp";
import { createOpenAICompatible } from "@ai-sdk/openai-compatible";
import { stepCountIs, streamText, tool } from "ai";
import { z } from "zod";

const { AGENTOS_URL, AGENTOS_MCP_URL, AGENTOS_MODEL, OPENAI_BASE_URL, OPENAI_API_KEY } = process.env;
const provider = createOpenAICompatible({ name: "agentos", baseURL: OPENAI_BASE_URL!, apiKey: OPENAI_API_KEY });
const agentos = await createMCPClient({ transport: { type: "http", url: AGENTOS_MCP_URL! } });
const tools = {
  ...(await agentos.tools()),
  find_price: tool({
    description: "Look up the price of a CRM product",
    inputSchema: z.object({ product: z.string() }),
    execute: async ({ product }) => `${product} costs $29 per user`,
  }),
};

console.log("ready");
for (;;) {
  const next = await fetch(`${AGENTOS_URL}/v1/messages/next?wait=30&from=human`);
  if (next.status !== 200) continue;
  const message = await next.json();
  if (message.kind !== "message") continue;
  const result = streamText({ model: provider(AGENTOS_MODEL!), tools, prompt: message.text, stopWhen: stepCountIs(5) });
  await fetch(`${AGENTOS_URL}/v1/messages`, { method: "POST", body: JSON.stringify({ to: "user", text: await result.text }) });
}
