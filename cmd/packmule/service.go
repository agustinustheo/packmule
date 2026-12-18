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
	"time"

	"github.com/agustinustheo/packmule/internal/config"
)

const launchdLabel = "run.packmule.agent"

// Tunable intervals for launchctl bootout/bootstrap waiting. Tests lower them.
var (
	launchdPollInterval   = 250 * time.Millisecond
	launchdBootoutTimeout = 30 * time.Second
	launchdNoticeAfter    = 2 * time.Second
	launchdRetryDelay     = 500 * time.Millisecond
	launchdBootstrapTries = 5
)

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

func qemuArchFor(goarch string) string {
	if goarch == "arm64" {
		return "aarch64"
	}
	return "x86_64"
}

// minimalServicePath builds a minimal, predictable PATH for the background
// packmule agent from the directories of the tools packmule needs plus the OS
// system directories, rather than copying the calling shell's interactive PATH.
func minimalServicePath(cfg *config.Config, exe, goos, goarch string, lookPath func(string) (string, error), stat func(string) (os.FileInfo, error)) string {
	var dirs []string
	seen := map[string]bool{}
	addDir := func(d string) {
		if d == "" || d == "." {
			return
		}
		d = filepath.Clean(d)
		if !filepath.IsAbs(d) || seen[d] {
			return
		}
		seen[d] = true
		dirs = append(dirs, d)
	}
	if exe != "" {
		addDir(filepath.Dir(exe))
	}
	addTool := func(tool string, preferSystem bool) {
		if tool == "" {
			return
		}
		if filepath.IsAbs(tool) {
			addDir(filepath.Dir(tool))
			return
		}
		if preferSystem && stat != nil {
			for _, sysDir := range standardToolDirs(goos) {
				if info, err := stat(filepath.Join(sysDir, tool)); err == nil && !info.IsDir() {
					addDir(sysDir)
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

	limaBin := "limactl"
	if cfg != nil && cfg.Lima.Limactl != "" {
		limaBin = cfg.Lima.Limactl
	}
	addTool(limaBin, false)
	if cfg != nil && len(cfg.GitHub.TokenCommand) > 0 {
		addTool(cfg.GitHub.TokenCommand[0], false)
	} else {
		addTool("gh", false)
	}
	if cfg != nil && len(cfg.Coordinator.TokenCommand) > 0 {
		addTool(cfg.Coordinator.TokenCommand[0], false)
	}
	for _, sysTool := range []string{"ssh", "ssh-keygen", "git"} {
		addTool(sysTool, true)
	}
	if goos == "linux" {
		addTool("qemu-system-"+qemuArchFor(goarch), true)
	}
	for _, sysDir := range standardSystemDirs(goos) {
		addDir(sysDir)
	}
	return strings.Join(dirs, ":")
}

// readServicePath extracts EnvironmentVariables.PATH from a macOS launchd plist
// or Environment=PATH=... from a Linux systemd unit file.
func readServicePath(unitPath, goos string) (string, error) {
	b, err := os.ReadFile(unitPath)
	if err != nil {
		return "", err
	}
	switch goos {
	case "darwin":
		return parsePlistPath(b)
	case "linux":
		return parseSystemdPath(string(b)), nil
	default:
		return "", nil
	}
}

func parsePlistPath(data []byte) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dictDepth := 0
	inEnvDict := false
	envDepth := 0
	lastKey := ""
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "dict":
				dictDepth++
				if !inEnvDict && dictDepth == 2 && lastKey == "EnvironmentVariables" {
					inEnvDict = true
					envDepth = dictDepth
				}
				lastKey = ""
			case "key":
				var k string
				if err := dec.DecodeElement(&k, &t); err != nil {
					return "", err
				}
				lastKey = strings.TrimSpace(k)
			case "string":
				var v string
				if err := dec.DecodeElement(&v, &t); err != nil {
					return "", err
				}
				if inEnvDict && dictDepth == envDepth && lastKey == "PATH" {
					return v, nil
				}
				lastKey = ""
			default:
				lastKey = ""
			}
		case xml.EndElement:
			if t.Name.Local == "dict" {
				if inEnvDict && dictDepth == envDepth {
					inEnvDict = false
				}
				dictDepth--
			}
		}
	}
}

