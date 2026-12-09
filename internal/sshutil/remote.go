package sshutil

import (
	"encoding/base64"
	"strings"
	"unicode/utf16"

	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/shellquote"
)

// remoteShell renders the scripts a phase runs on one kind of host (script.go has the
// step protocol). POSIX hosts get sh scripts; Windows hosts (whose OpenSSH lands in
// PowerShell or cmd.exe) get PowerShell scripts.
type remoteShell interface {
	// command is the remote command line that runs a script sent on stdin (script
	// turns the script into those bytes).
	command() string
	script(src string) []byte
	// probe finds syred ("found:<path>" or "missing:<path to install to>", and
	// "managed:<path>", where the hub installs its own copy) and runs p's steps
	// against a found one. The POSIX probe also reports the OS and architecture (the
	// first connection's question); the Windows one does too, for a host the POSIX
	// probe found to be Windows.
	probe(p probeSpec) string
	// setup moves a copied syred into place and readies the daemon (setupSpec).
	setup(s setupSpec) string
	// scpPath is the scp destination for a new copy of exePath (next to it, ".new").
	scpPath(exePath string) string
}

// probeSpec is what a probe does besides finding syred.
type probeSpec struct {
	// mkdir creates the directory of the managed copy (bootstrap may copy into it).
	mkdir bool
	// steps run, in order, against the found syred (none when it is missing).
	steps []probeStep
}

// probeStep is one probe step: syred with args, or (stepHash) the binary's SHA-256.
type probeStep struct {
	step scriptStep
	args []string
}

// setupSpec is what the setup script does, in this order.
type setupSpec struct {
	exe string
	// copied: a new copy waits at exe+".new" and is moved into place first.
	copied bool
	// runFlags name the daemon (`syred id` and `syred install` take them).
	runFlags []string
	// hubKey is the hub's public key to allow (`syred hub-key add`, the key on its
	// stdin); hubID its id. Empty: no hub key step.
	hubKey, hubID string
	installArgs   []string
	// startWait (Windows) starts the task and waits for the daemon after install.
	startWait []string
}

// posixShell targets Linux and macOS. syred is the hub-managed copy in ~/.local/bin when
// there is one (as on Windows), else one on PATH: an older syred on PATH would otherwise
// be found again, and re-copied, on every bootstrap, and status and uninstall would run it.
type posixShell struct{}

const posixUserBin = "$HOME/.local/bin/syred"

// command runs the script with sh reading it from stdin. The script is one brace group
// with stdin from /dev/null: sh reads all of it before running any of it, so no
// command it runs can read the script's own remaining lines.
func (posixShell) command() string { return "sh -s" }

func (posixShell) script(src string) []byte { return []byte(src) }

// posixScript builds a POSIX script of steps.
type posixScript struct{ b strings.Builder }

func newPOSIXScript() *posixScript {
	s := &posixScript{}
	s.b.WriteString("{\n")
	return s
}

func (s *posixScript) line(l string) { s.b.WriteString(l + "\n") }

// begin and end print a step's markers; end takes the exit code from $rc.
func (s *posixScript) begin(n scriptStep) { s.line(`printf '\n` + markerBegin + string(n) + `\n'`) }
func (s *posixScript) end(n scriptStep)   { s.line(`printf '\n` + markerEnd + string(n) + ` %s\n' "$rc"`) }

// step runs cmd as step n; fatal ends the script when it fails.
func (s *posixScript) step(n scriptStep, cmd string, fatal bool) {
	s.begin(n)
	s.line("{ " + cmd + "\n} 2>&1")
	s.line("rc=$?")
	s.end(n)
	if fatal {
		s.line(`[ "$rc" -eq 0 ] || exit 0`)
	}
}

func (s *posixScript) String() string { return s.b.String() + "} </dev/null\n" }

func posixWords(exe string, args []string) string {
	words := append(make([]string, 0, len(args)+1), exe)
	for _, a := range args {
		words = append(words, shellquote.POSIXWord(a))
	}
	return strings.Join(words, " ")
}

