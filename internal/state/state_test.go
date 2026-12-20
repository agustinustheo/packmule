package state

import (
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestKeysAndOpenSSHCompat(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	priv, pub, err := st.HostKey("build")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(priv, "BEGIN OPENSSH PRIVATE KEY") || !strings.HasPrefix(pub, "ssh-ed25519 ") {
		t.Fatalf("unexpected key format: priv=%q pub=%q", priv[:30], pub)
	}
	if _, err := ssh.ParseRawPrivateKey([]byte(priv)); err != nil {
		t.Fatalf("ParseRawPrivateKey: %v", err)
	}
	if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(pub)); err != nil {
		t.Fatalf("ParseAuthorizedKey: %v", err)
	}
	if path, err := exec.LookPath("ssh-keygen"); err == nil {
		out, err := exec.Command(path, "-y", "-f", st.Path("keys", "host-build")).CombinedOutput()
		if err != nil {
			t.Fatalf("ssh-keygen -y failed: %v: %s", err, out)
		}
		if !strings.HasPrefix(pub, strings.TrimSpace(string(out))) {
			t.Fatalf("ssh-keygen pub %q != stored %q", strings.TrimSpace(string(out)), pub)
		}
	}
	clientPath, err := st.ClientKey()
	if err != nil {
		t.Fatal(err)
	}
	clientPub, err := PublicKey(clientPath)
	if err != nil || !strings.HasPrefix(clientPub, "ssh-ed25519 ") {
		t.Fatalf("ClientKey pub = %q, %v", clientPub, err)
	}
}

func TestLocksOverridesAndClientID(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id1, err := st.ClientID()
	if err != nil {
		t.Fatal(err)
	}
	id2, err := st.ClientID()
	if err != nil || id1 != id2 {
		t.Fatalf("ClientID not stable: %q vs %q (%v)", id1, id2, err)
	}
	minV, maxV := 1, 1
	if err := st.SetOverrides(map[string]Override{"ci": {Min: &minV, Max: &maxV}}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Overrides()
	if err != nil || !got["ci"].Pinned() {
		t.Fatalf("Overrides = %+v, %v", got, err)
	}
	lk, ok, err := st.TryLock("agent")
	if err != nil || !ok || !st.AgentRunning() {
		t.Fatalf("TryLock/AgentRunning: ok=%v err=%v running=%v", ok, err, st.AgentRunning())
	}
	if _, err := st.TryLockRetry("agent", "busy"); err == nil {
		t.Fatal("TryLockRetry succeeded while locked")
	}
	lk.Release()
	if st.AgentRunning() {
		t.Fatal("AgentRunning true after Release")
	}
}
