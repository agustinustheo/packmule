package lima

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTrustHostKey(t *testing.T) {
	home := t.TempDir()
	l := &Limactl{Home: home}
	pub := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPackmuleKey packmule build"
	if err := l.TrustHostKey("vm", pub); err != nil {
		t.Fatalf("no known_hosts file (older Lima): %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "vm", "ssh.known_hosts")); !os.IsNotExist(err) {
		t.Fatal("TrustHostKey must not create known_hosts for older Lima")
	}
	os.MkdirAll(filepath.Join(home, "vm"), 0o700)
	path := filepath.Join(home, "vm", "ssh.known_hosts")
	os.WriteFile(path, []byte("lima-vm,[127.0.0.1]:60022 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILimaKey"), 0o600)
	for i := 0; i < 2; i++ {
		if err := l.TrustHostKey("vm", pub); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := os.ReadFile(path)
	want := "lima-vm,[127.0.0.1]:60022 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILimaKey\nlima-vm ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPackmuleKey\n"
	if string(data) != want {
		t.Fatalf("known_hosts =\n%s\nwant\n%s", data, want)
	}
}
