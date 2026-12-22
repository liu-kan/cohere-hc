package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
)

// Client is the thin HTTP/JSON client used by CLI commands and the Herdr Mod.
// It supports multiple coordinator URLs with automatic Leader caching and idempotent failover retries.
type Client struct {
	BaseURL       string
	BaseURLs      []string
	Token         string
	ClusterSecret string
	Actor         string
	HTTPClient    *http.Client

	mu           sync.Mutex
	preferredURL string
}

func NewClient(cfg ClientConfig) *Client {
	eps := cfg.Endpoints()
	cleaned := make([]string, 0, len(eps))
	for _, u := range eps {
		cleaned = append(cleaned, strings.TrimRight(u, "/"))
	}
	primary := ""
	if len(cleaned) > 0 {
		primary = cleaned[0]
	}
	return &Client{
		BaseURL:       primary,
		BaseURLs:      cleaned,
		Token:         cfg.Token,
		ClusterSecret: cfg.ClusterSecret,
		Actor:         cfg.ActorName,
		preferredURL:  primary,
		HTTPClient: &http.Client{
			Timeout: 60 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (c *Client) candidateURLs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := make(map[string]bool)
	var out []string
	if c.preferredURL != "" {
		u := strings.TrimRight(c.preferredURL, "/")
		seen[u] = true
		out = append(out, u)
	}
	for _, raw := range c.BaseURLs {
		u := strings.TrimRight(raw, "/")
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	if c.BaseURL != "" {
		u := strings.TrimRight(c.BaseURL, "/")
		if !seen[u] {
			out = append(out, u)
		}
	}
	return out
}

func (c *Client) rememberLeader(leaderURL string) {
	u := strings.TrimRight(strings.TrimSpace(leaderURL), "/")
	if u == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.preferredURL = u
	for _, existing := range c.BaseURLs {
		if strings.TrimRight(existing, "/") == u {
			return
		}
	}
	c.BaseURLs = append(c.BaseURLs, u)
}

func (c *Client) Health(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(ctx, http.MethodGet, "/v1/health", nil, nil, &out)
	return out, err
}

func (c *Client) ClusterStatus(ctx context.Context) (domain.ClusterStatus, error) {
	var out domain.ClusterStatus
	err := c.doJSON(ctx, http.MethodGet, "/v1/cluster/status", nil, nil, &out)
	return out, err
}

func (c *Client) ClusterJoin(ctx context.Context, peer domain.ClusterPeer) error {
	hdrs := map[string]string{}
	if c.ClusterSecret != "" {
		hdrs["X-Cohere-Cluster-Secret"] = c.ClusterSecret
	}
	return c.doJSON(ctx, http.MethodPost, "/v1/cluster/join", peer, hdrs, nil)
}

func (c *Client) ClusterRemove(ctx context.Context, nodeID string) error {
	hdrs := map[string]string{}
	if c.ClusterSecret != "" {
		hdrs["X-Cohere-Cluster-Secret"] = c.ClusterSecret
	}
	return c.doJSON(ctx, http.MethodPost, "/v1/cluster/remove", map[string]string{"node_id": nodeID}, hdrs, nil)
}

func (c *Client) ClusterTransferLeader(ctx context.Context) error {
	hdrs := map[string]string{}
	if c.ClusterSecret != "" {
		hdrs["X-Cohere-Cluster-Secret"] = c.ClusterSecret
	}
	return c.doJSON(ctx, http.MethodPost, "/v1/cluster/transfer-leader", map[string]any{}, hdrs, nil)
}

// SnapshotResponse extends store.Snapshot with optional cluster_status.
type SnapshotResponse struct {
	store.Snapshot
	ClusterStatus *domain.ClusterStatus `json:"cluster_status,omitempty"`
}

func (c *Client) Snapshot(ctx context.Context, project string, limit, offset int) (SnapshotResponse, error) {
	q := url.Values{}
	if project != "" {
		q.Set("project", project)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if offset > 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	path := "/v1/snapshot"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out SnapshotResponse
	err := c.doJSON(ctx, http.MethodGet, path, nil, nil, &out)
	return out, err
}

type EventsResponse struct {
	Events        []domain.Event        `json:"events"`
	LatestSeq     int64                 `json:"latest_seq"`
	ClusterStatus *domain.ClusterStatus `json:"cluster_status,omitempty"`
}

func (c *Client) Events(ctx context.Context, since int64, limit int) (EventsResponse, error) {
	q := url.Values{}
	q.Set("since", strconv.FormatInt(since, 10))
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out EventsResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/events?"+q.Encode(), nil, nil, &out)
	return out, err
}

func (c *Client) Command(ctx context.Context, commandID, action string, payload any) (CommandResponse, error) {
	if commandID == "" {
		commandID = store.NewID("cmd")
	}
	var raw json.RawMessage
	switch v := payload.(type) {
	case nil:
		raw = json.RawMessage(`{}`)
	case json.RawMessage:
		raw = v
	case []byte:
		raw = v
	case string:
		raw = json.RawMessage(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return CommandResponse{}, err
		}
		raw = b
	}
	reqBody := CommandRequest{
		CommandID: commandID,
		Action:    action,
		Payload:   raw,
	}
	var out CommandResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/commands", reqBody, nil, &out)
	return out, err
}

func (c *Client) doJSON(ctx context.Context, method, path string, body any, extraHeaders map[string]string, out any) error {
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}

	urls := c.candidateURLs()
	if len(urls) == 0 {
		return errors.New("no coordinator_url configured")
	}

	var lastErr error
	// Try each candidate URL; follow X-Cohere-Leader-URL redirects cleanly.
	visited := make(map[string]bool)
	queue := append([]string(nil), urls...)

	for len(queue) > 0 {
		base := queue[0]
		queue = queue[1:]
		if visited[base] {
			continue
		}
		visited[base] = true

		var bodyReader io.Reader
		if bodyBytes != nil {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, base+path, bodyReader)
		if err != nil {
			lastErr = err
			continue
		}
		if c.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}
		if c.Actor != "" {
			req.Header.Set("X-Cohere-Actor", c.Actor)
		}
		if bodyBytes != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}

		resp, err := c.HTTPClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		respBytes, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}

		if leaderHint := resp.Header.Get("X-Cohere-Leader-URL"); leaderHint != "" {
			c.rememberLeader(leaderHint)
			if resp.StatusCode == http.StatusTemporaryRedirect || resp.StatusCode == http.StatusServiceUnavailable {
				hint := strings.TrimRight(leaderHint, "/")
				if !visited[hint] {
					queue = append([]string{hint}, queue...)
				}
				lastErr = fmt.Errorf("coordinator HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
				continue
			}
		}

		if resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusTemporaryRedirect {
			lastErr = fmt.Errorf("coordinator HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("coordinator HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
		}

		c.rememberLeader(base)
		if out != nil {
			return json.Unmarshal(respBytes, out)
		}
		return nil
	}
	return lastErr
}
