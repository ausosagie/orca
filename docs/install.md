# Installing Orca on a Mac

This sets up Orca with a model that runs on your Mac. It costs nothing and needs no accounts. Connecting Claude Code or paid models comes after that, and is optional.

On a PC, use the [Windows guide](install-windows.md).

**Want an AI assistant to help?** Paste this into Claude Code, or a chat that can open web pages:

> Read https://raw.githubusercontent.com/ausosagie/orca/main/docs/install-with-ai.md and help me set up Orca on my Mac.

## Before you start

- **A Mac with macOS 14 or later.** An M-series chip is best. On Intel Macs, Ollama uses only the processor, so models are slow. Orca has only been tested on one M4 Mac with 32 GB of memory.
- **Free disk space** for a model, about 5 to 15 GB.
- **About 15 minutes**, plus the time to download the model.

Choose a model by your Mac's memory (Apple menu > About This Mac):

| Memory | Model | Download | Tested with Orca |
|---|---|---|---|
| 32 GB or more | `gemma4:26b-a4b-it-qat` | 15 GB | Yes |
| 16 or 24 GB | `gemma4:e4b-it-qat` | 6 GB | Not yet |
| 8 GB | `gemma4:e2b-it-qat` | 4 GB | Not yet |

## 1. Install Go and Ollama

Download and open both installers: [Go](https://go.dev/dl/) and [Ollama](https://ollama.com/download). If you use Homebrew, `brew install go` works too.

Open the Ollama app once, then open a **new** Terminal window and check both:

```sh
go version
ollama --version
```

## 2. Download a model

Use the name from the table:

```sh
ollama pull gemma4:e4b-it-qat
```

## 3. Install Orca

```sh
go install github.com/ausosagie/orca/cmd/orca@main
~/go/bin/orca status
```

The second command should say that Orca isn't running yet. To type just `orca`, add Go's program folder to your path, then open a new Terminal window:

```sh
echo 'export PATH="$HOME/go/bin:$PATH"' >> ~/.zshrc
```

## 4. Choose the model in Orca's settings

This creates the settings file, and stops if there already is one:

```sh
mkdir -p ~/Library/Application\ Support/orca
(set -C; cat > ~/Library/Application\ Support/orca/orca.yaml <<'END'
models:
  - {name: "gemma4:e4b-it-qat", provider: ollama, tier: low}
batch_thinking: false
END
)
```

## 5. Start and test it

```sh
orca serve
```

Leave that window open, because Orca runs only while it is. In a second window:

```sh
curl http://127.0.0.1:4141/v1/chat/completions -d '{
  "model": "orca/batch",
  "messages": [{"role": "user", "content": "Say hello in French."}]
}'
orca status
```

The first reply can take a minute while the model loads. `orca status` should then count one request answered on this device. **That's a working setup.**

`orca/batch` always uses a model on this device. With only a `low` model, requests for plain `orca` are refused, because they need the tier `medium`. See [Letting Orca choose](apps.md#letting-orca-choose) to add more models.

## 6. Connect Claude Code (optional)

This sends Claude Code through Orca with the account it already uses, so `orca status` can show its requests.

1. Create a key for Claude Code, and save it in a file that only you can read:

   ```sh
   (umask 077; set -C; orca keys create claude-code | sed -n 's/^Key for .*: //p' > ~/.orca-claude-code-key)
   ```

   From now on, every app needs a key, including the `curl` test above.

2. If Claude Code signs in with a Claude account, not an API key, add this line to `orca.yaml`:

   ```yaml
   forward_claude_login: true
   ```

3. Stop Orca with Ctrl+C and start it again. Then start Claude Code in another window:

   ```sh
   ANTHROPIC_BASE_URL=http://127.0.0.1:4141 \
   ANTHROPIC_CUSTOM_HEADERS="X-Orca-Key: $(cat ~/.orca-claude-code-key)" \
   CLAUDE_CODE_GATEWAY_HINT_HEADERS=1 claude
   ```

These settings last only for that command. Plain `claude` still connects directly, even when Orca is off.

[Connecting apps](apps.md) covers the VS Code extension, OpenClaw, Antigravity, OpenRouter, paid models and spending limits.

## If something goes wrong

| What you see | What to do |
|---|---|
| `command not found: orca` | Use `~/go/bin/orca`, or see step 3 |
| `command not found: go` or `ollama` | Open a new Terminal window. If that doesn't help, install it again |
| `address already in use` | Orca is already running in another window. If it isn't, add `port: 4142` to `orca.yaml`, and use that port in your apps |
| `local model unavailable: Ollama doesn't answer` | Open the Ollama app |
| `model ... not found` in Orca's log | Run `ollama list`, and copy the exact name into `orca.yaml` |
| `missing or unknown Orca key` | Every app needs a key once you have created one. With `curl`, add `-H "X-Orca-Key: $(cat ~/.orca-claude-code-key)"` |
| `prompt is too long` | Ollama gives models a shorter context on Macs with less memory. Increase the context length in the Ollama app's settings, which uses more memory, or send shorter prompts |
| Replies are very slow | Close other large apps, or choose a smaller model |

Changes to `orca.yaml` apply after a restart.

**To report a problem,** [open an issue](https://github.com/ausosagie/orca/issues) with your Mac's chip and memory, the model, what you did, and the error. Orca's log has no prompts or keys in it, but it does have the names of your apps and models. Never include a key.

## Update or remove

To update, run the `go install` command from step 3 again and restart Orca.

To remove Orca, stop it and undo any app settings that point to it. Then delete `~/go/bin/orca`, the folder `~/Library/Application Support/orca` and any key files that you made. `ollama rm <model>` deletes a model.
