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
	if err := l.TrustHostKey("vm", pub, true); err != nil {
		t.Fatalf("no known_hosts file (older Lima): %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "vm", "ssh.known_hosts")); !os.IsNotExist(err) {
		t.Fatal("TrustHostKey must not create known_hosts for older Lima")
	}
	os.MkdirAll(filepath.Join(home, "vm"), 0o700)
	path := filepath.Join(home, "vm", "ssh.known_hosts")
	limaLine := "lima-vm,[127.0.0.1]:60022 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILimaKey"
	ours := "lima-vm ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPackmuleKey"
	os.WriteFile(path, []byte(limaLine), 0o600)
	check := func(step, want string) {
		t.Helper()
		data, _ := os.ReadFile(path)
		if string(data) != want {
			t.Fatalf("%s: known_hosts =\n%s\nwant\n%s", step, data, want)
		}
	}

	// Before the VM holds the key, Lima's pin stays first.
	for i := 0; i < 2; i++ {
		if err := l.TrustHostKey("vm", pub, false); err != nil {
			t.Fatal(err)
		}
	}
	check("add", limaLine+"\n"+ours+"\n")

	// Once it does, Lima must pin our key: Lima reads the first line.
	if err := l.TrustHostKey("vm", pub, true); err != nil {
		t.Fatal(err)
	}
	check("pin", ours+"\n"+limaLine+"\n")

	// A later add must not undo the pin.
	if err := l.TrustHostKey("vm", pub, false); err != nil {
		t.Fatal(err)
	}
	check("add after pin", ours+"\n"+limaLine+"\n")

	// Lima rewrites the file at start with only the pinned key and its port.
	rewritten := "lima-vm,[127.0.0.1]:61000 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPackmuleKey\n"
	os.WriteFile(path, []byte(rewritten), 0o600)
	if err := l.TrustHostKey("vm", pub, true); err != nil {
		t.Fatal(err)
	}
	check("after Lima's rewrite", rewritten)
}
