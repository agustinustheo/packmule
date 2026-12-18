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
	launchdBootoutTimeout = 910 * time.Second // matches plist ExitTimeOut (900s) + margin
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

// requiredToolDirs returns the deduplicated directories containing the external
// tools packmule invokes via PATH. Bare command names check standardToolDirs
// first (so non-login SSH finds Homebrew binaries and interactive shell shims
// do not override standard installs) and fall back to lookPath for custom
// locations.
func requiredToolDirs(cfg *config.Config, goos, goarch string, lookPath func(string) (string, error), stat func(string) (os.FileInfo, error)) []string {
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

	if cfg == nil || !cfg.IsIncus() {
		limaBin := "limactl"
		if cfg != nil && cfg.Lima.Limactl != "" {
			limaBin = cfg.Lima.Limactl
		}
		addTool(limaBin)
	}
	if cfg != nil && len(cfg.GitHub.TokenCommand) > 0 {
		addTool(cfg.GitHub.TokenCommand[0])
	} else {
		addTool("gh")
	}
	if cfg != nil && len(cfg.Coordinator.TokenCommand) > 0 {
		addTool(cfg.Coordinator.TokenCommand[0])
	}
	for _, sysTool := range []string{"ssh", "ssh-keygen", "git"} {
		addTool(sysTool)
	}
	if goos == "linux" && (cfg == nil || !cfg.IsIncus()) {
		addTool("qemu-system-" + qemuArchFor(goarch))
	}
	return dirs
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
	for _, d := range requiredToolDirs(cfg, goos, goarch, lookPath, stat) {
		addDir(d)
	}
	for _, sysDir := range standardSystemDirs(goos) {
		addDir(sysDir)
	}
	return strings.Join(dirs, ":")
}

// readServiceExe extracts the packmule executable path from an installed macOS
// launchd plist (ProgramArguments[0]) or Linux systemd unit (ExecStart).
func readServiceExe(unitPath, goos string) (string, error) {
	b, err := os.ReadFile(unitPath)
	if err != nil {
		return "", err
	}
	switch goos {
	case "darwin":
		return parsePlistExe(b)
	case "linux":
		return parseSystemdExe(string(b)), nil
	default:
		return "", nil
	}
}

func parsePlistExe(data []byte) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dictDepth := 0
	inArgs := false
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
				lastKey = ""
			case "key":
				var k string
				if err := dec.DecodeElement(&k, &t); err != nil {
					return "", err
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
					return "", err
				}
				if inArgs {
					return v, nil
				}
				lastKey = ""
			default:
				lastKey = ""
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "dict":
				dictDepth--
			case "array":
				inArgs = false
			}
		}
	}
}

func parseSystemdExe(content string) string {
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
		k, rest, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != "ExecStart" {
			continue
		}
		tokens := splitSystemdEnv(strings.TrimSpace(rest))
		if len(tokens) == 0 {
			continue
		}
		cmd := strings.TrimLeft(unescapeSystemdPercent(tokens[0]), "-@+!:")
		if cmd != "" {
			found = cmd
		}
	}
	return found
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
		k, rest, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != "Environment" {
			continue
		}
		rest = strings.TrimSpace(rest)
		// Legacy units wrote unquoted Environment=PATH=... directly, which
		// could contain spaces (for example Visual Studio Code). Preserve the
		// full value when there are no quotes and no second KEY=VAL assignment.
		if val, ok := strings.CutPrefix(rest, "PATH="); ok && !strings.ContainsAny(rest, `"'`) {
			parts := strings.Fields(val)
			hasOtherAssign := false
			for _, p := range parts[1:] {
				if eq := strings.IndexByte(p, '='); eq > 0 {
					hasOtherAssign = true
					break
				}
			}
			if !hasOtherAssign {
				found = unescapeSystemdPercent(val)
				continue
			}
		}
		for _, item := range splitSystemdEnv(rest) {
			if val, ok := strings.CutPrefix(item, "PATH="); ok {
				found = unescapeSystemdPercent(val)
			}
		}
	}
	return found
}

// splitSystemdEnv splits a systemd Environment= or ExecStart= value into
// tokens, handling double quotes, single quotes, and backslash escapes.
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
				continue
			}
			if c == quote {
				quote = 0
				continue
			}
			cur.WriteByte(c)
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
			hasToken = true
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

