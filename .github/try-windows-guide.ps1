# Runs commands from the guides as they are written there, in the PowerShell that
# comes with Windows. There is no Ollama, so it checks only that a request gets as
# far as looking for the local model. The apps aren't installed either, so it checks
# only the keys and settings that they would get.
if (-not $env:GITHUB_ACTIONS) { throw 'This changes real settings and keys, so it runs only on GitHub' }
$ErrorActionPreference = 'Stop'

function Get-Block($file, $containing, $language = 'powershell') {
  $text = (Get-Content -Raw $file) -replace "`r", ''
  $found = @([regex]::Matches($text, "(?ms)^ *``````$language\n(.*?)^ *``````") |
    ForEach-Object { $_.Groups[1].Value } | Where-Object { $_.Contains($containing) })
  if ($found.Count -ne 1) { throw "$file has $($found.Count) blocks with '$containing', want 1" }
  $found[0]
}
function Assert($ok, $message) { if (-not $ok) { throw $message } }

$guide = 'docs/install-windows.md'
$configFile = "$env:LOCALAPPDATA\orca\orca.yaml"
$savedKey = "$HOME\.orca-claude-code-key"

# Step 4, twice: the second time must change nothing.
Invoke-Expression (Get-Block $guide '$settings =')
Assert ((Get-Content $configFile)[1] -eq '  - {name: "gemma4:e4b-it-qat", provider: ollama, tier: low}') 'orca.yaml is wrong'
Add-Content $configFile 'forward_claude_login: true'
Invoke-Expression (Get-Block $guide '$settings =')
Assert ((Get-Content $configFile).Count -eq 4) 'the second run changed orca.yaml'

# Step 5
$orca = Start-Process orca serve -PassThru -RedirectStandardError orca.log
try {
  for ($i = 0; -not ((orca status) -match 'is running'); $i++) {
    Assert ($i -lt 20) "Orca did not start: $(Get-Content -Raw orca.log)"
    Start-Sleep -Milliseconds 500
  }
  Assert ((Get-Content -Raw orca.log).Contains('gemma4:e4b-it-qat')) 'Orca did not read orca.yaml'
  $message = ''
  try { Invoke-Expression (Get-Block $guide 'Invoke-RestMethod') } catch { $message = "$($_.ErrorDetails) $_" }
  Assert ($message.Contains('local model unavailable')) "the test request gave: $message"

  # Step 6, twice: the second time must keep the key.
  Invoke-Expression (Get-Block $guide 'orca keys create')
  $key = Get-Content $savedKey
  Assert ($key -match '^orca_\w+$') 'the key file is wrong' # never print the key
  Invoke-Expression (Get-Block $guide 'orca keys create')
  Assert ((Get-Content $savedKey) -eq $key) 'the second run changed the key'
  Invoke-Expression ((Get-Block $guide 'ANTHROPIC_CUSTOM_HEADERS') -replace '(?m)^\s*claude$', '')
  Assert ($env:ANTHROPIC_CUSTOM_HEADERS -eq "X-Orca-Key: $key") 'the header is wrong'

  # The key works, and is needed.
  $request = @{ Uri = 'http://127.0.0.1:4141/v1/chat/completions'; Method = 'Post'; Body = '{"model":"orca/batch"}' }
  try { Invoke-RestMethod @request } catch { $without = "$($_.ErrorDetails) $_" }
  try { Invoke-RestMethod @request -Headers @{"X-Orca-Key" = (Get-Content $HOME\.orca-claude-code-key)} } catch { $with = "$($_.ErrorDetails) $_" }
  Assert ($without.Contains('missing or unknown Orca key')) "without a key: $without"
  Assert ($with -and -not $with.Contains('missing or unknown Orca key')) "with a key: $with"
} finally {
  Stop-Process $orca
}

# The commands in Connecting apps, with stand-ins for the apps and for typing a key.
$apps = 'docs/apps.md'
function claude {}
function agy {}
function Read-Host { ConvertTo-SecureString 'sk-or-test' -AsPlainText -Force }

