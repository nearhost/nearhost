package setup

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runInstallScript runs the Windows install command for line with
// Windows PowerShell, with ProgramData and USERPROFILE pointed at the
// test's own folders, and returns its standard output.
func runInstallScript(t *testing.T, programData, profile, line string) string {
	t.Helper()
	args := strings.Fields(installCommandFor(windowsVersion, line))
	cmd := exec.Command(args[0], args[1:]...)
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !strings.EqualFold(name, "ProgramData") && !strings.EqualFold(name, "USERPROFILE") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "ProgramData="+programData, "USERPROFILE="+profile)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the script failed: %v\n%s", err, stderr.String())
	}
	return string(out)
}

// elevated is whether this test runs as an elevated administrator, which
// is what the script asks before it uses the shared admin key file.
func elevated(t *testing.T) bool {
	t.Helper()
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command",
		"([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out)) == "True"
}

// fileACL is path's owner, whether its ACL is cut off from inheritance,
// and its access rules, by SID, sorted.
func fileACL(t *testing.T, path string) string {
	t.Helper()
	script := "$a = Get-Acl -LiteralPath '" + strings.ReplaceAll(path, "'", "''") + "'\n" +
		"$sid = [Security.Principal.SecurityIdentifier]\n" +
		"'owner ' + $a.GetOwner($sid).Value + ' protected ' + $a.AreAccessRulesProtected\n" +
		"$a.GetAccessRules($true, $true, $sid) | ForEach-Object { $_.IdentityReference.Value + ' ' + $_.AccessControlType + ' ' + $_.FileSystemRights + ' ' + $_.IsInherited } | Sort-Object"
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(strings.TrimSpace(string(out)), "\r\n", "\n")
}

func TestInstallScriptPicksTheKeyFile(t *testing.T) {
	if _, err := exec.LookPath("powershell"); err != nil {
		t.Skip("no Windows PowerShell")
	}
	admin := elevated(t)
	const stock = "AuthorizedKeysFile\t.ssh/authorized_keys\r\n\r\n" +
		"Match Group administrators\r\n       AuthorizedKeysFile __PROGRAMDATA__/ssh/administrators_authorized_keys\r\n"
	cases := []struct {
		name, config string
		adminFile    bool
	}{
		{"no sshd_config", "", false},
		{"the stock block", stock, admin},
		{"the block commented out", "AuthorizedKeysFile\t.ssh/authorized_keys\r\n#Match Group administrators\r\n#       AuthorizedKeysFile __PROGRAMDATA__/ssh/administrators_authorized_keys\r\n", false},
		{"the block naming the user's file", "Match Group administrators\n  AuthorizedKeysFile .ssh/authorized_keys\n", false},
		{"another block naming the admin file", "Match User someone\n  AuthorizedKeysFile __PROGRAMDATA__/ssh/administrators_authorized_keys\nMatch Group administrators\n  PasswordAuthentication no\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			programData, profile := t.TempDir(), t.TempDir()
			if err := os.MkdirAll(filepath.Join(programData, "ssh"), 0o755); err != nil {
				t.Fatal(err)
			}
			if c.config != "" {
				if err := os.WriteFile(filepath.Join(programData, "ssh", "sshd_config"), []byte(c.config), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			line := publicLine(t)
			for range 2 {
				out := strings.Fields(runInstallScript(t, programData, profile, line))
				if len(out) == 0 || out[len(out)-1] != "nearhost-key-installed" {
					t.Fatalf("stdout %q", out)
				}
			}
			adminPath := filepath.Join(programData, "ssh", "administrators_authorized_keys")
			userPath := filepath.Join(profile, ".ssh", "authorized_keys")
			want, other := userPath, adminPath
			if c.adminFile {
				want, other = adminPath, userPath
			}
			if got, err := os.ReadFile(want); err != nil || string(got) != line+"\n" {
				t.Errorf("%s = %q (%v), want the key once", want, got, err)
			}
			if _, err := os.Stat(other); !os.IsNotExist(err) {
				t.Errorf("%s was written too: %v", other, err)
			}
			if c.adminFile {
				// sshd takes the shared file only if SYSTEM and
				// Administrators alone may use it.
				want := "owner S-1-5-32-544 protected True\nS-1-5-18 Allow FullControl False\nS-1-5-32-544 Allow FullControl False"
				if got := fileACL(t, adminPath); got != want {
					t.Errorf("%s ACL:\n%s\nwant:\n%s", adminPath, got, want)
				}
			}
		})
	}
}

func TestInstallScriptKeepsTheKeysThereAre(t *testing.T) {
	if _, err := exec.LookPath("powershell"); err != nil {
		t.Skip("no Windows PowerShell")
	}
	programData, profile := t.TempDir(), t.TempDir()
	dir := filepath.Join(profile, ".ssh")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A BOM and no newline at the end, as Notepad might leave it.
	if err := os.WriteFile(filepath.Join(dir, "authorized_keys"), []byte("\uFEFFssh-ed25519 AAAAold other@host"), 0o600); err != nil {
		t.Fatal(err)
	}
	line := publicLine(t)
	runInstallScript(t, programData, profile, line)
	got, err := os.ReadFile(filepath.Join(dir, "authorized_keys"))
	if want := "ssh-ed25519 AAAAold other@host\n" + line + "\n"; err != nil || string(got) != want {
		t.Errorf("authorized_keys = %q (%v), want %q", got, err, want)
	}
}
