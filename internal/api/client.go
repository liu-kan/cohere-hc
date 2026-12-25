package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

// Client is the thin HTTP/JSON client used by CLI commands and the Herdr Mod.
// It supports multiple coordinator URLs with automatic Leader caching, persistent peer discovery,
// fast dial timeouts, and idempotent failover retries.
type Client struct {
	BaseURL       string
	BaseURLs      []string
	Token         string
	ClusterSecret string
	Actor         string
	CachePath     string
	HTTPClient    *http.Client

	mu           sync.Mutex
	preferredURL string
}

type endpointCacheFile struct {
	Clusters map[string]endpointCacheEntry `json:"clusters"`
}

type endpointCacheEntry struct {
	LeaderURL string    `json:"leader_url,omitempty"`
	PeerURLs  []string  `json:"peer_urls,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

func fastHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	tr := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   2 * time.Second,
			KeepAlive: 15 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   2 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		IdleConnTimeout:       30 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func NewClient(cfg ClientConfig) *Client {
	eps := cfg.Endpoints()
	cleaned := make([]string, 0, len(eps))
	seen := make(map[string]bool)
	for _, u := range eps {
		cu := strings.TrimRight(strings.TrimSpace(u), "/")
		if cu != "" && !seen[cu] {
			seen[cu] = true
			cleaned = append(cleaned, cu)
		}
	}
	primary := ""
	if len(cleaned) > 0 {
		primary = cleaned[0]
	}
	cli := &Client{
		BaseURL:       primary,
		BaseURLs:      cleaned,
		Token:         cfg.Token,
		ClusterSecret: cfg.ClusterSecret,
		Actor:         cfg.ActorName,
		CachePath:     cfg.CachePath,
		preferredURL:  primary,
		HTTPClient:    fastHTTPClient(15 * time.Second),
	}
	cli.loadEndpointCache()
	return cli
}

func (c *Client) cacheKey() string {
	sum := sha256.Sum256([]byte(c.Token))
	return hex.EncodeToString(sum[:8])
}

func (c *Client) loadEndpointCache() {
	if c.CachePath == "" || c.Token == "" {
		return
	}
	b, err := os.ReadFile(c.CachePath)
	if err != nil {
		return
	}
	var cf endpointCacheFile
	if err := json.Unmarshal(b, &cf); err != nil || cf.Clusters == nil {
		return
	}
	entry, ok := cf.Clusters[c.cacheKey()]
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := make(map[string]bool, len(c.BaseURLs))
	for _, u := range c.BaseURLs {
		seen[strings.TrimRight(u, "/")] = true
	}
	if leader := strings.TrimRight(strings.TrimSpace(entry.LeaderURL), "/"); leader != "" {
		c.preferredURL = leader
		if !seen[leader] {
			seen[leader] = true
			c.BaseURLs = append(c.BaseURLs, leader)
		}
	}
	for _, p := range entry.PeerURLs {
		pu := strings.TrimRight(strings.TrimSpace(p), "/")
		if pu != "" && !seen[pu] {
			seen[pu] = true
			c.BaseURLs = append(c.BaseURLs, pu)
		}
	}
}

func (c *Client) saveEndpointCacheLocked() {
	if c.CachePath == "" || c.Token == "" {
		return
	}
	var cf endpointCacheFile
	if b, err := os.ReadFile(c.CachePath); err == nil {
		_ = json.Unmarshal(b, &cf)
	}
	if cf.Clusters == nil {
		cf.Clusters = make(map[string]endpointCacheEntry)
	}
	peers := make([]string, 0, len(c.BaseURLs))
	seen := make(map[string]bool)
	for _, u := range c.BaseURLs {
		cu := strings.TrimRight(strings.TrimSpace(u), "/")
		if cu != "" && !seen[cu] {
			seen[cu] = true
			peers = append(peers, cu)
		}
	}
	key := c.cacheKey()
	prev := cf.Clusters[key]
	if prev.LeaderURL == c.preferredURL && len(prev.PeerURLs) == len(peers) {
		same := true
		for i := range peers {
			if prev.PeerURLs[i] != peers[i] {
				same = false
				break
			}
		}
		if same {
			return
		}
	}
	cf.Clusters[key] = endpointCacheEntry{
		LeaderURL: c.preferredURL,
		PeerURLs:  peers,
		UpdatedAt: time.Now().UTC(),
	}
	data, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(c.CachePath), 0o700)
	tmp := c.CachePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err == nil {
		_ = os.Rename(tmp, c.CachePath)
	}
}

func (c *Client) recordClusterEndpoints(cst *domain.ClusterStatus) {
	if cst == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := make(map[string]bool, len(c.BaseURLs))
	for _, u := range c.BaseURLs {
		seen[strings.TrimRight(u, "/")] = true
	}
	for _, p := range cst.Peers {
		pu := strings.TrimRight(strings.TrimSpace(p.HTTPURL), "/")
		if pu != "" && !seen[pu] {
			seen[pu] = true
			c.BaseURLs = append(c.BaseURLs, pu)
		}
	}
	if leader := strings.TrimRight(strings.TrimSpace(cst.LeaderHTTPURL), "/"); leader != "" {
		c.preferredURL = leader
		if !seen[leader] {
			seen[leader] = true
			c.BaseURLs = append(c.BaseURLs, leader)
		}
	}
	c.saveEndpointCacheLocked()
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
	found := false
	for _, existing := range c.BaseURLs {
		if strings.TrimRight(existing, "/") == u {
			found = true
			break
		}
	}
	if !found {
		c.BaseURLs = append(c.BaseURLs, u)
	}
	c.saveEndpointCacheLocked()
}

func (c *Client) Health(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(ctx, http.MethodGet, "/v1/health", nil, nil, &out)
	return out, err
}

func (c *Client) ClusterStatus(ctx context.Context) (domain.ClusterStatus, error) {
	var out domain.ClusterStatus
	err := c.doJSON(ctx, http.MethodGet, "/v1/cluster/status", nil, nil, &out)
	if err == nil {
		c.recordClusterEndpoints(&out)
	}
	return out, err
}

func (c *Client) ClusterJoin(ctx context.Context, peer domain.ClusterPeer) error {
	return c.ClusterJoinWithPolicy(ctx, peer, nil)
}

func (c *Client) ClusterJoinWithPolicy(ctx context.Context, peer domain.ClusterPeer, patch *domain.ClusterRTTPolicyPatch) error {
	hdrs := map[string]string{}
	if c.ClusterSecret != "" {
		hdrs["X-Cohere-Cluster-Secret"] = c.ClusterSecret
	}
	body := map[string]any{"peer": peer}
	if patch != nil && !patch.IsEmpty() {
		body["rtt_policy"] = patch
	}
	return c.doJSON(ctx, http.MethodPost, "/v1/cluster/join", body, hdrs, nil)
}

func (c *Client) ClusterPatchRTTPolicy(ctx context.Context, patch domain.ClusterRTTPolicyPatch) (domain.ClusterRTTPolicy, error) {
	hdrs := map[string]string{}
	if c.ClusterSecret != "" {
		hdrs["X-Cohere-Cluster-Secret"] = c.ClusterSecret
	}
	var resp struct {
		RTTPolicy domain.ClusterRTTPolicy `json:"rtt_policy"`
	}
	err := c.doJSON(ctx, http.MethodPost, "/v1/cluster/policy", patch, hdrs, &resp)
	return resp.RTTPolicy, err
}

// ReportHerdrAppHeartbeat measures round-trip HTTP RTT from this desktop client to all known
// cluster coordinator peers and posts online presence so Priority-1 herdr-app RTT evaluation works
// even when the desktop does not open an inbound listening port.
func (c *Client) ReportHerdrAppHeartbeat(ctx context.Context, clientID, probeAddr string, peers []domain.ClusterPeer) error {
	rtts := make(map[string]int64)
	var mu sync.Mutex
	var wg sync.WaitGroup
	probeCli := &http.Client{Timeout: 1200 * time.Millisecond}
	for _, p := range peers {
		if p.HTTPURL == "" || p.Witness {
			continue
		}
		peer := p
		wg.Add(1)
		go func() {
			defer wg.Done()
			u := strings.TrimRight(peer.HTTPURL, "/") + "/v1/health"
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				return
			}
			start := time.Now()
			resp, err := probeCli.Do(req)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ms := time.Since(start).Milliseconds()
				mu.Lock()
				rtts[peer.NodeID] = ms
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return c.doJSON(ctx, http.MethodPost, "/v1/cluster/herdr-app/heartbeat", domain.HerdrAppPresence{
		ClientID:     clientID,
		ProbeAddr:    probeAddr,
		ReportedRTTs: rtts,
	}, nil, nil)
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

// WorkerRegisterResponse is returned by /v1/worker/register.
type WorkerRegisterResponse struct {
	OK         bool        `json:"ok"`
	Host       domain.Host `json:"host"`
	LeaseTTLMS int64       `json:"lease_ttl_ms"`
}

// WorkerRegister registers or refreshes an outbound reverse_hc worker node with the active Leader.
func (c *Client) WorkerRegister(ctx context.Context, req WorkerRegisterRequest) (WorkerRegisterResponse, error) {
	var out WorkerRegisterResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/worker/register", req, nil, &out)
	return out, err
}

// WorkerPoll long-polls the active Leader for the next ReverseRPCRequest for hostID.
// Uses a bounded per-poll deadline so Wi-Fi <-> 5G/hotspot network handoffs recover before lease expiry.
func (c *Client) WorkerPoll(ctx context.Context, hostID string, waitMS int) (*transport.ReverseRPCRequest, error) {
	q := url.Values{}
	q.Set("host_id", hostID)
	waitDur := 6 * time.Second
	if waitMS > 0 {
		q.Set("wait_ms", strconv.Itoa(waitMS))
		waitDur = time.Duration(waitMS) * time.Millisecond
	}
	pollCtx, cancel := context.WithTimeout(ctx, waitDur+4*time.Second)
	defer cancel()
	var out struct {
		Request *transport.ReverseRPCRequest `json:"request"`
	}
	err := c.doJSON(pollCtx, http.MethodGet, "/v1/worker/poll?"+q.Encode(), nil, nil, &out)
	return out.Request, err
}

// WorkerRespond posts the result of a ReverseRPCRequest back to the active Leader.
func (c *Client) WorkerRespond(ctx context.Context, hostID string, resp transport.ReverseRPCResponse) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/worker/respond", map[string]any{
		"host_id":  hostID,
		"response": resp,
	}, nil, nil)
}

// WorkerPostEvents forwards local hc terminal events to the active Leader.
func (c *Client) WorkerPostEvents(ctx context.Context, hostID string, events []transport.TerminalEvent) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/worker/events", map[string]any{
		"host_id": hostID,
		"events":  events,
	}, nil, nil)
}

// WorkerUnregister cleanly marks an outbound worker node offline on shutdown (unless SSH fallback is reachable).
func (c *Client) WorkerUnregister(ctx context.Context, hostID string) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/worker/unregister", map[string]any{
		"host_id": hostID,
	}, nil, nil)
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
	if err == nil {
		c.recordClusterEndpoints(out.ClusterStatus)
	}
	return out, err
}

type EventsResponse struct {
	Events        []domain.Event        `json:"events"`
	LatestSeq     int64                 `json:"latest_seq"`
	ClusterStatus *domain.ClusterStatus `json:"cluster_status,omitempty"`
}

// PanelsResponse wraps live cross-node panels, tracked panel_calls, and cluster status.
type PanelsResponse struct {
	PanelListResult
	ClusterStatus *domain.ClusterStatus `json:"cluster_status,omitempty"`
}

func (c *Client) Panels(ctx context.Context, hostID string, includeFinished bool) (PanelsResponse, error) {
	q := url.Values{}
	if hostID != "" {
		q.Set("host", hostID)
	}
	if includeFinished {
		q.Set("all", "true")
	}
	path := "/v1/panels"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out PanelsResponse
	err := c.doJSON(ctx, http.MethodGet, path, nil, nil, &out)
	if err == nil {
		c.recordClusterEndpoints(out.ClusterStatus)
	}
	return out, err
}

func (c *Client) GetPanelCall(ctx context.Context, callID string) (domain.PanelCall, error) {
	q := url.Values{}
	q.Set("id", callID)
	var out domain.PanelCall
	err := c.doJSON(ctx, http.MethodGet, "/v1/panel-calls?"+q.Encode(), nil, nil, &out)
	return out, err
}

func (c *Client) GetPanelCallStatus(ctx context.Context, callID string, includeTail bool) (PanelCallStatusView, error) {
	q := url.Values{}
	q.Set("id", callID)
	if !includeTail {
		q.Set("tail", "false")
	}
	var out PanelCallStatusView
	err := c.doJSON(ctx, http.MethodGet, "/v1/panel-calls/status?"+q.Encode(), nil, nil, &out)
	return out, err
}

func (c *Client) WaitPanelCalls(ctx context.Context, req WaitPanelCallsRequest) (WaitPanelCallsResponse, error) {
	var out WaitPanelCallsResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/panel-calls/wait", req, nil, &out)
	return out, err
}

func (c *Client) Events(ctx context.Context, since int64, limit int) (EventsResponse, error) {
	q := url.Values{}
	q.Set("since", strconv.FormatInt(since, 10))
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out EventsResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/events?"+q.Encode(), nil, nil, &out)
	if err == nil {
		c.recordClusterEndpoints(out.ClusterStatus)
	}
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
			hint := strings.TrimRight(strings.TrimSpace(leaderHint), "/")
			if resp.StatusCode == http.StatusTemporaryRedirect || resp.StatusCode == http.StatusServiceUnavailable {
				if hint != "" && !visited[hint] {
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

		if leaderHint := resp.Header.Get("X-Cohere-Leader-URL"); leaderHint != "" {
			c.rememberLeader(leaderHint)
		} else {
			c.rememberLeader(base)
		}
		if out != nil {
			return json.Unmarshal(respBytes, out)
		}
		return nil
	}
	return lastErr
}
