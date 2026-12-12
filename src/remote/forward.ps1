$ErrorActionPreference = 'Stop'
$target = [Net.IPAddress]::Parse('WSL_ADDRESS')
$name = "Commander-$([guid]::NewGuid().ToString('N'))"
$ready = [Threading.EventWaitHandle]::new($false, 'ManualReset', $name)

function Connect-Commander {
    $tcp = [Net.Sockets.TcpClient]::new()
    try {
        $tcp.NoDelay = $true
        if (!$tcp.ConnectAsync($target, 8443).Wait(3000)) { throw 'WSL unreachable' }
        return $tcp
    } catch {
        $tcp.Dispose()
        throw
    }
}

# Check the reserved WSL socket before asking for any Windows permission.
[Console]::WriteLine('probe')
try {
    $probe = Connect-Commander
    $probe.ReceiveTimeout = 4000
    $reader = [IO.BinaryReader]::new($probe.GetStream())
    $expected = 'WSL_PROOF'
    if ([Text.Encoding]::ASCII.GetString($reader.ReadBytes($expected.Length)) -cne $expected) { throw 'wrong endpoint' }
} catch {
    [Console]::WriteLine('unreachable')
    exit 1
} finally {
    if ($probe) { $probe.Dispose() }
}

$lan = @(Get-NetIPConfiguration | Where-Object {
    $_.IPv4DefaultGateway -and $_.NetAdapter.Status -eq 'Up' -and $_.NetProfile.NetworkCategory -eq 'Private'
} | ForEach-Object { $_.IPv4Address.IPAddress })
if ($lan.Count -ne 1) { [Console]::WriteLine('network'); exit 1 }
$ip = [Net.IPAddress]::Parse($lan[0])
if (Get-NetTCPConnection -LocalPort 443 -State Listen -ErrorAction SilentlyContinue) {
    [Console]::WriteLine('occupied')
    exit 1
}

# Elevate only the scoped firewall change. The listener and TLS stay unprivileged.
$admin = {
    param([int]$owner, [string]$name, [string]$ip)
    $ErrorActionPreference = 'Stop'
    $parent = Get-Process -Id $owner
    $signal = [Threading.EventWaitHandle]::OpenExisting($name)
    if ($parent.HasExited) { exit 1 }
    New-NetFirewallRule -Name $name -DisplayName 'Commander remote control' -Profile Private -Direction Inbound -Action Allow -Program "$PSHOME\powershell.exe" -Protocol TCP -LocalAddress $ip -LocalPort 443 | Out-Null
    try {
        Write-Host 'Commander remote control is active. Stop sharing in Commander to close this window.'
        $signal.Set() | Out-Null
        while ($signal.WaitOne(0) -and !$parent.WaitForExit(250)) {}
    } finally {
        Remove-NetFirewallRule -Name $name
    }
}
$command = "& { $admin } $PID '$name' '$ip'"
$encoded = [Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($command))
$child = Start-Process "$PSHOME\powershell.exe" -Verb RunAs -PassThru -ArgumentList "-NoProfile -NonInteractive -EncodedCommand $encoded"
while (!$ready.WaitOne(200)) { if ($child.HasExited) { exit 1 } }

# Forward opaque TLS bytes only while this process is connected to Commander.
$listener = [Net.Sockets.TcpListener]::new($ip, 443)
$pairs = [Collections.ArrayList]::new()
try {
    $listener.ExclusiveAddressUse = $true
    $listener.Start(64)
    $read = [Console]::OpenStandardInput().ReadAsync([byte[]]::new(1), 0, 1)
    [Console]::WriteLine('ready')
    $accept = $listener.AcceptTcpClientAsync()
    while (!$read.IsCompleted -and !$child.HasExited) {
        try {
            if ($accept.Wait(200)) { $client = $accept.Result } else { $client = $null }
        } catch {
            $client = $null
            $accept = $listener.AcceptTcpClientAsync()
        }
        if ($client) {
            $accept = $listener.AcceptTcpClientAsync()
            if ($pairs.Count -ge 64) {
                $client.Dispose()
            } else {
                $server = Connect-Commander
                try {
                    $client.NoDelay = $true
                    $a = $client.GetStream()
                    $b = $server.GetStream()
                    $pairs.Add(@{client=$client; server=$server; up=$a.CopyToAsync($b, 16384); down=$b.CopyToAsync($a, 16384)}) | Out-Null
                } catch {
                    $client.Dispose()
                    $server.Dispose()
                }
            }
        }
        for ($i = $pairs.Count - 1; $i -ge 0; $i--) {
            $pair = $pairs[$i]
            if ($pair.up.IsCompleted -or $pair.down.IsCompleted) {
                $pair.client.Dispose()
                $pair.server.Dispose()
                $pairs.RemoveAt($i)
            }
        }
    }
} finally {
    $listener.Stop()
    $ready.Reset() | Out-Null
    foreach ($pair in $pairs) { $pair.client.Dispose(); $pair.server.Dispose() }
    $child.WaitForExit()
}
exit $child.ExitCode
