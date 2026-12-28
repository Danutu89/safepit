// An agent that works in a sandbox: Claude calls the tools, Safepit runs them.
//
//   npm install @safepit/sdk@next @anthropic-ai/sdk
//   export SAFEPIT_URL=... SAFEPIT_API_KEY=... ANTHROPIC_API_KEY=...
//   npx tsx agent.ts "Write a script that prints the first 20 primes, and run it"
import Anthropic from "@anthropic-ai/sdk";
import { Client } from "@safepit/sdk";

const MODEL = process.env["ANTHROPIC_MODEL"] ?? "claude-opus-5-6";
const MAX_STEPS = 30; // an agent that goes round in circles must end too

async function main(task: string): Promise<void> {
  const claude = new Anthropic();
  // The model's API key stays here. In the sandbox, any command could read it.
  const sandbox = await new Client().create({ timeoutSec: 1800 });
  try {
    const tools = sandbox.tools();
    const messages: Anthropic.MessageParam[] = [{ role: "user", content: task }];
    for (let step = 0; step < MAX_STEPS; step++) {
      const answer = await claude.messages.create({
        model: MODEL,
        max_tokens: 8000,
        tools: tools.forAnthropic(),
        messages,
      });
      messages.push({ role: "assistant", content: answer.content });
      for (const block of answer.content) {
        if (block.type === "text") {
          console.log(block.text);
        } else if (block.type === "tool_use") {
          console.log(`> ${block.name} ${JSON.stringify(block.input)}`);
        }
      }
      if (answer.stop_reason !== "tool_use") {
        return;
      }
      const results: Anthropic.ToolResultBlockParam[] = [];
      for (const block of answer.content) {
        if (block.type === "tool_use") {
          results.push(await tools.answerAnthropic(block));
        }
      }
      messages.push({ role: "user", content: results });
    }
    console.error(`stopped after ${MAX_STEPS} steps`);
  } finally {
    await sandbox.kill();
  }
}

await main(process.argv.slice(2).join(" ") || "Which Linux is this? Write the answer to os.txt, then read it back.");
