package fleet

import (
	"context"
	"errors"
	"net"
	"strconv"
	"syscall"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/vmspec"
)

// portTimeout bounds one connection to the forwarded port of a build box.
const portTimeout = 3 * time.Second

func dialPort(ctx context.Context, addr string) error {
	d := net.Dialer{Timeout: portTimeout}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return c.Close()
}

// buildboxAddr is the host address on which Lima forwards the SSH port of a
// build box VM. An address that listens on all interfaces is dialed on
// 127.0.0.1, as packmule run does.
func buildboxAddr(pool *config.Pool, vm string) string {
	_, n, _ := vmspec.ParseVMName(vm)
	host := pool.Buildbox.Listen
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.Itoa(vmspec.BuilderPort(pool, n)))
}

// checkPort connects to the forwarded port of a running build box and sets
// PortClosed and PortClosedFor in its view. With mutate it remembers since
// when the port is closed. Only a refused connection counts: a timeout or an
// address that is down says nothing about the forward, and a restart would
// not fix it.
func (m *Manager) checkPort(ctx context.Context, pool *config.Pool, v *VMView, now time.Time, mutate bool) {
	err := m.DialPort(ctx, buildboxAddr(pool, v.Name))
	if err != nil && !errors.Is(err, syscall.ECONNREFUSED) {
		// Refusals in a row count, so start again at the next one.
		if mutate {
			m.mu.Lock()
			delete(m.portClosedAt, v.Name)
			m.mu.Unlock()
		}
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		if mutate {
			delete(m.portClosedAt, v.Name)
		}
		return
	}
	v.PortClosed = true
	at, ok := m.portClosedAt[v.Name]
	if !ok && mutate {
		at, ok = now, true
		m.portClosedAt[v.Name] = at
		m.Log.Printf("%s: its port %s refuses connections: %v", v.Name, buildboxAddr(pool, v.Name), err)
	}
	if ok {
		v.PortClosedFor = now.Sub(at)
	}
}
