# Runs commands from the Windows guides as they are written there, in the
# PowerShell that comes with Windows. There is no Ollama, so it checks only that
# a request gets as far as looking for the local model.
$ErrorActionPreference = 'Stop'

function Get-Block($file, $containing) {
  $text = (Get-Content -Raw $file) -replace "`r", ''
  $found = @([regex]::Matches($text, '(?ms)^ *```powershell\n(.*?)^ *```') |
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
Assert ((Get-Content $configFile)[0] -eq 'batch_model: gemma4:e4b-it-qat') 'orca.yaml is wrong'
Add-Content $configFile 'forward_claude_login: true'
Invoke-Expression (Get-Block $guide '$settings =')
Assert ((Get-Content $configFile).Count -eq 3) 'the second run changed orca.yaml'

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

# The checks in the AI guide. Programs that aren't installed are normal.
$ErrorActionPreference = 'Continue'
Invoke-Expression (Get-Block 'docs/install-with-ai.md' 'Win32_OperatingSystem')
exit 0
