package vm

import (
	"errors"
	"strings"
	"testing"
)

func TestInstanceMeta(t *testing.T) {
	var empty Instance
	if got := empty.Meta("PackmuleSpec"); got != "" {
		t.Fatalf("nil metadata returned %q, want empty", got)
	}
	in := Instance{Metadata: map[string]string{"PackmuleSpec": "abc123"}}
	if got := in.Meta("PackmuleSpec"); got != "abc123" {
		t.Fatalf("Meta = %q, want abc123", got)
	}
	if got := in.Meta("missing"); got != "" {
		t.Fatalf("missing Meta = %q, want empty", got)
	}
}

func TestStartLockAndErrors(t *testing.T) {
	if got := StartLock("packmule-ci-1"); got != "start-packmule-ci-1" {
		t.Fatalf("StartLock = %q", got)
	}
	be := &BootError{VM: "packmule-ci-1", Line: "(initramfs)"}
	if !strings.Contains(be.Error(), "packmule-ci-1") || !strings.Contains(be.Error(), "(initramfs)") {
		t.Fatalf("BootError = %q", be.Error())
	}
	se := &ShellError{VM: "packmule-ci-1", Err: errors.New("exit 1"), Stderr: "boom", Code: 1}
	if !strings.Contains(se.Error(), "packmule-ci-1") || !strings.Contains(se.Error(), "boom") {
		t.Fatalf("ShellError with stderr = %q", se.Error())
	}
	seNoStderr := &ShellError{VM: "packmule-ci-1", Err: errors.New("exit 2"), Code: 2}
	if !strings.Contains(seNoStderr.Error(), "exit 2") {
		t.Fatalf("ShellError without stderr = %q", seNoStderr.Error())
	}
}
