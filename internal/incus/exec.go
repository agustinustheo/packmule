package incus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/agustinustheo/packmule/internal/vm"
	"golang.org/x/term"
)

var (
	defaultShellTimeout = 5 * time.Minute
	stdinProbeTimeout   = 15 * time.Second
)

func stripLeadingSudo(args []string) []string {
	if len(args) > 1 && args[0] == "sudo" && !strings.HasPrefix(args[1], "-") {
		return args[1:]
	}
	return args
}

func (d *Driver) incusBin() string {
	if d.IncusBin != "" {
		return d.IncusBin
	}
	return "incus"
}

func (d *Driver) execCmd(ctx context.Context, name string, interactive bool, args []string) *exec.Cmd {
	cli := []string{"exec", "--project", d.project()}
	if interactive {
		cli = append(cli, "--mode=auto")
	} else {
		cli = append(cli, "--mode=non-interactive")
	}
	cli = append(cli, "--cwd", "/", "--env", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "--env", "HOME=/root")
	if interactive {
		termEnv := os.Getenv("TERM")
		if termEnv == "" {
			termEnv = "xterm-256color"
		}
		cli = append(cli, "--env", "TERM="+termEnv)
	}
	cli = append(cli, "local:"+name, "--")
	cli = append(cli, args...)
	c := exec.CommandContext(ctx, d.incusBin(), cli...)
	c.WaitDelay = 2 * time.Second
	if d.Socket != "" {
		c.Env = append(os.Environ(), "INCUS_SOCKET="+d.Socket)
	}
	return c
}

func (d *Driver) runExec(ctx context.Context, name string, stdin io.Reader, args []string) ([]byte, error) {
	c := d.execCmd(ctx, name, false, stripLeadingSudo(args))
	if stdin != nil {
		c.Stdin = stdin
	}
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	err := c.Run()
	if err != nil {
		code := -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		se := strings.TrimSpace(stderr.String())
		if len(se) > 400 {
			se = se[len(se)-400:]
		}
		if ctx.Err() != nil {
			return stdout.Bytes(), &vm.ShellError{VM: name, Err: ctx.Err(), Stderr: se, Code: code}
		}
		return stdout.Bytes(), &vm.ShellError{VM: name, Err: err, Stderr: se, Code: code}
	}
	return stdout.Bytes(), nil
}

// Shell runs a non-interactive command inside the Incus VM and returns stdout.
func (d *Driver) Shell(ctx context.Context, name string, stdin io.Reader, args ...string) ([]byte, error) {
	if err := d.ready(ctx); err != nil {
		return nil, err
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("command in VM %s failed: empty command", name)
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultShellTimeout)
		defer cancel()
	}
	// Before opening a stdin-piped exec (e.g. install script, configure, or
	// warm tar), verify the guest agent responds to a cheap no-op exec.
	if stdin != nil {
		pctx, cancel := context.WithTimeout(ctx, stdinProbeTimeout)
		_, perr := d.runExec(pctx, name, nil, []string{"true"})
		cancel()
		if perr != nil {
			return nil, fmt.Errorf("guest agent probe on VM %s failed before exec: %w", name, perr)
		}
	}
	return d.runExec(ctx, name, stdin, args)
}

// InteractiveShell attaches stdin/stdout/stderr to an interactive shell or
// command inside the Incus VM via `incus exec`.
func (d *Driver) InteractiveShell(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if err := d.ready(ctx); err != nil {
		return 1, err
	}
	if len(args) == 0 {
		args = []string{"sh", "-c", `exec "${SHELL:-/bin/bash}" -l`}
	}
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		if saved, err := term.GetState(int(f.Fd())); err == nil {
			defer term.Restore(int(f.Fd()), saved)
		}
	}
	c := d.execCmd(ctx, name, true, args)
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	err := c.Run()
	if err == nil {
		return 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	return 1, err
}