func unescapeSystemdPercent(s string) string {
	return strings.ReplaceAll(s, "%%", "%")
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func systemdQuote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`)
	return `"` + r.Replace(s) + `"`
}

func systemdArg(s string) string {
	if strings.ContainsAny(s, " \t\"'\\") {
		return systemdQuote(s)
	}
	return strings.ReplaceAll(s, `%`, `%%`)
}

func resolveServicePath(flagVal, unitPath, goos, goarch string, cfg *config.Config, exe string, lookPath func(string) (string, error), stat func(string) (os.FileInfo, error)) (path string, kept bool, err error) {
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

// checkServicePath inspects an installed service unit's PATH and warns if any
// entry does not exist, is duplicated/unclean, is not needed by packmule, or if
// a required tool directory is missing from PATH.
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
	reqDirs := requiredToolDirs(cfg, goos, goarch, lookPath, stat)
	expected := map[string]bool{}
	if exe != "" {
		expected[filepath.Clean(filepath.Dir(exe))] = true
	}
	if unitExe, uerr := readServiceExe(unitPath, goos); uerr == nil && unitExe != "" {
		expected[filepath.Clean(filepath.Dir(unitExe))] = true
	}
	for _, d := range reqDirs {
		expected[filepath.Clean(d)] = true
	}
	for _, d := range standardToolDirs(goos) {
		expected[filepath.Clean(d)] = true
	}
	for _, d := range standardSystemDirs(goos) {
		expected[filepath.Clean(d)] = true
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
		info, serr := stat(clean)
		if serr != nil || !info.IsDir() {
			missing = append(missing, entry)
			continue
		}
		if !expected[clean] {
			unneeded = append(unneeded, entry)
		}
	}
	reqSeen := map[string]bool{}
	checkReq := func(d string) {
		clean := filepath.Clean(d)
		if reqSeen[clean] || seen[clean] {
			return
		}
		reqSeen[clean] = true
		if info, serr := stat(clean); serr == nil && info.IsDir() {
			missingRequired = append(missingRequired, clean)
		}
	}
	for _, d := range reqDirs {
		checkReq(d)
	}
	for _, d := range []string{"/usr/bin", "/bin"} {
		checkReq(d)
	}

	if len(missing) == 0 && len(missingRequired) == 0 && len(unneeded) == 0 && len(messy) == 0 {
		add(true, "service PATH (%s): minimal and valid", filepath.Base(unitPath))
		return
	}
	var problems []string
	if len(missing) > 0 {
		problems = append(problems, "does not exist: "+summarizeList(missing, 4))
	}
	if len(missingRequired) > 0 {
		problems = append(problems, "missing required: "+summarizeList(missingRequired, 4))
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
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return nil // not loaded
	}
	if _, err := run(ctx, "bootout", service); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, _ = run(ctx, "bootout", domain, unitPath)
	}
	deadline := time.Now().Add(launchdBootoutTimeout)
	noticeAt := time.Now().Add(launchdNoticeAfter)
	notified := false
	for {
		if _, err := run(ctx, "print", service); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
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
		svcPath, keptExisting, err := resolveServicePath(*pathFlag, unitPath, runtime.GOOS, runtime.GOARCH, cfg, rawExe, exec.LookPath, os.Stat)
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
		if keptExisting {
			checkServicePath(unitPath, runtime.GOOS, runtime.GOARCH, cfg, rawExe, exec.LookPath, os.Stat,
				func(bool, string, ...any) {},
				func(format string, args ...any) {
					fmt.Fprintf(a.stderr, "note: "+format+"\n", args...)
				},
			)
		}
		return 0, nil
	case "uninstall":
		if len(args) != 1 {
			return 2, fmt.Errorf("usage: packmule service uninstall")
		}
		if runtime.GOOS == "linux" {
			_ = exec.CommandContext(ctx, "systemctl", "--user", "disable", "--now", "packmule-agent.service").Run()
		} else {
			if err := bootoutLaunchd(ctx, a.stderr, strconv.Itoa(os.Getuid()), unitPath, execLaunchctl); err != nil {
				return 1, err
			}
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
