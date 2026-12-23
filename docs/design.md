# Orca design

Orca is a self-hosted server that makes many models, on your own devices and in the cloud, look like one. Apps connect as they would to Anthropic, OpenAI or Google and ask for `orca`. The user chooses which models are in the pool and what matters most, and Orca picks the model for each request.

**Status:** Phase 1 (one device). Measurements go in `findings.md`.

**Terms:** the *pool* is the list of models that Orca may choose from. A *tier* says how capable a model is: `low`, `medium`, `high` or `max`. An *app* is anything that sends requests.

## Goals

- Work with existing apps, without changes to them.
- Let apps ask for one model, `orca`, and only hint at how capable it must be.
- Save money by default, with other strategies available.
- Serve coding agents (Claude Code first), OpenClaw, and background batch jobs.
- Keep an app's requests on local devices when its key says so.
- Become easy enough for non-technical people to run.

**Not planned:** splitting one request across models, running an agent loop, or pooling strangers' devices. A device can read every prompt it runs and could falsify answers, so it must be trusted.

## What shaped the design

1. **Reading long prompts is the bottleneck.** On an M4 MacBook Air (32GB), llama3.1 8B took 10 s to read 2K tokens, 48 s for 8K and 120 s for 16K. Coding sessions often pass 40K. Routing therefore uses predicted wait, not just "local is free".
2. **Claude Code already signals its phase.** Its `opusplan` setting requests Opus in plan mode and Sonnet when executing. Optional gateway hint headers label each request's type. Choosing a tier therefore needs no AI classifier.
3. **LLM APIs are stateless.** Apps resend the whole conversation each time, so Orca can change models between requests. The new model must then read everything again, so switches should be rare.

## Architecture

```
Apps                       Orca                                      Models
Claude Code ──/v1/messages──────────┐
Scripts ──/v1/chat/completions──────┼─> need → filter → rank → send ──┬─> Ollama or LM Studio
Antigravity CLI ──/v1beta/models──┘       │                           └─> Google / OpenRouter
                                      usage, spending, choices
```

Requests for Claude with the app's own credential skip all of this and go to Anthropic.

- **One Go program:** `orca serve`, on 127.0.0.1 only.
- **API formats:** a request is forwarded as it is if the model accepts the app's format. Otherwise Orca translates it, as described [below](#translating-between-api-formats).
- **Storage:** `orca.yaml` for settings, `keys.json` for app keys (hashes only), `spending.json` for what each app spent in a month, and `usage/` for one line about each request and one about each choice, in files for each month.

## How Orca picks a model

```yaml
strategy: economy            # default for all apps
models:                      # the pool
  - {name: "gemma4:26b-a4b-it-qat", provider: ollama, tier: low}
  - {name: deepseek/deepseek-v4.1-flash-1214, provider: openrouter, tier: medium}
  - {name: gemini-4-hydrogen, provider: gemini, tier: high}
apps:                        # optional, by the name of the app's key
  openclaw: {tier: medium, strategy: economy}
```

The providers are `ollama` and `lmstudio` for local models, and `openrouter` and `gemini` for cloud models. Ollama and LM Studio can't be used together yet.

The user gives every model its tier. Orca doesn't guess, because a wrong guess would quietly give weak answers.

### What a model name means

A name is a hint about what the app needs, not an order for one model.

| App asks for | Orca reads it as |
|---|---|
| `orca`, or `orca/auto` | The app's own tier, or medium |
| `orca/low`, `orca/medium`, `orca/high`, `orca/max` | At least that tier |
| `orca/batch` | Low, always with a local model, however long it takes |
| `orca` or `orca/auto`, while the Antigravity CLI is planning | At least high |
| A Claude model, without a credential for Anthropic | Haiku is low, Sonnet medium, Opus high and Fable max |
| A cloud model in the pool | At least that model's tier |
| A local model in the pool | At least that model's tier, with a local model |
| A Claude model, with the app's own credential, such as a sign-in | That model. The request is passed through untouched |
| Anything else | Nothing. The request is refused |