Invoke-Expression (Get-Block $apps '$app =')
$key = Get-Content "$HOME\.orca-antigravity-key"
Assert ($key -match '^orca_\w+$') 'the antigravity key file is wrong'
Invoke-Expression (Get-Block $apps '$app =')
Assert ((Get-Content "$HOME\.orca-antigravity-key") -eq $key) 'the second run changed the antigravity key'
Invoke-Expression ((Get-Block $apps '$app =') -replace '"antigravity"', '"private"' -replace 'create \$app', 'create -local_only $app')
Assert ("$(orca keys list)" -match 'private\s+local only') 'the local-only key may use cloud models'
# Orca refuses a name that is taken. That must not leave something like a key.
Remove-Item "$HOME\.orca-private-key"
Invoke-Expression ((Get-Block $apps '$app =') -replace '"antigravity"', '"private"')
Assert (-not (Get-Content "$HOME\.orca-private-key" -ErrorAction Ignore)) 'a failed command saved a key'
Invoke-Expression (Get-Block $apps 'GOOGLE_GEMINI_BASE_URL')
Assert ($env:GEMINI_API_KEY -eq $key) 'agy would get the wrong key'

$env:ANTHROPIC_CUSTOM_HEADERS = ''
Invoke-Expression (Get-Block $apps 'ANTHROPIC_CUSTOM_HEADERS')
Assert ($env:ANTHROPIC_CUSTOM_HEADERS -eq "X-Orca-Key: $(Get-Content $savedKey)") 'the header in Connecting apps is wrong'
Invoke-Expression (Get-Block $apps 'ANTHROPIC_AUTH_TOKEN')
Assert ($env:ANTHROPIC_AUTH_TOKEN -eq (Get-Content $savedKey)) 'Claude Code would get the wrong key'

Invoke-Expression (Get-Block $apps 'Read-Host')
function Read-Host { ConvertTo-SecureString 'another-key' -AsPlainText -Force }
Invoke-Expression (Get-Block $apps 'Read-Host') # must keep the first key
'google-test' | Set-Content "$HOME\.orca-gemini-key"
'sk-ant-test' | Set-Content "$HOME\.orca-anthropic-key"
Invoke-Expression ((Get-Block $apps '$env:OPENROUTER_API_KEY') -replace '(?m)^orca serve$', '')
Assert ($env:OPENROUTER_API_KEY -eq 'sk-or-test') 'the OpenRouter key is wrong'
Assert ($env:GEMINI_API_KEY -eq 'google-test') 'the Gemini key is wrong'
Assert ($env:ANTHROPIC_API_KEY -eq 'sk-ant-test') 'the Anthropic key is wrong'

# The file may not end with a new line, and what is in it must stay.
Invoke-Expression (Get-Block $apps '$lines =') # does nothing without OpenClaw
New-Item -ItemType Directory "$HOME\.openclaw" | Out-Null
[IO.File]::WriteAllText("$HOME\.openclaw\.env", 'OLD=1')
Invoke-Expression (Get-Block $apps '$lines =')
$saved = @(Get-Content "$HOME\.openclaw\.env" | Where-Object { $_ })
Assert ($saved.Count -eq 3 -and $saved[0] -eq 'OLD=1') 'the .env file has the wrong lines'
Assert ($saved[1] -match '^ORCA_KEY=orca_\w+$') 'ORCA_KEY is wrong'
Assert ($saved[2] -match '^ORCA_PRIVATE_KEY=orca_\w+$') 'ORCA_PRIVATE_KEY is wrong'
Assert ("$(orca keys list)" -match 'openclaw-private\s+local only') 'openclaw-private may use cloud models'

# OpenClaw must get the two empty options, which keep a private job private.
function openclaw { node -e 'console.log(process.argv.slice(1).join(String.fromCharCode(10)))' -- @args }
$got = @(Invoke-Expression (Get-Block $apps 'openclaw automations create' 'sh'))
Assert ($got -contains '--fallbacks=' -and $got -contains '--tools=') "OpenClaw would get: $got"
Assert ($got -contains '0 7 * * *') "OpenClaw would get: $got"

# The checks in the AI guide. Programs that aren't installed are normal.
$ErrorActionPreference = 'Continue'
Invoke-Expression (Get-Block 'docs/install-with-ai.md' 'Win32_OperatingSystem')
exit 0
