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

// buildboxAddr is the address on which a build box VM's SSH server is
// reachable from this host. For backends with a direct bridge IP (such as
// Incus), loopback listen addresses dial the VM's bridge IP on port 2222
// directly; if directAddr is temporarily unknown on Incus, it returns "" so
// the agent does not dial 127.0.0.1 and trigger false restarts. Non-loopback
// addresses and Lima use listen:port. An unspecified address (0.0.0.0 / ::) is
// dialed on 127.0.0.1, as packmule run does.
func buildboxAddr(isIncus bool, pool *config.Pool, vm, directAddr string) string {
	_, n, _ := vmspec.ParseVMName(vm)
	host := pool.Buildbox.Listen
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() {
			if directAddr != "" {
				return net.JoinHostPort(directAddr, strconv.Itoa(vmspec.BuilderGuestPort))
			}
			if isIncus {
				return ""
			}
		}
		if ip.IsUnspecified() {
			host = "127.0.0.1"
		}
	}
	return net.JoinHostPort(host, strconv.Itoa(vmspec.BuilderPort(pool, n)))
}

// checkPort connects to the forwarded or direct SSH port of a running build
// box and sets PortClosed and PortClosedFor in its view. With mutate it
// remembers since when the port is closed. Only a refused connection counts:
// a timeout or an address that is down says nothing about the forward, and a
// restart would not fix it.
func (m *Manager) checkPort(ctx context.Context, pool *config.Pool, v *VMView, now time.Time, mutate bool) {
	addr := buildboxAddr(m.Cfg != nil && m.Cfg.IsIncus(), pool, v.Name, v.Address)
	if addr == "" {
		if mutate {
			m.mu.Lock()
			delete(m.portClosedAt, v.Name)
			m.mu.Unlock()
		}
		return
	}
	err := m.DialPort(ctx, addr)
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
		m.Log.Printf("%s: its port %s refuses connections: %v", v.Name, addr, err)
	}
	if ok {
		v.PortClosedFor = now.Sub(at)
	}
}
