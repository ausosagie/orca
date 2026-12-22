# Phase 0 findings

Measured on 2026-12-21 with an M4 MacBook Air (32GB), Ollama 0.40.25 and Claude Code 2.1.334.

**Conclusion:** the design holds. On this Mac, Claude Code's small side requests and batch jobs can run locally. Its main coding requests can't meet the 15 s limit, so they go to the cloud.

## Claude Code through a proxy

Tested by sending one-line prompts through `spike/proxy`.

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

## What this means for Phase 1

- **Route by request class first.** `auxiliary` requests are the first candidates for local models.
- **Match model families, not exact names.** `opusplan` requested the 5.5 models here, and this will change with new releases.
- **Check prompt size before sending to Ollama.** It gives no warning, so Orca must compare the prompt with the loaded context size, and leave a margin because token counts are estimates.
- **Read tool support from Ollama's model details**, so requests with tools never reach a model that rejects them.

## Not tested yet

- Switching phase inside one session (plan, approve, then execute).
- Moving a conversation from Claude to a local model and back.
- Quality of local answers to `auxiliary` requests.
- A larger mixture-of-experts model (~19GB download).
- Any device other than this Mac.
