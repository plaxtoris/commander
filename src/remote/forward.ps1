$ErrorActionPreference = 'Stop'
$target = 'WSL_ADDRESS'
$name = "Commander-$([guid]::NewGuid().ToString('N'))"
$ready = [Threading.EventWaitHandle]::new($false, 'ManualReset', $name)
$admin = {
    param([int]$owner, [string]$name, [string]$target)
    $ErrorActionPreference = 'Stop'
    $parent = Get-Process -Id $owner
    $signal = [Threading.EventWaitHandle]::OpenExisting($name)
    $netsh = "$env:SystemRoot\System32\netsh.exe"
    $lan = @(Get-NetIPConfiguration | Where-Object { $_.IPv4DefaultGateway -and $_.NetAdapter.Status -eq 'Up' -and $_.NetProfile.NetworkCategory -eq 'Private' } |
        ForEach-Object { $_.IPv4Address.IPAddress })
    if ($lan.Count -ne 1) { throw 'select one active network' }
    $ip = $lan[0]
    $rules = & $netsh interface portproxy show v4tov4
    if ($LASTEXITCODE -or ($rules -match '^\s*\S+\s+443\s+')) { throw 'port forwarding already configured' }
    if (Get-NetTCPConnection -LocalPort 443 -State Listen -ErrorAction SilentlyContinue) { throw 'port already in use' }
    if ($parent.HasExited) { exit 1 }
    & $netsh interface portproxy add v4tov4 listenaddress=$ip listenport=443 connectaddress=$target connectport=8443
    if ($LASTEXITCODE) { throw 'forwarding failed' }
    try {
        New-NetFirewallRule -Name $name -DisplayName 'Commander remote control' -Profile Private -Direction Inbound -Action Allow -Protocol TCP -LocalAddress $ip -LocalPort 443 | Out-Null
        Write-Host 'Commander remote control is active. Stop sharing in Commander to close this window.'
        $signal.Set() | Out-Null
        while ($signal.WaitOne(0) -and !$parent.WaitForExit(250)) {}
    } finally {
        $rules = & $netsh interface portproxy show v4tov4
        $own = '^\s*' + [regex]::Escape($ip) + '\s+443\s+' + [regex]::Escape($target) + '\s+8443\s*$'
        if ($rules -match $own) {
            & $netsh interface portproxy delete v4tov4 listenaddress=$ip listenport=443
        }
        $failed = $LASTEXITCODE
        Remove-NetFirewallRule -Name $name
        if ($failed) { throw 'check port forwarding' }
    }
}
$command = "& { $admin } $PID '$name' '$target'"
$encoded = [Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($command))
$child = Start-Process "$PSHOME\powershell.exe" -Verb RunAs -PassThru -ArgumentList "-NoProfile -NonInteractive -EncodedCommand $encoded"
while (!$ready.WaitOne(200)) { if ($child.HasExited) { exit 1 } }
[Console]::WriteLine('ready')
$inputStream = [Console]::OpenStandardInput()
$read = $inputStream.ReadAsync([byte[]]::new(1), 0, 1)
while (!$read.Wait(250)) { if ($child.HasExited) { exit 1 } }
$ready.Reset() | Out-Null
$child.WaitForExit()
exit $child.ExitCode