func (posixShell) probe(p probeSpec) string {
	s := newPOSIXScript()
	s.step(stepUname, "uname -s && uname -m", true)
	// A Git Bash / MSYS sh on Windows: the hub asks PowerShell instead.
	s.line(`case "$(uname -s)" in MINGW*|MSYS*|CYGWIN*|Windows*) exit 0 ;; esac`)
	if p.mkdir {
		s.line(`mkdir -p "$HOME/.local/bin" 2>/dev/null`)
	}
	s.line(`if [ -x "` + posixUserBin + `" ]; then P="` + posixUserBin + `"; F=found; elif P=$(command -v syred); then F=found; else P="` + posixUserBin + `"; F=missing; fi`)
	s.step(stepFind, `printf '%s:%s\nmanaged:%s\n' "$F" "$P" "`+posixUserBin+`"`, true)
	s.line(`[ "$F" = found ] || exit 0`)
	for _, st := range p.steps {
		if st.step == stepHash {
			s.step(st.step, `if command -v sha256sum >/dev/null 2>&1; then sha256sum -- "$P"; else shasum -a 256 -- "$P"; fi`, false)
			continue
		}
		s.step(st.step, posixWords(`"$P"`, st.args), false)
	}
	return s.String()
}

// setup moves a new copy in by renaming it over the old one (a running daemon keeps its
// inode; writing into a running binary would fail with ETXTBSY), then runs syred's own
// steps. The worker id `syred id` prints goes to `hub-key add --worker`.
func (posixShell) setup(sp setupSpec) string {
	s := newPOSIXScript()
	x := shellquote.POSIXWord(sp.exe)
	if sp.copied {
		n := shellquote.POSIXWord(sp.exe + ".new")
		s.step(stepFinishCopy, "chmod +x "+n+" && mv -f "+n+" "+x, true)
	}
	s.begin(stepID)
	s.line(`O=$(` + posixWords(x, append([]string{"id"}, sp.runFlags...)) + ` 2>&1)`)
	s.line("rc=$?")
	s.line(`printf '%s\n' "$O"`)
	s.end(stepID)
	s.line(`[ "$rc" -eq 0 ] || exit 0`)
	s.line(`W=$(printf '%s\n' "$O" | sed -n 's/^[[:space:]]*\([0-9a-fA-F]\{8\}-[0-9a-fA-F]\{4\}-[0-9a-fA-F]\{4\}-[0-9a-fA-F]\{4\}-[0-9a-fA-F]\{12\}\)[[:space:]]*$/\1/p' | head -n 1 | tr 'A-F' 'a-f')`)
	s.line(`[ -n "$W" ] || exit 0`)
	s.step(stepHooks, posixWords(x, []string{"install-hooks"}), false)
	if sp.hubKey != "" {
		s.step(stepHubKey, "printf '%s\\n' "+shellquote.POSIX(sp.hubKey)+" | "+posixWords(x, []string{"hub-key", "add", "--hub", sp.hubID, "--worker"})+` "$W"`, true)
	}
	s.step(stepInstall, posixWords(x, sp.installArgs), true)
	return s.String()
}

// nohupStart writes the detached daemon's config (cfg, a here-document on the whole
// command list, whose cat reads it) and starts it.
func (posixShell) nohupStart(exe, base string, cfg []byte) string {
	s := newPOSIXScript()
	s.step(stepNohupConfig, "{ "+install.WriteNohupConfigCmd(base)+"; } <<'SYRE_NOHUP_CONFIG'\n"+strings.TrimRight(string(cfg), "\n")+"\nSYRE_NOHUP_CONFIG", true)
	s.step(stepNohupStart, install.NohupStartCmd(exe, base), true)
	return s.String()
}

// scpPath is relative to the home directory, where the managed copy lives.
func (posixShell) scpPath(string) string { return "~/.local/bin/syred.new" }

