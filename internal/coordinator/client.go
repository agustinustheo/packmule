package coordinator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// APIError is an error HTTP response returned by the coordinator.
type APIError struct {
	Method     string
	Path       string
	StatusCode int
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("coordinator %s %s: %d %s (%s)", e.Method, e.Path, e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("coordinator %s %s: %d %s", e.Method, e.Path, e.StatusCode, e.Message)
}

// Client talks to a Packmule coordinator over HTTP(S).
type Client struct {
	BaseURL string
	HTTP    *http.Client
	Token   func(ctx context.Context) (string, error)
}

// TokenSource reads a coordinator bearer token from an environment variable or
// an optional command. The token itself is never included in errors.
func TokenSource(env string, command []string) func(ctx context.Context) (string, error) {
	var mu sync.Mutex
	var cached string
	var at time.Time
	return func(ctx context.Context) (string, error) {
		if env != "" {
			if v := strings.TrimSpace(os.Getenv(env)); v != "" {
				return v, nil
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if cached != "" && time.Since(at) < 5*time.Minute {
			return cached, nil
		}
		if len(command) == 0 {
			return "", fmt.Errorf("no coordinator token: set %s or coordinator.token_command", env)
		}
		c := exec.CommandContext(ctx, command[0], command[1:]...)
		c.Stderr = io.Discard
		out, err := c.Output()
		if err != nil {
			return "", fmt.Errorf("no coordinator token: %s failed: %v", command[0], err)
		}
		tok := strings.TrimSpace(string(out))
		if tok == "" {
			return "", fmt.Errorf("no coordinator token: %s printed nothing", command[0])
		}
		cached, at = tok, time.Now()
		return tok, nil
	}
}

func (c *Client) do(ctx context.Context, method, path string, auth bool, body, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+"/"+strings.TrimPrefix(path, "/"), rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "packmule")
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		if c.Token == nil {
			return 0, fmt.Errorf("coordinator %s %s: no token source configured", method, path)
		}
		tok, err := c.Token(ctx)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	// Redirects could forward credentials or fleet data to another endpoint.
	client := *hc
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("coordinator %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 300 {
		var er ErrorResponse
		_ = json.Unmarshal(data, &er)
		if er.Error == "" {
			er.Error = http.StatusText(resp.StatusCode)
		}
		return resp.StatusCode, &APIError{
			Method:     method,
			Path:       path,
			StatusCode: resp.StatusCode,
			Code:       er.Status,
			Message:    er.Error,
		}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("coordinator %s %s: invalid response JSON: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}

// Healthz checks whether the coordinator is alive.
func (c *Client) Healthz(ctx context.Context) error {
	_, err := c.do(ctx, http.MethodGet, "/healthz", false, nil, nil)
	return err
}

// Heartbeat posts host pool capacity and reservation updates and returns
// reservations assigned to this host.
func (c *Client) Heartbeat(ctx context.Context, req HeartbeatRequest) (*HeartbeatResponse, error) {
	var out HeartbeatResponse
	if _, err := c.do(ctx, http.MethodPost, "/v1/agents/heartbeat", true, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Status returns the coordinator's host and reservation status (agent auth).
func (c *Client) Status(ctx context.Context) (*StatusResponse, error) {
	var out StatusResponse
	if _, err := c.do(ctx, http.MethodGet, "/v1/status", true, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Reserve atomically requests a runner slot reservation (router auth).
func (c *Client) Reserve(ctx context.Context, req ReserveRequest) (*ReservationResponse, int, error) {
	var out ReservationResponse
	code, err := c.do(ctx, http.MethodPost, "/v1/reservations", true, req, &out)
	if err != nil {
		return nil, code, err
	}
	return &out, code, nil
}

// GetReservation fetches a reservation by ID (router auth).
func (c *Client) GetReservation(ctx context.Context, id string) (*ReservationResponse, error) {
	var out ReservationResponse
	if _, err := c.do(ctx, http.MethodGet, "/v1/reservations/"+id, true, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CancelReservation cancels a non-running reservation (router auth).
func (c *Client) CancelReservation(ctx context.Context, id string) (*ReservationResponse, int, error) {
	var out ReservationResponse
	code, err := c.do(ctx, http.MethodPost, "/v1/reservations/"+id+"/cancel", true, nil, &out)
	if err != nil {
		return nil, code, err
	}
	return &out, code, nil
}
