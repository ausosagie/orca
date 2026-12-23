# Orca design

Orca is a self-hosted server that makes many models, on your own devices and in the cloud, look like one. Apps connect as they would to Ollama or Anthropic, and Orca picks the model for each request.

**Status:** Phase 1 (one device). Measurements go in `findings.md`.

**Terms:** a *node* is a device offering models. An *app* is anything sending requests. One device can be both.

## Goals

- Work with existing apps, without changes to them.
- Save money by default, with other strategies available.
- Serve coding agents (Claude Code first), OpenClaw, and background batch jobs.
- Keep an app's requests on local devices when its key says so.
- Become easy enough for non-technical people to run.

**Not in v1:** splitting one request across models, running an agent loop, or pooling strangers' devices. A node can read every prompt it runs and could falsify answers, so nodes must be trusted.

## What shaped the design

1. **Reading long prompts is the bottleneck.** On an M4 MacBook Air (32GB), llama3.1 8B took 10 s to read 2K tokens, 48 s for 8K and 120 s for 16K. Coding sessions often pass 40K. Routing therefore uses predicted wait, not just "local is free".
2. **Claude Code already signals its phase.** Its `opusplan` setting requests Opus in plan mode and Sonnet when executing. Optional gateway hint headers label each request's type. v1 needs no AI classifier.
3. **LLM APIs are stateless.** Apps resend the whole conversation each time, so Orca can change models between requests. The new model must then read everything again, so switches should be rare.

## Architecture

```
Apps                     Orca server                         Nodes (dial out to server)
Claude Code ──/v1/messages──────────┐
Scripts ──/v1/chat/completions──> identify → classify → filter → score ──> node: Ollama
                                    │                               ├──> node: Ollama
                         usage, budgets, decision log               └──> Anthropic / OpenRouter
```

- **One Go binary:** `orca serve` and `orca node`. A single device can run both.
- **Nodes dial out over gRPC with TLS** (Phase 2). Nodes need no open ports, and Ollama stays bound to localhost. Apps always use plain HTTP and never see gRPC.
  - `Connect`: a long-lived control stream for capabilities, heartbeats, load and job announcements.
  - `RunJob`: one stream per job, opened by the node, so each request has its own cancellation and flow control.
- **Joining:** `orca node join <code>`. The code holds the address, a one-time token and the server's certificate fingerprint.
- **API formats:** a request is forwarded as it is if the model accepts the app's format. Otherwise Orca translates it, as described [below](#translating-between-api-formats).
- **Storage:** `orca.yaml` for settings, `keys.json` for app keys (hashes only), `spending.json` for what each app spent in a month, and `usage/` for one line about each request, in a file for each month. SQLite may replace the last one when there are several devices.

## How a request is routed

1. **Identify** the app from its Orca key: strategy, local-only flag, budget.
2. **Classify** the role. First match wins:
   - explicit override (`orca/plan`, `orca/execute`, `orca/fast`, `orca/batch`, or an `X-Orca-Role` header)
   - Claude Code hint headers
   - requested model: Opus → plan, others → execute. An app that asks for Haiku gets Haiku, unless its settings later allow a local model instead
   - the app's default role
3. **Filter** out models that break a hard rule: privacy, tool or vision support, context size, node health, budget, or the role's minimum quality tier.
4. **Score** the rest by strategy: `economy` (default), `quality`, `fast` or `local`. Economy picks the cheapest option whose predicted wait is under the app's limit (15 s by default for interactive use).
5. **Stay put.** A session keeps its model unless the phase changes, the model fails, or the conversation no longer fits.
6. **Fall back** to another local node, then to cloud within the budget, then return a clear error. This only happens before the first byte is sent.

**Predicted wait** = queue + model load + (prompt tokens − cached tokens) ÷ reading speed at that prompt size. A short benchmark gives the starting values, and real requests keep them current.

### Built so far

`orca/auto` chooses between the batch model and one OpenRouter model, by privacy, prompt size, predicted wait and whether the local model is busy. A conversation keeps its model, and the other model is the fallback. Roles, strategies and Claude aren't part of that choice yet, with one exception.

**Planning in the Antigravity CLI** can have its own model, `plan_model`. Orca recognizes it by the `/plan` that `agy` puts before the user's message, so it needs no memory of the phase. All requests that belong to one message go the same way, and a comment on a plan goes the same way as the plan. Approving a plan starts a new message, so the model changes there. Agents that a script in `agy` starts can't ask for a plan: a model may have written their prompts, and the plan model can cost money. If the plan model fails before it replies, `orca/auto` makes its usual choice.

### Translating between API formats

