# nearhost.ps1 is how the nearhost skill talks to Nearhost on Windows: the
# agent API on ~\.nearhost\<id>.sock, which Nearhost serves on the laptop it
# runs on, or on a Windows server Nearhost reaches, whose sshd forwards no
# socket, on the loopback port named in ~\.nearhost\<id>.addr. It is the twin
# of nearhost.sh, which serves Linux, macOS and the servers Nearhost
# reaches, and it needs only Windows PowerShell 5.1 or PowerShell 7, and
# curl.exe, which Windows ships.
#
#   nearhost.ps1 socket                                  find Nearhost
#   nearhost.ps1 use <socket>                            use that Nearhost for this session
#   nearhost.ps1 status [--all] [path]                   the project holding path
#   nearhost.ps1 propose [--web N] [--name X] [path]     ask to add the project
#   nearhost.ps1 wait <id>                               wait up to 50s for the answer
#   nearhost.ps1 doctor [path]                           check how the project is served
#   nearhost.ps1 reload [path]                           make Nearhost re-read .nearhostrc
#   nearhost.ps1 passthrough <port> [--label X] [--on H] open a server's port on the laptop
#   nearhost.ps1 passthrough-wait <id> [--on H]          wait up to 50s for the answer
#   nearhost.ps1 passthrough-close --session <id> | <id> [--on H]
#                                                        close a session's passthroughs, or one
#   nearhost.ps1 open <path> [--label X]                 open a document in the user's browser
#   nearhost.ps1 open-wait <id>                          wait up to 50s for the answer
#   nearhost.ps1 show <file>... [--title X] [--caption X]...
#                                                        show images, video and audio; each
#                                                        caption goes after its file
#   nearhost.ps1 show-wait <id>                          wait up to 50s for the answer
#   nearhost.ps1 notify <title> [--body X] [--link URL]  send the user a notification
#       [--priority low|normal|high] [--key K]
#
# It prints the API's JSON. Exit status: 0 done, 1 refused or failed,
# 2 no Nearhost reachable or no curl to reach it with, 3 Nearhost has no page or window to ask the user in, 4 Nearhost
# answers from several machines and no app is open on any, so the user chooses, 5 API mismatch or a call this Nearhost lacks, 6 declined
# by the user, or refused as the user declined one moments ago, 7 expired, 8 superseded: the change waited on no longer waits.
# passthrough-close always exits 0: it runs when a session ends.
#
# --on H runs the command on H, an SSH host this machine reaches, where the
# dev server runs: the script sends nearhost.sh, which sits beside it, to
# sh -s there with the system's ssh, and Nearhost lists the passthrough
# under that server. A Windows host, which has no sh, gets a copy of this
# script instead, run with --remote. When SSH cannot reach H, it exits 2.
#
# The file stays ASCII, as Windows PowerShell 5.1 reads a file without a byte
# order mark in the system's code page.

$Api = 1

# Windows PowerShell writes progress, as of loading a module, to stderr as
# CLIXML when its output is not a console, as when --on runs it over SSH.
# The script shows none.
$ProgressPreference = 'SilentlyContinue'

# Windows PowerShell 5.1 runs only on Windows and has no $IsWindows. Under
# PowerShell 7 on macOS or Linux, as in the tests, the script calls curl and
# reads $HOME.
$OnWindows = ($PSVersionTable.PSVersion.Major -le 5) -or $IsWindows
if ($OnWindows) {
	$UserHome = $env:USERPROFILE
	$CurlName = 'curl.exe'
} else {
	$UserHome = $env:HOME
	$CurlName = 'curl'
}
$NearhostDir = Join-Path $UserHome '.nearhost'

# Nearhost speaks UTF-8, both in what curl prints and in what it reads,
# with no byte order mark. Windows PowerShell 5.1 writes a native command's
# stdin in the console's input encoding, which under code page 65001 starts
# with a byte order mark that no JSON parser takes, so that is set too.
$Utf8 = New-Object System.Text.UTF8Encoding $false
try {
	[Console]::OutputEncoding = $Utf8
	[Console]::InputEncoding = $Utf8
} catch {
	# Without a console the encodings stay as they are.
	$null = $_
}
$OutputEncoding = $Utf8

$script:Document = ''
# ShowPaths is set by show: the absolute paths of its files.
$script:ShowPaths = @()
$script:Soft = $false
$script:Sock = ''
$script:Hello = ''
$script:Status = ''
$script:Body = ''
$script:Requester = 'agent'
$script:Session = ''
# Target is the project directory a command is about, for the advice when
# no Nearhost answers.
$script:Target = ''
# Follow is set for a follow-up by id, which looks for the id on each
# Nearhost that answers, in Order, the pick order.
$script:Follow = $false
$script:Order = @()
# Remote is set for a run by --on from another machine, which sends the
# requester and the session as RemoteRequester and RemoteSession.
$script:Remote = $false
$script:RemoteRequester = ''
$script:RemoteSession = ''
# CurlRc is curl's exit status when Invoke-Api finds nothing answering: 28
# is a timeout, which a socket that is there but slow gives.
$script:CurlRc = 0

# ShScript is nearhost.sh, which --on runs on the host.
$script:ShScript = Join-Path $PSScriptRoot 'nearhost.sh'

$found = Get-Command $CurlName -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
$script:Curl = if ($found) { $found.Path } else { '' }

# Write-Out and Write-Err print a line ending in a bare newline, as sh does.
function Write-Out([string]$Text) {
	[Console]::Out.Write($Text + "`n")
}

function Write-Err([string]$Text) {
	[Console]::Error.Write($Text + "`n")
}

# Complete-Script exits with Code. Run by --on, it prints nearhost-exit:<Code>
# as the last line first: a Windows host's sshd gives the caller the
# command's status only as 0 or 1.
function Complete-Script([int]$Code) {
	if ($script:Remote) {
		Write-Out "nearhost-exit:$Code"
	}
	exit $Code
}

# Write-NothingShown ends what the script says with the paths of the files
# show was given, for the agent to give the user.
function Write-NothingShown {
	Write-Err 'Nothing was shown. Tell the user the files are at:'
	Write-Err ($script:ShowPaths -join "`n")
}

# Exit-Script prints Message and exits with Code: die in nearhost.sh.
function Exit-Script([int]$Code, [string]$Message) {
	Write-Err $Message
	# Document is set by open, which must leave the agent with the path to
	# give the user when Nearhost cannot show it.
	if ($script:Document) {
		if ($Code -eq 2 -and -not $Message.StartsWith('curl')) {
			Write-Err "Nearhost isn't running or connected, so nothing was opened. Tell the user the document is at $($script:Document)."
		} elseif ($Code -eq 3 -or $Code -eq 5) {
			Write-Err "Nothing was opened. Tell the user the document is at $($script:Document)."
		}
	}
	if ($script:ShowPaths.Count -gt 0 -and (2, 3, 5) -contains $Code) {
		Write-NothingShown
	}
	# Soft is set by passthrough-close, which always exits 0.
	if ($script:Soft) {
		Complete-Script 0
	}
	Complete-Script $Code
}

# ConvertFrom-Body reads Text as JSON, or gives $null when it is not.
function ConvertFrom-Body([string]$Text) {
	if (-not $Text) {
		return $null
	}
	try {
		return ConvertFrom-Json -InputObject $Text -ErrorAction Stop
	} catch {
		return $null
	}
}

# Get-Field prints the top-level field Name of the JSON Text, or '' when it
# has none.
function Get-Field([string]$Name, [string]$Text) {
	$o = ConvertFrom-Body $Text
	if ($null -eq $o) {
		return ''
	}
	$p = $o.PSObject.Properties[$Name]
	if ($null -eq $p -or $null -eq $p.Value) {
		return ''
	}
	return [string]$p.Value
}

# Get-Text is Get-Field for text to show the user on one line: line breaks
# and tabs become spaces, as text_field does in nearhost.sh.
function Get-Text([string]$Name, [string]$Text) {
	return (Get-Field $Name $Text) -replace "[`r`n`t\u2028\u2029]", ' '
}

# Invoke-Api asks Nearhost on Sock, waiting up to Limit seconds, with the
# curl Arguments, and Data on curl's stdin when given. It sets Status and
# Body, or gives $false when nothing answers on Sock. Data holds any token,
# which an argument would show to anyone who lists this machine's processes.
# Sock may be an address file, as on a Windows server, which names a port on
# 127.0.0.1: the calls go there in place of http://nearhost/, with the
# token header curl reads from the file beside it, and never through a
# proxy, which would be given the token.
function Invoke-Api([string]$Sock, [int]$Limit, [string[]]$Arguments, $Data = $null) {
	$script:CurlRc = 0
	if ($Sock.EndsWith('.addr')) {
		$addr = ''
		try {
			$addr = ([string](@(Get-Content -LiteralPath $Sock -TotalCount 1 -ErrorAction Stop)[0])).Trim()
		} catch {
			return $false
		}
		# Only a loopback port: the token goes nowhere else.
		if ($addr -notmatch '^127\.0\.0\.1:[0-9]+$') {
			return $false
		}
		$target = @('--noproxy', '*')
		$headers = $Sock.Substring(0, $Sock.Length - 5) + '.token'
		if (Test-Path -LiteralPath $headers -PathType Leaf) {
			$target += @('-H', "@$headers")
		}
		$Arguments = @($Arguments | ForEach-Object {
				if ($_.StartsWith('http://nearhost/')) { "http://$addr/" + $_.Substring(16) } else { $_ }
			})
	} else {
		$target = @('--unix-socket', $Sock)
	}
	$curlArgs = @('-s') + $target + @('--max-time', [string]$Limit, '-w', '\n%{http_code}') + $Arguments
	if ($null -ne $Data) {
		$out = $Data | & $script:Curl @curlArgs
	} else {
		$out = & $script:Curl @curlArgs
	}
	if ($LASTEXITCODE -ne 0) {
		$script:CurlRc = $LASTEXITCODE
		return $false
	}
	$lines = @($out)
	if ($lines.Count -eq 0) {
		return $false
	}
	$script:Status = [string]$lines[$lines.Count - 1]
	$script:Body = ''
	if ($lines.Count -gt 1) {
		$script:Body = ($lines[0..($lines.Count - 2)] -join "`n").TrimEnd("`n")
	}
	return $true
}

# Get-CoreEntry gives the files in ~\.nearhost a Nearhost may answer on, by
# name: sockets, and address files, as a Windows server has.
function Get-CoreEntry {
	return @(Get-ChildItem -LiteralPath $NearhostDir -Force -ErrorAction SilentlyContinue |
		Where-Object { -not $_.PSIsContainer -and ($_.Extension -eq '.sock' -or $_.Extension -eq '.addr') } | Sort-Object Name)
}

# Exit-NoNearhost says what to do when no Nearhost answers here. On a
# Windows server, reached over SSH or holding a Nearhost's address file, or
# a socket where Nearhost is not installed, it says what nearhost.sh says on
# a server: connect it on the laptop. Otherwise this is the laptop.
function Exit-NoNearhost {
	$files = @(Get-CoreEntry)
	$addrs = @($files | Where-Object { $_.Extension -eq '.addr' })
	$installed = $null -ne (Get-Command nearhost -CommandType Application -ErrorAction SilentlyContinue)
	if ($env:SSH_CONNECTION -or $addrs.Count -gt 0 -or (-not $installed -and $files.Count -gt 0)) {
		$name = ([System.Net.Dns]::GetHostName()).Split('.')[0]
		if (-not $name) {
			$name = '<server>'
		}
		$dir = $script:Target
		if (-not $dir) {
			$dir = (Get-Location).ProviderPath
		}
		$steps = "select $name and press c, or, while Nearhost has nothing to serve, press c on its first screen and choose $name."
		Exit-Script 2 "No Nearhost reaches this server. On your laptop, start nearhost there and connect this server: $steps If this server is not in Nearhost yet, run this on the laptop instead: nearhost add --server $name $dir"
	}
	if ($installed) {
		Exit-Script 2 'Nearhost is not running on this machine. Run: nearhost add <path>, then start nearhost to serve it.'
	}
	Exit-Script 2 'Nearhost is not installed on this machine. To serve projects here, install it: https://nearhost.dev/docs/'
}

