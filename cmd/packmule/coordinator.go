package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/agustinustheo/packmule/internal/config"
	"github.com/agustinustheo/packmule/internal/coordinator"
)

func (a *app) cmdCoordinator(ctx context.Context, args []string) (int, error) {
	fs := newFlags("coordinator", "coordinator [--listen 127.0.0.1:8787] [--allow-repo owner/repo,...]")
	listen := fs.String("listen", "127.0.0.1:8787", "address to listen on (defaults to loopback; use a private network address or TLS to expose)")
	agentTokenEnv := fs.String("agent-token-env", "PACKMULE_COORDINATOR_AGENT_TOKEN", "environment variable holding the agent bearer token")
	agentTokenFile := fs.String("agent-token-file", "", "file holding the agent bearer token (overrides --agent-token-env)")
	routerTokenEnv := fs.String("router-token-env", "PACKMULE_COORDINATOR_ROUTER_TOKEN", "environment variable holding the router bearer token")
	routerTokenFile := fs.String("router-token-file", "", "file holding the router bearer token (overrides --router-token-env)")
	hostTTL := fs.Duration("host-ttl", 45*time.Second, "time without heartbeat before a host is considered stale")
	reservationTTL := fs.Duration("reservation-ttl", 10*time.Minute, "default reservation TTL")
	maxReservationTTL := fs.Duration("max-reservation-ttl", 15*time.Minute, "maximum allowed reservation TTL")
	allowRepos := fs.String("allow-repo", "", "comma-separated allowlist of owner/name repositories")
	tlsCert := fs.String("tls-cert", "", "path to TLS certificate PEM file")
	tlsKey := fs.String("tls-key", "", "path to TLS private key PEM file")
	if ok, code := parseFlags(fs, args); !ok {
		return code, nil
	}
	if fs.NArg() > 0 {
		return 2, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if (*tlsCert == "") != (*tlsKey == "") {
		return 2, errors.New("--tls-cert and --tls-key must be set together")
	}

	if *hostTTL <= 0 || *reservationTTL < 30*time.Second || *reservationTTL > *maxReservationTTL {
		return 2, errors.New("host TTL must be positive and reservation TTL must be between 30s and the maximum reservation TTL")
	}
	agentTok, err := readToken(*agentTokenFile, *agentTokenEnv, "agent")
	if err != nil {
		return 2, err
	}
	routerTok, err := readToken(*routerTokenFile, *routerTokenEnv, "router")
	if err != nil {
		return 2, err
	}

	var repos []string
	if strings.TrimSpace(*allowRepos) != "" {
		for _, r := range strings.Split(*allowRepos, ",") {
			r = strings.TrimSpace(r)
			if r != "" {
				repos = append(repos, r)
			}
		}
	}

	logger := a.logger()
	handler, err := coordinator.NewServer(coordinator.ServerConfig{
		AgentToken:            agentTok,
		RouterToken:           routerTok,
		HostTTL:               *hostTTL,
		DefaultReservationTTL: *reservationTTL,
		MaxReservationTTL:     *maxReservationTTL,
		AllowedRepos:          repos,
		Log:                   logger,
	})
	if err != nil {
		return 2, err
	}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return 1, fmt.Errorf("cannot listen on %s: %w", *listen, err)
	}

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	if !isLoopbackAddr(ln.Addr().String()) && *tlsCert == "" {
		logger.Printf("coordinator: warning: listening on non-loopback %s without TLS; deploy only on a private network (Tailscale/WireGuard/LAN) or enable --tls-cert/--tls-key", ln.Addr())
	}
	scheme := "http"
	if *tlsCert != "" {
		scheme = "https"
	}
	logger.Printf("coordinator listening on %s://%s (host_ttl=%s, default_ttl=%s, max_ttl=%s)", scheme, ln.Addr(), *hostTTL, *reservationTTL, *maxReservationTTL)

	errCh := make(chan error, 1)
	go func() {
		if *tlsCert != "" {
			errCh <- srv.ServeTLS(ln, *tlsCert, *tlsKey)
		} else {
			errCh <- srv.Serve(ln)
		}
	}()

	select {
	case <-ctx.Done():
		logger.Printf("coordinator stopping")
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return 0, nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return 0, nil
		}
		return 1, err
	}
}

func readToken(filePath, envName, role string) (string, error) {
	if strings.TrimSpace(filePath) != "" {
		b, err := os.ReadFile(config.ExpandHome(filePath))
		if err != nil {
			return "", fmt.Errorf("cannot read %s token file %s: %w", role, filePath, err)
		}
		tok := strings.TrimSpace(string(b))
		if tok == "" {
			return "", fmt.Errorf("%s token file %s is empty", role, filePath)
		}
		return tok, nil
	}
	tok := strings.TrimSpace(os.Getenv(envName))
	if tok == "" {
		return "", fmt.Errorf("missing %s token: set %s or pass --%s-token-file", role, envName, role)
	}
	return tok, nil
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func coordinatorFor(cfg *config.Config) *coordinator.Client {
	if cfg.Coordinator.URL == "" {
		return nil
	}
	return &coordinator.Client{
		BaseURL: cfg.Coordinator.URL,
		Token:   coordinator.TokenSource(cfg.Coordinator.TokenEnv, cfg.Coordinator.TokenCommand),
	}
}

func hasCoordinatedPools(cfg *config.Config) bool {
	for i := range cfg.Pools {
		if cfg.Pools[i].IsCoordinatedRunner() {
			return true
		}
	}
	return false
}