- **A tier is a minimum.** If no model meets it, Orca refuses the request with a clear error. It never uses a weaker one instead.
- **A hint can't widen access.** It never gets around a local-only key, a spending limit or the pool.
- **LM Studio may run a model on a device linked to this one**, and Orca can't tell. So its models count as local for price and speed, but local-only apps can't use them.
- **Orca's own Anthropic key is an exception for now.** Claude can't be in the pool yet, so if Orca has a key for Anthropic, that key still pays for the Claude model that an app names in Anthropic's format.

### The choice

1. **Filter.** Leave out models that break a rule: below the tier, in the cloud when the request must stay here, no provider key or spending limit, an API format that can't be used, or a prompt that is too long.
2. **Rank** the rest by strategy:
   - `economy`: the cheapest that can start within `max_wait`. Local models cost nothing. Slower ones come last.
   - `local`: any local model that the prompt fits, even a slow one, then the cloud by price.
   - `quality`: the highest tier, then as in `economy`.

   If two models are equal, a local one comes first, then the one that is listed first.
3. **Stay put.** A conversation keeps its model for each tier, so planning and working can use different ones. Another model would have to read everything again. After a failure it moves to the model that replied, unless that one is too slow. Claude Code sends the IDs of its session and agent, and other conversations are recognized by how they begin. A choice made before a price or speed is known isn't kept, if knowing it could change the choice.
4. **Try in order** until a model replies. Only models that passed the filter are tried, so a fallback never goes below the tier. This stops once the app has received anything.
5. **Refuse** if none is left. The app gets the reason without the names of models, and `orca explain` has the details.

**Predicted wait** = model load + prompt tokens ÷ reading speed. Orca measures the speed once it could change a choice, and a local model that is busy counts as too slow. Speeds of cloud models aren't known, so a `fast` strategy has to wait.

**Prices** only rank models here. Before paying, Orca checks the price again and sets the highest possible cost aside.

### Planning

- **The Antigravity CLI** puts `/plan` before the user's message in plan mode, so Orca needs no memory of the phase. All requests that belong to one message go the same way, and a comment on a plan goes the same way as the plan. Approving a plan starts a new message, so the tier changes there. Agents that a script in `agy` starts can't ask for a plan: a model may have written their prompts, and a high tier can cost money.
- **Claude Code** names one model for planning and another for working, with its `opusplan` setting. Those names are hints like any others.

### Translating between API formats

Orca has one internal format, Anthropic's Messages, and translates every other format only to and from that one. Adding a format therefore doesn't depend on how many there are. Anthropic's was chosen because Ollama, OpenRouter and Anthropic all accept it, and because it has a place for reasoning, and for images and errors in tool results. OpenAI's Chat Completions has no standard way to carry those.

| App's format | Forwarded as it is to | Translated for |
|---|---|---|
| Anthropic | Anthropic, Ollama, LM Studio, OpenRouter | |
| OpenAI | Ollama, LM Studio, OpenRouter | |
| Gemini | Google | Ollama, LM Studio, OpenRouter |

Google's own API therefore only takes part in the choice for apps that use Gemini's format. Other apps can use a Gemini model through OpenRouter.

Each format has two halves, built only when something needs them:

- **For apps:** translate their requests, and the replies back. Built for Gemini, in `internal/translate`.
- **For providers:** translate requests to a provider that accepts nothing else, and its replies back. None is built. Google would need one before Claude Code could use Gemini.

A translated request then goes through the same code as any other in Anthropic's format, so the same checks and limits apply. Earlier reasoning is left out of it, because only the model that wrote it can check its signature.

### Room for a classifier