# Test-Flag says whether the top-level field Name of the JSON Text is true.
# An older Nearhost without Name counts as false.
function Test-Flag([string]$Name, [string]$Text) {
	$o = ConvertFrom-Body $Text
	if ($null -eq $o) {
		return $false
	}
	$p = $o.PSObject.Properties[$Name]
	return $null -ne $p -and $p.Value -is [bool] -and $p.Value
}

# Select-Core chooses among Cores, the Nearhosts Find-Socket found, most
# likely first: the laptop's, forwarded over SSH, then by machine, and sets
# Order to them in that order. The one with an app open wins, or the first
# of several; with none open, it exits 4 with the choices, but for a
# follow-up by id (Follow set), which takes the first: Invoke-Follow then
# looks for the id on each. It sorts as nearhost.sh does, by ordinal.
function Select-Core($Cores) {
	# A List sorted with an explicit Comparison leaves no overload for
	# Windows PowerShell 5.1 and PowerShell 7 to resolve differently.
	$list = New-Object 'System.Collections.Generic.List[object]'
	foreach ($c in $Cores) {
		$kind = if ($c.Forwarded) { '0' } else { '1' }
		$list.Add([pscustomobject]@{ Key = "$kind`t$($c.Machine)`t$($c.Sock)"; Core = $c })
	}
	$list.Sort([System.Comparison[object]] { param($x, $y) [string]::CompareOrdinal($x.Key, $y.Key) })
	$sorted = @($list | ForEach-Object { $_.Core })
	$script:Order = $sorted
	$open = @($sorted | Where-Object { $_.Attached })
	if ($open.Count -eq 0 -and $script:Follow) {
		$script:Sock = $sorted[0].Sock
		$script:Hello = $sorted[0].Hello
		return
	}
	if ($open.Count -gt 0) {
		$choice = $open[0]
		$script:Sock = $choice.Sock
		$script:Hello = $choice.Hello
		# The socket ends the line, to tell it from another of the same name.
		if ($open.Count -eq 1) {
			[Console]::Error.Write("Using Nearhost on $($choice.Machine): its app is open. NEARHOST_SOCKET=$($choice.Sock)`n")
		} else {
			$apps = if ($open.Count -gt 2) { 'several' } else { 'both' }
			$laptop = if ($choice.Forwarded) { ', the laptop' } else { '' }
			[Console]::Error.Write("Using Nearhost on $($choice.Machine)${laptop}: apps are open on ${apps}. NEARHOST_SOCKET=$($choice.Sock)`n")
		}
		return
	}
	$either = if ($sorted.Count -gt 2) { 'any' } else { 'either' }
	if ($script:Remote) {
		# The agent cannot choose one here: NEARHOST_SOCKET and use stay on
		# its own machine. An app opened on one makes the choice.
		$text = "Nearhost answers on $(Get-ShortHostName) from $($sorted.Count) machines, and --on cannot choose between them: no app or interface is open on $either. Ask the user to open Nearhost's app or page on the one to use, then ask again.`n"
	} else {
		$text = "Nearhost answers here from $($sorted.Count) machines, and no app or interface is open on $either. Ask the user which to use:`n"
	}
	$i = 0
	foreach ($c in $sorted) {
		$i++
		if ($c.Forwarded) {
			$how = 'the laptop, over SSH'
		} elseif ($c.Networked) {
			$how = 'this machine, networked, for a paired device such as a tablet'
		} else {
			$how = 'this machine'
		}
		if ($script:Remote) {
			$text += "$i. $($c.Machine) (${how})`n"
		} else {
			$text += "$i. $($c.Machine) (${how}): NEARHOST_SOCKET=$($c.Sock)`n"
		}
	}
	[Console]::Error.Write($text)
	if ($script:Soft) {
		Complete-Script 0
	}
	Complete-Script 4
}

# Get-ChosenFile prints where use keeps the Nearhost chosen for the agent's
# session, or '' without a session. Run by --on, there is none here.
function Get-ChosenFile {
	if ($script:Remote) {
		return ''
	}
	$sid = [string]$env:CLAUDE_CODE_SESSION_ID
	if (-not (Test-PlainWord $sid)) {
		return ''
	}
	return Join-Path (Join-Path (Get-StateDirectory) 'chosen') $sid
}

# Use-Chosen sets Sock and Hello to the Nearhost chosen for this session
# while it answers, and gives $true. One that no longer does is forgotten,
# saying so; it gives $false then, as with none chosen.
function Use-Chosen {
	$cf = Get-ChosenFile
	if (-not $cf -or -not (Test-Path -LiteralPath $cf -PathType Leaf)) {
		return $false
	}
	$chosen = ''
	try {
		$chosen = [string](@(Get-Content -LiteralPath $cf -TotalCount 1 -ErrorAction Stop)[0])
	} catch {
		$null = $_
	}
	if ($chosen -and (Invoke-Api -Sock $chosen -Limit 2 -Arguments @('http://nearhost/v1')) -and $script:Status -eq '200') {
		$script:Sock = $chosen
		$script:Hello = $script:Body
		return $true
	}
	Remove-Item -LiteralPath $cf -Force -ErrorAction SilentlyContinue
	Write-Err "The Nearhost chosen for this session no longer answers on $chosen, so the script looks for Nearhost again."
	return $false
}

# Get-MachineName prints the machine a hello names, up to its first dot, or
# its laptop for an older Nearhost, or ?.
function Get-MachineName([string]$Text) {
	$machine = Get-Text machine $Text
	if (-not $machine) {
		$machine = Get-Text laptop $Text
	}
	$machine = $machine.Split('.')[0]
	if (-not $machine) {
		$machine = '?'
	}
	return $machine
}

# Find-Socket sets Sock and Hello, the answer to GET /v1, or exits. It takes
# NEARHOST_SOCKET, then the Nearhost chosen for this session with use, then
# the one Nearhost that answers in ~\.nearhost, or picks among several.
function Find-Socket {
	if (-not $script:Curl) {
		Exit-Script 2 'curl is needed to reach Nearhost and is not installed here. Install curl, then run this again.'
	}
	if ($env:NEARHOST_SOCKET) {
		if (-not (Invoke-Api -Sock $env:NEARHOST_SOCKET -Limit 2 -Arguments @('http://nearhost/v1')) -or $script:Status -ne '200') {
			Exit-Script 2 "Nothing answers on NEARHOST_SOCKET ($($env:NEARHOST_SOCKET)). Unset it to look in $NearhostDir."
		}
		$script:Sock = $env:NEARHOST_SOCKET
		$script:Hello = $script:Body
	} elseif (Use-Chosen) {
		# A follow-up by id may be for an id another Nearhost issued, as
		# before the choice: Invoke-Follow looks on the others when the
		# chosen one does not know it.
		if ($script:Follow) {
			$chosenSock = $script:Sock
			$chosenHello = $script:Hello
			$script:Order = @([pscustomobject]@{ Sock = $chosenSock; Hello = $chosenHello })
			$others = @(Get-CoreEntry | Where-Object { $_.FullName -ne $chosenSock })
			foreach ($o in $others) {
				if ((Invoke-Api -Sock $o.FullName -Limit 2 -Arguments @('http://nearhost/v1')) -and $script:Status -eq '200') {
					$script:Order += [pscustomobject]@{ Sock = $o.FullName; Hello = $script:Body }
				}
			}
			$script:Sock = $chosenSock
			$script:Hello = $chosenHello
		}
	} else {
		$count = 0
		# Cores holds each Nearhost that answers: the laptop's, forwarded over
		# SSH, or this machine's own, its machine, whether an app is open on
		# it and whether it is networked.
		$cores = @()
		$sockets = @(Get-CoreEntry)
		foreach ($s in $sockets) {
			# Sockets that do not answer are left by runs that have ended,
			# as are address files whose port nothing answers on.
			if (-not (Invoke-Api -Sock $s.FullName -Limit 2 -Arguments @('http://nearhost/v1'))) {
				continue
			}
			if ($script:Status -ne '200') {
				continue
			}
			$count++
			$cores += [pscustomobject]@{
				Sock      = $s.FullName
				Hello     = $script:Body
				Forwarded = (Get-Field origin $script:Body) -ne 'local'
				Machine   = Get-MachineName $script:Body
				Attached  = Test-Flag attached $script:Body
				Networked = Test-Flag networked $script:Body
			}
			$script:Sock = $s.FullName
			$script:Hello = $script:Body
		}
		if ($count -eq 0) {
			Exit-NoNearhost
		}
		if ($count -gt 1) {
			Select-Core $cores
		} else {
			$script:Order = $cores
		}
	}
	$speaks = Get-Field api $script:Hello
	if ($speaks -ne [string]$Api) {
		$laptop = Get-Field laptop $script:Hello
		$n = 0
		if ([int]::TryParse($speaks, [ref]$n) -and $n -gt $Api) {
			Exit-Script 5 "Nearhost on $laptop speaks API $speaks and this skill speaks ${Api}: update the nearhost plugin."
		}
		if (-not $speaks) {
			$speaks = '?'
		}
		Exit-Script 5 "Nearhost on $laptop speaks API $speaks and this skill speaks ${Api}: update Nearhost on $laptop."
	}
}

# Test-Several says whether this is a follow-up by id (Follow set) with more
# than one Nearhost answering, which Invoke-Follow looks for the id on in turn.
function Test-Several {
	return $script:Follow -and @($script:Order).Count -gt 1
}

# Invoke-Follow makes a call on an id, such as a wait, with Limit and
# Arguments: on the Nearhost Find-Socket took, then, while the answer is a
# 404, as from one that does not know the id, on each other that answered,
# in Order: follow_id in nearhost.sh. It leaves Sock and Hello on the one
# that knew it, or Status and Body as the first answered, and gives $false
# when the first does not answer.
function Invoke-Follow([int]$Limit, [string[]]$Arguments) {
	if (-not (Invoke-Api -Sock $script:Sock -Limit $Limit -Arguments $Arguments)) {
		return $false
	}
	if ($script:Status -ne '404') {
		return $true
	}
	$status = $script:Status
	$body = $script:Body
	foreach ($c in @($script:Order)) {
		if ($c.Sock -eq $script:Sock) {
			continue
		}
		if (-not (Invoke-Api -Sock $c.Sock -Limit $Limit -Arguments $Arguments)) {
			continue
		}
		if ($script:Status -ne '404') {
			$script:Sock = $c.Sock
			$script:Hello = $c.Hello
			return $true
		}
	}
	$script:Status = $status
	$script:Body = $body
	return $true
}

# Test-Capability says whether this Nearhost lists Name in its capabilities.
# An older Nearhost has no such list, which counts as lacking every one.
function Test-Capability([string]$Name) {
	$o = ConvertFrom-Body $script:Hello
	if ($null -eq $o -or $null -eq $o.PSObject.Properties['capabilities']) {
		return $false
	}
	return @($o.capabilities) -contains $Name
}

# Assert-Capability exits 5 unless this Nearhost has Name.
function Assert-Capability([string]$Name) {
	if (-not (Test-Capability $Name)) {
		Exit-Script 5 "Nearhost on $(Get-Field laptop $script:Hello) doesn't support $Name yet: update Nearhost there."
	}
}

