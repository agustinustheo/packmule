package coordinator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/agustinustheo/packmule/internal/github"
)

// APIError is an error HTTP response returned by the coordinator.
type APIError struct {
	Method, Path, Code, Message string
	StatusCode                  int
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

func TokenSource(env string, command []string) func(ctx context.Context) (string, error) {
	return github.CachedTokenSource("coordinator", "coordinator.token_command", env, command, true, "")
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

var defaultHTTPClient = &http.Client{
	Timeout:       10 * time.Second,
	Transport:     github.PooledTransport(),
	CheckRedirect: noRedirect,
}

func (c *Client) do(ctx context.Context, method, path string, auth bool, timeout time.Duration, body, out any) (int, error) {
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
	base := defaultHTTPClient
	if c.HTTP != nil {
		base = c.HTTP
	}
	cp := *base
	cp.CheckRedirect = noRedirect
	if timeout > 0 && (cp.Timeout == 0 || cp.Timeout < timeout) {
		cp.Timeout = timeout
	}
	resp, err := cp.Do(req)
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
		return resp.StatusCode, &APIError{Method: method, Path: path, StatusCode: resp.StatusCode, Code: er.Status, Message: er.Error}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("coordinator %s %s: invalid response JSON: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}

func (c *Client) Healthz(ctx context.Context) error {
	_, err := c.do(ctx, http.MethodGet, "/healthz", false, 0, nil, nil)
	return err
}

func (c *Client) Heartbeat(ctx context.Context, req HeartbeatRequest) (*HeartbeatResponse, error) {
	return c.HeartbeatWait(ctx, req, 0)
}

// HeartbeatWait posts a heartbeat and, when wait > 0, asks the coordinator to
// hold the response until work arrives or wait elapses.
func (c *Client) HeartbeatWait(ctx context.Context, req HeartbeatRequest, wait time.Duration) (*HeartbeatResponse, error) {
	path := "/v1/agents/heartbeat"
	timeout := time.Duration(0)
	if wait > 0 {
		path += "?wait=" + wait.Round(time.Millisecond).String()
		timeout = wait + 10*time.Second
	}
	var out HeartbeatResponse
	if _, err := c.do(ctx, http.MethodPost, path, true, timeout, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Status(ctx context.Context) (*StatusResponse, error) {
	var out StatusResponse
	if _, err := c.do(ctx, http.MethodGet, "/v1/status", true, 0, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Reserve(ctx context.Context, req ReserveRequest) (*ReservationResponse, int, error) {
	var out ReservationResponse
	code, err := c.do(ctx, http.MethodPost, "/v1/reservations", true, 0, req, &out)
	if err != nil {
		return nil, code, err
	}
	return &out, code, nil
}

func (c *Client) GetReservation(ctx context.Context, id string) (*ReservationResponse, error) {
	var out ReservationResponse
	if _, err := c.do(ctx, http.MethodGet, "/v1/reservations/"+id, true, 0, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) CancelReservation(ctx context.Context, id string) (*ReservationResponse, int, error) {
	var out ReservationResponse
	code, err := c.do(ctx, http.MethodPost, "/v1/reservations/"+id+"/cancel", true, 0, nil, &out)
	if err != nil {
		return nil, code, err
	}
	return &out, code, nil
}
