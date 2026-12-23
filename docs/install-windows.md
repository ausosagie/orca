# Installing Orca on Windows

This sets up Orca with a model that runs on your PC. It costs nothing and needs no accounts. Connecting Claude Code or paid models comes after that, and is optional.

> **Orca is new on Windows.** Its automatic tests run on Windows, but nobody has tried this guide on a real PC yet. Please [report](#if-something-goes-wrong) anything that doesn't work.

**Want an AI assistant to help?** Paste this into Claude Code, or a chat that can open web pages:

> Read https://raw.githubusercontent.com/ausosagie/orca/main/docs/install-with-ai.md and help me set up Orca on my Windows PC.

## Before you start

- **Windows 11, or Windows 10 version 22H2.**
- **Free disk space:** about 5 GB for the programs, plus the model.
- **About 15 minutes**, plus the time to download the model.

Choose a model by the memory of your graphics card. To find it, open Task Manager > Performance > GPU and look for **Dedicated GPU memory**.

| Graphics memory | Model | Download |
|---|---|---|
| 24 GB or more | `gemma4:26b-a4b-it-qat` | 16 GB |
| 8 to 23 GB | `gemma4:e4b-it-qat` | 6 GB |
| Less, or no graphics card | `gemma4:e2b-it-qat` | 4 GB |

These are estimates. Without a suitable graphics card, Ollama uses the processor, which is much slower.

## 1. Install Go and Ollama

Download and open both installers: [Go](https://go.dev/dl/) (the `.msi` file) and [Ollama](https://ollama.com/download).

Then open a **new** PowerShell window (Start > type `PowerShell`) and check both:

```powershell
go version
ollama --version
```

Use PowerShell for the whole guide, not Command Prompt. You don't need to run it as administrator.

## 2. Download a model

Use the name from the table:

```powershell
ollama pull gemma4:e4b-it-qat
```

## 3. Install Orca

```powershell
go install github.com/ausosagie/orca/cmd/orca@main
orca status
```

The second command should say that Orca isn't running yet. If Windows can't find `orca`, use `& "$HOME\go\bin\orca.exe"` in its place.

## 4. Choose the model in Orca's settings

Change the model name if you chose another one. This creates the settings file, and changes nothing if there already is one:

```powershell
$settings = "$env:LOCALAPPDATA\orca\orca.yaml"
if (Test-Path $settings) { "You already have $settings" } else {
  New-Item -ItemType Directory -Force "$env:LOCALAPPDATA\orca" | Out-Null
  'models:', '  - {name: "gemma4:e4b-it-qat", provider: ollama, tier: low}', 'batch_thinking: false' | Set-Content -Encoding ascii $settings
}
```

Keep this folder where it is. Windows makes it private to your account, which a folder such as `C:\orca` isn't.

To change the settings later, run `notepad "$env:LOCALAPPDATA\orca\orca.yaml"`.

## 5. Start and test it

```powershell
orca serve
```

Leave that window open, because Orca runs only while it is. In a second PowerShell window:

```powershell
$body = '{"model": "orca/batch", "messages": [{"role": "user", "content": "Say hello in French."}]}'
$reply = Invoke-RestMethod http://127.0.0.1:4141/v1/chat/completions -Method Post -ContentType application/json -Body $body
$reply.choices[0].message.content
orca status
```

The first reply can take a minute while the model loads. `orca status` should then count one request answered on this device. **That's a working setup.**

`orca/batch` always uses a model on this device. With only a `low` model, requests for plain `orca` are refused, because they need the tier `medium`. See [Letting Orca choose](apps.md#letting-orca-choose) to add more models.

To stop Orca, press Ctrl+C in its window.

## 6. Connect Claude Code (optional)

This sends Claude Code through Orca with the account it already uses, so `orca status` can show its requests. It is for Claude Code installed on Windows itself, not inside WSL.

1. Create a key for Claude Code, and save it in your user folder:

   ```powershell
   $keyFile = "$HOME\.orca-claude-code-key"
   if (cat $keyFile -ErrorAction Ignore) { "You already have $keyFile" } else {
     @(orca keys create claude-code) -match '^Key for' -replace '^Key for .*: ' | Set-Content -Encoding ascii $keyFile
   }
   ```

   From now on, every app needs a key, including the test in step 5.

2. If Claude Code signs in with a Claude account, not an API key, add this line to `orca.yaml`:

   ```yaml
   forward_claude_login: true
   ```

3. Stop Orca with Ctrl+C and start it again. Then start Claude Code in another window:

   ```powershell
   $env:ANTHROPIC_BASE_URL = "http://127.0.0.1:4141"
   $env:ANTHROPIC_CUSTOM_HEADERS = "X-Orca-Key: $(Get-Content $HOME\.orca-claude-code-key)"
   $env:CLAUDE_CODE_GATEWAY_HINT_HEADERS = "1"
   claude
   ```

These settings last until you close that window. In a new one, plain `claude` connects directly, even when Orca is off.

[Connecting apps](apps.md) covers the VS Code extension, OpenClaw, Antigravity, OpenRouter, paid models and spending limits, with commands for PowerShell.

## If something goes wrong

| What you see | What to do |
|---|---|
| `orca`, `go` or `ollama` `is not recognized` | Open a new PowerShell window. If that doesn't help, see step 3 for `orca`, or install the others again |
| Windows blocks `orca.exe` | Orca isn't signed, so Smart App Control, antivirus software or a company's rules may block it. Don't turn protection off for Orca. Report it instead |
| An error about a port or "socket address" when Orca starts | Orca is probably already running in another window. If it isn't, add `port: 4142` to `orca.yaml`, and use that port in your apps |
| `local model unavailable` | Open Ollama from the Start menu |
| `model ... not found` | Run `ollama list`, and copy the exact name into `orca.yaml` |
| `missing or unknown Orca key` | Every app needs a key once you have created one. In the step 5 test, add `-Headers @{"X-Orca-Key" = (Get-Content $HOME\.orca-claude-code-key)}` to the second line |
| `prompt is too long` | With less than 24 GB of graphics memory, Ollama gives models a short context. Increase the context length in Ollama's settings, which uses more memory, or send shorter prompts |
| Replies are very slow | Run `ollama ps` while the model is loaded. If it doesn't say `100% GPU`, choose a smaller model |

Changes to `orca.yaml` apply after a restart.

**To report a problem,** [open an issue](https://github.com/ausosagie/orca/issues) with your Windows version, graphics card and its memory, the model, what you did, and the error. Orca's log has no prompts or keys in it, but it does have the names of your apps and models. Never include a key.

## Update or remove

To update, stop Orca first, because Windows can't replace a program while it runs. Then run the `go install` command from step 3 again and start Orca.

To remove Orca, stop it and undo any app settings that point to it. Then delete `orca.exe` in `$HOME\go\bin`, the folder `$env:LOCALAPPDATA\orca` and any key files that you made. `ollama rm <model>` deletes a model.