# Format-Directory drops a trailing separator, but not from a root.
function Format-Directory([string]$Path) {
	if ($Path.Length -gt 1 -and $Path -ne [IO.Path]::GetPathRoot($Path)) {
		return $Path.TrimEnd([char[]]@('\', '/'))
	}
	return $Path
}

# Get-AbsoluteDirectory prints Path as an absolute directory, as the shell
# sees it: a symlink on the way stays.
function Get-AbsoluteDirectory([string]$Path) {
	$item = Get-Item -LiteralPath $Path -Force -ErrorAction SilentlyContinue
	if ($null -eq $item -or -not $item.PSIsContainer) {
		Exit-Script 1 "$Path is not a directory here."
	}
	return Format-Directory $item.FullName
}

# Expand-ShortName gives the long form of a Windows path written with 8.3
# short names, such as C:\Users\RUNNER~1, as Nearhost and Go see it.
function Expand-ShortName([string]$Path) {
	if (-not $OnWindows -or -not $Path.Contains('~')) {
		return $Path
	}
	try {
		if (-not ('Nearhost.LongPath' -as [type])) {
			Add-Type -Namespace Nearhost -Name LongPath -MemberDefinition '[DllImport("kernel32.dll", CharSet = CharSet.Unicode)] public static extern uint GetLongPathName(string shortPath, System.Text.StringBuilder longPath, uint size);'
		}
		$buf = New-Object System.Text.StringBuilder 32768
		$n = [Nearhost.LongPath]::GetLongPathName($Path, $buf, [uint32]$buf.Capacity)
		if ($n -gt 0 -and $n -lt $buf.Capacity) {
			return $buf.ToString()
		}
	} catch {
		$null = $_
	}
	return $Path
}

# Get-ResolvedDirectory prints the absolute directory Path with its symlinks
# and junctions resolved, as pwd -P does. The project may be in Nearhost's
# config either way.
function Get-ResolvedDirectory([string]$Path, [int]$Depth = 0) {
	$root = [IO.Path]::GetPathRoot($Path)
	$current = $root
	foreach ($part in ($Path.Substring($root.Length) -split '[\\/]')) {
		if ($part -eq '' -or $part -eq '.') {
			continue
		}
		$next = Join-Path $current $part
		$item = Get-Item -LiteralPath $next -Force -ErrorAction SilentlyContinue
		if ($null -ne $item -and $Depth -lt 40 -and ($item.LinkType -eq 'SymbolicLink' -or $item.LinkType -eq 'Junction')) {
			$target = [string](@($item.Target)[0])
			if ($target.StartsWith('\\?\')) {
				$target = $target.Substring(4)
			}
			if (-not [IO.Path]::IsPathRooted($target)) {
				$target = Join-Path $current $target
			}
			$next = Get-ResolvedDirectory ([IO.Path]::GetFullPath($target)) ($Depth + 1)
		}
		$current = $next
	}
	return Format-Directory (Expand-ShortName $current)
}

# ConvertTo-Query escapes Value for a URL's query.
function ConvertTo-Query([string]$Value) {
	return [Uri]::EscapeDataString($Value)
}

# ConvertTo-Body prints Fields as one line of JSON.
function ConvertTo-Body($Fields) {
	return ConvertTo-Json -InputObject $Fields -Compress -Depth 4
}

# Write-ApproveLink prints on stderr where the user can answer the request in
# Body, a 202, on Nearhost's page, when the API gave the link, with the
# network address alone on a networked core: approve_link in nearhost.sh.
# For a proposal to add a project, which the page cannot accept, Add gives
# the advice and the link to decline it.
function Write-ApproveLink([switch]$Add) {
	$url = Get-Text network_approve_url $script:Body
	if (-not $url) {
		$url = Get-Text approve_url $script:Body
	}
	if (-not $url) {
		return
	}
	$laptop = Get-Field laptop $script:Hello
	$advice = ''
	if ($Add) {
		$advice = Get-Text advice $script:Body
	}
	if ($advice) {
		Write-Err "$advice Or decline it at $url"
	} else {
		Write-Err "Answer in Nearhost on $laptop, or open $url"
	}
}

# Exit-Answer prints Body and exits for Status: 0 for success, otherwise with
# the API's error. It gives the link to answer a 202 first, as Write-ApproveLink
# does for Add.
function Exit-Answer([switch]$Add) {
	Write-Out $script:Body
	if ($script:Status -eq '202') {
		Write-ApproveLink -Add:$Add
	}
	if ($script:Status -match '^2\d\d\z') {
		Complete-Script 0
	}
	if ($script:Status -eq '409') {
		Complete-Script 3
	}
	Complete-Script 1
}

# Exit-HeldBack exits 6 when Nearhost refused the request because the user
# said No to one of its Kind from this machine moments ago, printing Body and
# saying when the agent may ask again: held_back in nearhost.sh. It never asks
# again by itself. Otherwise it returns.
function Exit-HeldBack([string]$Kind) {
	if ($script:Status -ne '429') {
		return
	}
	$m = [regex]::Match((Get-Text error $script:Body), '^refused; ask again in ([0-9]+) s\z')
	if (-not $m.Success) {
		return
	}
	$n = $m.Groups[1].Value
	Write-Out $script:Body
	# A No to a document holds back media too, and the other way round.
	# Nearhost doesn't say here which of them it was.
	if ($Kind -ne 'passthrough' -and (Test-Capability media)) {
		$Kind = 'document or media'
	}
	if ($script:Document) {
		Exit-SaidNo "The user said No to a $Kind from this machine in Nearhost, so nothing was opened." $n " Tell the user the document is at $($script:Document)."
	}
	Exit-SaidNo "The user said No to a $Kind from this machine in Nearhost." $n
}

# Exit-Held exits 6 for a request in Body that Nearhost ended without asking,
# as the user said No to another of its Kind from this machine, saying when
# the agent may ask again: held in nearhost.sh. It returns for any other.
# Nearhost's reason says what the No was to, as one to a document ends
# requests for media too, and the other way round.
function Exit-Held([string]$Kind) {
	if ((Get-Field held $script:Body) -ne 'True') {
		return
	}
	$reason = Get-Text reason $script:Body
	if ($reason.Contains('another document request')) {
		$Kind = 'document'
	} elseif ($reason.Contains('another media request')) {
		$Kind = 'request to show media'
	}
	Exit-SaidNo "The user said No to another $Kind from this machine in Nearhost, so this one was not asked." (Get-Field retry_after $script:Body)
}

# Exit-SaidNo exits 6 saying What, that the agent must not ask again by
# itself, and when it may if the user asks, which is after N seconds, then
# After: said_no in nearhost.sh.
function Exit-SaidNo([string]$What, [string]$N, [string]$After = '') {
	if ($N -match '^[0-9]+\z' -and [int]$N -gt 0) {
		Write-Err "$What Do not ask again on your own; if the user asks you to, ask again in $N seconds or later.$After"
	} else {
		Write-Err "$What Do not ask again on your own; if the user asks you to, you may ask again now.$After"
	}
	if ($script:ShowPaths.Count -gt 0) {
		Write-NothingShown
	}
	Complete-Script 6
}

# Get-Requester prints who is asking: claude-code inside Claude Code,
# otherwise agent. Run by --on, it is the requester the agent's machine
# sent.
function Get-Requester {
	if ($script:Remote) {
		return $script:RemoteRequester
	}
	if ($env:CLAUDECODE -eq '1') {
		return 'claude-code'
	}
	return 'agent'
}

# Get-SessionId prints the agent's session ID: Claude Code's, or, run by
# --on, the one the agent's machine sent.
function Get-SessionId {
	if ($script:Remote) {
		return $script:RemoteSession
	}
	return [string]$env:CLAUDE_CODE_SESSION_ID
}

# Get-StateDirectory prints where the skill keeps tokens and session markers.
function Get-StateDirectory {
	$base = $env:XDG_STATE_HOME
	if (-not $base) {
		$base = Join-Path (Join-Path $UserHome '.local') 'state'
	}
	return Join-Path $base 'nearhost'
}

# Test-PlainWord says whether Word is safe in a file name and a URL: letters,
# digits, dot, underscore and dash, not starting with a dot.
function Test-PlainWord([string]$Word) {
	return $Word -cmatch '^[A-Za-z0-9_-][A-Za-z0-9._-]*\z'
}

# Initialize-PrivateDirectory makes each directory, and gives it mode 0700
# even when it existed already. On Windows the profile folder is the user's
# own already. It gives $false when a directory cannot be made or chmod'd.
function Initialize-PrivateDirectory([string[]]$Paths) {
	foreach ($d in $Paths) {
		try {
			$null = [IO.Directory]::CreateDirectory($d)
		} catch {
			return $false
		}
		if (-not $OnWindows) {
			& chmod 700 $d
			if ($LASTEXITCODE -ne 0) {
				return $false
			}
		}
	}
	return $true
}

# Write-PrivateFile writes Text and a newline to Path with mode 0600, set
# before the text goes in.
function Write-PrivateFile([string]$Path, [string]$Text) {
	try {
		Remove-Item -LiteralPath $Path -Force -ErrorAction SilentlyContinue
		[IO.File]::WriteAllText($Path, '')
		if (-not $OnWindows) {
			& chmod 600 $Path
			if ($LASTEXITCODE -ne 0) {
				return
			}
		}
		[IO.File]::WriteAllText($Path, "$Text`n")
	} catch {
		$null = $_
	}
}

# Get-TokenFile prints the path of this requester's token for this laptop:
# the passthrough token, or Kind's, documents or media, next to it and apart
# from it.
function Get-TokenFile([string]$Kind = '') {
	$lid = Get-Field id $script:Hello
	if (-not (Test-PlainWord $lid)) {
		return ''
	}
	$name = $script:Requester
	if ($Kind) {
		$name = "$name.$Kind"
	}
	return Join-Path (Join-Path (Join-Path (Get-StateDirectory) 'tokens') $lid) $name
}

# Save-Token stores the token in Body, if it has one, in Path or by default
# in the passthrough token file. An agent that can't be told apart from
# others never keeps one.
function Save-Token([string]$Path = '') {
	if ($script:Requester -eq 'agent') {
		return
	}
	$tok = Get-Field token $script:Body
	if ($tok -cnotmatch '^[A-Za-z0-9_-]+\z') {
		return
	}
	if (-not $Path) {
		$Path = Get-TokenFile
		if (-not $Path) {
			return
		}
	}
	$state = Get-StateDirectory
	if (-not (Initialize-PrivateDirectory @($state, (Join-Path $state 'tokens'), (Split-Path -Parent $Path)))) {
		return
	}
	Write-PrivateFile $Path $tok
}

# Write-Body prints Body without the one-time token, which belongs in the
# token file and never in what an agent reads.
function Write-Body {
	$s = ([regex]'"token":"[^"]*",?').Replace($script:Body, '', 1)
	Write-Out (([regex]',}\z').Replace($s, '}', 1))
}

# Get-SessionMarker prints the path of session Id's marker.
function Get-SessionMarker([string]$Id) {
	return Join-Path (Join-Path (Get-StateDirectory) 'sessions') $Id
}

# Read-Marker gives the lines of the marker at Path, which ends each in a
# newline.
function Read-Marker([string]$Path) {
	$text = [IO.File]::ReadAllText($Path)
	if ($text.EndsWith("`n")) {
		$text = $text.Substring(0, $text.Length - 1)
	}
	if ($text -eq '') {
		return , @()
	}
	return , $text.Split([char]10)
}

# Save-Session notes that this session has a passthrough open, or asked for,
# at Target, so that passthrough-close --session can find it without
# looking: save_session in nearhost.sh. The marker has a line per target:
# the socket of a Nearhost here, Sock by default, or "ssh <ssh> <host>" for
# one opened on host with --on. A target already in it is not added again.
function Save-Session([string]$Target = '') {
	# Run by --on, the session ends on the agent's machine, not here.
	if ($script:Remote) {
		return
	}
	if (-not (Test-PlainWord $script:Session)) {
		return
	}
	if (-not $Target) {
		$Target = $script:Sock
	}
	$state = Get-StateDirectory
	if (-not (Initialize-PrivateDirectory @($state, (Join-Path $state 'sessions')))) {
		return
	}
	$marker = Get-SessionMarker $script:Session
	# The marker is opened, or made, for this save alone, read and appended
	# to, the first target too, so two saves at once both stay. One that
	# finds it held by another tries again shortly.
	for ($try = 0; $try -lt 20; $try++) {
		try {
			$fs = [IO.File]::Open($marker, [IO.FileMode]::OpenOrCreate, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None)
		} catch {
			Start-Sleep -Milliseconds 25
			continue
		}
		try {
			if ($fs.Length -eq 0 -and -not $OnWindows) {
				& chmod 600 $marker
				if ($LASTEXITCODE -ne 0) {
					return
				}
			}
			$reader = New-Object IO.StreamReader($fs, (New-Object Text.UTF8Encoding($false)), $false, 1024, $true)
			$text = $reader.ReadToEnd()
			$reader.Dispose()
			$lines = $text
			if ($lines.EndsWith("`n")) {
				$lines = $lines.Substring(0, $lines.Length - 1)
			}
			if ($lines -ne '' -and $lines.Split([char]10) -ccontains $Target) {
				return
			}
			$add = "$Target`n"
			if ($text -and -not $text.EndsWith("`n")) {
				$add = "`n$add"
			}
			$bytes = (New-Object Text.UTF8Encoding($false)).GetBytes($add)
			$null = $fs.Seek(0, [IO.SeekOrigin]::End)
			$fs.Write($bytes, 0, $bytes.Length)
		} catch {
			$null = $_
		} finally {
			$fs.Dispose()
		}
		return
	}
}

# ConvertTo-ShellWord prints Word single-quoted for a POSIX shell, each ' in
# it written as '\'', so sh -s on the host reads it byte for byte: sq in
# nearhost.sh.
function ConvertTo-ShellWord([string]$Word) {
	return "'" + $Word.Replace("'", "'\''") + "'"
}

# Test-OnHost says whether Name is an SSH host name that ssh cannot read as
# an option: letters, digits, dot, underscore, @ and dash, not starting with
# a dash.
function Test-OnHost([string]$Name) {
	return $Name -cmatch '^[A-Za-z0-9._@][A-Za-z0-9._@-]*\z'
}

# Assert-OnHost exits 1 unless Name passes Test-OnHost.
function Assert-OnHost([string]$Name) {
	if (-not (Test-OnHost $Name)) {
		Exit-Script 1 '--on needs the SSH host the dev server runs on, such as: --on apollo'
	}
	if ($script:Remote) {
		Exit-Script 1 '--on cannot be used on a host reached with --on'
	}
}

# Test-AbsolutePath says whether Path is one nearhost.sh can run from the
# marker, in Git Bash too: from / or a drive letter.
function Test-AbsolutePath([string]$Path) {
	return $Path -cmatch '^(/|[A-Za-z]:[\\/])'
}

# Find-SSH prints the full path of the ssh to run, as Get-Command finds it,
# or exits 2.
function Find-SSH {
	$ssh = Get-Command ssh -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
	if (-not $ssh -or -not (Test-AbsolutePath $ssh.Path)) {
		Exit-Script 2 'ssh is needed for --on and is not installed here.'
	}
	return $ssh.Path
}

# Get-RemoteInput gives what goes to sh -s on the host, as bytes: a line
# setting the arguments to --remote, the requester, the session and
# Arguments, each single-quoted, then nearhost.sh as it is, with its LF line
# endings: remote_input in nearhost.sh.
function Get-RemoteInput([string[]]$Arguments) {
	$line = 'set -- --remote ' + (ConvertTo-ShellWord (Get-Requester)) + ' ' + (ConvertTo-ShellWord (Get-SessionId))
	foreach ($a in $Arguments) {
		$line += ' ' + (ConvertTo-ShellWord $a)
	}
	$head = $Utf8.GetBytes("$line`n")
	$body = [IO.File]::ReadAllBytes($script:ShScript)
	$all = New-Object byte[] ($head.Length + $body.Length)
	[Array]::Copy($head, 0, $all, 0, $head.Length)
	[Array]::Copy($body, 0, $all, $head.Length, $body.Length)
	return , $all
}

# Invoke-Native starts File with Arguments, a command line, and writes Data
# to its stdin. It gives the process and the tasks writing its stdin and
# reading its stdout and stderr. Data is written as bytes, so no encoding adds
# a byte order mark or a CR, and without waiting: nearhost.sh is more than a
# pipe holds, and an ssh that hangs reads none of it. Close-NativeInput ends
# stdin once it is written.
function Invoke-Native([string]$File, [string]$Arguments, [byte[]]$Data) {
	$psi = New-Object System.Diagnostics.ProcessStartInfo
	$psi.FileName = $File
	$psi.Arguments = $Arguments
	$psi.UseShellExecute = $false
	$psi.RedirectStandardInput = $true
	$psi.RedirectStandardOutput = $true
	$psi.RedirectStandardError = $true
	$psi.StandardOutputEncoding = $Utf8
	$psi.StandardErrorEncoding = $Utf8
	# PowerShell 7 has this; Windows PowerShell 5.1 writes stdin in the
	# console's input encoding, set to UTF-8 without a byte order mark above.
	if ($psi.PSObject.Properties['StandardInputEncoding']) {
		$psi.StandardInputEncoding = $Utf8
	}
	$p = [Diagnostics.Process]::Start($psi)
	# Both are read from the start, so a full pipe cannot stall the command
	# while its stdin is written.
	$out = $p.StandardOutput.ReadToEndAsync()
	$err = $p.StandardError.ReadToEndAsync()
	$run = @{ Process = $p; In = $null; Out = $out; Err = $err }
	try {
		if ($Data.Length -gt 0) {
			$run.In = $p.StandardInput.BaseStream.WriteAsync($Data, 0, $Data.Length)
		} else {
			$p.StandardInput.Close()
		}
	} catch {
		# A command that fails early reads none of it.
		$null = $_
	}
	return $run
}

# Close-NativeInput ends the stdin of each of Runs, from Invoke-Native, as
# soon as it is written, waiting up to Limit milliseconds for all of them, or
# with -1 as long as it takes.
function Close-NativeInput($Runs, [int]$Limit) {
	$clock = [Diagnostics.Stopwatch]::StartNew()
	$left = @($Runs | Where-Object { $null -ne $_.In })
	while ($left.Count -gt 0) {
		$ms = -1
		if ($Limit -ge 0) {
			$ms = [int][Math]::Max(0, $Limit - $clock.ElapsedMilliseconds)
		}
		$n = [Threading.Tasks.Task]::WaitAny([Threading.Tasks.Task[]]@($left | ForEach-Object { $_.In }), $ms)
		if ($n -lt 0) {
			return
		}
		$run = $left[$n]
		try {
			$run.Process.StandardInput.Close()
		} catch {
			# A command that failed early read none of it.
			$null = $_
		}
		$run.In = $null
		$left = @($left | Where-Object { $null -ne $_.In })
	}
}

# Wait-Native waits for Run, from Invoke-Native, to end, and gives its status,
# stdout and stderr.
function Wait-Native($Run) {
	Close-NativeInput $Run -1
	$Run.Process.WaitForExit()
	return @{ Code = $Run.Process.ExitCode; Out = $Run.Out.Result; Err = $Run.Err.Result }
}

# Invoke-SSH starts Ssh to run sh -s on OnHost, giving up connecting after
# Timeout seconds, and writes Data to its stdin, as Invoke-Native does. The
# command is the constant sh -s, as sshd runs it through the login shell
# there, which may not be POSIX; OnHost passed Test-OnHost, so it needs no
# quoting. With Command, it runs that instead, words that need no quoting
# either.
function Invoke-SSH([string]$Ssh, [string]$OnHost, [int]$Timeout, [byte[]]$Data, [string]$Command = '"sh -s"') {
	return Invoke-Native $Ssh "-o BatchMode=yes -o ConnectTimeout=$Timeout -- $OnHost $Command" $Data
}

# ConvertTo-WinWord gives Words joined by NUL in base64url without padding:
# one word that cmd and PowerShell, which each re-parse a command line and
# quote differently, pass on as it is, for --remote --args-b64 to decode.
function ConvertTo-WinWord([string[]]$Words) {
	$b64 = [Convert]::ToBase64String($Utf8.GetBytes(($Words -join "`0")))
	return $b64.TrimEnd('=').Replace('+', '-').Replace('/', '_')
}

# ConvertFrom-WinWord gives the words ConvertTo-WinWord joined into Word,
# or none when Word is not such a word.
function ConvertFrom-WinWord([string]$Word) {
	if ($Word -cnotmatch '^[A-Za-z0-9_-]+\z') {
		return @()
	}
	$Word = $Word.Replace('-', '+').Replace('_', '/')
	$Word += '=' * ((4 - $Word.Length % 4) % 4)
	try {
		return $Utf8.GetString([Convert]::FromBase64String($Word)).Split([char]0)
	} catch {
		return @()
	}
}

# Get-WinCommand gives the command that runs this script's Arguments on a
# Windows host for --on, from the copy Copy-ToWindows made in .nearhost
# there, named by its Id, with the requester and session from here:
# win_command in nearhost.sh.
function Get-WinCommand([string]$Id, [string[]]$Arguments) {
	$word = ConvertTo-WinWord (@((Get-Requester), (Get-SessionId)) + $Arguments)
	return "powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File .nearhost\nearhost-$Api-$Id.ps1 --remote --args-b64 $word"
}

# Get-WinId gives this script's id: the first 12 hex digits of its SHA-256,
# as win_id in nearhost.sh gives it.
function Get-WinId {
	$sha = [Security.Cryptography.SHA256]::Create()
	try {
		$sum = $sha.ComputeHash([IO.File]::ReadAllBytes($PSCommandPath))
	} finally {
		$sha.Dispose()
	}
	return (-join ($sum | ForEach-Object { $_.ToString('x2') })).Substring(0, 12)
}

# Test-WinId says whether Id is a copy's id, 12 lower-case hex digits.
function Test-WinId([string]$Id) {
	return $Id -cmatch '^[0-9a-f]{12}\z'
}

# Copy-ToWindows copies this script to OnHost's .nearhost, where Nearhost
# keeps its files once it has connected, and gives the copy's id, or exits 2.
# The copy is named by its content, so another version of the skill, from
# this machine or another, runs its own, and the session's end closes with
# the one that opened. Without that folder the copy fails, and it is made,
# with Ssh, first: copy_windows in nearhost.sh.
function Copy-ToWindows([string]$Ssh, [string]$OnHost) {
	$scp = Get-Command scp -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
	if (-not $scp) {
		Exit-Script 2 'scp is needed for --on a Windows host and is not installed here.'
	}
	$id = Get-WinId
	$copy = "-q -o BatchMode=yes -o ConnectTimeout=5 `"$PSCommandPath`" ${OnHost}:.nearhost/nearhost-$Api-$id.ps1"
	$run = Wait-Native (Invoke-Native $scp.Path $copy ([byte[]]@()))
	if ($run.Code -eq 0) {
		return $id
	}
	$null = Wait-Native (Invoke-SSH -Ssh $Ssh -OnHost $OnHost -Timeout 5 -Data ([byte[]]@()) -Command '"powershell -NoProfile -Command \"New-Item -ItemType Directory -Force $HOME\.nearhost | Out-Null\""')
	$run = Wait-Native (Invoke-Native $scp.Path $copy ([byte[]]@()))
	if ($run.Code -ne 0) {
		$first = ([string]$run.Err -split "`n")[0].TrimEnd("`r")
		if (-not $first) {
			$first = 'scp failed'
		}
		Exit-Script 2 "SSH could not copy nearhost.ps1 to ${OnHost}: $first"
	}
	return $id
}

# Invoke-Windows runs this script's Arguments on OnHost, a Windows host,
# from a fresh copy, and gives its stdout, stderr, status and the copy's id: run_windows in
# nearhost.sh. A Windows host's sshd gives the command's status as 0 or 1,
# so the status is the one the script prints last, nearhost-exit:N, which
# is taken off its stdout; a run without it did not finish, and exits 2.
function Invoke-Windows([string]$Ssh, [string]$OnHost, [string[]]$Arguments) {
	$id = Copy-ToWindows $Ssh $OnHost
	$run = Wait-Native (Invoke-SSH -Ssh $Ssh -OnHost $OnHost -Timeout 5 -Data ([byte[]]@()) -Command (Get-WinCommand $id $Arguments))
	$err = [string]$run.Err
	if ($run.Code -eq 255) {
		$first = ($err -split "`n")[0].TrimEnd("`r")
		if (-not $first) {
			$first = 'ssh exited with status 255'
		}
		Exit-Script 2 "SSH could not reach ${OnHost}: $first"
	}
	$lines = @(([string]$run.Out).Replace("`r", '').TrimEnd("`n").Split([char]10))
	$m = [regex]::Match($lines[$lines.Count - 1], '^nearhost-exit:([0-9]+)\z')
	if (-not $m.Success) {
		if ($err) {
			[Console]::Error.Write($err)
		}
		Exit-Script 2 "--on $OnHost ran, but Nearhost's script there did not finish"
	}
	$out = ''
	if ($lines.Count -gt 1) {
		$out = ($lines[0..($lines.Count - 2)] -join "`n") + "`n"
	}
	return @{ Code = [int]$m.Groups[1].Value; Out = $out; Err = $err; Id = $id }
}

# Test-WindowsBanner says whether OnHost's sshd announces Windows' OpenSSH,
# OpenSSH_for_Windows, in the banner ssh -v shows: windows_banner in
# nearhost.sh. ssh -v names this machine's own client first, which on
# Windows is OpenSSH_for_Windows too, then each host's software as
# "remote software version", a jump host's before the target's: only the
# last of those is OnHost's. The log goes to a file with -E: Windows' ssh,
# started with its stderr a pipe, may never exit once -v writes there. A
# host that does not answer within 15 seconds says nothing.
function Test-WindowsBanner([string]$Ssh, [string]$OnHost) {
	$text = ''
	$log = ''
	try {
		$log = [IO.Path]::GetTempFileName()
		$run = Invoke-Native $Ssh "-v -E `"$log`" -o BatchMode=yes -o ConnectTimeout=5 -- $OnHost exit" ([byte[]]@())
		if (-not $run.Process.WaitForExit(15000)) {
			try {
				$run.Process.Kill()
			} catch {
				$null = $_
			}
			return $false
		}
		$text = [IO.File]::ReadAllText($log)
	} catch {
		return $false
	} finally {
		if ($log) {
			Remove-Item -LiteralPath $log -Force -ErrorAction SilentlyContinue
		}
	}
	$found = [regex]::Matches($text, 'remote software version (\S+)')
	if ($found.Count -eq 0) {
		return $false
	}
	return $found[$found.Count - 1].Groups[1].Value.StartsWith('OpenSSH_for_Windows')
}

# Invoke-On runs nearhost.sh's Arguments on OnHost over SSH, with the
# requester and session from here, and exits with its status: run_on in
# nearhost.sh. Its output passes through, but for an SSH failure, which
# exits 2. When Arguments opened a passthrough there, or asked for one, the
# session's marker here gains "ssh <ssh> <host>", so the session's end
# closes it with the same ssh. A Windows host's shell, cmd or PowerShell,
# says sh is not recognized: it runs this script there instead, with
# Invoke-Windows, and the marker's line is "ssh-win <id> <ssh> <host>",
# with the id of the copy that ran.
function Invoke-On([string]$OnHost, [string[]]$Arguments) {
	Assert-OnHost $OnHost
	if (-not (Test-Path -LiteralPath $script:ShScript -PathType Leaf)) {
		Exit-Script 1 "--on needs nearhost.sh beside this script, at $($script:ShScript)"
	}
	$ssh = Find-SSH
	try {
		$run = Wait-Native (Invoke-SSH -Ssh $ssh -OnHost $OnHost -Timeout 5 -Data (Get-RemoteInput $Arguments))
	} catch {
		Exit-Script 2 "ssh is needed for --on and could not be run: $($_.Exception.Message)"
	}
	$out = [string]$run.Out
	$err = [string]$run.Err
	$rc = $run.Code
	if ($rc -eq 255) {
		$first = ($err -split "`n")[0].TrimEnd("`r")
		if (-not $first) {
			$first = 'ssh exited with status 255'
		}
		Exit-Script 2 "SSH could not reach ${OnHost}: $first"
	}
	$target = "ssh $ssh $OnHost"
	# A Windows in another language says sh is not recognized in its own
	# words: a failure that printed nothing asks the host's banner, which
	# says Windows in every language. Only a failure pays for asking.
	$windows = $false
	if ($rc -ne 0) {
		$windows = $err.Contains('is not recognized') -or (-not $out -and (Test-WindowsBanner $ssh $OnHost))
	}
	if ($windows) {
		$run = Invoke-Windows -Ssh $ssh -OnHost $OnHost -Arguments $Arguments
		$out = $run.Out
		$err = $run.Err
		$rc = $run.Code
		$target = "ssh-win $($run.Id) $ssh $OnHost"
	}
	if ($out) {
		[Console]::Out.Write($out)
	}
	if ($err) {
		[Console]::Error.Write($err)
	}
	if ($rc -eq 0) {
		# As here: a passthrough that opened, or one the user is asked about,
		# whose answer, a 202's, has no state.
		$state = Get-Field state $out
		if (($Arguments[0] -ceq 'passthrough' -and ($state -ceq 'open' -or $state -eq '')) -or ($Arguments[0] -ceq 'passthrough-wait' -and $state -ceq 'open')) {
			$script:Session = Get-SessionId
			Save-Session $target
		}
	}
	Complete-Script $rc
}

# Close-All closes session Id's passthroughs on every Nearhost that answers
# in ~\.nearhost, or on NEARHOST_SOCKET's alone when it is set, and gives
# $false unless each accepts it: close_all in nearhost.sh. One that wants a
# token this machine lacks, or lacks the call (404), has none of them. One
# nothing answers on is left by a Nearhost that ended, and has none either;
# one that does not answer within the second (a timeout) may have them
# still, so it fails.
function Close-All([string]$Id) {
	if (-not $script:Curl) {
		return $false
	}
	if ($env:NEARHOST_SOCKET) {
		$socks = @($env:NEARHOST_SOCKET)
	} else {
		$socks = @(Get-CoreEntry | ForEach-Object { $_.FullName })
	}
	$ok = $true
	foreach ($s in $socks) {
		if (-not (Test-Path -LiteralPath $s)) {
			continue
		}
		if (-not (Invoke-Api -Sock $s -Limit 1 -Arguments @('-X', 'DELETE', "http://nearhost/v1/passthroughs?session=$Id"))) {
			if ($script:CurlRc -eq 28) {
				$ok = $false
			}
			continue
		}
		if (@('204', '401', '404') -notcontains $script:Status) {
			$ok = $false
		}
	}
	return $ok
}

# Close-Socket closes session Id's passthroughs on the Nearhost at Sock, and
# gives $false unless that Nearhost confirms it. A socket that is gone gives
# $true: that Nearhost is not running, and its passthroughs ended with it.
function Close-Socket([string]$Sock, [string]$Id) {
	if (-not (Test-Path -LiteralPath $Sock)) {
		return $true
	}
	if (-not $script:Curl) {
		return $false
	}
	return (Invoke-Api -Sock $Sock -Limit 1 -Arguments @('-X', 'DELETE', "http://nearhost/v1/passthroughs?session=$Id")) -and $script:Status -eq '204'
}

# Get-MarkerTarget gives the ssh, host and, for ssh-win, the copy's id of
# a marker's ssh or ssh-win Line, or $null for a line that names no target
# to close over ssh: parse_target in nearhost.sh.
function Get-MarkerTarget([string]$Line) {
	$copyId = ''
	if ($Line.StartsWith('ssh-win ')) {
		# The id of the copy of this script that opened it.
		$rest = $Line.Substring(8)
		$at = $rest.IndexOf(' ')
		if ($at -lt 0) {
			return $null
		}
		$copyId = $rest.Substring(0, $at)
		$rest = $rest.Substring($at + 1)
		if (-not (Test-WinId $copyId)) {
			return $null
		}
	} elseif ($Line.StartsWith('ssh ')) {
		$rest = $Line.Substring(4)
	} else {
		return $null
	}
	$at = $rest.LastIndexOf(' ')
	if ($at -lt 0) {
		return $null
	}
	$bin = $rest.Substring(0, $at)
	$onHost = $rest.Substring($at + 1)
	if (-not (Test-OnHost $onHost) -or -not (Test-AbsolutePath $bin)) {
		return $null
	}
	return @{ Bin = $bin; Host = $onHost; Win = $copyId }
}

# Test-StaleDirectory says whether the directory at Path was made over two
# minutes ago: a claim or lock left by a close that was killed.
function Test-StaleDirectory([string]$Path) {
	try {
		return ([IO.Directory]::GetCreationTimeUtc($Path) -lt [DateTime]::UtcNow.AddMinutes(-2))
	} catch {
		return $false
	}
}

# Initialize-OnlyDirectory makes the directory at Path, and gives $false when it
# is there already or cannot be made: claims and locks are taken by making
# them.
function Initialize-OnlyDirectory([string]$Path) {
	try {
		$null = New-Item -ItemType Directory -Path $Path -ErrorAction Stop
		return $true
	} catch {
		return $false
	}
}

# Get-ClaimPath gives the claim of a Windows host's close of Target, from
# Get-MarkerTarget, beside Marker: claim_close in nearhost.sh.
function Get-ClaimPath([string]$Marker, $Target) {
	return "$Marker.closing-$($Target.Win)-$($Target.Host)"
}

# Request-Close claims the close of Target beside Marker for a closer in the
# background, and gives $false when another closer holds it, unless that
# claim is stale: claim_close in nearhost.sh.
function Request-Close([string]$Marker, $Target) {
	$claim = Get-ClaimPath $Marker $Target
	if (Initialize-OnlyDirectory $claim) {
		return $true
	}
	if (-not (Test-StaleDirectory $claim)) {
		return $false
	}
	Remove-Item -LiteralPath $claim -Force -ErrorAction SilentlyContinue
	return (Initialize-OnlyDirectory $claim)
}

# Lock-Marker takes Marker.lock, which every rewrite of a marker holds,
# waiting up to about two seconds, and breaking a stale one: lock_marker
# in nearhost.sh.
function Lock-Marker([string]$Marker) {
	$lock = "$Marker.lock"
	for ($n = 0; -not (Initialize-OnlyDirectory $lock); $n++) {
		if ($n -ge 20) {
			if (-not (Test-StaleDirectory $lock)) {
				return $false
			}
			Remove-Item -LiteralPath $lock -Force -ErrorAction SilentlyContinue
			$n = 0
			continue
		}
		Start-Sleep -Milliseconds 100
	}
	return $true
}

# Clear-MarkerLine removes from Marker, under its lock, the lines in Done,
# and removes Marker once it is empty. It reads Marker afresh, so a line a
# closer in the background removed meanwhile stays removed. Without the
# lock it changes nothing: what stays is tried again. drop_lines in
# nearhost.sh.
function Clear-MarkerLine([string]$Marker, [string[]]$Done) {
	if ($Done.Count -eq 0 -or -not (Test-Path -LiteralPath $Marker -PathType Leaf)) {
		return
	}
	if (-not (Lock-Marker $Marker)) {
		return
	}
	try {
		$lines = Read-Marker $Marker
		$left = @($lines | Where-Object { $Done -cnotcontains $_ })
		if ($left.Count -gt 0) {
			# Write-PrivateFile says nothing of a failure, and may leave an
			# empty file: the marker is replaced only by a new version that
			# was written whole, so it is never emptied.
			$text = ($left -join "`n") + "`n"
			$new = "$Marker.new"
			Write-PrivateFile $new ($left -join "`n")
			$whole = $false
			try {
				$whole = (Test-Path -LiteralPath $new -PathType Leaf) -and ([IO.File]::ReadAllText($new) -ceq $text)
			} catch {
				$null = $_
			}
			if ($whole) {
				# [NullString]: a $null string argument reaches .NET as "".
				[IO.File]::Replace($new, $Marker, [NullString]::Value)
			} elseif (Test-Path -LiteralPath $new -PathType Leaf) {
				Remove-Item -LiteralPath $new -Force -ErrorAction SilentlyContinue
			}
		} else {
			Remove-Item -LiteralPath $Marker -Force -ErrorAction SilentlyContinue
		}
	} catch {
		$null = $_
	} finally {
		Remove-Item -LiteralPath "$Marker.lock" -Force -ErrorAction SilentlyContinue
	}
}

# Invoke-DetachedClose runs this script's passthrough-close --win-b64 for
# session Id's Windows host Line in the background, detached from this
# run, so the hook's end or its timeout leave it to finish: close_detached
# in nearhost.sh. The session and line cross as one word, as they do to a
# Windows host. On Windows it starts as a new hidden process, as the shell
# would; elsewhere in a session of its own where setsid is, with nothing
# of this run's input or output.
function Invoke-DetachedClose([string]$Id, [string]$Line) {
	$exe = (Get-Process -Id $PID).Path
	$word = ConvertTo-WinWord @($Id, $Line)
	$psi = New-Object System.Diagnostics.ProcessStartInfo
	$scriptArgs = "-NoProfile -NonInteractive -ExecutionPolicy Bypass -File `"$PSCommandPath`" passthrough-close --win-b64 $word"
	if ($OnWindows) {
		$psi.FileName = $exe
		$psi.Arguments = $scriptArgs
		$psi.UseShellExecute = $true
		$psi.WindowStyle = [Diagnostics.ProcessWindowStyle]::Hidden
	} else {
		$setsid = Get-Command setsid -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
		if ($setsid) {
			$psi.FileName = $setsid.Source
			$psi.Arguments = "`"$exe`" $scriptArgs"
		} else {
			$psi.FileName = $exe
			$psi.Arguments = $scriptArgs
		}
		$psi.UseShellExecute = $false
		$psi.RedirectStandardInput = $true
		$psi.RedirectStandardOutput = $true
		$psi.RedirectStandardError = $true
	}
	try {
		$p = [Diagnostics.Process]::Start($psi)
		if (-not $OnWindows) {
			$p.StandardInput.Close()
		}
		$p.Dispose()
	} catch {
		$null = $_
	}
}

