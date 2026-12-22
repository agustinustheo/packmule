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

// Longer than the 3 seconds Linux takes to report that a guest without its IPv4
// address is unreachable (EHOSTUNREACH).
const portTimeout = 5 * time.Second

func dialPort(ctx context.Context, addr string) error {
	c, err := (&net.Dialer{Timeout: portTimeout}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return c.Close()
}

// buildboxAddr returns the address dialed to reach a build box's SSH server.
func buildboxAddr(isIncus bool, pool *config.Pool, vmName, directAddr string) string {
	return buildboxHostPort(isIncus, pool, vmName, directAddr, true)
}

func buildboxHostPort(isIncus bool, pool *config.Pool, vmName, directAddr string, forDial bool) string {
	_, n, _ := vmspec.ParseVMName(vmName)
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
		if forDial && ip.IsUnspecified() {
			host = "127.0.0.1"
		}
	}
	return net.JoinHostPort(host, strconv.Itoa(vmspec.BuilderPort(pool, n)))
}

func (m *Manager) checkPort(ctx context.Context, pool *config.Pool, v *VMView, now time.Time, mutate bool) {
	clear := func() {
		if mutate {
			m.mu.Lock()
			delete(m.portClosedAt, v.Name)
			m.mu.Unlock()
		}
	}
	isIncus := m.Cfg != nil && m.Cfg.IsIncus()
	addr := buildboxAddr(isIncus, pool, v.Name, v.Address)
	// An Incus VM that listens on loopback and lost its address has none to dial.
	err := error(syscall.EHOSTUNREACH)
	if addr != "" {
		err = m.DialPort(ctx, addr)
	}
	// Incus forwards the port to the guest's address, so there "no route to host"
	// means that the guest lost it. Elsewhere it can mean that listen is down.
	if !errors.Is(err, syscall.ECONNREFUSED) && !(isIncus && errors.Is(err, syscall.EHOSTUNREACH)) {
		clear()
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	v.PortClosed = true
	at, ok := m.portClosedAt[v.Name]
	if !ok && mutate {
		at, ok = now, true
		m.portClosedAt[v.Name] = at
		m.Log.Printf("%s: its port cannot be reached: %v", v.Name, err)
	}
	if ok {
		v.PortClosedFor = now.Sub(at)
	}
}
