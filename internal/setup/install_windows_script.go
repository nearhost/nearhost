package setup

import (
	"encoding/base64"
	"encoding/binary"
	"strings"
	"unicode/utf16"
)

// windowsKeyInstalled is the last line the Windows install script writes
// to standard output. The default shell of a Windows server flattens a
// command's exit code to 0 or 1, so this line, not the exit code, says the
// key was added.
const windowsKeyInstalled = "nearhost-key-installed"

// installWindowsScript adds the authorized_keys line that replaces
// '{{key}}' to the account's key file on a Windows server, unless that
// exact line is there already.
//
// sshd on Windows reads an administrator's keys from the shared
// administrators_authorized_keys, but only while sshd_config's stock
// "Match Group administrators" block says so; every other account, and an
// administrator once that block is commented out, uses its own
// .ssh\authorized_keys. A config the account cannot read counts as no
// block. The shared file must be writable by SYSTEM and Administrators
// alone, or sshd ignores it, so icacls sets that, by well-known SID so a
// Windows in another language works too.
//
// The file is written whole as UTF-8 without a BOM: Windows PowerShell's
// own file commands write a BOM or UTF-16, which sshd does not read. The
// script runs under Windows PowerShell 5.1, which every Windows 11 has,
// and stays short because the encoded command must fit on a cmd.exe
// command line.
const installWindowsScript = `$ProgressPreference = 'SilentlyContinue'; $ErrorActionPreference = 'Stop'
$k = '{{key}}'
$n = [string][char]10
$a = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if ($a) {
  $a = $false; $m = $false
  try { $c = [IO.File]::ReadAllLines("$env:ProgramData\ssh\sshd_config") } catch { $c = @() }
  foreach ($l in $c) {
    $l = $l.Trim()
    if ($l -match '^Match\s') { $m = $l -match '^Match\s+Group\s+administrators(\s|$)' }
    elseif ($m -and $l -match '^AuthorizedKeysFile[\s=].*administrators_authorized_keys') { $a = $true }
  }
}
if ($a) { $f = "$env:ProgramData\ssh\administrators_authorized_keys" }
else { $d = "$env:USERPROFILE\.ssh"; [void][IO.Directory]::CreateDirectory($d); $f = "$d\authorized_keys" }
$t = ''
if ([IO.File]::Exists($f)) { $t = [IO.File]::ReadAllText($f) }
if (-not (($t -split '\r?\n') -ccontains $k)) {
  if ($t -ne '' -and -not $t.EndsWith($n)) { $t += $n }
  [IO.File]::WriteAllText($f, $t + $k + $n, (New-Object Text.UTF8Encoding $false))
}
if ($a) {
  icacls $f /inheritance:r /grant '*S-1-5-18:F' /grant '*S-1-5-32-544:F' | Out-Null
  if ($LASTEXITCODE) { throw "icacls could not limit $f to SYSTEM and Administrators." }
}
Write-Output '` + windowsKeyInstalled + `'
`

// windowsServer is whether an SSH server's version string is Windows's
// own OpenSSH, such as "SSH-2.0-OpenSSH_for_Windows_9.5".
func windowsServer(serverVersion string) bool {
	return strings.HasPrefix(serverVersion, "SSH-2.0-OpenSSH_for_Windows")
}

// installCommandFor is the command InstallKey runs to add line on a server
// with serverVersion: InstallCommand, which reads the line on its standard
// input, or on Windows the PowerShell script with the line in it, encoded
// so no shell between sshd and PowerShell can change it.
func installCommandFor(serverVersion, line string) string {
	if !windowsServer(serverVersion) {
		return InstallCommand
	}
	script := strings.Replace(installWindowsScript, "'{{key}}'", psQuote(line), 1)
	u := utf16.Encode([]rune(script))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2*i:], c)
	}
	return "powershell -NoProfile -NonInteractive -EncodedCommand " + base64.StdEncoding.EncodeToString(b)
}

// psQuote is s as a PowerShell single-quoted string. PowerShell takes the
// curly single quotes as quotes too, so each of them is doubled as well.
func psQuote(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		b.WriteRune(r)
		switch r {
		case '\'', '‘', '’', '‚', '‛':
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}