# Close-Win closes session Id's passthroughs at Line, a marker's ssh-win
# line that Close-Session claimed, and removes Line from the marker once
# the Windows host confirms it, then gives up the claim. A close that
# fails leaves Line for the next try: close_win in nearhost.sh.
function Close-Win([string]$Id, [string]$Line) {
	$target = Get-MarkerTarget $Line
	if ($null -eq $target -or -not $target.Win) {
		return
	}
	$marker = Get-SessionMarker $Id
	try {
		$run = Wait-Native (Invoke-SSH -Ssh $target.Bin -OnHost $target.Host -Timeout 2 -Data ([byte[]]@()) -Command (Get-WinCommand $target.Win @('passthrough-close', '--session', $Id)))
		$last = @(([string]$run.Out).Replace("`r", '').TrimEnd("`n").Split([char]10))[-1]
		if ($last -ceq 'nearhost-exit:0') {
			Clear-MarkerLine $marker @($Line)
		}
	} catch {
		$null = $_
	} finally {
		Remove-Item -LiteralPath (Get-ClaimPath $marker $target) -Force -ErrorAction SilentlyContinue
	}
}

# Close-Session closes session Id's passthroughs at every target in its
# marker, the ssh ones at once, cutting off what has not finished after 2.5
# seconds, and keeps in the marker only the targets that did not close:
# close_session in nearhost.sh. A Windows host's close takes longer than
# that: it is claimed, left in the marker, and handed to a closer in the
# background once the marker is written, which removes it when the host
# confirms the close. So it is never lost, as it leaves the marker only
# once closed, nor closed twice at once, as a claimed line is not handed
# off again.
function Close-Session([string]$Id) {
	$marker = Get-SessionMarker $Id
	if (-not (Test-Path -LiteralPath $marker -PathType Leaf)) {
		return
	}
	try {
		$lines = Read-Marker $marker
	} catch {
		return
	}
	# The hook has 3 seconds, and PowerShell takes some of them to start.
	# NEARHOST_CLOSE_WAIT_MS sets another cut-off, for tests on a slow
	# machine, where starting each ssh can take longer than that.
	$wait = 2500
	$set = 0
	if ([int]::TryParse("$env:NEARHOST_CLOSE_WAIT_MS", [ref]$set) -and $set -gt 0) {
		$wait = $set
	}
	$deadline = [DateTime]::UtcNow.AddMilliseconds($wait)
	# keep holds, for each line, whether it stays: $null for one that names
	# no target and is dropped, or the run closing it over ssh.
	$keep = New-Object object[] $lines.Count
	$wins = @()
	$data = $null
	for ($i = 0; $i -lt $lines.Count; $i++) {
		$line = $lines[$i]
		$target = Get-MarkerTarget $line
		if ($null -eq $target) {
			continue
		}
		$keep[$i] = $true
		if ($target.Win) {
			# Kept: the closer in the background removes it.
			if (Request-Close $marker $target) {
				$wins += $line
			}
			continue
		}
		try {
			if ($null -eq $data) {
				$data = Get-RemoteInput @('passthrough-close', '--session', $Id)
			}
			$keep[$i] = Invoke-SSH -Ssh $target.Bin -OnHost $target.Host -Timeout 2 -Data $data
		} catch {
			$null = $_
		}
	}
	for ($i = 0; $i -lt $lines.Count; $i++) {
		if ((Test-AbsolutePath $lines[$i]) -and -not $lines[$i].StartsWith('ssh ')) {
			$keep[$i] = -not (Close-Socket $lines[$i] $Id)
		}
	}
	# Every other Nearhost that answers here is told too, as a passthrough
	# the marker missed may be on any. Their answers change nothing kept.
	$others = @(Get-CoreEntry | Where-Object { $lines -cnotcontains $_.FullName })
	foreach ($o in $others) {
		$null = Close-Socket $o.FullName $Id
	}
	$runs = @($keep | Where-Object { $_ -is [hashtable] })
	Close-NativeInput $runs ([int][Math]::Max(0, ($deadline - [DateTime]::UtcNow).TotalMilliseconds))
	for ($i = 0; $i -lt $lines.Count; $i++) {
		$run = $keep[$i]
		if ($run -isnot [hashtable]) {
			continue
		}
		$ms = [int][Math]::Max(0, ($deadline - [DateTime]::UtcNow).TotalMilliseconds)
		if ($run.Process.WaitForExit($ms)) {
			$keep[$i] = $run.Process.ExitCode -ne 0
		} else {
			try {
				$run.Process.Kill()
			} catch {
				$null = $_
			}
			$keep[$i] = $true
		}
	}
	$done = @()
	for ($i = 0; $i -lt $lines.Count; $i++) {
		if ($keep[$i] -ne $true) {
			$done += $lines[$i]
		}
	}
	Clear-MarkerLine $marker $done
	# Handed off only now: the marker is written, and each closer rewrites
	# it under its lock.
	foreach ($w in $wins) {
		Invoke-DetachedClose $Id $w
	}
}