The tier comes from fixed rules: the name that the app asks for, its settings, and whether it is planning. A classifier may later help with that, by judging whether a request is easy enough for a cheaper model. It could be a small local model, or a hosted one such as [Jev](https://typesafe.ai). Not built yet.

- **It only advises.** It returns a tier and how confident it is. The filter still applies, so it can't get around privacy, budgets or context size.
- **It is optional.** If it is off, slow, unsure or failing, the rules decide.
- **A hosted one is off by default**, because it sees part of each prompt. It is never used for local-only apps, and its cost counts towards the spending limits.
- **It decides once for each task**, not for each request. After a switch, the new model must read the whole conversation again, which can cost more than it saves.
- **It starts by watching.** Orca records what it would have picked, without acting on it. It is turned on only if those choices are good and would save money.

RouteLLM was considered too. Its last change was in August 2024, its recommended router needs OpenAI for embeddings, and it would add a Python service.

## Several devices

The direction for later. Nothing of this is built, and it gets its own plan.

Each computer runs the same Orca. Apps talk to the Orca on their own device, which picks a model and sends the request straight to the device that has it.

- **Another Orca is one more provider in `models`**, with an address and an Orca key. This needs no new dependency.
- **Each Orca reports its models'** tier, context size, speed and load. The device that runs the model makes the final check that the prompt fits.
- **One device that is always on can offer the cloud models**, so that keys and spending stay in one place. Phones use it as their way in.
- **`local_only` keeps meaning *this device***, unless the user widens it to their own devices.
- **A request from another Orca is never passed on to a third.**
- **How the devices connect is still open.** Tailscale Serve is the first candidate, because Orca could keep listening only on 127.0.0.1.

These choices leave room for sharing with other people later:

- Every caller, app or Orca, has its own key, and permissions belong to the key.
- Devices tell each other only about models, never about apps, requests or other devices.
- No device needs to see all requests.
- Every provider takes part in the choice in the same way, so a new kind doesn't change how Orca picks.

## Tools

| Kind | Who runs it | What Orca does |
|---|---|---|
| App tools (file edits, shell) | The app | Passes everything through, and routes only to models that support tools. Checks local models' calls against the tool's schema |
| Provider tools (Anthropic web search) | The provider | Sends the request to that provider. A local-only key gets a clear error |
| Device tools | The device | Later: one MCP endpoint combining tools from all devices, enabled per tool and per app key |

## Rules that must hold

- Forward requests to Anthropic byte-for-byte, including unknown headers and fields. The only exceptions are `Accept-Encoding`, so that Orca can read token counts in the reply, and a `Referer` that has an Orca key in it. Pass `ping` events through.
- Never translate a request if the model accepts the app's format. Translation loses details.
- Refuse a request that can't be fully translated, instead of leaving out something that could change the answer. Only hints, such as a seed or safety settings, may be left out.
- Never make a translated reply look whole if it was cut off.
- Never edit earlier conversation history. Current Claude models can reject altered history.
- Mark reasoning blocks from local models, and remove them consistently before sending history to Claude.
- Give local tool calls Anthropic-compatible IDs, so a session can return to Claude.
- Check the runtime's real context size, and never route a prompt that would be cut off.
- Never send a local-only app's request to the cloud, whatever model it asks for, and even when every local model is down. Refuse to send it to LM Studio too, which may run a model on another device without saying so.
- Never answer with a model below the tier that the request needs. Refuse it instead, also after a failure. Only Claude Code's small side requests can go to a weaker model, if the user sets `fast_model`.
- Never use a model that isn't in the pool, except when an app pays for Claude itself, or names a Claude model that Orca's own Anthropic key pays for.
- Refuse a model name Orca doesn't recognize. A mistyped local model must not send a private prompt to the cloud.
- Refuse requests when a check can't be completed, such as when the app key file is damaged. A lost setting must mean less access, not more.
- Never store or log text from prompts and replies. That includes errors from Go that quote a broken reply, because a server may repeat the prompt in it. Errors that Ollama, LM Studio or OpenRouter report to Orca's own questions, such as which models are loaded, do go to the log, but not to apps.
- Never store or log credentials. Orca keeps only hashes of its own app keys.
- Never pass an Orca key to a provider, or one provider's credential to another.
- Use Orca's own provider keys only for apps that have an Orca key.
- Never start a paid request once it could pass a spending limit, including when many arrive at once. Set aside its highest possible cost first, and count that if the real cost stays unknown.
- Never pay with Orca's own keys without a limit, for a model whose price is unknown, or for a request option that could add to the cost.

## Build order

| Phase | Outcome |
|---|---|
| 0 | Risky assumptions tested with throwaway code, since removed |
| 1 | One device: three API formats, keys, spending limits, and a pool with tiers and strategies |
| 2 | Claude Code through the pool, with Claude as one of its models |
| 3 | [Several devices](#several-devices) |
| 4 | Web UI, installers, and access for people who don't use a terminal |
| Later | Warm handoffs (a local model reads the conversation in the background before taking over), a queue for local requests, device tools over MCP, OpenAI Responses API, [AI classifier](#room-for-a-classifier) |
