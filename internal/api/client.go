package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
)

// Client is the thin HTTP/JSON client used by CLI commands and the Herdr Mod.
type Client struct {
	BaseURL    string
	Token      string
	Actor      string
	HTTPClient *http.Client
}

func NewClient(cfg ClientConfig) *Client {
	return &Client{
		BaseURL: strings.TrimRight(cfg.CoordinatorURL, "/"),
		Token:   cfg.Token,
		Actor:   cfg.ActorName,
		HTTPClient: &http.Client{
			Timeout: 60 * time.Second,
		},
	}
}

func (c *Client) Health(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(ctx, http.MethodGet, "/v1/health", nil, &out)
	return out, err
}

func (c *Client) Snapshot(ctx context.Context, project string, limit, offset int) (store.Snapshot, error) {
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
	var out store.Snapshot
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

type EventsResponse struct {
	Events    []domain.Event `json:"events"`
	LatestSeq int64          `json:"latest_seq"`
}

func (c *Client) Events(ctx context.Context, since int64, limit int) (EventsResponse, error) {
	q := url.Values{}
	q.Set("since", strconv.FormatInt(since, 10))
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out EventsResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/events?"+q.Encode(), nil, &out)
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
	err := c.doJSON(ctx, http.MethodPost, "/v1/commands", reqBody, &out)
	return out, err
}

func (c *Client) doJSON(ctx context.Context, method, path string, body any, out any) error {
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bodyReader)
	if err != nil {
		return err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if c.Actor != "" {
		req.Header.Set("X-Cohere-Actor", c.Actor)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("coordinator HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	if out != nil {
		return json.Unmarshal(respBytes, out)
	}
	return nil
}