# Get-ShortHostName prints this machine's name up to its first dot.
function Get-ShortHostName {
	try {
		$name = [Net.Dns]::GetHostName().Split('.')[0]
	} catch {
		$name = ''
	}
	if (-not $name) {
		return '<server>'
	}
	return $name
}

# Find-Passthrough finds Nearhost and checks that it has passthroughs. Port
# is the port asked for, for the way to forward it by hand.
function Find-Passthrough([string]$Port) {
	Find-Socket
	# A follow-up by id among several Nearhosts looks for the id on each, so
	# the one it took first may lack passthroughs.
	if (-not (Test-Capability passthrough) -and -not (Test-Several)) {
		$byHand = ''
		if ($Port) {
			$byHand = " Meanwhile, forward it yourself: ssh -N -L ${Port}:localhost:$Port $(Get-ShortHostName)"
		}
		Exit-Script 5 "Nearhost on $(Get-Field laptop $script:Hello) is too old for passthrough; update it there.$byHand"
	}
	$script:Requester = Get-Requester
	$script:Session = Get-SessionId
}

# Find-NearhostFor finds Nearhost and checks that it shows Capability,
# documents or media.
function Find-NearhostFor([string]$Capability) {
	Find-Socket
	if (-not (Test-Several)) {
		Assert-Capability $Capability
	}
	$script:Requester = Get-Requester
	$script:Session = Get-SessionId
}

