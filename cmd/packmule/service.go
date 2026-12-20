package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/incus"
	"github.com/agustinustheo/packmule/internal/lima"
	"github.com/agustinustheo/packmule/internal/state"
)

const launchdLabel = "run.packmule.agent"

var (
	launchdPollInterval   = 250 * time.Millisecond
	launchdBootoutTimeout = 910 * time.Second
	launchdNoticeAfter    = 2 * time.Second
	launchdRetryDelay     = 500 * time.Millisecond
	launchdBootstrapTries = 5
)

const systemdUnit = `[Unit]
Description=packmule agent: VMs for CI runners and build boxes
After=network-online.target

[Service]
ExecStart={{.Exe}} --config {{.Config}} agent
Restart=on-failure
RestartSec=10
TimeoutStopSec=15min
# With Lima, host agents and QEMU run in this unit's cgroup (with Incus,
# incusd owns the VMs). Stop only the agent, so a restart or upgrade leaves
# running VMs intact.
KillMode=process
Environment={{.Path}}

[Install]
WantedBy=default.target
`

const launchdPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>run.packmule.agent</string>
  <key>ProgramArguments</key>
  <array>
    <string>{{.Exe}}</string>
    <string>--config</string>
    <string>{{.Config}}</string>
    <string>agent</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict><key>PATH</key><string>{{.Path}}</string></dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ExitTimeOut</key><integer>900</integer>
  <key>StandardOutPath</key><string>{{.Log}}</string>
  <key>StandardErrorPath</key><string>{{.Log}}</string>
