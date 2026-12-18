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
	"time"

	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/gorilla/websocket"
	incusclient "github.com/lxc/incus/v6/client"
	"github.com/lxc/incus/v6/shared/api"
	"golang.org/x/term"
)

// syncBuffer is a concurrency-safe bytes.Buffer for Incus exec stdout/stderr
// streams, which the Incus client writes to from background websocket
// goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]byte, b.buf.Len())
	copy(out, b.buf.Bytes())
	return out
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// execControl serializes writes to the Incus exec control websocket so two
// goroutines can never write concurrently (which panics in gorilla/websocket).
type execControl struct {
	mu       sync.Mutex
	conn     *websocket.Conn
	signaled bool
	closed   bool
}

func (c *execControl) attach(conn *websocket.Conn) {
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
}

func (c *execControl) detach() {
	c.mu.Lock()
	c.closed = true
	c.conn = nil
	c.mu.Unlock()
}

func (c *execControl) send(msg api.InstanceExecControl) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn == nil {
		return nil
	}
	return c.conn.WriteJSON(msg)
}

func (c *execControl) killOnce() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn == nil || c.signaled {
		return
	}
	c.signaled = true
	_ = c.conn.WriteJSON(api.InstanceExecControl{
		Command: "signal",
		Signal:  sigkillNum(),
	})
}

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

// stripLeadingSudo removes a bare leading "sudo" (with no flags such as "-u")
// because Incus ExecInstance already executes as UID 0. Avoiding sudo on every
// 15-second guest probe saves fork/PAM overhead and auth.log SSD writes.
func stripLeadingSudo(args []string) []string {
	if len(args) > 1 && args[0] == "sudo" && !strings.HasPrefix(args[1], "-") {
		return args[1:]
	}
	return args
}

func execReturnCode(op incusclient.Operation) (int, error) {
	if op == nil {
		return -1, errors.New("incus exec returned nil operation")
	}
	meta := op.Get().Metadata
	if meta == nil {
		return -1, errors.New("incus exec completed without exit-code metadata")
	}
	raw, ok := meta["return"]
	if !ok {
		return -1, errors.New("incus exec completed without a return code")
	}
	switch v := raw.(type) {
	case float64:
		return int(v), nil
	case int:
		return v, nil
	case int64:
		return int(v), nil
	default:
		return -1, fmt.Errorf("incus exec returned unexpected exit-code type %T", raw)
	}
}

// Shell runs a non-interactive command inside the Incus VM over virtio-vsock
// and returns its stdout.
func (d *Driver) Shell(ctx context.Context, name string, stdin io.Reader, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.requireOwner(); err != nil {
		return nil, err
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("command in VM %s failed: empty command", name)
	}
	args = stripLeadingSudo(args)
	srv, err := d.server()
	if err != nil {
		return nil, err
	}
	if stdin == nil {
		stdin = bytes.NewReader(nil)
	}
	var stdout, stderr syncBuffer
	dataDone := make(chan bool)
	execDone := make(chan struct{})
	var ctrl execControl

	execArgs := &incusclient.InstanceExecArgs{
		Stdin:    stdin,
		Stdout:   &stdout,
		Stderr:   &stderr,
		DataDone: dataDone,
		Control: func(conn *websocket.Conn) {
			ctrl.attach(conn)
			defer ctrl.detach()
			select {
			case <-ctx.Done():
				ctrl.killOnce()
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
	if waitErr != nil {
		ctrl.killOnce()
		close(execDone)
		_ = op.Cancel()
		// Briefly allow websocket readers to flush trailing stderr before reading.
		select {
		case <-dataDone:
		case <-time.After(100 * time.Millisecond):
		}
		return stdout.Bytes(), &vm.ShellError{VM: name, Err: waitErr, Stderr: trimStderr(stderr.String()), Code: -1}
	}
	close(execDone)

	select {
	case <-dataDone:
	case <-ctx.Done():
		return stdout.Bytes(), &vm.ShellError{VM: name, Err: ctx.Err(), Stderr: trimStderr(stderr.String()), Code: -1}
	}

	code, cerr := execReturnCode(op)
	if cerr != nil {
		return stdout.Bytes(), &vm.ShellError{
			VM:     name,
			Err:    cerr,
			Stderr: trimStderr(stderr.String()),
			Code:   -1,
		}
	}
	if code != 0 {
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
	if err := d.requireOwner(); err != nil {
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
	var ctrl execControl

	var controlFn func(*websocket.Conn)
	if interactive {
		controlFn = func(conn *websocket.Conn) {
			ctrl.attach(conn)
			defer ctrl.detach()
			winch := make(chan os.Signal, 4)
			notifyWinch(winch)
			defer stopNotify(winch)
			sendResize := func() {
				w, h, err := term.GetSize(ttyFD)
				if err != nil || w <= 0 || h <= 0 {
					return
				}
				_ = ctrl.send(api.InstanceExecControl{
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
					ctrl.killOnce()
					return
				case <-execDone:
					return
				}
			}
		}
	} else {
		controlFn = func(conn *websocket.Conn) {
			ctrl.attach(conn)
			defer ctrl.detach()
			select {
			case <-ctx.Done():
				ctrl.killOnce()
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
	if waitErr != nil {
		ctrl.killOnce()
		close(execDone)
		_ = op.Cancel()
		return 1, waitErr
	}
	close(execDone)
	select {
	case <-dataDone:
	case <-ctx.Done():
		return 1, ctx.Err()
	}
	code, cerr := execReturnCode(op)
	if cerr != nil {
		return 1, cerr
	}
	return code, nil
}

func trimStderr(s string) string {
	msg := strings.TrimSpace(s)
	if len(msg) > 2000 {
		msg = msg[len(msg)-2000:]
	}
	return msg
}