func parseSystemdPath(content string) string {
	inService := false
	found := ""
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inService = strings.EqualFold(line, "[Service]")
			continue
		}
		if !inService {
			continue
		}
		rest, ok := strings.CutPrefix(line, "Environment=")
		if !ok {
			continue
		}
		for _, item := range splitSystemdEnv(strings.TrimSpace(rest)) {
			if val, ok := strings.CutPrefix(item, "PATH="); ok {
				found = val
			}
		}
	}
	return found
}

// splitSystemdEnv splits a systemd Environment= value into KEY=VALUE entries,
// handling quoted values and backslash escapes.
func splitSystemdEnv(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	hasToken := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote {
			if c == '\\' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				continue
			}
			if c == '"' {
				inQuote = false
				continue
			}
			cur.WriteByte(c)
			continue
		}
		switch c {
		case '"':
			inQuote = true
			hasToken = true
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
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + r.Replace(s) + `"`
}

func systemdArg(s string) string {
	if strings.ContainsAny(s, " \t\"'\\") {
		return systemdQuote(s)
	}
	return s
}

func resolveServicePath(flagVal, unitPath, goos, goarch string, cfg *config.Config, exe string, lookPath func(string) (string, error), stat func(string) (os.FileInfo, error)) (string, error) {
	if flagVal == "auto" {
		return minimalServicePath(cfg, exe, goos, goarch, lookPath, stat), nil
	}
	if flagVal != "" {
		if strings.ContainsAny(flagVal, "\r\n\x00") {
			return "", fmt.Errorf("--path must not contain newlines or NUL bytes")
		}
		return flagVal, nil
	}
	if existing, err := readServicePath(unitPath, goos); err == nil && existing != "" {
		return existing, nil
	}
	return minimalServicePath(cfg, exe, goos, goarch, lookPath, stat), nil
}

// checkServicePath inspects an installed service unit's PATH and warns if any
// entry does not exist, is duplicated/unclean, or is not needed by packmule.
func checkServicePath(unitPath, goos, goarch string, cfg *config.Config, exe string, lookPath func(string) (string, error), stat func(string) (os.FileInfo, error), add func(bool, string, ...any), warn func(string, ...any)) {
	if _, err := stat(unitPath); err != nil {
		return
	}
	pathVal, err := readServicePath(unitPath, goos)
	if err != nil {
		warn("service PATH (%s): cannot read PATH: %v", unitPath, err)
		return
	}
	if pathVal == "" {
		warn("service PATH (%s): no PATH set. Run `packmule service install --path auto` to write a minimal PATH", unitPath)
		return
	}
	expected := map[string]bool{}
	for _, d := range strings.Split(minimalServicePath(cfg, exe, goos, goarch, lookPath, stat), ":") {
		if d != "" {
			expected[filepath.Clean(d)] = true
		}
	}
	for _, d := range standardToolDirs(goos) {
		expected[filepath.Clean(d)] = true
	}
	for _, d := range standardSystemDirs(goos) {
		expected[filepath.Clean(d)] = true
	}

	var missing, unneeded, messy []string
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
		info, serr := stat(clean)
		if serr != nil || !info.IsDir() {
			missing = append(missing, entry)
			continue
		}
		if !expected[clean] {
			unneeded = append(unneeded, entry)
		}
	}
	if len(missing) == 0 && len(unneeded) == 0 && len(messy) == 0 {
		add(true, "service PATH (%s): minimal and valid", filepath.Base(unitPath))
		return
	}
	var problems []string
	if len(missing) > 0 {
		problems = append(problems, "missing: "+summarizeList(missing, 4))
	}
	if len(unneeded) > 0 {
		problems = append(problems, "unneeded: "+summarizeList(unneeded, 4))
	}
	if len(messy) > 0 {
		problems = append(problems, "unclean/duplicate: "+summarizeList(messy, 4))
	}
	warn("service PATH (%s) has extra or missing entries (%s). Run `packmule service install --path auto` to replace it with a minimal PATH",
		unitPath, strings.Join(problems, "; "))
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