</dict>
</plist>
`

func renderServiceTemplate(tmpl string, data map[string]string) (string, error) {
	var b strings.Builder
	err := template.Must(template.New("unit").Parse(tmpl)).Execute(&b, data)
	return b.String(), err
}

func serviceUnitPath(home, goos string) (string, error) {
	switch goos {
	case "linux":
		return filepath.Join(home, ".config", "systemd", "user", "packmule-agent.service"), nil
	case "darwin":
		return filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist"), nil
	default:
		return "", fmt.Errorf("services are supported on Linux (systemd) and macOS (launchd), not %s", goos)
	}
}

func standardSystemDirs(goos string) []string {
	if goos == "darwin" {
		return []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"}
	}
	return []string{"/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"}
}

func standardToolDirs(goos string) []string {
	if goos == "darwin" {
		return []string{"/usr/bin", "/bin", "/opt/homebrew/bin", "/usr/local/bin"}
	}
	return []string{"/usr/bin", "/bin", "/usr/local/bin"}
}

func requiredToolDirs(cfg *config.Config, goos, goarch string, lookPath func(string) (string, error), stat func(string) (os.FileInfo, error)) []string {
	var dirs []string
	seen := map[string]bool{}
	addDir := func(d string) {
		if d = filepath.Clean(d); d != "" && d != "." && filepath.IsAbs(d) && !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	addTool := func(tool string) {
		if tool == "" {
			return
		}
		if filepath.IsAbs(tool) {
			addDir(filepath.Dir(tool))
			return
		}
		if strings.ContainsRune(tool, os.PathSeparator) {
			if abs, err := filepath.Abs(tool); err == nil {
				addDir(filepath.Dir(abs))
			}
			return
		}
		if stat != nil {
			for _, d := range standardToolDirs(goos) {
				if info, err := stat(filepath.Join(d, tool)); err == nil && !info.IsDir() {
					addDir(d)
					return
				}
			}
		}
		if lookPath != nil {
			if p, err := lookPath(tool); err == nil && p != "" {
				addDir(filepath.Dir(p))
			}
		}
	}
	if cfg == nil || !cfg.IsIncus() {
		limaBin := "limactl"
		if cfg != nil && cfg.Lima.Limactl != "" {
			limaBin = cfg.Lima.Limactl
		}
		addTool(limaBin)
	} else {
		addTool("incus")
	}
	if cfg != nil && len(cfg.GitHub.TokenCommand) > 0 {
		addTool(cfg.GitHub.TokenCommand[0])
	} else {
		addTool("gh")
	}
	if cfg != nil && len(cfg.Coordinator.TokenCommand) > 0 {
		addTool(cfg.Coordinator.TokenCommand[0])
	}
	for _, t := range []string{"ssh", "ssh-keygen", "git"} {
		addTool(t)
	}
	if goos == "linux" && (cfg == nil || !cfg.IsIncus()) {
		addTool("qemu-system-" + lima.QEMUArch(goarch))
	}
	return dirs
}

func minimalServicePath(cfg *config.Config, exe, goos, goarch string, lookPath func(string) (string, error), stat func(string) (os.FileInfo, error)) string {
	var dirs []string
	seen := map[string]bool{}
	add := func(d string) {
		if d = filepath.Clean(d); d != "" && d != "." && filepath.IsAbs(d) && !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	if exe != "" {
		add(filepath.Dir(exe))
	}
	for _, d := range requiredToolDirs(cfg, goos, goarch, lookPath, stat) {
		add(d)
	}
	for _, d := range standardSystemDirs(goos) {
		add(d)
	}
	return strings.Join(dirs, ":")
}

// readServiceUnit extracts both the executable and PATH from an installed unit.
func readServiceUnit(unitPath, goos string) (exe, path string, err error) {
	b, err := os.ReadFile(unitPath)
	if err != nil {
		return "", "", err
	}
	switch goos {
	case "darwin":
		return parsePlist(b)
	case "linux":
		exe, path = parseSystemd(string(b))
		return exe, path, nil
	default:
		return "", "", nil
	}
}

func readServiceExe(unitPath, goos string) (string, error) {
	exe, _, err := readServiceUnit(unitPath, goos)
	return exe, err
}

func readServicePath(unitPath, goos string) (string, error) {
	_, p, err := readServiceUnit(unitPath, goos)
	return p, err
}

func parseSystemdPath(content string) string {
	_, p := parseSystemd(content)
	return p
}

func parsePlist(data []byte) (exe, path string, err error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dictDepth, envDepth := 0, 0
	inArgs, inEnv := false, false
	lastKey := ""
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return exe, path, nil
		}
		if err != nil {
			return "", "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "dict":
				dictDepth++
				if !inEnv && dictDepth == 2 && lastKey == "EnvironmentVariables" {
					inEnv, envDepth = true, dictDepth
				}
				lastKey = ""
			case "key":
				var k string
				if err := dec.DecodeElement(&k, &t); err != nil {
					return "", "", err
				}
				lastKey = strings.TrimSpace(k)
			case "array":
				if dictDepth == 1 && lastKey == "ProgramArguments" {
					inArgs = true
				}
				lastKey = ""
			case "string":
				var v string
				if err := dec.DecodeElement(&v, &t); err != nil {
					return "", "", err
				}
				if inArgs && exe == "" {
					exe = v
				} else if inEnv && dictDepth == envDepth && lastKey == "PATH" {
					path = v
				}
				lastKey = ""
			default:
				lastKey = ""
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "dict":
				if inEnv && dictDepth == envDepth {
					inEnv = false
				}
				dictDepth--
			case "array":
				inArgs = false
			}
		}
	}
}

func parseSystemd(content string) (exe, path string) {
	inService := false
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' && line[len(line)-1] == ']' {
			inService = strings.EqualFold(line, "[Service]")
			continue
		}
		if !inService {
			continue
		}
		k, rest, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		switch strings.TrimSpace(k) {
		case "ExecStart":
			if toks := splitSystemdEnv(rest); len(toks) > 0 {
				if cmd := strings.TrimLeft(strings.ReplaceAll(toks[0], "%%", "%"), "-@+!:"); cmd != "" {
					exe = cmd
				}
			}
		case "Environment":
			if val, ok := strings.CutPrefix(rest, "PATH="); ok && !strings.ContainsAny(rest, `"'`) {
				parts := strings.Fields(val)
				other := false
				for _, p := range parts[1:] {
					if strings.IndexByte(p, '=') > 0 {
						other = true
						break
					}
				}
				if !other {
					path = strings.ReplaceAll(val, "%%", "%")
					continue
				}
			}
			for _, item := range splitSystemdEnv(rest) {
				if val, ok := strings.CutPrefix(item, "PATH="); ok {
					path = strings.ReplaceAll(val, "%%", "%")
				}
			}
		}
	}
	return exe, path
}

