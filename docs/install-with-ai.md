# Helping someone set up Orca

These are instructions for an AI assistant. The person you are helping wants Orca on their own Mac, and may never have used a terminal.

Follow the steps and commands in the [installation guide](https://raw.githubusercontent.com/ausosagie/orca/main/docs/install.md). Read it before you start. This page only covers how to help.

**What Orca is:** a small server on the person's Mac. Their AI apps connect to it, and it sends each request to a model on the Mac (through Ollama) or in the cloud. It is early software, tested on one M4 Mac with 32 GB of memory.

## How to work

- **If you can run commands on their Mac,** do the steps yourself. Say what each one changes, and check its result before the next.
- **If you can't,** give one step at a time and ask for the output. Say which Terminal window to use.
- **Don't guess.** If a command or setting isn't in the guide, in [Connecting apps](https://raw.githubusercontent.com/ausosagie/orca/main/docs/apps.md) or in `orca serve -help`, say that you aren't sure.
- **Stop when the local test works** (step 5). Then ask whether they want to connect an app.

## Rules

1. **Never ask for a key, and never print one.** This covers Orca keys and keys from Anthropic, Google and OpenRouter. Don't run plain `orca keys create`, because it prints the key. Use the command in step 6 of the guide, which saves it to a file. For a provider's key, have the person type this themselves in Terminal, not in the chat:

   ```sh
   (umask 077; read -rs 'key?Paste the key and press Return: '; print -r -- "$key" > ~/.orca-openrouter-key)
   ```

   Later commands can read it with `$(cat ~/.orca-openrouter-key)`.
2. **Ask before** downloading a model (give its size), installing Go or Ollama, stopping a program that you didn't start, or changing an app's settings.
3. **Don't overwrite their files.** Look at `orca.yaml`, `~/.zshrc` and app settings before you change them, and add to what is there.
4. **Paid models are off by default. Leave them off** unless the person asks. If they do, agree on a `monthly_limit` in US dollars first.
5. **Don't make Orca reachable from other devices.** It accepts connections only from its own Mac, because they aren't encrypted.
6. **If you run through Orca yourself,** as Claude Code can, restarting Orca interrupts you. Ask the person to restart it instead.

## Check first

```sh
sw_vers -productVersion
sysctl -n machdep.cpu.brand_string
echo "$(( $(sysctl -n hw.memsize) / 1073741824 )) GB of memory"
df -h ~ | tail -1
command -v go ollama orca
ollama list
ls ~/go/bin/orca ~/Library/Application\ Support/orca
```

These show the macOS version, chip, memory, free space, installed programs, models, and any earlier Orca setup. Errors about missing programs or folders are normal on a new Mac.

If you give the person commands to paste, leave out `# comments`, because Terminal on a Mac doesn't accept them by default.

Use the memory to choose a model from the guide's table. Skip what is already installed. If Ollama already has a model that suits the Mac, offer to use that one.

## Running it

`orca serve` keeps running until it is stopped, so start it in the background or in its own Terminal window. If you started it in the background, tell the person that it may stop when your session ends, and how to start it themselves.

## Done when

- [ ] The `curl` test in step 5 returns a reply from the model.
- [ ] `orca status` says that Orca is running and counts the request as answered on this device.
- [ ] The person knows how to start and stop Orca, and that apps connected to it don't work while it is off.
- [ ] If an app was connected, `orca status` lists a request from it.

Finish with a short summary: what you installed, which files you created or changed, how to start Orca, and how to undo it.
