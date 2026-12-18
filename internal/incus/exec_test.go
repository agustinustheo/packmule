package incus

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agustinustheo/packmule/internal/vm"
	"github.com/gorilla/websocket"
	incusclient "github.com/lxc/incus/v6/client"
	"github.com/lxc/incus/v6/shared/api"
)

func TestStripLeadingSudo(t *testing.T) {
	cases := []struct {
		in   []string
		want []string
	}{
		{[]string{"sudo", "/usr/local/sbin/packmule-guest", "status"}, []string{"/usr/local/sbin/packmule-guest", "status"}},
		{[]string{"sudo", "sh", "-c", "echo ok"}, []string{"sh", "-c", "echo ok"}},
		{[]string{"sudo", "-u", "builder", "whoami"}, []string{"sudo", "-u", "builder", "whoami"}},
		{[]string{"sudo"}, []string{"sudo"}},
		{[]string{"echo", "hi"}, []string{"echo", "hi"}},
	}
	for _, tc := range cases {
		got := stripLeadingSudo(tc.in)
		if strings.Join(got, "\x00") != strings.Join(tc.want, "\x00") {
			t.Errorf("stripLeadingSudo(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

type fakeExecOp struct {
	incusclient.Operation
	meta     map[string]any
	waitFn   func(ctx context.Context) error
	canceled bool
	mu       sync.Mutex
}

func (o *fakeExecOp) Get() api.Operation {
	return api.Operation{Metadata: o.meta}
}

func (o *fakeExecOp) WaitContext(ctx context.Context) error {
	if o.waitFn != nil {
		return o.waitFn(ctx)
	}
	return nil
}

func (o *fakeExecOp) Cancel() error {
	o.mu.Lock()
	o.canceled = true
	o.mu.Unlock()
	return nil
}

type execFakeServer struct {
	*fakeServer
	mu       sync.Mutex
	lastCmd  []string
	execFn   func(name string, req api.InstanceExecPost, args *incusclient.InstanceExecArgs) (incusclient.Operation, error)
	stateFn  func(name string) (*api.InstanceState, error)
	updateFn func(name string, req api.InstanceStatePut) (incusclient.Operation, error)
}

func (f *execFakeServer) ExecInstance(name string, req api.InstanceExecPost, args *incusclient.InstanceExecArgs) (incusclient.Operation, error) {
	f.mu.Lock()
	f.lastCmd = append([]string(nil), req.Command...)
	fn := f.execFn
	f.mu.Unlock()
	if fn != nil {
		return fn(name, req, args)
	}
	return nil, errors.New("no execFn")
}

func (f *execFakeServer) GetInstanceState(name string) (*api.InstanceState, string, error) {
	if f.stateFn != nil {
		st, err := f.stateFn(name)
		return st, "etag", err
	}
	return f.fakeServer.GetInstanceState(name)
}

func (f *execFakeServer) UpdateInstanceState(name string, req api.InstanceStatePut, _ string) (incusclient.Operation, error) {
	if f.updateFn != nil {
		return f.updateFn(name, req)
	}
	return &fakeIncusOp{}, nil
}

func TestShellSuccessExitCodeAndMissingReturn(t *testing.T) {
	fs := &execFakeServer{fakeServer: newFakeServer()}
	drv := &Driver{
		Owner:   "fleet-a",
		connect: func(string) (incusclient.InstanceServer, error) { return fs, nil },
	}

	// Normal success + bare sudo stripped.
	fs.execFn = func(name string, req api.InstanceExecPost, args *incusclient.InstanceExecArgs) (incusclient.Operation, error) {
		_, _ = args.Stdout.Write([]byte("hello\n"))
		close(args.DataDone)
		return &fakeExecOp{meta: map[string]any{"return": float64(0)}}, nil
	}
	out, err := drv.Shell(t.Context(), "vm1", nil, "sudo", "echo", "hello")
	if err != nil || string(out) != "hello\n" {
		t.Fatalf("Shell = %q, %v", out, err)
	}
	if strings.Join(fs.lastCmd, " ") != "echo hello" {
		t.Fatalf("expected bare sudo to be stripped, got %v", fs.lastCmd)
	}

	// Non-zero exit code surfaces vm.ShellError with Code and Stderr.
	fs.execFn = func(name string, req api.InstanceExecPost, args *incusclient.InstanceExecArgs) (incusclient.Operation, error) {
		_, _ = args.Stderr.Write([]byte("boom\n"))
		close(args.DataDone)
		return &fakeExecOp{meta: map[string]any{"return": float64(75)}}, nil
	}
	_, err = drv.Shell(t.Context(), "vm1", nil, "false")
	var se *vm.ShellError
	if !errors.As(err, &se) || se.Code != 75 || se.Stderr != "boom" {
		t.Fatalf("non-zero Shell err = %v", err)
	}

	// Missing "return" metadata must fail rather than reporting success.
	fs.execFn = func(name string, req api.InstanceExecPost, args *incusclient.InstanceExecArgs) (incusclient.Operation, error) {
		close(args.DataDone)
		return &fakeExecOp{meta: map[string]any{}}, nil
	}
	if _, err := drv.Shell(t.Context(), "vm1", nil, "true"); err == nil {
		t.Fatal("missing return metadata must return an error")
	}
}

// TestShellCancelConcurrentControlAndBuffers stresses concurrent websocket
// control writes and stdout/stderr writes on context cancellation under -race.
func TestShellCancelConcurrentControlAndBuffers(t *testing.T) {
	upgrader := websocket.Upgrader{}
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer wsSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")

	for range 10 {
		fs := &execFakeServer{fakeServer: newFakeServer()}
		drv := &Driver{
			Owner:   "fleet-a",
			connect: func(string) (incusclient.InstanceServer, error) { return fs, nil },
		}

		ctx, cancel := context.WithCancel(t.Context())
		ctrlReady := make(chan struct{})
		fs.execFn = func(name string, req api.InstanceExecPost, args *incusclient.InstanceExecArgs) (incusclient.Operation, error) {
			conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
			if err != nil {
				return nil, err
			}
			go func() {
				defer conn.Close()
				close(ctrlReady)
				args.Control(conn)
			}()
			// Continuously write to stdout/stderr while cancellation happens to
			// exercise syncBuffer under -race.
			go func() {
				for range 50 {
					_, _ = args.Stdout.Write([]byte("out "))
					_, _ = args.Stderr.Write([]byte("err "))
					time.Sleep(time.Millisecond)
				}
				close(args.DataDone)
			}()
			return &fakeExecOp{
				waitFn: func(wctx context.Context) error {
					<-ctrlReady
					<-wctx.Done()
					return wctx.Err()
				},
			}, nil
		}

		go func() {
			<-ctrlReady
			cancel()
		}()
		_, err := drv.Shell(ctx, "vm1", nil, "sleep", "60")
		if err == nil {
			t.Fatal("expected error on canceled Shell")
		}
	}
}

func TestWaitReadyAndStopForceStop(t *testing.T) {
	origPoll := readyPollInterval
	readyPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { readyPollInterval = origPoll })

	fs := &execFakeServer{fakeServer: newFakeServer()}
	drv := &Driver{
		Owner:   "fleet-a",
		connect: func(string) (incusclient.InstanceServer, error) { return fs, nil },
	}

	// Fast-fail on FAILED marker / systemd failed unit.
	fs.stateFn = func(string) (*api.InstanceState, error) {
		return &api.InstanceState{Status: "Running", StatusCode: api.Running}, nil
	}
	fs.execFn = func(name string, req api.InstanceExecPost, args *incusclient.InstanceExecArgs) (incusclient.Operation, error) {
		_, _ = args.Stdout.Write([]byte("FAILED\npackmule boot failed (exit 1)\n"))
		close(args.DataDone)
		return &fakeExecOp{meta: map[string]any{"return": float64(0)}}, nil
	}
	if err := drv.Start(t.Context(), "vm1"); err == nil || !strings.Contains(err.Error(), "packmule boot failed") {
		t.Fatalf("Start should fast-fail on FAILED probe, got %v", err)
	}

	// ForceStop succeeds when WaitContext fails because the VM already stopped.
	calls := 0
	fs.stateFn = func(string) (*api.InstanceState, error) {
		calls++
		if calls == 1 {
			return &api.InstanceState{Status: "Running", StatusCode: api.Running}, nil
		}
		return &api.InstanceState{Status: "Stopped", StatusCode: api.Stopped}, nil
	}
	fs.updateFn = func(string, api.InstanceStatePut) (incusclient.Operation, error) {
		return &fakeIncusOp{err: errors.New("instance already stopped")}, nil
	}
	if err := drv.ForceStop(t.Context(), "vm1"); err != nil {
		t.Fatalf("ForceStop should succeed when VM is already stopped: %v", err)
	}

	// Stop must not fall through to ACPI UpdateInstanceState when ctx is canceled.
	acpiCalled := false
	fs.stateFn = func(string) (*api.InstanceState, error) {
		return &api.InstanceState{Status: "Running", StatusCode: api.Running}, nil
	}
	fs.execFn = func(name string, req api.InstanceExecPost, args *incusclient.InstanceExecArgs) (incusclient.Operation, error) {
		close(args.DataDone)
		return &fakeExecOp{meta: map[string]any{"return": float64(0)}}, nil
	}
	fs.updateFn = func(string, api.InstanceStatePut) (incusclient.Operation, error) {
		acpiCalled = true
		return &fakeIncusOp{}, nil
	}
	stopCtx, stopCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stopCancel()
	if err := drv.Stop(stopCtx, "vm1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop on canceled ctx = %v, want DeadlineExceeded", err)
	}
	if acpiCalled {
		t.Fatal("Stop fell through to ACPI stop after context cancellation")
	}
}