func splitSystemdEnv(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	hasToken := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if quote == '"' && c == '\\' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			} else if c == quote {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote, hasToken = c, true
		case '\\':
			if i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				hasToken = true
			}
		case ' ', '\t':
			if hasToken {
				out = append(out, cur.String())
				cur.Reset()
				hasToken = false
			}
		default:
			cur.WriteByte(c)
			hasToken = true
		}
	}
	if hasToken {
		out = append(out, cur.String())
	}
	return out
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func systemdQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`).Replace(s) + `"`
}

func systemdArg(s string) string {
	if strings.ContainsAny(s, " \t\"'\\") {
		return systemdQuote(s)
	}
	return strings.ReplaceAll(s, `%`, `%%`)
}

func resolveServicePath(flagVal, unitPath, goos, goarch string, cfg *config.Config, exe string, lookPath func(string) (string, error), stat func(string) (os.FileInfo, error)) (string, bool, error) {
	if flagVal == "auto" {
		return minimalServicePath(cfg, exe, goos, goarch, lookPath, stat), false, nil
	}
	if flagVal != "" {
		if strings.ContainsAny(flagVal, "\r\n\x00") {
			return "", false, fmt.Errorf("--path must not contain newlines or NUL bytes")
		}
		return flagVal, false, nil
	}
	if existing, err := readServicePath(unitPath, goos); err == nil && existing != "" {
		return existing, true, nil
	}
	return minimalServicePath(cfg, exe, goos, goarch, lookPath, stat), false, nil
}

func checkServicePath(unitPath, goos, goarch string, cfg *config.Config, exe string, lookPath func(string) (string, error), stat func(string) (os.FileInfo, error), add func(bool, string, ...any), warn func(string, ...any)) {
	if _, err := stat(unitPath); err != nil {
		return
	}
	unitExe, pathVal, err := readServiceUnit(unitPath, goos)
	if err != nil {
		warn("service PATH (%s): cannot read PATH: %v", unitPath, err)
		return
	}
	if pathVal == "" {
		warn("service PATH (%s): no PATH set. Run `packmule service install --path auto` to write a minimal PATH", unitPath)
		return
	}
	reqDirs := requiredToolDirs(cfg, goos, goarch, lookPath, stat)
	expected := map[string]bool{}
	for _, d := range append(append(append([]string{}, reqDirs...), standardToolDirs(goos)...), standardSystemDirs(goos)...) {
		expected[filepath.Clean(d)] = true
	}
	if exe != "" {
		expected[filepath.Clean(filepath.Dir(exe))] = true
	}
	if unitExe != "" {
		expected[filepath.Clean(filepath.Dir(unitExe))] = true
	}

	var missing, missingRequired, unneeded, messy []string
	seen := map[string]bool{}
	for _, entry := range strings.Split(pathVal, ":") {
		if entry == "" {
			messy = append(messy, "(empty entry)")
			continue
		}
		clean := filepath.Clean(entry)
		if clean != entry {
			messy = append(messy, entry)
		}
		if seen[clean] {
			messy = append(messy, entry+" (duplicate)")
			continue
		}
		seen[clean] = true
		if info, serr := stat(clean); serr != nil || !info.IsDir() {
			missing = append(missing, entry)
		} else if !expected[clean] {
			unneeded = append(unneeded, entry)
		}
	}
	reqSeen := map[string]bool{}
	for _, d := range append(append([]string{}, reqDirs...), "/usr/bin", "/bin") {
		clean := filepath.Clean(d)
		if !reqSeen[clean] && !seen[clean] {
			reqSeen[clean] = true
			if info, serr := stat(clean); serr == nil && info.IsDir() {
				missingRequired = append(missingRequired, clean)
			}
		}
	}
	if len(missing)+len(missingRequired)+len(unneeded)+len(messy) == 0 {
		add(true, "service PATH (%s): minimal and valid", filepath.Base(unitPath))
		return
	}
	var problems []string
	for _, grp := range []struct {
		label string
		items []string
	}{{"does not exist", missing}, {"missing required", missingRequired}, {"unneeded", unneeded}, {"unclean/duplicate", messy}} {
		if len(grp.items) > 0 {
			problems = append(problems, grp.label+": "+summarizeList(grp.items, 4))
		}
	}
	warn("service PATH (%s) has extra or missing entries (%s). Run `packmule service install --path auto` to replace it with a minimal PATH", unitPath, strings.Join(problems, "; "))
}