# Send-WithToken POSTs Fields to Url with the token stored in TokenFile. A
# token Nearhost no longer knows is dropped and the request asked again
# without it.
function Send-WithToken([string]$Url, $Fields, [string]$TokenFile) {
	$tok = ''
	if ($script:Requester -ne 'agent' -and $TokenFile -and (Test-Path -LiteralPath $TokenFile -PathType Leaf)) {
		$tok = [string](Get-Content -LiteralPath $TokenFile -TotalCount 1 -ErrorAction SilentlyContinue)
		if ($tok -cnotmatch '^[A-Za-z0-9_-]*\z') {
			$tok = ''
		}
	}
	$attempt = 0
	while ($true) {
		$body = [ordered]@{}
		foreach ($k in $Fields.Keys) {
			$body[$k] = $Fields[$k]
		}
		if ($tok) {
			$body['token'] = $tok
		}
		# The body goes on stdin, as it holds the token.
		if (-not (Invoke-Api -Sock $script:Sock -Limit 60 -Arguments @('-X', 'POST', '-H', 'Content-Type: application/json', '--data-binary', '@-', $Url) -Data (ConvertTo-Body $body))) {
			Exit-Script 2 'Nearhost stopped answering.'
		}
		if ($script:Status -eq '401' -and $tok -and $attempt -eq 0) {
			Remove-Item -LiteralPath $TokenFile -Force -ErrorAction SilentlyContinue
			$tok = ''
			$attempt = 1
			continue
		}
		break
	}
}

# Exit-Refused exits 1 for a document or files Nearhost refused to show,
# leaving the agent with the paths to give the user.
function Exit-Refused {
	if ($script:ShowPaths.Count -gt 0) {
		Write-NothingShown
	} else {
		Write-Err "Nothing was opened. Tell the user the document is at $($script:Document)."
	}
	Complete-Script 1
}

# Get-FileKind gives what the file called Name is by its extension, in any
# case: document for open, media for show, or '' for neither. As in Nearhost,
# an extension alone, such as .png, names no kind.
function Get-FileKind([string]$Name) {
	if ($Name -match '[^\\/]\.(md|markdown|html|htm)\z') {
		return 'document'
	}
	if ($Name -match '[^\\/]\.(png|jpg|jpeg|gif|webp|avif|svg|ico|bmp|mp4|m4v|mov|webm|ogv|mp3|wav|ogg|oga|opus|m4a|aac|flac|weba)\z') {
		return 'media'
	}
	return ''
}

# Get-FileItem gives the file at Path, or $null when there is none the agent
# can reach. A variable such as Env:PATH, which Test-Path calls a leaf too, is
# no file. A path through a link and .. is the file Windows opens by it:
# link\.. is dropped as text here as it is there.
function Get-FileItem([string]$Path) {
	if (-not $Path -or -not (Test-Path -LiteralPath $Path -PathType Leaf -ErrorAction SilentlyContinue)) {
		return $null
	}
	$item = Get-Item -LiteralPath $Path -Force -ErrorAction SilentlyContinue
	if ($item -is [IO.FileInfo]) {
		return $item
	}
	return $null
}

# Get-ShowPath gives the absolute path of the file Name for show, its folder
# resolved as open does, or exits 1 for one that show can't take.
function Get-ShowPath([string]$Name) {
	$path = $Name
	if ($Name -notmatch "[`r`n]") {
		$item = Get-FileItem $Name
		if ($null -eq $item) {
			Exit-Script 1 "$Name is not a file here, or can't be read."
		}
		if ((Get-FileKind $Name) -eq 'document') {
			Exit-Script 1 "$Name is a document. Use open for it, and show for images, video and audio."
		}
		$path = Join-Path (Get-ResolvedDirectory $item.DirectoryName) $item.Name
	}
	# It could not be told from two paths where the script lists them.
	if ($path -match "[`r`n]") {
		Exit-Script 1 "$($path -replace "[`r`n]", '?') has a line break in its path, shown here as ?, so nothing was sent. Rename it, then show it again."
	}
	return $path
}

# Exit-Show exits for the answer to a request to show a Kind, keeping
# Capability's token when it gave one.
function Exit-Show([string]$Kind, [string]$Capability) {
	Exit-HeldBack $Kind
	switch ($script:Status) {
		{ $_ -eq '200' -or $_ -eq '201' } {
			Save-Token (Get-TokenFile $Capability)
			Write-Body
			Complete-Script 0
		}
		'202' {
			Write-Out $script:Body
			Write-ApproveLink
			Complete-Script 0
		}
		'409' {
			# Nothing on the laptop can ask the user, or the server dropped
			# off. An older Nearhost says it runs as nearhost up.
			$msg = Get-Text error $script:Body
			if ($script:Body.Contains('has no page or window to ask you in') -or $script:Body.Contains('nearhost up')) {
				if (-not $msg) {
					$msg = 'Nearhost on the laptop has no page or window to ask you in; open nearhost there, then ask again.'
				}
				Exit-Script 3 $msg
			}
			if ($script:Body.Contains("isn't connected")) {
				Exit-Script 2 $msg
			}
		}
	}
	Write-Out $script:Body
	Exit-Refused
}

