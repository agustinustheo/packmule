package lima

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agustinustheo/packmule/internal/vm"
)

func TestInstanceToVM(t *testing.T) {
	cases := []struct {
		name      string
		vmType    string
		tracksRSS bool
	}{
		{"qemu tracks RSS", "qemu", true},
		{"vz does not track RSS", "vz", false},
		{"krunkit does not track RSS", "krunkit", false},
		{"empty vmType does not track RSS", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := Instance{
				Name:      "packmule-ci-1",
				Status:    StatusRunning,
				CPUs:      4,
				Memory:    4 << 30,
				DriverPID: 1234,
				VMType:    tc.vmType,
				Param:     map[string]string{vm.MetaPool: "old", vm.MetaOwner: "top"},
			}
			in.Config.Param = map[string]string{vm.MetaPool: "ci", vm.MetaOwner: "cfg"}
			got := in.toVM()
			if got.TracksRSS != tc.tracksRSS {
				t.Fatalf("TracksRSS = %v, want %v", got.TracksRSS, tc.tracksRSS)
			}
			if got.Meta(vm.MetaPool) != "ci" || got.Meta(vm.MetaOwner) != "cfg" {
				t.Fatalf("Config.Param must override Param, got %+v", got.Metadata)
			}
			// Mutating the returned metadata must not mutate the source Instance.
			got.Metadata[vm.MetaPool] = "mutated"
			if in.Config.Param[vm.MetaPool] != "ci" {
				t.Fatalf("toVM did not copy metadata map")
			}
		})
	}
}

func TestInteractiveShell(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls")
	fakeBin := filepath.Join(dir, "limactl")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + logPath + "\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = \"fail-42\" ]; then exit 42; fi\n" +
		"done\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	l := &Limactl{Home: dir, Path: fakeBin}

	// Empty args opens a login shell without an extra "--".
	var out, errBuf bytes.Buffer
	code, err := l.InteractiveShell(t.Context(), "packmule-ci-1", nil, strings.NewReader(""), &out, &errBuf)
	if err != nil || code != 0 {
		t.Fatalf("login shell: code=%d err=%v", code, err)
	}
	// Command with flags receives "--" so limactl does not parse guest flags.
	code, err = l.InteractiveShell(t.Context(), "packmule-ci-1", []string{"ls", "-la"}, strings.NewReader(""), &out, &errBuf)
	if err != nil || code != 0 {
		t.Fatalf("command shell: code=%d err=%v", code, err)
	}
	// Non-zero guest exit code is returned without an error.
	code, err = l.InteractiveShell(t.Context(), "packmule-ci-1", []string{"fail-42"}, strings.NewReader(""), &out, &errBuf)
	if err != nil || code != 42 {
		t.Fatalf("exit code: got code=%d err=%v, want 42 nil", code, err)
	}

	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(string(b)), "\n")
	want := []string{
		"shell --workdir / packmule-ci-1",
		"shell --workdir / packmule-ci-1 -- ls -la",
		"shell --workdir / packmule-ci-1 -- fail-42",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("calls = %q, want %q", got, want)
	}
}