func summarizeList(items []string, limit int) string {
	if len(items) <= limit {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(items[:limit], ", "), len(items)-limit)
}

type cmdRunner func(ctx context.Context, args ...string) ([]byte, error)

func execLaunchctl(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "launchctl", args...).CombinedOutput()
}

func bootoutLaunchd(ctx context.Context, stderr io.Writer, uid, unitPath string, run cmdRunner) error {
	domain := "gui/" + uid
	service := domain + "/" + launchdLabel
	if _, err := run(ctx, "print", service); err != nil {
		return ctx.Err()
	}
	if _, err := run(ctx, "bootout", service); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, _ = run(ctx, "bootout", domain, unitPath)
	}
	deadline, noticeAt, notified := time.Now().Add(launchdBootoutTimeout), time.Now().Add(launchdNoticeAfter), false
	for {
		if _, err := run(ctx, "print", service); err != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("previous agent is still stopping after %s (a VM action may be in progress); wait for it to finish and rerun `packmule service install`", launchdBootoutTimeout)
		}
		if !notified && time.Now().After(noticeAt) {
			fmt.Fprintln(stderr, "packmule: waiting for the previous agent to stop...")
			notified = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(launchdPollInterval):
		}
	}
}

func reloadLaunchd(ctx context.Context, stderr io.Writer, uid, unitPath string, run cmdRunner) error {
	if err := bootoutLaunchd(ctx, stderr, uid, unitPath, run); err != nil {
		return err
	}
	domain := "gui/" + uid
	var lastOut []byte
	var lastErr error
	for try := range launchdBootstrapTries {
		out, err := run(ctx, "bootstrap", domain, unitPath)
		if err == nil {
			return nil
		}
		lastOut, lastErr = out, err
		if !isTransientBootstrapErr(out, err) || try == launchdBootstrapTries-1 {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(launchdRetryDelay):
		}
	}
	if len(bytes.TrimSpace(lastOut)) > 0 {
		fmt.Fprintf(stderr, "%s\n", bytes.TrimSpace(lastOut))
	}
	return fmt.Errorf("launchctl bootstrap %s %s failed: %w", domain, unitPath, lastErr)
}

func isTransientBootstrapErr(out []byte, err error) bool {
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 5 {
		return true
	}
	msg := strings.ToLower(string(out) + " " + err.Error())
	return strings.Contains(msg, "input/output error") || strings.Contains(msg, "bootstrap failed: 5")
}