# Wait-Show waits for the user's answer to the request Id to show a Kind, and
# exits for it. What is what it shows, for a failure.
function Wait-Show([string]$Id, [string]$Kind, [string]$Capability, [string]$What) {
	$script:Follow = $true
	Find-NearhostFor $Capability
	if (-not (Invoke-Follow -Limit 60 -Arguments @("http://nearhost/v1/$Capability/${Id}?wait=50"))) {
		Exit-Script 2 'Nearhost stopped answering: it may have quit.'
	}
	if ($script:Status -ne '200') {
		Write-Out $script:Body
		Complete-Script 1
	}
	$state = Get-Field state $script:Body
	if ($state -eq 'open') {
		Save-Token (Get-TokenFile $Capability)
	}
	Write-Body
	if ($state -eq 'declined') {
		Exit-Held $Kind
		# The user's No has no reason. A reason means the user said yes and
		# showing it failed.
		$reason = Get-Text reason $script:Body
		if ($reason) {
			Exit-Script 1 "Nearhost could not show ${What}: $reason"
		}
		Complete-Script 6
	}
	if ($state -eq 'expired') {
		Complete-Script 7
	}
	Complete-Script 0
}

# Test-Id says whether Id looks like an id the API gave.
function Test-Id([string]$Id) {
	return $Id -cmatch '^[0-9a-f]+\z'
}

# Invoke-PathCall asks Nearhost about the directory Dir with a GET to Url,
# giving the path as the agent sees it and with its symlinks resolved.
function Invoke-PathCall([string]$Url, [int]$Limit, [string]$Dir) {
	$query = "path=$(ConvertTo-Query $Dir)&real=$(ConvertTo-Query (Get-ResolvedDirectory $Dir))"
	if (-not (Invoke-Api -Sock $script:Sock -Limit $Limit -Arguments @("${Url}?$query"))) {
		Exit-Script 2 'Nearhost stopped answering.'
	}
}

# Get-FileArgument gives the arguments after this script's path as the
# process got them, for a PowerShell started with -File on it, as the skill
# starts it, and nothing otherwise. -File changes some on the way to $args:
# one that starts with a dash and holds a colon is split in two, or joined
# to the next when the colon ends it, and --% is dropped.
function Get-FileArgument {
	$line = [Environment]::GetCommandLineArgs()
	for ($i = 1; $i -lt $line.Count - 1; $i++) {
		# After -Command, what looks like -File is the command's own.
		if ($line[$i] -match '^(-|--|/)c(o(m(m(a(nd?)?)?)?)?)?\z') {
			return
		}
		if ($line[$i] -match '^(-|--|/)f(i(le?)?)?\z') {
			# In full, as another nearhost.ps1 may call this one. A relative path
			# is from where the process started, as GetFullPath takes it, not
			# from where the script has since gone.
			if ([IO.Path]::GetFullPath($line[$i + 1]) -eq [IO.Path]::GetFullPath($PSCommandPath)) {
				$line | Select-Object -Skip ($i + 2)
			}
			return
		}
	}
}

# Read-IdAndOn reads the arguments after the command as an id and an
# optional --on host, checking the host, and gives both. More than one id
# exits 1 with TooMany.
function Read-IdAndOn([string]$TooMany) {
	$id = ''
	$on = ''
	$i = 0
	while ($i -lt $argv.Count) {
		$a = [string]$argv[$i]
		if ($a -ceq '--on') {
			if ($i + 1 -ge $argv.Count) {
				Exit-Script 1 '--on needs the SSH host the dev server runs on'
			}
			$on = [string]$argv[$i + 1]
			Assert-OnHost $on
			$i += 2
		} else {
			if ($id) {
				Exit-Script 1 $TooMany
			}
			$id = $a
			$i++
		}
	}
	return $id, $on
}

$argv = @($args)
# --remote --args-b64 WORD comes first when --on runs the script on this
# machine, a Windows host, from another: WORD is the requester, the session
# and the arguments, joined by NUL, in base64url, as cmd and PowerShell
# each re-parse a command line, and quote differently. Nothing else may use
# it.
if ($argv.Count -gt 0 -and [string]$argv[0] -ceq '--remote') {
	if (-not $env:SSH_CONNECTION) {
		Exit-Script 1 '--remote is only for the script that --on runs over SSH.'
	}
	$word = ''
	if ($argv.Count -eq 3 -and [string]$argv[1] -ceq '--args-b64') {
		$word = [string]$argv[2]
	}
	$words = @(ConvertFrom-WinWord $word)
	if ($words.Count -lt 2) {
		Exit-Script 1 '--remote needs --args-b64 with the requester, the session and the arguments'
	}
	if ($words[0] -cne 'claude-code' -and $words[0] -cne 'agent') {
		Exit-Script 1 "--remote needs the requester claude-code or agent, not $($words[0])"
	}
	$script:Remote = $true
	$script:RemoteRequester = $words[0]
	$script:RemoteSession = $words[1]
	$argv = @($words | Select-Object -Skip 2)
}
$cmd = ''
if ($argv.Count -gt 0) {
	$cmd = [string]$argv[0]
	$argv = @($argv | Select-Object -Skip 1)
}
$first = ''
if ($argv.Count -gt 0) {
	$first = [string]$argv[0]
}