// bootoutLaunchd unloads the macOS launch agent if loaded and waits until
// launchd finishes tearing it down so a subsequent bootstrap does not race
// with exit and fail with "Input/output error" (exit 5).
func bootoutLaunchd(ctx context.Context, stderr io.Writer, uid, unitPath string, run cmdRunner) error {
	domain := "gui/" + uid
	service := domain + "/" + launchdLabel
	if _, err := run(ctx, "print", service); err != nil {
		return nil // not loaded
	}
	if _, err := run(ctx, "bootout", service); err != nil {
		_, _ = run(ctx, "bootout", domain, unitPath)
	}
	deadline := time.Now().Add(launchdBootoutTimeout)
	noticeAt := time.Now().Add(launchdNoticeAfter)
	notified := false
	for {
		if _, err := run(ctx, "print", service); err != nil {
			return nil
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

// reloadLaunchd unloads any running launch agent, waits for teardown, and
// bootstraps unitPath, retrying brief post-unload exit-5 races.
func reloadLaunchd(ctx context.Context, stderr io.Writer, uid, unitPath string, run cmdRunner) error {
	if err := bootoutLaunchd(ctx, stderr, uid, unitPath, run); err != nil {
		return err
	}
	domain := "gui/" + uid
	var lastOut []byte
	var lastErr error
	for try := 0; try < launchdBootstrapTries; try++ {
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

func writeFileAtomic(path string, body []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp." + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, body, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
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
		svcPath, err := resolveServicePath(*pathFlag, unitPath, runtime.GOOS, runtime.GOARCH, cfg, rawExe, exec.LookPath, os.Stat)
		if err != nil {
			return 2, err
		}
		logPath := filepath.Join(home, "Library", "Logs", "packmule-agent.log")
		var tmpl string
		var data map[string]string
		if runtime.GOOS == "linux" {
			tmpl = systemdUnit
			data = map[string]string{
				"Exe":    systemdArg(exe),
				"Config": systemdArg(cfgPath),
				"Path":   systemdQuote("PATH=" + svcPath),
			}
		} else {
			tmpl = launchdPlist
			data = map[string]string{
				"Exe":    xmlEscape(exe),
				"Config": xmlEscape(cfgPath),
				"Path":   xmlEscape(svcPath),
				"Log":    xmlEscape(logPath),
			}
		}
		body, err := renderServiceTemplate(tmpl, data)
		if err != nil {
			return 1, err
		}
		if err := writeFileAtomic(unitPath, []byte(body), 0o644); err != nil {
			return 1, err
		}
		if runtime.GOOS == "linux" {
			if err := runAll(ctx, a.stderr, [][]string{
				{"systemctl", "--user", "daemon-reload"},
				{"systemctl", "--user", "enable", "--now", "packmule-agent.service"},
			}); err != nil {
				return 1, err
			}
			fmt.Fprintf(a.stdout, "Installed and started %s.\nPATH: %s\nLogs: journalctl --user -u packmule-agent -f\nTo keep it running after you log out: sudo loginctl enable-linger %s\n", unitPath, svcPath, os.Getenv("USER"))
		} else {
			uid := strconv.Itoa(os.Getuid())
			if err := reloadLaunchd(ctx, a.stderr, uid, unitPath, execLaunchctl); err != nil {
				return 1, err
			}
			fmt.Fprintf(a.stdout, "Installed and started %s.\nPATH: %s\nLogs: tail -f %s\n", unitPath, svcPath, logPath)
		}
		return 0, nil
	case "uninstall":
		if len(args) != 1 {
			return 2, fmt.Errorf("usage: packmule service uninstall")
		}
		if runtime.GOOS == "linux" {
			_ = exec.CommandContext(ctx, "systemctl", "--user", "disable", "--now", "packmule-agent.service").Run()
		} else {
			_ = bootoutLaunchd(ctx, a.stderr, strconv.Itoa(os.Getuid()), unitPath, execLaunchctl)
		}
		if err := os.Remove(unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 1, err
		}
		if runtime.GOOS == "linux" {
			_ = exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run()
		}
		fmt.Fprintf(a.stdout, "Removed the agent service. The VMs keep their state; stop them with `packmule down`.\n")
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