// windowsShell targets Windows with OpenSSH. syred.exe lives in
// %LOCALAPPDATA%\Programs\syred unless one is already on PATH.
type windowsShell struct{}

// encodePS wraps a PowerShell script as a command line both cmd.exe and PowerShell run.
func encodePS(script string) string {
	// Without this, Windows PowerShell writes progress records ("Preparing modules for
	// first use") to a redirected stderr as CLIXML, burying real error messages.
	u := utf16.Encode([]rune(psPrelude + script))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		b[2*i] = byte(c)
		b[2*i+1] = byte(c >> 8)
	}
	return "powershell -NoProfile -NonInteractive -EncodedCommand " + base64.StdEncoding.EncodeToString(b)
}

const psPrelude = "$ProgressPreference = 'SilentlyContinue'\n"

// psLoader runs the script on stdin, base64 of its UTF-8 (the console's code page would
// mangle anything else, and cmd.exe caps a command line at 8191 characters).
const psLoader = `$s = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String([Console]::In.ReadToEnd().Trim()))
& ([scriptblock]::Create($s))`

func (windowsShell) command() string { return encodePS(psLoader) }

func (windowsShell) script(src string) []byte {
	return []byte(base64.StdEncoding.EncodeToString([]byte(src)) + "\n")
}

// decodeWindowsScript returns the script windowsShell.script encoded.
func decodeWindowsScript(stdin []byte) (string, bool) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(stdin)))
	return string(b), err == nil
}

// decodePS returns the script inside an encodePS command line, if it is one (without
// the prelude encodePS adds).
func decodePS(cmd string) (string, bool) {
	const prefix = "powershell -NoProfile -NonInteractive -EncodedCommand "
	if !strings.HasPrefix(cmd, prefix) {
		return "", false
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(cmd, prefix))
	if err != nil || len(b)%2 != 0 {
		return "", false
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
	}
	return strings.TrimPrefix(string(utf16.Decode(u)), psPrelude), true
}

// psStepFunc runs a step: its markers and output go straight to stdout, its exit code
// (a native command's, or 1 for an exception) is the function's value, and its output
// stays in $global:SyreOut.
const psStepFunc = `function Step([string]$n, [scriptblock]$b) {
  [Console]::Out.WriteLine('')
  [Console]::Out.WriteLine('` + markerBegin + `' + $n)
  $global:LASTEXITCODE = 0
  $c = 0
  try { $o = & $b 2>&1 | Out-String; if ($LASTEXITCODE) { $c = $LASTEXITCODE } } catch { $o = $_ | Out-String; $c = 1 }
  [Console]::Out.WriteLine($o.TrimEnd())
  [Console]::Out.WriteLine('` + markerEnd + `' + $n + ' ' + $c)
  $global:SyreOut = $o
  $c
}
`

// psScript builds a PowerShell script of steps.
type psScript struct{ b strings.Builder }

func newPSScript() *psScript {
	s := &psScript{}
	s.b.WriteString(psStepFunc)
	return s
}

func (s *psScript) line(l string) { s.b.WriteString(l + "\n") }

// step runs body as step n; fatal ends the script when it fails.
func (s *psScript) step(n scriptStep, body string, fatal bool) {
	call := "Step '" + string(n) + "' {\n" + body + "\n}"
	if fatal {
		s.line("if ((" + call + ") -ne 0) { return }")
		return
	}
	s.line(call + " | Out-Null")
}

func (s *psScript) String() string { return s.b.String() }

func psWords(exe string, args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellquote.PowerShell(a)
	}
	return strings.TrimSpace("& " + exe + " " + strings.Join(quoted, " "))
}

