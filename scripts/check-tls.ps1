# Read-only diagnostic. Run on the affected Windows client, then on a control.
[CmdletBinding()]
param(
    [Parameter(Mandatory)][ValidatePattern('^[a-zA-Z0-9.-]+$')][string]$Domain,
    [ipaddress]$Address,
    [ipaddress]$Source,
    [ValidateRange(1,10)][int]$Samples=3
)
$ErrorActionPreference='Stop'
if (-not $Address) {
    $Address = [Net.Dns]::GetHostAddresses($Domain) |
        Where-Object AddressFamily -eq InterNetwork | Select-Object -First 1
}
if (!$Address -or $Address.AddressFamily -ne 'InterNetwork' -or ($Source -and $Source.AddressFamily -ne 'InterNetwork')) {
    throw 'Укажите адрес IPv4.'
}
if ($Domain.StartsWith('-') -or [uri]::CheckHostName($Domain) -ne 'Dns') { throw 'Проверьте имя сайта.' }
$bindArgs=@()
if ($Source) { $bindArgs=@('--interface',$Source.IPAddressToString) }
$ts='неизвестно'
try {
    $ts=(Get-NetTCPSetting -SettingName Internet -ErrorAction Stop).Timestamps
} catch { Write-Verbose 'Не удалось прочитать профиль Internet.' }
$fmt='%{local_ip}|%{remote_ip}|%{http_code}|%{time_connect}|%{time_appconnect}|%{time_starttransfer}|%{time_total}'
foreach ($version in 'default','1.2') {
    for ($i=1; $i -le $Samples; $i++) {
        $raw = & curl.exe -q -4 @bindArgs --noproxy '*' --resolve "$($Domain):443:$Address" --tls-max $version --silent --max-time 8 -o NUL -w $fmt "https://$Domain/"
        $exitCode=$LASTEXITCODE
        if (!$raw) {throw 'curl не выдал измерений.'}
        $localIP,$remoteIP,$code,$tcp,$tls,$first,$total=$raw -split '\|'
        $stage = if ($exitCode -eq 0) {'HTTP'} elseif ($exitCode -ne 28) {"curl $exitCode"}
            elseif ([double]$tcp -eq 0) {'таймаут TCP'}
            elseif ([double]$tls -eq 0) {'таймаут TLS'}
            elseif ([double]$first -eq 0) {'таймаут до ответа HTTP'}
            else {'таймаут загрузки'}
        [pscustomobject]@{
            Hostname=$Domain; Local=$localIP; Remote=$remoteIP; ProfileTimestamps=$ts
            TLSMax=$version; Attempt=$i; Stage=$stage; Code=$code
            TCPSeconds=$tcp; TLSSeconds=$tls; FirstSeconds=$first; TotalSeconds=$total
        }
    }
}
