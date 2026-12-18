package incus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/gorilla/websocket"
	incusclient "github.com/lxc/incus/v6/client"
	"github.com/lxc/incus/v6/shared/api"
	"golang.org/x/term"
)

func defaultGuestEnv(interactive bool) map[string]string {
	env := map[string]string{
		"PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME": "/root",
	}
	if interactive {
		t := os.Getenv("TERM")
		if t == "" {
			t = "xterm-256color"
		}
		env["TERM"] = t
	}
	return env
}

func sendExecControl(conn *websocket.Conn, msg api.InstanceExecControl) error {
	if conn == nil {
		return nil
	}
	return conn.WriteJSON(msg)
}

func execReturnCode(op incusclient.Operation) int {
	if op == nil {
		return -1
	}
	meta := op.Get().Metadata
	if meta == nil {
		return 0
	}
	switch v := meta["return"].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return 0
	}
}

// Shell runs a non-interactive command inside the Incus VM over virtio-vsock
// and returns its stdout.
func (d *Driver) Shell(ctx context.Context, name string, stdin io.Reader, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("command in VM %s failed: empty command", name)
	}
	srv, err := d.server()
	if err != nil {
		return nil, err
	}
	if stdin == nil {
		stdin = bytes.NewReader(nil)
	}
	var stdout, stderr bytes.Buffer
	dataDone := make(chan bool)
	execDone := make(chan struct{})
	var ctrlMu sync.Mutex
	var ctrlConn *websocket.Conn

	execArgs := &incusclient.InstanceExecArgs{
		Stdin:    stdin,
		Stdout:   &stdout,
		Stderr:   &stderr,
		DataDone: dataDone,
		Control: func(conn *websocket.Conn) {
			ctrlMu.Lock()
			ctrlConn = conn
			ctrlMu.Unlock()
			select {
			case <-ctx.Done():
				_ = sendExecControl(conn, api.InstanceExecControl{
					Command: "signal",
					Signal:  sigkillNum(),
				})
			case <-execDone:
			}
		},
	}

	req := api.InstanceExecPost{
		Command:     args,
		WaitForWS:   true,
		Interactive: false,
		Environment: defaultGuestEnv(false),
		Cwd:         "/",
	}
	op, err := srv.ExecInstance(name, req, execArgs)
	if err != nil {
		close(execDone)
		return nil, &vm.ShellError{VM: name, Err: err, Code: -1}
	}

	waitErr := op.WaitContext(ctx)
	close(execDone)
	if waitErr != nil {
		ctrlMu.Lock()
		c := ctrlConn
		ctrlMu.Unlock()
		if c != nil {
			_ = sendExecControl(c, api.InstanceExecControl{
				Command: "signal",
				Signal:  sigkillNum(),
			})
		}
		_ = op.Cancel()
		msg := trimStderr(stderr.String())
		return stdout.Bytes(), &vm.ShellError{VM: name, Err: waitErr, Stderr: msg, Code: -1}
	}

	select {
	case <-dataDone:
	case <-ctx.Done():
		return stdout.Bytes(), &vm.ShellError{VM: name, Err: ctx.Err(), Stderr: trimStderr(stderr.String()), Code: -1}
	}

	if code := execReturnCode(op); code != 0 {
		return stdout.Bytes(), &vm.ShellError{
			VM:     name,
			Err:    fmt.Errorf("exit status %d", code),
			Stderr: trimStderr(stderr.String()),
			Code:   code,
		}
	}
	return stdout.Bytes(), nil
}

// InteractiveShell runs an interactive login shell or command inside the Incus
// VM over virtio-vsock, forwarding PTY raw mode and window resizes when stdin
// is a terminal.
func (d *Driver) InteractiveShell(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	srv, err := d.server()
	if err != nil {
		return 1, err
	}
	cmd := args
	if len(cmd) == 0 {
		cmd = []string{"bash", "-l"}
	}
	interactive := false
	width, height := 80, 24
	var ttyFD int
	var oldState *term.State
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		ttyFD = int(f.Fd())
		if w, h, err := term.GetSize(ttyFD); err == nil && w > 0 && h > 0 {
			width, height = w, h
		}
		if st, err := term.MakeRaw(ttyFD); err == nil {
			oldState = st
			interactive = true
			defer func() { _ = term.Restore(ttyFD, oldState) }()
		}
	}

	if stdin == nil {
		stdin = bytes.NewReader(nil)
	}
	dataDone := make(chan bool)
	execDone := make(chan struct{})

	var controlFn func(*websocket.Conn)
	if interactive {
		controlFn = func(conn *websocket.Conn) {
			winch := make(chan os.Signal, 4)
			notifyWinch(winch)
			defer stopNotify(winch)
			sendResize := func() {
				w, h, err := term.GetSize(ttyFD)
				if err != nil || w <= 0 || h <= 0 {
					return
				}
				_ = sendExecControl(conn, api.InstanceExecControl{
					Command: "window-resize",
					Args: map[string]string{
						"width":  strconv.Itoa(w),
						"height": strconv.Itoa(h),
					},
				})
			}
			sendResize()
			for {
				select {
				case <-winch:
					sendResize()
				case <-ctx.Done():
					_ = sendExecControl(conn, api.InstanceExecControl{
						Command: "signal",
						Signal:  sigkillNum(),
					})
					return
				case <-execDone:
					return
				}
			}
		}
	} else {
		controlFn = func(conn *websocket.Conn) {
			select {
			case <-ctx.Done():
				_ = sendExecControl(conn, api.InstanceExecControl{
					Command: "signal",
					Signal:  sigkillNum(),
				})
			case <-execDone:
			}
		}
	}

	req := api.InstanceExecPost{
		Command:     cmd,
		WaitForWS:   true,
		Interactive: interactive,
		Width:       width,
		Height:      height,
		Environment: defaultGuestEnv(interactive),
		Cwd:         "/",
	}
	execArgs := &incusclient.InstanceExecArgs{
		Stdin:    stdin,
		Stdout:   stdout,
		Stderr:   stderr,
		Control:  controlFn,
		DataDone: dataDone,
	}
	op, err := srv.ExecInstance(name, req, execArgs)
	if err != nil {
		close(execDone)
		return 1, err
	}
	waitErr := op.WaitContext(ctx)
	close(execDone)
	if waitErr != nil {
		_ = op.Cancel()
		if errors.Is(waitErr, context.Canceled) || errors.Is(waitErr, context.DeadlineExceeded) {
			return 1, waitErr
		}
		return 1, waitErr
	}
	select {
	case <-dataDone:
	case <-ctx.Done():
		return 1, ctx.Err()
	}
	return execReturnCode(op), nil
}

func trimStderr(s string) string {
	msg := strings.TrimSpace(s)
	if len(msg) > 2000 {
		msg = msg[len(msg)-2000:]
	}
	return msg
}