func (windowsShell) probe(p probeSpec) string {
	s := newPSScript()
	s.step(stepWinArch, `[Environment]::OSVersion.Platform; $env:PROCESSOR_ARCHITECTURE`, true)
	s.line(`$m = Join-Path $env:LOCALAPPDATA 'Programs\syred\syred.exe'`)
	if p.mkdir {
		s.line(`New-Item -ItemType Directory -Force -Path (Split-Path -Parent $m) -ErrorAction SilentlyContinue | Out-Null`)
	}
	s.line(`if (Test-Path -LiteralPath $m) { $p = $m; $f = 'found' } elseif ($c = Get-Command syred.exe -ErrorAction SilentlyContinue) { $p = $c.Source; $f = 'found' } else { $p = $m; $f = 'missing' }`)
	s.step(stepFind, `"$($f):$p"; "managed:$m"`, true)
	s.line(`if ($f -ne 'found') { return }`)
	for _, st := range p.steps {
		if st.step == stepHash {
			s.step(st.step, `(Get-FileHash -Algorithm SHA256 -LiteralPath $p).Hash`, false)
			continue
		}
		s.step(st.step, psWords("$p", st.args), false)
	}
	return s.String()
}

// setup moves a new copy into place: a running exe cannot be overwritten on Windows but
// can be renamed, so the old one is moved aside first, to a name of its own
// (<exe>.old-<id>, as atomicfile.ReplaceExecutable does): an older aside copy that
// still runs must not stand in the way. Aside copies nothing runs any more are removed.
// Then syred's own steps; the worker id `syred id` prints goes to `hub-key add
// --worker`, the hub key on its stdin.
func (windowsShell) setup(sp setupSpec) string {
	s := newPSScript()
	x := shellquote.PowerShell(sp.exe)
	s.line("$x = " + x)
	if sp.copied {
		s.step(stepFinishCopy, `Get-ChildItem -LiteralPath (Split-Path -Parent $x) -File -ErrorAction SilentlyContinue |
  Where-Object { $_.Name -like ((Split-Path -Leaf $x) + '.old-*') } |
  Remove-Item -Force -ErrorAction SilentlyContinue
if (Test-Path -LiteralPath $x) { Move-Item -LiteralPath $x -Destination ("$x.old-" + [guid]::NewGuid().ToString('N').Substring(0, 12)) -ErrorAction Stop }
Move-Item -LiteralPath "$x.new" -Destination $x -Force -ErrorAction Stop`, true)
	}
	s.step(stepID, psWords("$x", append([]string{"id"}, sp.runFlags...)), true)
	s.line(`$w = [regex]::Match($global:SyreOut, '(?m)^\s*([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\s*$').Groups[1].Value.ToLower()`)
	s.line(`if (-not $w) { return }`)
	s.step(stepHooks, psWords("$x", []string{"install-hooks"}), false)
	if sp.hubKey != "" {
		s.step(stepHubKey, shellquote.PowerShell(sp.hubKey)+" | "+psWords("$x", []string{"hub-key", "add", "--hub", sp.hubID, "--worker"})+" $w", true)
	}
	s.step(stepInstall, psWords("$x", sp.installArgs), true)
	if len(sp.startWait) > 0 {
		s.step(stepStartWait, psWords("$x", sp.startWait), false)
	}
	return s.String()
}

// scpPath turns C:\Users\me\x.exe into /C:/Users/me/x.exe.new, the form Windows
// OpenSSH's SFTP server accepts for an absolute path.
func (windowsShell) scpPath(exePath string) string {
	p := strings.ReplaceAll(exePath+".new", `\`, "/")
	if len(p) >= 2 && p[1] == ':' {
		p = "/" + p
	}
	return p
}

// parseWindowsArch parses the winarch step's output ("Win32NT", "AMD64").
func parseWindowsArch(out string) (arch string, ok bool) {
	var lines []string
	for _, l := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) < 2 || !strings.EqualFold(lines[0], "Win32NT") {
		return "", false
	}
	switch strings.ToUpper(lines[1]) {
	case "AMD64", "X64":
		return "amd64", true
	case "ARM64":
		return "arm64", true
	case "X86":
		return "386", true
	}
	return strings.ToLower(lines[1]), true
}
