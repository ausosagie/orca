# Findings

Phase 0 was measured on 2026-12-21 with an M4 MacBook Air (32GB), Ollama 0.40.25 and Claude Code 2.1.334.

**Conclusion:** the design holds. On this Mac, Claude Code's small side requests and batch jobs can run locally. Its main coding requests can't meet the 15 s limit, so they go to the cloud.

## Claude Code through a proxy

Tested by sending one-line prompts through a small test proxy, [since removed](https://github.com/ausosagie/orca/tree/038b044/spike/proxy).

| Question | Result |
|---|---|
| Does Claude Code work through a proxy? | Yes, with only the base URL changed |
| Does `opusplan` signal the phase? | Yes. Plan mode requested `claude-opus-5-5`, and normal mode requested `claude-sonnet-5-5` |
| Do hint headers arrive? | Yes, with `CLAUDE_CODE_GATEWAY_HINT_HEADERS=1`: request class, session ID and prompt ID |
| Are requests forwarded unchanged? | Yes. Checked against a fake server: identical body, unknown headers kept, streaming not delayed |

Request sizes, even for a one-word reply. Tokens are estimated at 4 bytes each.

| Request class | Size | Tools | Estimated time to read locally (llama3.1) |
|---|---|---|---|
| `auxiliary` | 4 KB, ~1K tokens | 0 | ~5 s |
| `main` | 87–94 KB, ~22K tokens | 18 | More than 2 minutes |

## Local models

| Model | Reading ~1K tokens | Reading ~4K tokens | Correct tool calls |
|---|---|---|---|
| llama3.1 (8B) | 5.2 s | 22.9 s | 5 of 5 |
| mistral-nemo (12B) | 8.0 s | 34.6 s | 5 of 5 |
| gemma3 (4B) | 3.1 s | 11.4 s | Not supported (returns a 400) |

An earlier test of llama3.1 took 48 s for 8K tokens and 120 s for 16K. The tool test was easy: one tool and a short prompt. It doesn't show that these models can handle a coding agent's 18 tools.

**Ollama silently cuts off long prompts.** With a 2,048-token context, a prompt of about 4,000 tokens returned a normal 200 reply, but the model had read only 1,027 tokens and had lost the start of the prompt. All three models load with a 32,768-token context by default on this Mac.

**Token counts depend heavily on the content.** On llama3.1, English and code have about 4 bytes per token, JSON 1.9, tables of numbers 1.5 and spaced digits only 1.0. Orca first assumed 3 for everything, so a long table of numbers could pass its size check and be cut short. It now estimates from the content.

**The loaded context size can change between requests.** After another app loaded llama3.1 with a 2,048-token context, a plain request made Ollama reload it with 32,768. The size reported beforehand is therefore not always the one used. Orca now loads the model with default settings before reading it.

## Claude Code's side requests on local models

Added during Phase 1. The `auxiliary` request seen so far asks for a session title of two to five words, as JSON in a set format. The same request was sent through Orca with eight different session texts, with the model already loaded.

| Model | Valid replies | Time per reply |
|---|---|---|
| llama3.1 (8B) | 7 of 8 | ~1 s |
| gemma3 (4B) | 0 of 8 | ~2 s |

- **Ollama doesn't enforce the format** on its Anthropic-style endpoint. The invalid replies weren't plain JSON, often because of Markdown around it. Orca checks each reply and sends the original request to Claude if the check fails.
- **llama3.1's titles are usable but follow the instructions loosely.** Some were too long ("Set Up Postgres in Docker Compose and Add a Healthcheck") or vague ("Checkout Test").
- **Ollama's own API does enforce the format.** `gemma3` gave valid JSON in 2 of 2 tries there. Using it would need format translation, which v1 avoids.

## OpenClaw

Added during Phase 1, with OpenClaw 2026.12.16, a new agent and an empty workspace. Real workspaces add more to the prompt. Both API formats work with only a custom provider in its settings. Each time below comes from one run with llama3.1 (8B) on this Mac.

| Request | Prompt | Result |
|---|---|---|
| First turn, 17 tools | 7,818 tokens (36 KB) | First word after 60 s |
| Second turn, same instructions | 7,901 tokens, 2,969 of them cached | First word after 82 s |
| Summary, tools off and no workspace files | About 10 KB | Whole OpenClaw run took 26 s, using two model calls |

- **Conversations are too slow for this Mac.** Caching didn't make the second turn faster.
- **llama3.1 handles the tools badly.** Asked "What is 2+2?", it called the tool for asking the user a question. With tools off, the backup summary was correct in 2 of 3 runs. In the third, the model wrote a made-up tool call instead.
- **OpenClaw's setting for smaller local prompts barely helped.** The request shrank by 2%.
- **OpenClaw doesn't label its requests**, unlike Claude Code. Orca can tell its uses apart only by app key and model name.

## Gemma 4 26B compared with llama3.1

Added during Phase 1, on 2026-12-21, on battery power. Gemma is `gemma4:26b-a4b-it-qat` with thinking on, its default. These are small tests, mostly with one try per prompt.

| Test | llama3.1 (8B) | Gemma 4 26B |
|---|---|---|
| Reading about 6,400 tokens | 38 s | 20 s |
| Writing | 19 tokens/s | 33 tokens/s |
| Choosing the right one of 8 tools, or none | 6 of 9 | 9 of 9 |
| One-sentence summaries with the key facts | 3 of 4 | 4 of 4 |
| OpenClaw jobs: summary, reading a file, "What is 2+2?" | 2 of 3, 22–31 s each | 3 of 3, 16–26 s each |
| Memory with a 32,768-token context | 9 GB | 15 GB |

- **llama3.1 called a tool for every question that needed none.**
- **Gemma leaves little room for anything else.** Free memory fell to 16%, and macOS moved about 7 GB to disk.
- **Turning thinking off makes short answers much faster.** Summaries took 1.2 s instead of 11 s, and all 4 were still right.
- **Without thinking, Gemma can leave stray text after using a tool.** Replaying OpenClaw's own request gave replies starting with `thought <channel|>` in 11 of 20 tries, and in 0 of 6 with thinking on. Requests with no tools or results had none in 40 tries. The same request without its tool list, but with the tool's result, had it in 9 of 12. `batch_thinking: false` therefore skips requests that offer tools or contain a tool's result.
- **With all its usual tools, OpenClaw is too slow on Gemma.** On 2026-12-22, reading one small file took 4 minutes, in four calls of about a minute each. The jobs in the table had few or no tools. Through `orca/auto`, OpenRouter answered the same request in 9 s, because Orca predicted a wait of 35 s for Gemma.
- **In OpenAI's format, Ollama prefers `reasoning` to `reasoning_effort`.** Orca sets both.

## OpenRouter

Added during Phase 1, on 2026-12-21, with free models only. Every request went through Orca.

| Request | Model | Result |
|---|---|---|
| OpenAI and Anthropic format, streamed and not | `nvidia/nemotron-3-ultra-550b-a55b:free` | Correct, in under 1 s |
| Tool call | The same | Correct |
| Claude Code reading a small file | The same | Correct, in 3 s |
| Short prompt | `google/gemma-4-31b-it:free`, `z-ai/glm-5.3:free` | Refused as too busy (429) |

- **Both formats report the cost**, including at the end of a stream. That is how Orca corrects its spending.
- **Not tested with a paid model:** whether the reported cost matches the bill, and whether OpenRouter respects the highest price that Orca sends.

## Antigravity CLI with other models

Added during Phase 1, on 2026-12-22, with `agy` 1.6.2. Orca translated between Gemini's format and Anthropic's. The task was to read a small file and write another one, and both models did it correctly. One try each.

| Model | Whole task | Requests | Prompt tokens | Cached |
|---|---|---|---|---|
| Gemma 4 26B on this Mac | 77 s | 6 | 70.8K | 58.8K |
| `nvidia/nemotron-3.5-super-vl:free` | 9 s | 3 | 40.1K | 26.0K |

- **The first prompt is the slow part locally.** It took Gemma 44 s, and later requests took 3 to 15 s, because most of the prompt was cached.
- **`agy` accepts other model names** in `customModelsConfig`, including ones with `/` and `:` in them.
- **`agy` sends a tool's result as if the model had said it**, with `role: "model"`. Anthropic's format needs it in a user message.

### Planning with another model

The same `agy` in plan mode, with Gemini 4 Hydrogen as the model for plans. The task was a small change to a Python file. One try, with Google and OpenRouter themselves.

| Step | Model | Time | Requests | Prompt tokens | Cached | Cost |
|---|---|---|---|---|---|---|
| Plan | `gemini-4-hydrogen`, high thinking | 41 s | 3 | 42.2K | 11.2K | $0.08 |
| Carry it out | `nvidia/nemotron-3.5-super-vl:free` | 24 s | 4 | 65.5K | 39.0K | $0.00 |

The change was correct. Planning again afterwards, in the same conversation, also worked, so Google accepted the free model's tool calls in the history. The costs are Orca's own count.

- **`agy` starts the user's message with `/plan` in plan mode**, in every request until the user's next message. Approving a plan sends `[Approved] plan.md`, rejecting it `[Rejected] plan.md`, and commenting `[plan.md]` with the comments below. None of these has `/plan`, not even in plan mode.
- **A script that the model writes can start agents, whose prompts look like the user's.** They can even start with `/plan`. Only these agents have a tool called `finish`, which is how Orca tells them apart.
- **Plan mode doesn't take away the editing tools.** A model that ignores its instructions can still change files, unless `agy` asks for permission first.
- **`agy` gives another model's tool calls a placeholder signature**, which Google accepts instead of its own.
- **`agy`'s own pair of models, Orchestrator, isn't offered with an API key.**

## What this means for Phase 1

- **Route by request class first.** `auxiliary` requests are the first candidates for local models.
- **Match model families, not exact names.** `opusplan` requested the 5.5 models here, and this will change with new releases.
- **Check prompt size before sending to Ollama.** It gives no warning, so Orca must compare the prompt with the loaded context size, and leave a margin because token counts are estimates.
- **Read tool support from Ollama's model details**, so requests with tools never reach a model that rejects them.

## Not tested yet

- Switching phase inside one session (plan, approve, then execute).
- Moving a conversation from Claude to a local model and back.
- Other kinds of `auxiliary` request, and a side-by-side comparison with Claude's titles.
- A larger mixture-of-experts model (~19GB download).
- Any device other than this Mac.