func (a *app) cmdService(ctx context.Context, args []string) (int, error) {
	if len(args) == 0 {
		return 2, fmt.Errorf("usage: packmule service install [--path PATH|auto] | uninstall | status")
	}
	home, _ := os.UserHomeDir()
	unitPath, err := serviceUnitPath(home, runtime.GOOS)
	if err != nil {
		return 1, err
	}
	switch args[0] {
	case "install":
		fs := newFlags("service install", "service install [--path PATH|auto]")
		pathFlag := fs.String("path", "", "PATH for the agent service (\"auto\" builds a minimal PATH; default keeps an existing service PATH or builds a minimal one)")
		if ok, code := parseFlags(fs, args[1:]); !ok {
			return code, nil
		}
		if len(fs.Args()) > 0 {
			return 2, fmt.Errorf("usage: packmule service install [--path PATH|auto]")
		}
		cfg, err := config.Load(a.configPath)
		if err != nil {
			return 1, fmt.Errorf("fix the config before installing the service: %w", err)
		}
		rawExe, err := os.Executable()
		if err != nil {
			return 1, err
		}
		exe, _ := filepath.EvalSymlinks(rawExe)
		if exe == "" {
			exe = rawExe
		}
		cfgPath, _ := filepath.Abs(a.configPath)
		svcPath, kept, err := resolveServicePath(*pathFlag, unitPath, runtime.GOOS, runtime.GOARCH, cfg, rawExe, exec.LookPath, os.Stat)
		if err != nil {
			return 2, err
		}
		logPath := filepath.Join(home, "Library", "Logs", "packmule-agent.log")
		tmpl, data := launchdPlist, map[string]string{"Exe": xmlEscape(exe), "Config": xmlEscape(cfgPath), "Path": xmlEscape(svcPath), "Log": xmlEscape(logPath)}
		if runtime.GOOS == "linux" {
			tmpl, data = systemdUnit, map[string]string{"Exe": systemdArg(exe), "Config": systemdArg(cfgPath), "Path": systemdQuote("PATH=" + svcPath)}
		}
		body, err := renderServiceTemplate(tmpl, data)
		if err != nil {
			return 1, err
		}
		if err := state.WriteAtomic(unitPath, []byte(body), 0o644); err != nil {
			return 1, err
		}
		if runtime.GOOS == "linux" {
			if err := runAll(ctx, a.stderr, [][]string{{"systemctl", "--user", "daemon-reload"}, {"systemctl", "--user", "enable", "--now", "packmule-agent.service"}}); err != nil {
				return 1, err
			}
			fmt.Fprintf(a.stdout, "Installed and started %s.\nPATH: %s\nLogs: journalctl --user -u packmule-agent -f\nTo keep it running after you log out: sudo loginctl enable-linger %s\n", unitPath, svcPath, os.Getenv("USER"))
			if cfg.IsIncus() {
				if h := incus.NewAccessProbe(incusFor(cfg, io.Discard).SocketPath()).ManagerHint(ctx); h != "" {
					fmt.Fprintf(a.stderr, "warning: %s\n", h)
				}
			}
		} else {
			if err := reloadLaunchd(ctx, a.stderr, strconv.Itoa(os.Getuid()), unitPath, execLaunchctl); err != nil {
				return 1, err
			}
			fmt.Fprintf(a.stdout, "Installed and started %s.\nPATH: %s\nLogs: tail -f %s\n", unitPath, svcPath, logPath)
		}
		if kept {
			checkServicePath(unitPath, runtime.GOOS, runtime.GOARCH, cfg, rawExe, exec.LookPath, os.Stat,
				func(bool, string, ...any) {}, func(f string, v ...any) { fmt.Fprintf(a.stderr, "note: "+f+"\n", v...) })
		}
		return 0, nil
	case "uninstall":
		if len(args) != 1 {
			return 2, fmt.Errorf("usage: packmule service uninstall")
		}
		if runtime.GOOS == "linux" {
			_ = exec.CommandContext(ctx, "systemctl", "--user", "disable", "--now", "packmule-agent.service").Run()
		} else if err := bootoutLaunchd(ctx, a.stderr, strconv.Itoa(os.Getuid()), unitPath, execLaunchctl); err != nil {
			return 1, err
		}
		if err := os.Remove(unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 1, err
		}
		if runtime.GOOS == "linux" {
			_ = exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run()
		}
		fmt.Fprintln(a.stdout, "Removed the agent service. The VMs keep their state; stop them with `packmule down`.")
		return 0, nil
	case "status":
		if len(args) != 1 {
			return 2, fmt.Errorf("usage: packmule service status")
		}
		if _, err := os.Stat(unitPath); err != nil {
			fmt.Fprintf(a.stdout, "The agent service is not installed (%s).\n", unitPath)
			return 0, nil
		}
		if runtime.GOOS == "linux" {
			return execPassthrough(ctx, "systemctl", []string{"--user", "status", "--no-pager", "packmule-agent.service"})
		}
		return execPassthrough(ctx, "launchctl", []string{"print", "gui/" + strconv.Itoa(os.Getuid()) + "/" + launchdLabel})
	default:
		return 2, fmt.Errorf("usage: packmule service install [--path PATH|auto] | uninstall | status")
	}
}
