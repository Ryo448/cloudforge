package databases

import (
	"context"
	"errors"
	"net"
	"strconv"
	"time"
)

func (m *Manager) ConfigureDatabaseTunnel(owner, id string, publish func() error) error {
	m.mu.Lock()
	r, err := m.get(owner, id)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	if m.active[id] {
		m.mu.Unlock()
		return ErrConflict
	}
	if r.State != "running" || !m.tlsAvailable(r) {
		m.mu.Unlock()
		return errors.New("inicie o banco e aguarde a validação do TLS")
	}
	m.active[id] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.active, id)
		m.mu.Unlock()
	}()
	return publish()
}

// OpenDatabaseTunnel gives cloudflared a private port dedicated to one managed instance.
func (m *Manager) OpenDatabaseTunnel(owner, id string) (int, context.CancelFunc, error) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return 0, nil, err
	}
	stop := serveDatabaseRelay(context.Background(), listener, net.IP.IsLoopback, func(ctx context.Context) (net.Conn, error) {
		return m.dialDatabaseTunnel(ctx, owner, id)
	})
	return listener.Addr().(*net.TCPAddr).Port, stop, nil
}

const tunnelCacheTTL = 30 * time.Second

func (m *Manager) dialTunnelTarget(ctx context.Context, port int) (net.Conn, error) {
	addr := net.JoinHostPort(localHost, strconv.Itoa(port))
	if m.dialTunnel != nil {
		return m.dialTunnel(ctx, "tcp4", addr)
	}
	dialer := net.Dialer{Timeout: 2 * time.Second}
	return dialer.DialContext(ctx, "tcp4", addr)
}

func (m *Manager) dialDatabaseTunnel(ctx context.Context, owner, id string) (net.Conn, error) {
	key := tunnelCacheKey{owner: owner, id: id}
	now := time.Now()

	m.mu.Lock()
	stamp := m.ready[id]
	if cached, ok := m.tunnelCache[key]; ok && stamp != "" && cached.stamp == stamp && cached.port > 0 && now.Sub(cached.validatedAt) < tunnelCacheTTL {
		m.mu.Unlock()
		conn, err := m.dialTunnelTarget(ctx, cached.port)
		if err != nil {
			m.mu.Lock()
			if cur, exists := m.tunnelCache[key]; exists && cur == cached {
				delete(m.tunnelCache, key)
			}
			m.mu.Unlock()
			return nil, err
		}
		return conn, nil
	}

	r, err := m.get(owner, id)
	if err != nil || r.State != "running" || !m.tlsAvailable(r) || r.Port < 1 || r.Port != r.ReservedPort {
		delete(m.tunnelCache, key)
		m.mu.Unlock()
		return nil, ErrUnavailable
	}
	s, err := m.secrets(r)
	started := m.ready[r.ID]
	m.mu.Unlock()
	if err != nil || s.TLS == nil {
		return nil, ErrUnavailable
	}
	probe, err := dialTLS(ctx, r, s.TLS, r.Port)
	if err != nil {
		return nil, ErrUnavailable
	}
	_ = probe.Close()

	m.mu.Lock()
	current, err := m.get(owner, id)
	if err != nil || current.State != "running" || current.Port != r.Port || started != m.ready[id] || !m.tlsAvailable(current) {
		delete(m.tunnelCache, key)
		m.mu.Unlock()
		return nil, ErrUnavailable
	}
	if m.tunnelCache == nil {
		m.tunnelCache = map[tunnelCacheKey]tunnelTarget{}
	}
	entry := tunnelTarget{port: r.Port, stamp: started, validatedAt: time.Now()}
	m.tunnelCache[key] = entry
	m.mu.Unlock()

	conn, err := m.dialTunnelTarget(ctx, r.Port)
	if err != nil {
		m.mu.Lock()
		if cur, exists := m.tunnelCache[key]; exists && cur == entry {
			delete(m.tunnelCache, key)
		}
		m.mu.Unlock()
		return nil, err
	}
	return conn, nil
}
