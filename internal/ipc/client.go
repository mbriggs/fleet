package ipc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/mbriggs/fleet/internal/api"
	"github.com/mbriggs/fleet/internal/fleet"
)

const maxResponseBytes = 16 * 1024 * 1024

// IsAgentEnv reports whether the process is running inside a supervised Fleet agent session.
// Checks session-scoped markers rather than FLEET_AGENT_SOCKET overrides.
func IsAgentEnv() bool {
	for _, key := range []string{"FLEET_RUN_TOKEN", "FLEET_RUN_ID", "FLEET_AGENT_ID"} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
}

// Client is a zero-TLS HTTP/1.1 client over admin.sock or agent.sock with peer UID verification.
type Client struct {
	Rationale   string
	socketPath  string
	bearerToken string
	http        *http.Client
}

// FromEnv selects agent.sock when inside an agent session (never falling back to admin.sock),
// or admin.sock for operator CLI invocations.
func FromEnv(paths fleet.Paths) *Client {
	if IsAgentEnv() {
		return New(paths.AgentSocket, strings.TrimSpace(os.Getenv("FLEET_RUN_TOKEN")))
	}
	return ForAdmin(paths)
}

// ForAdmin returns a client targeting admin.sock without a bearer token.
func ForAdmin(paths fleet.Paths) *Client {
	return New(paths.AdminSocket, "")
}

// New constructs a UDS HTTP client for socketPath with an optional bearer token.
func New(socketPath, bearerToken string) *Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			conn, err := dialer.DialContext(ctx, "unix", socketPath)
			if err != nil {
				return nil, fmt.Errorf("could not connect to fleet daemon at %s (is `fleet daemon` running?): %w", socketPath, err)
			}
			if err := verifyPeerUID(conn, socketPath); err != nil {
				_ = conn.Close()
				return nil, err
			}
			return conn, nil
		},
		DisableKeepAlives: true,
	}
	return &Client{
		socketPath:  socketPath,
		bearerToken: bearerToken,
		http: &http.Client{
			Transport: transport,
			Timeout:   0, // caller controls deadline via ctx (fleet ask / --wait can run for minutes)
		},
	}
}

// SocketPath returns the target Unix domain socket path.
func (c *Client) SocketPath() string { return c.socketPath }

func (c *Client) Get(ctx context.Context, pathAndQuery string, dst any) error {
	return c.sendJSON(ctx, http.MethodGet, pathAndQuery, nil, dst)
}

func (c *Client) Post(ctx context.Context, pathAndQuery string, body, dst any) error {
	return c.sendJSON(ctx, http.MethodPost, pathAndQuery, body, dst)
}

func (c *Client) PostEmpty(ctx context.Context, pathAndQuery string, dst any) error {
	return c.sendJSON(ctx, http.MethodPost, pathAndQuery, nil, dst)
}

func (c *Client) Put(ctx context.Context, pathAndQuery string, body, dst any) error {
	return c.sendJSON(ctx, http.MethodPut, pathAndQuery, body, dst)
}

func (c *Client) Delete(ctx context.Context, pathAndQuery string, dst any) error {
	return c.sendJSON(ctx, http.MethodDelete, pathAndQuery, nil, dst)
}

// GetWithTimeout is a convenience helper for quick health checks (e.g. install / doctor).
func (c *Client) GetWithTimeout(pathAndQuery string, timeout time.Duration, dst any) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return c.Get(ctx, pathAndQuery, dst)
}

func (c *Client) sendJSON(ctx context.Context, method, pathAndQuery string, body, dst any) error {
	var bodyReader io.Reader
	hasBody := false
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("serializing request body: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
		hasBody = true
	}

	req, err := http.NewRequestWithContext(ctx, method, "http://localhost"+pathAndQuery, bodyReader)
	if err != nil {
		return fmt.Errorf("building HTTP request: %w", err)
	}
	req.Host = "localhost"
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Rationale != "" {
		req.Header.Set("X-Fleet-Reason", strings.Join(strings.Fields(c.Rationale), " "))
	}
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		var opErr *net.OpError
		if errors.As(err, &opErr) {
			return fmt.Errorf("could not connect to fleet daemon at %s (is `fleet daemon` running?): %w", c.socketPath, err)
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("reading response body: %w", err)
	}
	if len(data) > maxResponseBytes {
		return fmt.Errorf("daemon response exceeded %d bytes", maxResponseBytes)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := strings.TrimSpace(string(data))
		var errResp api.ErrorResponse
		if json.Unmarshal(data, &errResp) == nil && strings.TrimSpace(errResp.Error) != "" {
			detail = strings.TrimSpace(errResp.Error)
		}
		if detail == "" {
			return fmt.Errorf("daemon returned HTTP %s", resp.Status)
		}
		return errors.New(detail)
	}

	if dst == nil {
		return nil
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("decoding JSON response from %s: %w (%s)", pathAndQuery, err, string(data))
	}
	return nil
}