switch -CaseSensitive ($cmd) {
	'use' {
		if ($argv.Count -ne 1 -or -not $first) {
			Exit-Script 1 'use needs the socket of the Nearhost to use, as a NEARHOST_SOCKET= choice printed it'
		}
		$cf = Get-ChosenFile
		if (-not $cf) {
			Exit-Script 1 "use needs an agent session to remember the choice in, and there is none here: set NEARHOST_SOCKET=$first on each run instead."
		}
		if (-not $script:Curl) {
			Exit-Script 2 'curl is needed to reach Nearhost and is not installed here. Install curl, then run this again.'
		}
		# The choice outlives this directory, so it is kept as an absolute path.
		if (-not (Test-AbsolutePath $first)) {
			$first = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($first)
		}
		if (-not (Invoke-Api -Sock $first -Limit 2 -Arguments @('http://nearhost/v1')) -or $script:Status -ne '200') {
			Exit-Script 2 "Nothing answers on ${first}: run the command again to see the choices."
		}
		$machine = Get-MachineName $script:Body
		$state = Get-StateDirectory
		if (-not (Initialize-PrivateDirectory @($state, (Join-Path $state 'chosen')))) {
			Exit-Script 1 "Could not keep the choice in $(Join-Path $state 'chosen')."
		}
		Write-PrivateFile $cf $first
		Write-Out "Using Nearhost on $machine for the rest of this session."
		Complete-Script 0
	}
	'socket' {
		Find-Socket
		Write-Out $script:Sock
		Write-Out $script:Hello
		Complete-Script 0
	}
	'status' {
		$all = $false
		if ($first -eq '--all') {
			$all = $true
			$argv = @($argv | Select-Object -Skip 1)
		}
		Find-Socket
		if ($all) {
			if (-not (Invoke-Api -Sock $script:Sock -Limit 10 -Arguments @('http://nearhost/v1/projects'))) {
				Exit-Script 2 'Nearhost stopped answering.'
			}
		} else {
			$path = '.'
			if ($argv.Count -gt 0) {
				$path = [string]$argv[0]
			}
			$dir = Get-AbsoluteDirectory $path
			Invoke-PathCall -Url 'http://nearhost/v1/projects' -Limit 10 -Dir $dir
		}
		Write-Out $script:Body
		# 404: no project holds the path, so it is not in Nearhost yet.
		if ($script:Status -ne '200') {
			Complete-Script 1
		}
		Complete-Script 0
	}
	'propose' {
		$web = '0'
		$name = ''
		$i = 0
		while ($i -lt $argv.Count) {
			$a = [string]$argv[$i]
			if ($a -ceq '--web') {
				if ($i + 1 -ge $argv.Count) {
					Exit-Script 1 '--web needs a port'
				}
				$web = [string]$argv[$i + 1]
				$i += 2
			} elseif ($a -ceq '--name') {
				if ($i + 1 -ge $argv.Count) {
					Exit-Script 1 '--name needs a name'
				}
				$name = [string]$argv[$i + 1]
				$i += 2
			} else {
				break
			}
		}
		$port = 0
		if ($web -cnotmatch '^[0-9]+\z' -or -not [int]::TryParse($web, [ref]$port)) {
			Exit-Script 1 "--web must be a port number, not $web"
		}
		$path = '.'
		if ($i -lt $argv.Count) {
			$path = [string]$argv[$i]
		}
		$dir = Get-AbsoluteDirectory $path
		$script:Target = $dir
		Find-Socket
		$fields = [ordered]@{ path = $dir; real = (Get-ResolvedDirectory $dir); web = $port }
		if ($name) {
			$fields['name'] = $name
		}
		if (-not (Invoke-Api -Sock $script:Sock -Limit 10 -Arguments @('-X', 'POST', '-H', 'Content-Type: application/json', '--data-binary', '@-', 'http://nearhost/v1/proposals') -Data (ConvertTo-Body $fields))) {
			Exit-Script 2 'Nearhost stopped answering.'
		}
		Exit-Answer -Add
	}
	'wait' {
		if (-not (Test-Id $first)) {
			Exit-Script 1 'wait needs the id propose printed'
		}
		$script:Follow = $true
		Find-Socket
		if (-not (Invoke-Follow -Limit 60 -Arguments @("http://nearhost/v1/proposals/${first}?wait=50"))) {
			Exit-Script 2 'Nearhost stopped answering: it may have quit.'
		}
		Write-Out $script:Body
		if ($script:Status -ne '200') {
			Complete-Script 1
		}
		switch (Get-Field state $script:Body) {
			'declined' { Complete-Script 6 }
			'expired' { Complete-Script 7 }
			'superseded' { Complete-Script 8 }
		}
		Complete-Script 0
	}
	'doctor' {
		$path = '.'
		if ($first) {
			$path = $first
		}
		$dir = Get-AbsoluteDirectory $path
		$script:Target = $dir
		Find-Socket
		Assert-Capability doctor
		Invoke-PathCall -Url 'http://nearhost/v1/doctor' -Limit 60 -Dir $dir
		Write-Out $script:Body
		if ($script:Status -ne '200') {
			Complete-Script 1
		}
		Complete-Script 0
	}
	'reload' {
		$path = '.'
		if ($first) {
			$path = $first
		}
		$dir = Get-AbsoluteDirectory $path
		$script:Target = $dir
		Find-Socket
		Assert-Capability reload
		$fields = [ordered]@{ path = $dir; real = (Get-ResolvedDirectory $dir) }
		if (-not (Invoke-Api -Sock $script:Sock -Limit 60 -Arguments @('-X', 'POST', '-H', 'Content-Type: application/json', '--data-binary', '@-', 'http://nearhost/v1/projects/reload') -Data (ConvertTo-Body $fields))) {
			Exit-Script 2 'Nearhost stopped answering.'
		}
		# 200 is either applied or declined: the user already refused this change.
		if ($script:Status -eq '200' -and (Get-Field state $script:Body) -eq 'declined') {
			Write-Out $script:Body
			Complete-Script 6
		}
		Exit-Answer
	}
	'passthrough' {
		$port = ''
		$label = ''
		$on = ''
		$i = 0
		while ($i -lt $argv.Count) {
			$a = [string]$argv[$i]
			if ($a -ceq '--label') {
				if ($i + 1 -ge $argv.Count) {
					Exit-Script 1 '--label needs a name'
				}
				$label = [string]$argv[$i + 1]
				$i += 2
			} elseif ($a -ceq '--on') {
				if ($i + 1 -ge $argv.Count) {
					Exit-Script 1 '--on needs the SSH host the dev server runs on'
				}
				$on = [string]$argv[$i + 1]
				Assert-OnHost $on
				$i += 2
			} else {
				if ($port) {
					Exit-Script 1 'passthrough takes one port'
				}
				$port = $a
				$i++
			}
		}
		if ($port -cnotmatch '^[1-9][0-9]*\z') {
			Exit-Script 1 "passthrough needs the server's port, such as: passthrough 3000"
		}
		if ($port.Length -gt 5 -or [int]$port -gt 65535) {
			Exit-Script 1 "port must be between 1 and 65535, not $port"
		}
		if ($on) {
			if ($label) {
				Invoke-On $on @('passthrough', $port, '--label', $label)
			}
			Invoke-On $on @('passthrough', $port)
		}
		Find-Passthrough $port
		$fields = [ordered]@{ port = [int]$port; requester = $script:Requester; session = $script:Session }
		if ($label) {
			$fields['label'] = $label
		}
		Send-WithToken -Url 'http://nearhost/v1/passthroughs' -Fields $fields -TokenFile (Get-TokenFile)
		Exit-HeldBack passthrough
		switch ($script:Status) {
			{ $_ -eq '200' -or $_ -eq '201' } {
				Save-Token
				Write-Body
				if ((Get-Field state $script:Body) -eq 'open') {
					Save-Session
				}
				Complete-Script 0
			}
			'202' {
				Write-Out $script:Body
				Write-ApproveLink
				Save-Session
				Complete-Script 0
			}
			'409' {
				# Nothing on the laptop can ask the user, or the server dropped
				# off. An older Nearhost says it runs as nearhost up.
				if ($script:Body.Contains('has no page or window to ask you in') -or $script:Body.Contains('nearhost up')) {
					Exit-Answer
				}
				if ($script:Body.Contains("isn't connected")) {
					$machine = Get-ShortHostName
					Exit-Script 2 "Nearhost isn't connected to this server. On your laptop, select $machine in Nearhost and press c, then ask again. Or forward it yourself: ssh -N -L ${port}:localhost:$port $machine"
				}
			}
		}
		Write-Out $script:Body
		Complete-Script 1
	}
	'passthrough-wait' {
		$id, $on = Read-IdAndOn 'passthrough-wait takes one id'
		if (-not (Test-Id $id)) {
			Exit-Script 1 'passthrough-wait needs the id passthrough printed'
		}
		if ($on) {
			Invoke-On $on @('passthrough-wait', $id)
		}
		$script:Follow = $true
		Find-Passthrough ''
		if (-not (Invoke-Follow -Limit 60 -Arguments @("http://nearhost/v1/passthroughs/${id}?wait=50"))) {
			Exit-Script 2 'Nearhost stopped answering: it may have quit.'
		}
		if ($script:Status -ne '200') {
			Write-Out $script:Body
			Complete-Script 1
		}
		$state = Get-Field state $script:Body
		if ($state -eq 'open') {
			Save-Token
			Save-Session
		} elseif ($state -eq 'closed') {
			Save-Token
		}
		Write-Body
		if ($state -eq 'declined') {
			Exit-Held passthrough
			# The user's No has no reason. A reason means the user said yes and
			# opening the port failed, which is no answer to stop asking for.
			$reason = Get-Text reason $script:Body
			if ($reason) {
				Exit-Script 1 "Nearhost could not open the port: $reason"
			}
			Complete-Script 6
		}
		if ($state -eq 'expired') {
			Complete-Script 7
		}
		Complete-Script 0
	}
	'passthrough-close' {
		# This runs when a session ends, wherever that was: it must stay quiet,
		# quick and successful.
		$script:Soft = $true
		if ($first -ceq '--win-b64' -and -not $script:Remote) {
			# The closer Close-Session hands a Windows host's line to, in the
			# background: the session and the line, as one word.
			$words = @()
			if ($argv.Count -eq 2) {
				$words = @(ConvertFrom-WinWord ([string]$argv[1]))
			}
			if ($words.Count -eq 2 -and (Test-PlainWord $words[0])) {
				Close-Win $words[0] $words[1]
			}
			Complete-Script 0
		}
		if ($first -ceq '--session') {
			$sid = ''
			if ($argv.Count -gt 1) {
				$sid = [string]$argv[1]
			}
			if (-not (Test-PlainWord $sid)) {
				Complete-Script 0
			}
			if ($script:Remote) {
				# Run by --on from the agent's machine, which keeps the marker:
				# the exit status says whether the close needs trying again.
				# It goes to every Nearhost here, as the passthroughs may be on
				# any; none answering means there is nothing left to close.
				if (Close-All $sid) {
					Complete-Script 0
				}
				Complete-Script 1
			}
			# The session is over, and so is its choice of a Nearhost.
			Remove-Item -LiteralPath (Join-Path (Join-Path (Get-StateDirectory) 'chosen') $sid) -Force -ErrorAction SilentlyContinue
			Close-Session $sid
			Complete-Script 0
		}
		$id, $on = Read-IdAndOn 'passthrough-close takes one id'
		if (-not (Test-Id $id)) {
			Exit-Script 1 'usage: passthrough-close --session <id> | <id> [--on host]'
		}
		if ($on) {
			Invoke-On $on @('passthrough-close', $id)
		}
		$script:Follow = $true
		Find-Socket
		if (-not (Invoke-Follow -Limit 20 -Arguments @('-X', 'DELETE', "http://nearhost/v1/passthroughs/$id"))) {
			Complete-Script 0
		}
		if ($script:Status -ne '204') {
			Write-Out $script:Body
		}
		Complete-Script 0
	}
	'open' {
		$label = ''
		$file = ''
		$i = 0
		while ($i -lt $argv.Count) {
			$a = [string]$argv[$i]
			if ($a -ceq '--label') {
				if ($i + 1 -ge $argv.Count) {
					Exit-Script 1 '--label needs a name'
				}
				$label = [string]$argv[$i + 1]
				$i += 2
			} else {
				if ($file) {
					Exit-Script 1 'open takes one document'
				}
				$file = $a
				$i++
			}
		}
		if (-not $file) {
			Exit-Script 1 "open needs the document's path, such as: open docs/plan.md"
		}
		$item = Get-FileItem $file
		if ($null -eq $item) {
			Exit-Script 1 "$file is not a file here."
		}
		if ((Get-FileKind $file) -eq 'media') {
			Exit-Script 1 "$file is not a document. Use show for images, video and audio."
		}
		# The folder is resolved, as git reports the root that way.
		$fdir = Get-ResolvedDirectory $item.DirectoryName
		$doc = Join-Path $fdir $item.Name
		$script:Document = $doc
		$root = ''
		$git = Get-Command git -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
		if ($git) {
			# The trailing . keeps a root such as C:\ from ending the argument in
			# a backslash, which Windows PowerShell 5.1 passes on badly.
			$top = & $git.Path -C (Join-Path $fdir '.') rev-parse --show-toplevel 2>$null
			if ($LASTEXITCODE -eq 0 -and $top) {
				$root = [string](@($top)[0])
				if ($OnWindows) {
					$root = $root.Replace('/', '\')
				}
			}
		}
		if (-not $root) {
			$root = $fdir
		}
		Find-NearhostFor documents
		$fields = [ordered]@{ path = $doc; root = $root; requester = $script:Requester; session = $script:Session }
		if ($label) {
			$fields['label'] = $label
		}
		Send-WithToken -Url 'http://nearhost/v1/documents' -Fields $fields -TokenFile (Get-TokenFile documents)
		Exit-Show document documents
	}
	'open-wait' {
		if (-not (Test-Id $first)) {
			Exit-Script 1 'open-wait needs the id open printed'
		}
		Wait-Show $first document documents 'the document'
	}
	'show' {
		$words = @(Get-FileArgument)
		if ($words.Count -gt 0 -and [string]$words[0] -ceq 'show') {
			$argv = @($words | Select-Object -Skip 1)
		}
		$files = @()
		$paths = @()
		$title = ''
		$last = ''
		$captioned = $false
		$ended = $false
		$i = 0
		while ($i -lt $argv.Count) {
			$a = [string]$argv[$i]
			$i++
			if ($ended -or -not $a.StartsWith('-', [StringComparison]::Ordinal)) {
				$path = Get-ShowPath $a
				$files += [ordered]@{ path = $path }
				$paths += $path
				$last = $a
				$captioned = $false
			} elseif ($a -ceq '--') {
				$ended = $true
			} elseif ($a -ceq '--title') {
				if ($i -ge $argv.Count) {
					Exit-Script 1 '--title needs the text'
				}
				$title = [string]$argv[$i]
				$i++
			} elseif ($a -ceq '--caption') {
				if ($i -ge $argv.Count) {
					Exit-Script 1 '--caption needs the text'
				}
				if ($files.Count -eq 0) {
					Exit-Script 1 '--caption goes after the file it describes'
				}
				if ($captioned) {
					Exit-Script 1 "$last already has a caption"
				}
				$captioned = $true
				if ([string]$argv[$i]) {
					$files[-1]['caption'] = [string]$argv[$i]
				}
				$i++
			} else {
				Exit-Script 1 "show has no option $a. If it is a file, put ./ before its name."
			}
		}
		if ($files.Count -eq 0) {
			Exit-Script 1 'show needs one or more files, such as: show art/hero.png'
		}
		$script:ShowPaths = $paths
		Find-NearhostFor media
		$fields = [ordered]@{ files = $files; requester = $script:Requester; session = $script:Session }
		if ($title) {
			$fields['title'] = $title
		}
		Send-WithToken -Url 'http://nearhost/v1/media' -Fields $fields -TokenFile (Get-TokenFile media)
		Exit-Show 'document or media' media
	}
	'show-wait' {
		if (-not (Test-Id $first)) {
			Exit-Script 1 'show-wait needs the id show printed'
		}
		Wait-Show $first 'request to show media' media 'the files'
	}
	'notify' {
		$words = @(Get-FileArgument)
		if ($words.Count -gt 0 -and [string]$words[0] -ceq 'notify') {
			$argv = @($words | Select-Object -Skip 1)
		}
		$title = ''
		$given = @{}
		$needs = @{ '--body' = 'the text'; '--link' = 'a URL'; '--priority' = 'low, normal or high'; '--key' = 'a key' }
		$i = 0
		while ($i -lt $argv.Count) {
			$a = [string]$argv[$i]
			if (@($needs.Keys) -ccontains $a) {
				if ($i + 1 -ge $argv.Count) {
					Exit-Script 1 "$a needs $($needs[$a])"
				}
				$given[$a.Substring(2)] = [string]$argv[$i + 1]
				$i += 2
			} elseif ($a.StartsWith('-')) {
				# With no title yet, it may be one that starts with a dash.
				$dashed = ''
				if (-not $title) {
					$dashed = "The title can't start with a dash. "
				}
				Exit-Script 1 "${dashed}usage: notify <title> [--body <text>] [--link <url>] [--priority low|normal|high] [--key <key>]"
			} else {
				if ($title) {
					Exit-Script 1 'notify takes one title'
				}
				$title = $a
				$i++
			}
		}
		if (-not $title) {
			Exit-Script 1 'notify needs a title, such as: notify "Tests passed"'
		}
		Find-Socket
		Assert-Capability notifications
		$fields = [ordered]@{ title = $title; app = (Get-Requester) }
		foreach ($name in 'body', 'link', 'priority', 'key') {
			if ($given[$name]) {
				$fields[$name] = $given[$name]
			}
		}
		# The request goes on stdin, in UTF-8, where curl reads no option or
		# @file from it. Nearhost answers within 10 seconds.
		if (-not (Invoke-Api -Sock $script:Sock -Limit 12 -Arguments @('-X', 'POST', '-H', 'Content-Type: application/json', '--data-binary', '@-', 'http://nearhost/v1/notifications') -Data (ConvertTo-Body $fields))) {
			Exit-Script 2 'Nearhost stopped answering. The notification may have been sent.'
		}
		Exit-Answer
	}
}
Exit-Script 1 'usage: nearhost.ps1 socket | use <socket> | status [--all] [path] | propose [--web N] [--name X] [path] | wait <id> | doctor [path] | reload [path] | passthrough <port> [--label X] [--on host] | passthrough-wait <id> [--on host] | passthrough-close --session <id> | <id> [--on host] | open <path> [--label X] | open-wait <id> | show <file>... [--title X] [--caption X]... | show-wait <id> | notify <title> [--body <text>] [--link <url>] [--priority low|normal|high] [--key <key>]'