Orca has one internal format, Anthropic's Messages, and translates every other format only to and from that one. Adding a format therefore doesn't depend on how many there are. Anthropic's was chosen because Ollama, OpenRouter and Anthropic all accept it, and because it has a place for reasoning, and for images and errors in tool results. OpenAI's Chat Completions has no standard way to carry those.

| App's format | Forwarded as it is to | Translated for |
|---|---|---|
| Anthropic | Anthropic, Ollama, OpenRouter | |
| OpenAI | Ollama, OpenRouter | |
| Gemini | Google | Ollama, OpenRouter |

Each format has two halves, built only when something needs them:

- **For apps:** translate their requests, and the replies back. Built for Gemini, in `internal/translate`.
- **For providers:** translate requests to a provider that accepts nothing else, and its replies back. None is built. Google would need one before Claude Code could use Gemini.

A translated request then goes through the same code as any other in Anthropic's format, so the same checks and limits apply. Earlier reasoning is left out of it, because only the model that wrote it can check its signature.

### Room for a classifier

Routing starts with fixed rules based on the app, request size, tools and Claude Code's labels. A classifier may later help with step 2, by judging whether a request is easy enough for a cheaper model. It could be a small local model, or a hosted one such as [Jev](https://typesafe.ai). Not built yet.

- **It only advises.** It returns a role and how confident it is. The filters in step 3 still apply, so it can't get around privacy, budgets or context size.
- **It is optional.** If it is off, slow, unsure or failing, the rules decide.
- **A hosted one is off by default**, because it sees part of each prompt. It is never used for local-only apps, and its cost counts towards the spending limits.
- **It decides once for each task**, not for each request. After a switch, the new model must read the whole conversation again, which can cost more than it saves.
- **It starts by watching.** Orca records what it would have picked, without acting on it. It is turned on only if those choices are good and would save money.

RouteLLM was considered too. Its last change was in August 2024, its recommended router needs OpenAI for embeddings, and it would add a Python service.

## Tools

| Kind | Who runs it | What Orca does |
|---|---|---|
| App tools (file edits, shell) | The app | Passes everything through, and routes only to models that support tools. Checks local models' calls against the tool's schema |
| Provider tools (Anthropic web search) | The provider | Sends the request to that provider. A local-only key gets a clear error |
| Device tools | The node | Later: one MCP endpoint combining tools from all nodes, enabled per tool and per app key |

## Rules that must hold

- Forward requests to Anthropic byte-for-byte, including unknown headers and fields. The only exceptions are `Accept-Encoding`, so that Orca can read token counts in the reply, and a `Referer` that has an Orca key in it. Pass `ping` events through.
- Never translate a request if the model accepts the app's format. Translation loses details.
- Refuse a request that can't be fully translated, instead of leaving out something that could change the answer. Only hints, such as a seed or safety settings, may be left out.
- Never make a translated reply look whole if it was cut off.
- Never edit earlier conversation history. Current Claude models can reject altered history.
- Mark reasoning blocks from local models, and remove them consistently before sending history to Claude.
- Give local tool calls Anthropic-compatible IDs, so a session can return to Claude.
- Check the runtime's real context size, and never route a prompt that would be cut off.
- Never send a local-only app's request to the cloud, even when every node is down. Refuse to send it to LM Studio too, which may run a model on another device without saying so.
- Refuse a model name Orca doesn't recognize. A mistyped local model must not send a private prompt to the cloud.
- Refuse requests when a check can't be completed, such as when the app key file is damaged. A lost setting must mean less access, not more.
- Never store or log text from prompts and replies.
- Never store or log credentials. Orca keeps only hashes of its own app keys.
- Never pass an Orca key to a provider, or one provider's credential to another.
- Use Orca's own provider keys only for apps that have an Orca key.
- Never start a paid request once it could pass a spending limit, including when many arrive at once. Set aside its highest possible cost first, and count that if the real cost stays unknown.
- Never pay with Orca's own keys without a limit, for a model whose price is unknown, or for a request option that could add to the cost.

## Build order

| Phase | Outcome |
|---|---|
| 0 | Risky assumptions tested with throwaway code, since removed |
| 1 | MVP on one device: both APIs, routing, wait prediction, queue, fallback, budgets, CLI |
| 2 | Multiple devices over gRPC |
| 3 | Warm handoffs (the local model reads the conversation in the background before taking over), more strategies and runtimes |
| 4 | Web UI, network discovery, installers, Ollama's own API |
| Later | Device tools over MCP, Tailscale access, OpenAI Responses API, [AI classifier](#room-for-a-classifier), job splitting |
