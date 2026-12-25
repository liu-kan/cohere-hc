package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/liu-kan/cohere-hc/internal/api"
	"github.com/liu-kan/cohere-hc/internal/cluster"
	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

func TestCrossNodePanelSpawnReadSendHandoffAndAutoReplyCall(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "cohere.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	mt := transport.NewMockTransport()
	mt.AddHost(transport.HostIdentity{CoreID: "core-a", CoreName: "node-a", Online: true}, "")
	mt.AddHost(transport.HostIdentity{CoreID: "core-b", CoreName: "node-b", Online: true}, "nodeb")

	coord := api.NewCoordinator(st, mt, dir)
	if err := st.UpsertHost(ctx, domain.Host{ID: "core-a", Name: "node-a", TransportMode: "local_hc", Online: true, TotalResources: domain.ResourceSpec{Slots: 2}}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertHost(ctx, domain.Host{ID: "core-b", Name: "node-b", TransportMode: "ssh_hc", SSHTarget: "u@node-b", Online: true, TotalResources: domain.ResourceSpec{Slots: 4}}); err != nil {
		t.Fatal(err)
	}

	tokens := api.ServerTokens{HumanToken: "h-tok", AgentToken: "a-tok", ClusterSecret: "c-sec"}
	srv := httptest.NewServer(api.NewServer(coord, tokens).Handler())
	defer srv.Close()

	human := api.NewClient(api.ClientConfig{CoordinatorURL: srv.URL, Token: "h-tok", Role: domain.RoleHuman, ActorName: "alice"})
	agent := api.NewClient(api.ClientConfig{CoordinatorURL: srv.URL, Token: "a-tok", Role: domain.RoleAgent, ActorName: "bot"})

	// 1. Agent token guardrails:
	// - Human approval red lines remain strictly forbidden (403 agent_role_forbidden).
	if _, err := agent.Command(ctx, "cmd-agent-approve-forbid", "plan.approve", map[string]any{
		"approval_id": "appr_1",
	}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected 403 for agent plan.approve, got: %v", err)
	}
	// - Agents cannot use force=true to bypass a blocked permission prompt (403 agent_force_forbidden).
	if _, err := agent.Command(ctx, "cmd-agent-force-forbid", "panel.send", api.SendPanelRequest{
		HostID: "core-b", Terminal: "t1", Text: "yes", Force: true,
	}); err == nil || !strings.Contains(err.Error(), "agent_force_forbidden") {
		t.Fatalf("expected agent_force_forbidden for agent panel.send force=true, got: %v", err)
	}
	// - Agents cannot kill arbitrary non-cohere user terminals (missing cohere.panel=1 label).
	userHandle, err := mt.RunTerminal(ctx, transport.HostTarget{HostID: "core-a"}, transport.RunTerminalReq{
		Argv: []string{"zsh"}, Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("spawn raw user shell: %v", err)
	}
	if _, err := agent.Command(ctx, "cmd-agent-kill-user-shell", "panel.kill", map[string]any{
		"host_id": "core-a", "terminal": userHandle.Address,
	}); err == nil || !strings.Contains(err.Error(), "agent_panel_scope_forbidden") {
		t.Fatalf("expected agent_panel_scope_forbidden when killing non-cohere shell, got: %v", err)
	}

	// 2. Spawn interactive agent panels on node-a (with machine-prefixed herdr.space stripped) and node-b.
	respA, err := human.Command(ctx, "cmd-spawn-a", "panel.spawn", api.SpawnPanelRequest{
		HostID:     "core-a",
		Name:       "lead",
		Argv:       []string{"claude"},
		Cwd:        "/work/repo",
		HerdrSpace: "desktop/sp-1",
		HerdrTab:   "desktop/tb-2",
	})
	if err != nil {
		t.Fatalf("spawn node-a: %v", err)
	}
	var panelA domain.PanelInfo
	_ = json.Unmarshal(respA.Result, &panelA)
	if panelA.Address == "" || panelA.Labels["herdr.space"] != "sp-1" || panelA.Labels["herdr.tab"] != "tb-2" {
		t.Fatalf("unexpected panelA: %+v", panelA)
	}

	respB, err := human.Command(ctx, "cmd-spawn-b", "panel.spawn", api.SpawnPanelRequest{
		HostID: "core-b",
		Name:   "trainer",
		Argv:   []string{"codex", "--no-daemon"},
		Cwd:    "/srv/exp",
	})
	if err != nil {
		t.Fatalf("spawn node-b: %v", err)
	}
	var panelB domain.PanelInfo
	_ = json.Unmarshal(respB.Result, &panelB)

	// 3. List panels aggregates both nodes (user shell + panelA + panelB = 3).
	listed, err := human.Panels(ctx, "", false)
	if err != nil {
		t.Fatalf("list panels: %v", err)
	}
	if len(listed.Panels) != 3 {
		t.Fatalf("expected 3 panels across nodes, got %d", len(listed.Panels))
	}

	// 3b. Agent token CAN spawn & coordinate sub-agent panels on remote node-b, and kill only cohere.panel=1 terminals!
	agentSpawnResp, err := agent.Command(ctx, "cmd-agent-spawn-sub", "panel.spawn", api.SpawnPanelRequest{
		HostID: "core-b", Name: "sub-worker", Argv: []string{"claude"},
	})
	if err != nil {
		t.Fatalf("agent panel.spawn failed: %v", err)
	}
	var subPanel domain.PanelInfo
	_ = json.Unmarshal(agentSpawnResp.Result, &subPanel)
	if subPanel.Labels["cohere.created_by"] != "bot" || subPanel.Labels["cohere.created_role"] != "agent" {
		t.Fatalf("expected agent provenance labels on subPanel, got %+v", subPanel.Labels)
	}
	if _, err := agent.Command(ctx, "cmd-agent-kill-sub", "panel.kill", map[string]any{
		"host_id": "core-b", "terminal": subPanel.Address,
	}); err != nil {
		t.Fatalf("agent should be able to clean up its own cohere.panel=1 sub-agent: %v", err)
	}

	// 4. Read screen output from node-b & send message with --if idle guard.
	mt.SetScreen("core-a", panelA.Address, "Source analysis:\nFound latency spike in batch loader.\n")
	mt.SetScreen("core-b", panelB.Address, "GPU ready on node-b\n")
	mt.EmitOSC("core-b", panelB.Address, transport.OSCStatus{State: "idle"})

	readResp, err := human.Command(ctx, "cmd-read-b", "panel.read", map[string]any{
		"host_id": "core-b", "terminal": panelB.Address, "lines": 50,
	})
	if err != nil {
		t.Fatalf("panel.read: %v", err)
	}
	if !strings.Contains(string(readResp.Result), "GPU ready on node-b") {
		t.Fatalf("unexpected read result: %s", string(readResp.Result))
	}

	if _, err := human.Command(ctx, "cmd-send-b", "panel.send", api.SendPanelRequest{
		HostID: "core-b", Terminal: panelB.Address, Text: "check nvidia-smi", IfStatus: "idle",
	}); err != nil {
		t.Fatalf("panel.send idle: %v", err)
	}

	// 5. Handoff context excerpt from node-a -> node-b.
	if _, err := human.Command(ctx, "cmd-handoff", "panel.handoff", api.HandoffPanelRequest{
		SourceHostID: "core-a", SourceTerminal: panelA.Address,
		TargetHostID: "core-b", TargetTerminal: panelB.Address,
		Note: "Please profile this on GPU",
	}); err != nil {
		t.Fatalf("panel.handoff: %v", err)
	}
	sentMsgs := mt.GetSentMessages()
	last := sentMsgs[len(sentMsgs)-1]
	if last.HostID != "core-b" || !strings.Contains(last.Text, "[cohere-handoff from=node-a/") || !strings.Contains(last.Text, "latency spike") {
		t.Fatalf("unexpected handoff message: %+v", last)
	}

	// 6. Cross-node panel.call with auto_reply=true: blocked -> unblocked -> done -> auto-reply to node-a!
	callResp, err := human.Command(ctx, "cmd-call-ab", "panel.call", api.CallPanelRequest{
		SourceHostID:   "core-a",
		SourceTerminal: panelA.Address,
		TargetHostID:   "core-b",
		TargetTerminal: panelB.Address,
		Prompt:         "Run benchmark suite and report accuracy",
		AutoReply:      true,
	})
	if err != nil {
		t.Fatalf("panel.call: %v", err)
	}
	var createdCall domain.PanelCall
	_ = json.Unmarshal(callResp.Result, &createdCall)
	if createdCall.Status != domain.PanelCallWaiting || !createdCall.AutoReply {
		t.Fatalf("unexpected created call: %+v", createdCall)
	}

	// Target starts working, then hits a permission prompt (blocked).
	mt.EmitOSC("core-b", panelB.Address, transport.OSCStatus{State: "working"})
	mt.EmitOSC("core-b", panelB.Address, transport.OSCStatus{State: "blocked", Msg: "Allow running benchmark.sh?"})
	if err := coord.StepOnce(ctx); err != nil {
		t.Fatalf("StepOnce blocked: %v", err)
	}
	snap, err := human.Snapshot(ctx, "", 50, 0)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(snap.PanelCalls) != 1 || snap.PanelCalls[0].Status != domain.PanelCallBlocked || !strings.Contains(snap.PanelCalls[0].BlockedMessage, "benchmark.sh") {
		t.Fatalf("expected blocked panel call in snapshot, got: %+v", snap.PanelCalls)
	}

	// Operator unblocks target; target finishes with result on screen.
	mt.EmitOSC("core-b", panelB.Address, transport.OSCStatus{State: "working"})
	mt.SetScreen("core-b", panelB.Address, "Benchmark complete:\naccuracy=0.952 p99=14ms\n")
	mt.EmitOSC("core-b", panelB.Address, transport.OSCStatus{State: "done"})
	if err := coord.StepOnce(ctx); err != nil {
		t.Fatalf("StepOnce done: %v", err)
	}

	updatedCall, err := human.GetPanelCall(ctx, createdCall.ID)
	if err != nil {
		t.Fatalf("get panel call via HTTP API: %v", err)
	}
	if updatedCall.Status != domain.PanelCallReplied {
		t.Fatalf("expected panel call replied, got %+v", updatedCall)
	}
	if !strings.Contains(updatedCall.ReplyText, "accuracy=0.952") {
		t.Fatalf("expected captured reply text, got %q", updatedCall.ReplyText)
	}

	// Verify auto-reply was delivered to source panel on node-a!
	var deliveredToA bool
	for _, msg := range mt.GetSentMessages() {
		if msg.HostID == "core-a" && msg.Terminal == panelA.Address && strings.Contains(msg.Text, "accuracy=0.952") && strings.Contains(msg.Text, "[cohere-call id="+createdCall.ID) {
			deliveredToA = true
		}
	}
	if !deliveredToA {
		t.Fatalf("expected auto-reply delivered to core-a/%s, sent=%+v", panelA.Address, mt.GetSentMessages())
	}
}

func TestClusterPanelCallFailoverAutoReply(t *testing.T) {
	ctx := context.Background()
	mt := transport.NewMockTransport()
	mt.AddHost(transport.HostIdentity{CoreID: "core-a", CoreName: "node-a", Online: true}, "")
	mt.AddHost(transport.HostIdentity{CoreID: "core-b", CoreName: "node-b", Online: true}, "")

	tokens := api.ServerTokens{HumanToken: "h-tok", AgentToken: "a-tok", ClusterSecret: "c-sec"}

	type nodePack struct {
		id    string
		st    *store.Store
		rn    *cluster.RaftNode
		coord *api.Coordinator
		srv   *httptest.Server
	}

	startNode := func(id string, bootstrap, witness bool) *nodePack {
		d := t.TempDir()
		st, err := store.Open(filepath.Join(d, "cohere.db"))
		if err != nil {
			t.Fatalf("open store %s: %v", id, err)
		}
		var srvHandler http.Handler
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if srvHandler == nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			srvHandler.ServeHTTP(w, r)
		}))
		rn, err := cluster.StartRaftNode(st, cluster.RaftConfig{
			NodeID:         id,
			RaftAddr:       "127.0.0.1:0",
			HTTPURL:        ts.URL,
			StateDir:       d,
			Bootstrap:      bootstrap,
			Witness:        witness,
			ElectionTimout: 250 * time.Millisecond,
		})
		if err != nil {
			ts.Close()
			t.Fatalf("start raft %s: %v", id, err)
		}
		coord := api.NewClusterCoordinator(st, mt, d, rn)
		srvHandler = api.NewServer(coord, tokens).Handler()
		return &nodePack{id: id, st: st, rn: rn, coord: coord, srv: ts}
	}

	n1 := startNode("b1", true, false)
	defer func() { n1.srv.Close(); _ = n1.rn.Close(); _ = n1.st.Close() }()
	ld := time.Now().Add(8 * time.Second)
	for time.Now().Before(ld) && !n1.rn.IsLeader() {
		time.Sleep(50 * time.Millisecond)
	}
	if !n1.rn.IsLeader() {
		t.Fatalf("b1 failed to become initial leader")
	}

	n2 := startNode("b2", false, false)
	defer func() { n2.srv.Close(); _ = n2.rn.Close(); _ = n2.st.Close() }()
	n3 := startNode("b3", false, true)
	defer func() { n3.srv.Close(); _ = n3.rn.Close(); _ = n3.st.Close() }()

	cli := api.NewClient(api.ClientConfig{
		CoordinatorURLs: []string{n1.srv.URL, n2.srv.URL, n3.srv.URL},
		Token:           "h-tok",
		ClusterSecret:   "c-sec",
		Role:            domain.RoleHuman,
		ActorName:       "alice",
	})
	for _, p := range []*nodePack{n2, n3} {
		if err := cli.ClusterJoin(ctx, domain.ClusterPeer{
			NodeID: p.id, RaftAddr: p.rn.RaftAddr(), HTTPURL: p.srv.URL, Voter: true, Witness: p.id == "b3",
		}); err != nil {
			t.Fatalf("join %s: %v", p.id, err)
		}
	}

	// Register hosts & spawn panels through cluster.
	for _, h := range []domain.Host{
		{ID: "core-a", Name: "node-a", TransportMode: "local_hc", Online: true, TotalResources: domain.ResourceSpec{Slots: 2}},
		{ID: "core-b", Name: "node-b", TransportMode: "ssh_hc", SSHTarget: "u@node-b", Online: true, TotalResources: domain.ResourceSpec{Slots: 2}},
	} {
		if _, err := cli.Command(ctx, "host-"+h.ID, "host.configure", map[string]any{
			"host_id": h.ID, "name": h.Name, "transport_mode": h.TransportMode, "ssh_target": h.SSHTarget, "online": true, "total_resources": h.TotalResources,
		}); err != nil {
			t.Fatalf("register %s: %v", h.ID, err)
		}
	}

	rA, err := cli.Command(ctx, "sp-a", "panel.spawn", api.SpawnPanelRequest{HostID: "core-a", Name: "src", Argv: []string{"claude"}})
	if err != nil {
		t.Fatalf("spawn a: %v", err)
	}
	var pA domain.PanelInfo
	_ = json.Unmarshal(rA.Result, &pA)

	rB, err := cli.Command(ctx, "sp-b", "panel.spawn", api.SpawnPanelRequest{HostID: "core-b", Name: "dst", Argv: []string{"claude"}})
	if err != nil {
		t.Fatalf("spawn b: %v", err)
	}
	var pB domain.PanelInfo
	_ = json.Unmarshal(rB.Result, &pB)

	// Dispatch panel.call via Follower b2 (forwarded to Leader b1).
	fCli := api.NewClient(api.ClientConfig{CoordinatorURL: n2.srv.URL, Token: "h-tok", Role: domain.RoleHuman, ActorName: "alice"})
	cResp, err := fCli.Command(ctx, "call-failover", "panel.call", api.CallPanelRequest{
		SourceHostID: "core-a", SourceTerminal: pA.Address,
		TargetHostID: "core-b", TargetTerminal: pB.Address,
		Prompt: "Long task across leader failover", AutoReply: true,
	})
	if err != nil {
		t.Fatalf("panel.call via follower: %v", err)
	}
	var pc domain.PanelCall
	_ = json.Unmarshal(cResp.Result, &pc)

	// Kill original Leader b1 -> b2 becomes new Leader (b3 is witness).
	n1.srv.Close()
	_ = n1.rn.Close()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if n2.rn.IsLeader() && n2.rn.VerifyLeader() == nil {
			if _, gErr := n2.st.GetPanelCall(ctx, pc.ID); gErr == nil {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !n2.rn.IsLeader() || n2.rn.VerifyLeader() != nil {
		t.Fatalf("expected b2 to become verified leader after b1 shutdown; b2 status=%+v", n2.rn.Status())
	}

	// Target finishes while b2 is the new Leader -> b2 reconciles and auto-replies to node-a!
	mt.EmitOSC("core-b", pB.Address, transport.OSCStatus{State: "working"})
	mt.SetScreen("core-b", pB.Address, "Survived leader failover OK")
	mt.EmitOSC("core-b", pB.Address, transport.OSCStatus{State: "done"})

	if err := n2.coord.StepOnce(ctx); err != nil {
		t.Fatalf("b2 StepOnce: %v", err)
	}

	got, err := n2.st.GetPanelCall(ctx, pc.ID)
	if err != nil {
		t.Fatalf("get call on b2: %v", err)
	}
	if got.Status != domain.PanelCallReplied || !strings.Contains(got.ReplyText, "Survived leader failover OK") {
		t.Fatalf("expected b2 to auto-reply after failover, got %+v", got)
	}
}

func TestHostRenamePersistenceAndPanelRename(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "cohere.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	mt := transport.NewMockTransport()
	// Both hosts report "localhost" as their raw hc core name.
	localID := transport.HostIdentity{CoreID: "core-local", CoreName: "localhost", Online: true}
	remoteID := transport.HostIdentity{CoreID: "core-remote", CoreName: "localhost", Online: true}
	mt.AddHost(localID, "")
	mt.Hosts[""] = localID
	mt.AddHost(remoteID, "ssh-remote")
	mt.Hosts["u@100.64.0.99"] = remoteID

	coord := api.NewCoordinator(st, mt, dir)
	tokens := api.ServerTokens{HumanToken: "h-tok", AgentToken: "a-tok", ClusterSecret: "c-sec"}
	srv := httptest.NewServer(api.NewServer(coord, tokens).Handler())
	defer srv.Close()

	human := api.NewClient(api.ClientConfig{CoordinatorURL: srv.URL, Token: "h-tok", Role: domain.RoleHuman, ActorName: "alice"})
	agent := api.NewClient(api.ClientConfig{CoordinatorURL: srv.URL, Token: "a-tok", Role: domain.RoleAgent, ActorName: "bot"})

	// 1. Initial sync & SSH host add both default to "localhost".
	if _, err := coord.SyncHosts(ctx); err != nil {
		t.Fatalf("initial SyncHosts: %v", err)
	}
	if _, err := human.Command(ctx, "add-remote-1", "host.add_ssh", map[string]any{
		"ssh_target": "u@100.64.0.99",
	}); err != nil {
		t.Fatalf("initial host.add_ssh: %v", err)
	}

	// 2. Rename both hosts via host.configure.
	if _, err := human.Command(ctx, "ren-local", "host.configure", map[string]any{
		"host_id": "core-local", "name": "gpu-node",
	}); err != nil {
		t.Fatalf("rename local host: %v", err)
	}
	if _, err := human.Command(ctx, "ren-remote", "host.configure", map[string]any{
		"host_id": "core-remote", "name": "hz1-worker",
	}); err != nil {
		t.Fatalf("rename remote host: %v", err)
	}

	// 3. Re-sync and re-add SSH host without explicit name -> custom names MUST persist!
	if _, err := coord.SyncHosts(ctx); err != nil {
		t.Fatalf("second SyncHosts: %v", err)
	}
	if _, err := human.Command(ctx, "add-remote-2", "host.add_ssh", map[string]any{
		"ssh_target": "u@100.64.0.99",
	}); err != nil {
		t.Fatalf("re-add ssh host: %v", err)
	}

	hLocal, err := st.GetHost(ctx, "core-local")
	if err != nil || hLocal.Name != "gpu-node" {
		t.Fatalf("expected core-local name to persist as gpu-node, got %+v err=%v", hLocal, err)
	}
	hRemote, err := st.GetHost(ctx, "core-remote")
	if err != nil || hRemote.Name != "hz1-worker" {
		t.Fatalf("expected core-remote name to persist as hz1-worker, got %+v err=%v", hRemote, err)
	}

	// 4. Spawn an unnamed panel on core-local -> rename at runtime -> clear -> reject finished.
	spResp, err := human.Command(ctx, "sp-unnamed", "panel.spawn", api.SpawnPanelRequest{
		HostID: "core-local", Argv: []string{"claude"},
	})
	if err != nil {
		t.Fatalf("spawn unnamed panel: %v", err)
	}
	var sp domain.PanelInfo
	_ = json.Unmarshal(spResp.Result, &sp)
	if sp.HostName != "gpu-node" || sp.Name != "" {
		t.Fatalf("unexpected initial unnamed panel: %+v", sp)
	}

	// Non-cohere user terminal cannot be renamed by agent role.
	userShell, err := mt.RunTerminal(ctx, transport.HostTarget{HostID: "core-local"}, transport.RunTerminalReq{
		Argv: []string{"zsh"},
	})
	if err != nil {
		t.Fatalf("run user shell: %v", err)
	}
	if _, err := agent.Command(ctx, "agent-ren-user", "panel.rename", map[string]any{
		"host_id": "core-local", "terminal": userShell.Address, "name": "hijacked",
	}); err == nil || !strings.Contains(err.Error(), "agent_panel_scope_forbidden") {
		t.Fatalf("expected agent_panel_scope_forbidden, got: %v", err)
	}

	// Human (and agent for cohere.panel=1) can rename live panel.
	if _, err := human.Command(ctx, "ren-panel-1", "panel.rename", map[string]any{
		"host_id": "core-local", "terminal": sp.Address, "name": "bench-reviewer",
	}); err != nil {
		t.Fatalf("panel.rename: %v", err)
	}
	listed, err := human.Panels(ctx, "core-local", false)
	if err != nil {
		t.Fatalf("list panels: %v", err)
	}
	var found *domain.PanelInfo
	for i := range listed.Panels {
		if listed.Panels[i].Address == sp.Address {
			found = &listed.Panels[i]
			break
		}
	}
	if found == nil || found.Name != "bench-reviewer" || found.HostName != "gpu-node" {
		t.Fatalf("expected renamed panel bench-reviewer on gpu-node, got %+v", found)
	}

	// Agent can rename cohere.panel=1 panel.
	if _, err := agent.Command(ctx, "agent-ren-sub", "panel.rename", map[string]any{
		"host_id": "core-local", "terminal": sp.Address, "name": "sub-renamed",
	}); err != nil {
		t.Fatalf("agent rename cohere.panel=1 failed: %v", err)
	}

	// Clearing name reverts override.
	if _, err := human.Command(ctx, "ren-panel-clear", "panel.rename", map[string]any{
		"host_id": "core-local", "terminal": sp.Address, "name": "",
	}); err != nil {
		t.Fatalf("panel.rename clear: %v", err)
	}
	listed2, err := human.Panels(ctx, "core-local", false)
	if err != nil {
		t.Fatalf("list panels after clear: %v", err)
	}
	for _, p := range listed2.Panels {
		if p.Address == sp.Address && p.Name != "" {
			t.Fatalf("expected cleared panel name, got %q", p.Name)
		}
	}

	// Finished panel cannot be renamed.
	mt.FinishTerminal("core-local", sp.Address, 0, "exited")
	if _, err := human.Command(ctx, "ren-panel-finished", "panel.rename", map[string]any{
		"host_id": "core-local", "terminal": sp.Address, "name": "too-late",
	}); err == nil || !strings.Contains(err.Error(), "already finished") {
		t.Fatalf("expected error renaming finished panel, got: %v", err)
	}
}

func TestClientEndpointCacheFailoverAndGracefulLeaderExit(t *testing.T) {
	ctx := context.Background()
	mt := transport.NewMockTransport()
	tokens := api.ServerTokens{HumanToken: "h-tok-cache", AgentToken: "a-tok-cache", ClusterSecret: "c-sec-cache"}

	type nodePack struct {
		id    string
		st    *store.Store
		rn    *cluster.RaftNode
		coord *api.Coordinator
		srv   *httptest.Server
	}

	startNode := func(id string, bootstrap, witness bool) *nodePack {
		d := t.TempDir()
		st, err := store.Open(filepath.Join(d, "cohere.db"))
		if err != nil {
			t.Fatalf("open store %s: %v", id, err)
		}
		var srvHandler http.Handler
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if srvHandler == nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			srvHandler.ServeHTTP(w, r)
		}))
		rn, err := cluster.StartRaftNode(st, cluster.RaftConfig{
			NodeID:         id,
			RaftAddr:       "127.0.0.1:0",
			HTTPURL:        ts.URL,
			StateDir:       d,
			Bootstrap:      bootstrap,
			Witness:        witness,
			ElectionTimout: 250 * time.Millisecond,
		})
		if err != nil {
			ts.Close()
			t.Fatalf("start raft %s: %v", id, err)
		}
		coord := api.NewClusterCoordinator(st, mt, d, rn)
		srvHandler = api.NewServer(coord, tokens).Handler()
		return &nodePack{id: id, st: st, rn: rn, coord: coord, srv: ts}
	}

	n1 := startNode("b1", true, false)
	defer func() { n1.srv.Close(); _ = n1.rn.Close(); _ = n1.st.Close() }()
	for dl := time.Now().Add(8 * time.Second); time.Now().Before(dl) && !n1.rn.IsLeader(); {
		time.Sleep(50 * time.Millisecond)
	}
	if !n1.rn.IsLeader() {
		t.Fatalf("b1 failed to become initial leader")
	}

	n2 := startNode("b2", false, false)
	defer func() { n2.srv.Close(); _ = n2.rn.Close(); _ = n2.st.Close() }()
	n3 := startNode("b3", false, true)
	defer func() { n3.srv.Close(); _ = n3.rn.Close(); _ = n3.st.Close() }()

	adminCli := api.NewClient(api.ClientConfig{
		CoordinatorURL: n1.srv.URL, Token: tokens.HumanToken, ClusterSecret: tokens.ClusterSecret, Role: domain.RoleHuman, ActorName: "admin",
	})
	for _, p := range []*nodePack{n2, n3} {
		if err := adminCli.ClusterJoin(ctx, domain.ClusterPeer{
			NodeID: p.id, RaftAddr: p.rn.RaftAddr(), HTTPURL: p.srv.URL, Voter: true, Witness: p.id == "b3",
		}); err != nil {
			t.Fatalf("join %s: %v", p.id, err)
		}
	}

	// Write a client.json containing ONLY b1's URL (simulating single-seed desktop config).
	cfgPath := filepath.Join(t.TempDir(), "client.json")
	if err := api.SaveClientConfig(cfgPath, api.ClientConfig{
		CoordinatorURL:  n1.srv.URL,
		CoordinatorURLs: []string{n1.srv.URL},
		Token:           tokens.HumanToken,
		ClusterSecret:   tokens.ClusterSecret,
		Role:            domain.RoleHuman,
		ActorName:       "mac-operator",
	}); err != nil {
		t.Fatalf("save client config: %v", err)
	}

	// First subprocess connects while b1 is up -> discovers and caches b2 & b3 peer URLs.
	cfg1, err := api.LoadClientConfig(cfgPath)
	if err != nil {
		t.Fatalf("load client config: %v", err)
	}
	cli1 := api.NewClient(cfg1)
	snap1, err := cli1.Snapshot(ctx, "", 10, 0)
	if err != nil || snap1.ClusterStatus == nil || len(snap1.ClusterStatus.Peers) != 3 {
		t.Fatalf("initial snapshot failed or missing 3 peers: snap=%+v err=%v", snap1.ClusterStatus, err)
	}

	// Gracefully shut down Node 1 (Leader): must hand off leadership to b2 (NOT stay on Witness b3).
	_ = n1.rn.Close()
	n1.srv.Close()

	// Fresh subprocess using the SAME single-URL client.json must seamlessly fail over via cached peers to Leader b2!
	var lastEv api.EventsResponse
	var lastErr error
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		cfg2, err := api.LoadClientConfig(cfgPath)
		if err != nil {
			t.Fatalf("reload client config: %v", err)
		}
		cli2 := api.NewClient(cfg2)
		ev, err := cli2.Events(ctx, 0, 50)
		if err == nil && ev.ClusterStatus != nil && ev.ClusterStatus.HasQuorum && ev.ClusterStatus.LeaderID == "b2" {
			lastEv = ev
			lastErr = nil
			break
		}
		lastEv = ev
		lastErr = err
		time.Sleep(150 * time.Millisecond)
	}
	if lastErr != nil || lastEv.ClusterStatus == nil || lastEv.ClusterStatus.LeaderID != "b2" {
		t.Fatalf("expected fresh single-seed client to fail over cleanly to leader b2, got status=%+v err=%v", lastEv.ClusterStatus, lastErr)
	}
}

func TestListPanelsPrefersForegroundLiveCwd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "cohere.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	mt := transport.NewMockTransport()
	mt.AddHost(transport.HostIdentity{CoreID: "core-a", CoreName: "gpu.pve", Online: true}, "")
	coord := api.NewCoordinator(st, mt, dir)
	if err := st.UpsertHost(ctx, domain.Host{ID: "core-a", Name: "gpu.pve", TransportMode: "local_hc", Online: true, TotalResources: domain.ResourceSpec{Slots: 2}}); err != nil {
		t.Fatal(err)
	}
	h, err := mt.RunTerminal(ctx, transport.HostTarget{HostID: "core-a"}, transport.RunTerminalReq{
		Argv: []string{"bash"}, Cwd: "/mnt/leil-ec/data/workspace/src/loomr",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate user running `cd /mnt/leil-ec/data/workspace/src/cohere-hc && agy` inside the shell.
	mt.Terminals["core-a"][h.Address].Foreground = &transport.TerminalForeground{
		Name: "agy",
		PID:  4242,
		Cwd:  "/mnt/leil-ec/data/workspace/src/cohere-hc",
		Argv: []string{"agy", "--chat"},
	}
	mt.Terminals["core-a"][h.Address].Status = &transport.OSCStatus{
		State: "working",
		Title: "Refactor sidebar UI",
	}

	listed, err := coord.ListPanels(ctx, "core-a", false)
	if err != nil {
		t.Fatalf("ListPanels: %v", err)
	}
	if len(listed.Panels) != 1 || listed.Panels[0].Cwd != "/mnt/leil-ec/data/workspace/src/cohere-hc" {
		t.Fatalf("expected live foreground cwd, got %+v", listed.Panels)
	}
	p0 := listed.Panels[0]
	if p0.ForegroundName != "agy" || len(p0.ForegroundArgv) != 2 || p0.ForegroundArgv[0] != "agy" {
		t.Fatalf("expected foreground_name=agy and foreground_argv, got %+v", p0)
	}
	if p0.Title != "Refactor sidebar UI" {
		t.Fatalf("expected fallback OSC status title, got %q", p0.Title)
	}
}

func TestReverseWorkerBridgeDualFallbackAndDeferredSleepAutoReply(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "cohere.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Remote always-on GPU server (simulated via MockTransport as ssh_hc).
	serverMT := transport.NewMockTransport()
	serverMT.AddHost(transport.HostIdentity{CoreID: "core-gpu", CoreName: "gpu.pve", Online: true}, "")

	// Intermittent MacBook local herdr-core (served solely over outbound reverse_hc worker bridge).
	macMT := transport.NewMockTransport()
	macID := transport.HostIdentity{CoreID: "core-mac", CoreName: "localhost", Online: true}
	macMT.AddHost(macID, "")
	// Pre-populate a local terminal + internal cohere.worker=1 daemon terminal (must be hidden from ListPanels).
	macTerm, err := macMT.RunTerminal(ctx, transport.HostTarget{HostID: "core-mac"}, transport.RunTerminalReq{
		Argv: []string{"zsh"}, Cwd: "/Users/liuk/src/loomr",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = macMT.RunTerminal(ctx, transport.HostTarget{HostID: "core-mac"}, transport.RunTerminalReq{
		Argv: []string{"cohere-hc", "worker"}, Labels: map[string]string{"cohere.worker": "1"},
	})
	if err != nil {
		t.Fatal(err)
	}

	revHub := transport.NewReverseWorkerHub(5 * time.Second)
	coord := api.NewCoordinator(st, &reverseTestRouter{gpu: serverMT, rev: revHub}, dir)
	coord.ReverseHub = revHub

	// Register always-on GPU host with a running worker panel.
	if err := st.UpsertHost(ctx, domain.Host{
		ID: "core-gpu", Name: "gpu.pve", TransportMode: "ssh_hc", SSHTarget: "liuk@100.64.0.1", Online: true, TotalResources: domain.ResourceSpec{Slots: 2},
	}); err != nil {
		t.Fatal(err)
	}
	gpuPanel, err := serverMT.RunTerminal(ctx, transport.HostTarget{HostID: "core-gpu"}, transport.RunTerminalReq{
		Argv: []string{"claude"}, Name: "gpu-worker", Labels: map[string]string{"cohere.panel": "1"},
	})
	if err != nil {
		t.Fatal(err)
	}

	tokens := api.ServerTokens{HumanToken: "h-tok-rev", AgentToken: "a-tok-rev", ClusterSecret: "c-sec-rev"}
	srv := httptest.NewServer(api.NewServer(coord, tokens).Handler())
	defer srv.Close()

	cli := api.NewClient(api.ClientConfig{CoordinatorURL: srv.URL, Token: tokens.HumanToken, Role: domain.RoleHuman, ActorName: "liuk"})

	// Start simulated outbound worker loop for core-mac.
	startWorker := func() func() {
		wCtx, wCancel := context.WithCancel(ctx)
		if _, err := cli.WorkerRegister(wCtx, api.WorkerRegisterRequest{
			Identity:     macID,
			Name:         "macbook-m1",
			ScheduleMode: domain.HostScheduleOverflow,
		}); err != nil {
			t.Fatalf("WorkerRegister: %v", err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			for wCtx.Err() == nil {
				req, pErr := cli.WorkerPoll(wCtx, "core-mac", 300)
				if pErr != nil || req == nil {
					continue
				}
				resp := transport.ExecuteReverseRPC(wCtx, macMT, "core-mac", *req)
				_ = cli.WorkerRespond(wCtx, "core-mac", resp)
			}
		}()
		return func() {
			wCancel()
			<-done
			_ = cli.WorkerUnregister(context.Background(), "core-mac")
		}
	}

	stopWorker1 := startWorker()

	// 1. Custom rename persists across worker re-registrations on the same core.id.
	if _, err := cli.Command(ctx, "ren-mac", "host.configure", map[string]any{
		"host_id": "core-mac", "name": "liuk-mbp",
	}); err != nil {
		t.Fatalf("rename mac: %v", err)
	}

	// 2. ListPanels over reverse_hc returns mac user terminal (and hides cohere.worker=1 daemon).
	listed, err := cli.Panels(ctx, "core-mac", false)
	if err != nil {
		t.Fatalf("ListPanels core-mac: %v", err)
	}
	if len(listed.Panels) != 1 || listed.Panels[0].Address != macTerm.Address || listed.Panels[0].HostName != "liuk-mbp" {
		t.Fatalf("expected 1 user panel on liuk-mbp (worker hidden), got %+v", listed.Panels)
	}

	// 3. Rename & send to Mac local panel over reverse_hc.
	if _, err := cli.Command(ctx, "ren-mac-term", "panel.rename", map[string]any{
		"host_id": "core-mac", "terminal": macTerm.Address, "name": "mac-lead",
	}); err != nil {
		t.Fatalf("panel.rename over reverse_hc: %v", err)
	}

	// 4. Mac calls GPU worker with auto_reply=true, then Mac closes lid (WorkerUnregister)!
	callResp, err := cli.Command(ctx, "call-mac-gpu", "panel.call", api.CallPanelRequest{
		SourceHostID: "core-mac", SourceTerminal: macTerm.Address,
		TargetHostID: "core-gpu", TargetTerminal: gpuPanel.Address,
		Prompt: "Train overnight", AutoReply: true,
	})
	if err != nil {
		t.Fatalf("panel.call mac->gpu: %v", err)
	}
	var pc domain.PanelCall
	_ = json.Unmarshal(callResp.Result, &pc)

	stopWorker1()
	macHost, _ := st.GetHost(ctx, "core-mac")
	if macHost.Online {
		t.Fatalf("expected core-mac offline immediately after WorkerUnregister")
	}

	// 5. GPU finishes while Mac is asleep -> call MUST enter pending_reply with captured output!
	serverMT.EmitOSC("core-gpu", gpuPanel.Address, transport.OSCStatus{State: "working"})
	serverMT.SetScreen("core-gpu", gpuPanel.Address, "Training done: loss=0.042\n")
	serverMT.EmitOSC("core-gpu", gpuPanel.Address, transport.OSCStatus{State: "done"})
	if err := coord.StepOnce(ctx); err != nil {
		t.Fatalf("StepOnce while mac asleep: %v", err)
	}
	pendingCall, err := st.GetPanelCall(ctx, pc.ID)
	if err != nil || pendingCall.Status != domain.PanelCallPendingReply || !strings.Contains(pendingCall.ReplyText, "loss=0.042") {
		t.Fatalf("expected pending_reply queued while mac asleep, got %+v err=%v", pendingCall, err)
	}

	// 6. Mac wakes up and worker reconnects -> custom name preserved AND queued reply auto-delivered!
	stopWorker2 := startWorker()
	defer stopWorker2()
	macHost2, _ := st.GetHost(ctx, "core-mac")
	if !macHost2.Online || macHost2.Name != "liuk-mbp" || !macHost2.Ephemeral {
		t.Fatalf("expected reconnected mac online with preserved name liuk-mbp & ephemeral=true, got %+v", macHost2)
	}

	if err := coord.StepOnce(ctx); err != nil {
		t.Fatalf("StepOnce after mac wake: %v", err)
	}
	doneCall, err := st.GetPanelCall(ctx, pc.ID)
	if err != nil || doneCall.Status != domain.PanelCallReplied {
		t.Fatalf("expected pending_reply delivered after mac wake, got %+v err=%v", doneCall, err)
	}
	var delivered bool
	for _, msg := range macMT.GetSentMessages() {
		if msg.Terminal == macTerm.Address && strings.Contains(msg.Text, "loss=0.042") {
			delivered = true
		}
	}
	if !delivered {
		t.Fatalf("expected queued reply injected into mac terminal %s, got %+v", macTerm.Address, macMT.GetSentMessages())
	}
}

type reverseTestRouter struct {
	gpu *transport.MockTransport
	rev *transport.ReverseWorkerHub
}

func (r *reverseTestRouter) pick(target transport.HostTarget) transport.NodeTransport {
	if r.rev.HasActiveSession(target.HostID) || target.TransportMode == "reverse_hc" {
		return r.rev
	}
	return r.gpu
}
func (r *reverseTestRouter) ProbeHost(ctx context.Context, target transport.HostTarget) (transport.HostIdentity, error) {
	return r.pick(target).ProbeHost(ctx, target)
}
func (r *reverseTestRouter) ListMachines(ctx context.Context) ([]transport.MachineSnapshot, error) {
	return nil, nil
}
func (r *reverseTestRouter) RunTerminal(ctx context.Context, target transport.HostTarget, req transport.RunTerminalReq) (transport.TerminalHandle, error) {
	return r.pick(target).RunTerminal(ctx, target, req)
}
func (r *reverseTestRouter) ListTerminals(ctx context.Context, target transport.HostTarget, labels map[string]string, includeFinished bool) ([]transport.TerminalInfo, error) {
	return r.pick(target).ListTerminals(ctx, target, labels, includeFinished)
}
func (r *reverseTestRouter) SubscribeEvents(ctx context.Context, labelFilter map[string]string) (<-chan transport.TerminalEvent, error) {
	return r.rev.SubscribeEvents(ctx, labelFilter)
}
func (r *reverseTestRouter) GetTerminal(ctx context.Context, target transport.HostTarget, addr string) (transport.TerminalInfo, error) {
	return r.pick(target).GetTerminal(ctx, target, addr)
}
func (r *reverseTestRouter) ReadTerminal(ctx context.Context, target transport.HostTarget, addr string, lines int) (transport.ReadTerminalResult, error) {
	return r.pick(target).ReadTerminal(ctx, target, addr, lines)
}
func (r *reverseTestRouter) SendTerminal(ctx context.Context, target transport.HostTarget, req transport.SendTerminalReq) (transport.SendTerminalResult, error) {
	return r.pick(target).SendTerminal(ctx, target, req)
}
func (r *reverseTestRouter) WaitTerminal(ctx context.Context, target transport.HostTarget, req transport.WaitTerminalReq) (transport.WaitTerminalResult, error) {
	return r.pick(target).WaitTerminal(ctx, target, req)
}
func (r *reverseTestRouter) LabelTerminal(ctx context.Context, target transport.HostTarget, addr string, labels map[string]string) error {
	return r.pick(target).LabelTerminal(ctx, target, addr, labels)
}
func (r *reverseTestRouter) InterruptTerminal(ctx context.Context, target transport.HostTarget, addr string) error {
	return r.pick(target).InterruptTerminal(ctx, target, addr)
}
func (r *reverseTestRouter) KillTerminal(ctx context.Context, target transport.HostTarget, addr string) error {
	return r.pick(target).KillTerminal(ctx, target, addr)
}
func (r *reverseTestRouter) Exec(ctx context.Context, target transport.HostTarget, req transport.ExecReq) (transport.ExecResp, error) {
	return r.pick(target).Exec(ctx, target, req)
}
func (r *reverseTestRouter) VerifyMount(ctx context.Context, target transport.HostTarget, mount domain.HostMount, checkRelPaths []string) (transport.MountVerifyResult, error) {
	return r.pick(target).VerifyMount(ctx, target, mount, checkRelPaths)
}
func (r *reverseTestRouter) PullFileChunk(ctx context.Context, target transport.HostTarget, absPath string, offset int64, length int64) ([]byte, error) {
	return r.pick(target).PullFileChunk(ctx, target, absPath, offset, length)
}
func (r *reverseTestRouter) PushFileChunk(ctx context.Context, target transport.HostTarget, stagingPath string, offset int64, data []byte) error {
	return r.pick(target).PushFileChunk(ctx, target, stagingPath, offset, data)
}
func (r *reverseTestRouter) FinalizeStagedFile(ctx context.Context, target transport.HostTarget, stagingPath, destPath, expectedSHA256 string) error {
	return r.pick(target).FinalizeStagedFile(ctx, target, stagingPath, destPath, expectedSHA256)
}

func TestClusterFollowerLocalHCBridgeToPureSSHLeader(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tokens := api.ServerTokens{HumanToken: "h-tok-fbr", AgentToken: "a-tok-fbr", ClusterSecret: "c-sec-fbr"}

	// gpu.pve (b1) owns a local herdr-core (core-gpu) with a live terminal.
	gpuLocalMT := transport.NewMockTransport()
	gpuLocalMT.AddHost(transport.HostIdentity{CoreID: "core-gpu", CoreName: "gpu.pve", Online: true}, "")
	gpuTerm, err := gpuLocalMT.RunTerminal(ctx, transport.HostTarget{HostID: "core-gpu"}, transport.RunTerminalReq{
		Argv: []string{"claude"}, Name: "gpu-lead", Cwd: "/srv/cohere-hc",
	})
	if err != nil {
		t.Fatal(err)
	}
	gpuLocalMT.SetScreen("core-gpu", gpuTerm.Address, "gpu.pve live screen OK")

	type nodePack struct {
		id    string
		st    *store.Store
		rn    *cluster.RaftNode
		coord *api.Coordinator
		srv   *httptest.Server
	}

	startNode := func(id string, bootstrap, witness bool, hasLocalHC bool) *nodePack {
		d := t.TempDir()
		st, err := store.Open(filepath.Join(d, "cohere.db"))
		if err != nil {
			t.Fatalf("open store %s: %v", id, err)
		}
		var srvHandler http.Handler
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if srvHandler == nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			srvHandler.ServeHTTP(w, r)
		}))
		rn, err := cluster.StartRaftNode(st, cluster.RaftConfig{
			NodeID:         id,
			RaftAddr:       "127.0.0.1:0",
			HTTPURL:        ts.URL,
			StateDir:       d,
			Bootstrap:      bootstrap,
			Witness:        witness,
			ElectionTimout: 250 * time.Millisecond,
		})
		if err != nil {
			ts.Close()
			t.Fatalf("start raft %s: %v", id, err)
		}
		revHub := transport.NewReverseWorkerHub(10 * time.Second)
		hyb := transport.NewHybridTransport(nil, nil)
		hyb.Reverse = revHub
		coord := api.NewClusterCoordinator(st, hyb, d, rn)
		coord.ReverseHub = revHub
		coord.PeerToken = tokens.HumanToken
		if hasLocalHC {
			coord.LocalBridgeTransport = gpuLocalMT
			coord.SetLocalCoreID("core-gpu")
		}
		srvHandler = api.NewServer(coord, tokens).Handler()
		return &nodePack{id: id, st: st, rn: rn, coord: coord, srv: ts}
	}

	// b1 = gpu.pve (has local_hc), b2 = hz1 (pure SSH, ZERO local hc), b3 = witness.
	b1 := startNode("gpu.pve", true, false, true)
	defer func() { b1.srv.Close(); _ = b1.rn.Close(); _ = b1.st.Close() }()
	for dl := time.Now().Add(8 * time.Second); time.Now().Before(dl) && !b1.rn.IsLeader(); {
		time.Sleep(50 * time.Millisecond)
	}
	if !b1.rn.IsLeader() {
		t.Fatalf("b1 failed to become initial leader")
	}

	b2 := startNode("hz1", false, false, false)
	defer func() { b2.srv.Close(); _ = b2.rn.Close(); _ = b2.st.Close() }()
	b3 := startNode("w1", false, true, false)
	defer func() { b3.srv.Close(); _ = b3.rn.Close(); _ = b3.st.Close() }()

	adminCli := api.NewClient(api.ClientConfig{
		CoordinatorURL: b1.srv.URL, Token: tokens.HumanToken, ClusterSecret: tokens.ClusterSecret, Role: domain.RoleHuman, ActorName: "admin",
	})
	for _, p := range []*nodePack{b2, b3} {
		if err := adminCli.ClusterJoin(ctx, domain.ClusterPeer{
			NodeID: p.id, RaftAddr: p.rn.RaftAddr(), HTTPURL: p.srv.URL, Voter: true, Witness: p.id == "w1",
		}); err != nil {
			t.Fatalf("join %s: %v", p.id, err)
		}
	}

	// Register gpu.pve's local_hc host (NO ssh_target!) in Raft while b1 is Leader.
	if err := b1.coord.ApplyCmd(ctx, "host.upsert", "reg-gpu-local", "system", domain.Host{
		ID:             "core-gpu",
		Name:           "gpu.pve",
		TransportMode:  "local_hc",
		Online:         true,
		TotalResources: domain.ResourceSpec{Slots: 2},
	}).Err; err != nil {
		t.Fatalf("register core-gpu: %v", err)
	}

	// Start coordinator loops on all 3 nodes.
	b1.coord.StartLoop(ctx, 200*time.Millisecond)
	b2.coord.StartLoop(ctx, 200*time.Millisecond)
	b3.coord.StartLoop(ctx, 200*time.Millisecond)

	// Transfer leadership from gpu.pve (b1) -> hz1 (b2, pure SSH with no local hc!).
	if err := b1.rn.TransferLeadership(); err != nil {
		t.Fatalf("TransferLeadership: %v", err)
	}
	for dl := time.Now().Add(8 * time.Second); time.Now().Before(dl); {
		if b2.rn.IsLeader() && b2.coord.ReverseHub.HasActiveSession("core-gpu") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !b2.rn.IsLeader() {
		t.Fatalf("expected hz1 (b2) to become leader, b2 status=%+v", b2.rn.Status())
	}
	if !b2.coord.ReverseHub.HasActiveSession("core-gpu") {
		t.Fatalf("expected Follower gpu.pve to automatically bridge core-gpu to pure-SSH Leader hz1")
	}

	// Verify host preserved transport_mode=local_hc and ephemeral=false (NOT overwritten to reverse_hc/ephemeral!).
	hAfter, err := b2.st.GetHost(ctx, "core-gpu")
	if err != nil || hAfter.TransportMode != "local_hc" || hAfter.Ephemeral || !hAfter.Online {
		t.Fatalf("expected core-gpu preserved as online non-ephemeral local_hc, got %+v err=%v", hAfter, err)
	}

	// Querying Leader hz1 directly returns gpu.pve's live panel with ZERO host_errors!
	hz1Cli := api.NewClient(api.ClientConfig{CoordinatorURL: b2.srv.URL, Token: tokens.HumanToken, Role: domain.RoleHuman, ActorName: "liuk"})
	listed, err := hz1Cli.Panels(ctx, "", false)
	if err != nil {
		t.Fatalf("ListPanels on pure-SSH leader hz1: %v", err)
	}
	if len(listed.HostErrors) != 0 {
		t.Fatalf("expected zero host_errors on Leader hz1, got %+v", listed.HostErrors)
	}
	if len(listed.Panels) != 1 || listed.Panels[0].Address != gpuTerm.Address {
		t.Fatalf("expected gpu.pve panel %s via Leader hz1, got %+v", gpuTerm.Address, listed.Panels)
	}

	// Read & send to gpu.pve panel via pure-SSH Leader hz1.
	readResp, err := hz1Cli.Command(ctx, "read-via-hz1", "panel.read", map[string]any{
		"host_id": "core-gpu", "terminal": gpuTerm.Address, "lines": 20,
	})
	if err != nil || !strings.Contains(string(readResp.Result), "gpu.pve live screen OK") {
		t.Fatalf("panel.read via pure-SSH Leader hz1 failed: resp=%s err=%v", string(readResp.Result), err)
	}
	if _, err := hz1Cli.Command(ctx, "send-via-hz1", "panel.send", api.SendPanelRequest{
		HostID: "core-gpu", Terminal: gpuTerm.Address, Text: "hello from hz1",
	}); err != nil {
		t.Fatalf("panel.send via pure-SSH Leader hz1 failed: %v", err)
	}
}

func TestListPanelsAndWorkerEventsDropCrossMachineMirrors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "cohere.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	mt := transport.NewMockTransport()
	macID := transport.HostIdentity{CoreID: "core-mac", CoreName: "liuks-mbp", Online: true}
	mt.AddHost(macID, "")
	// One genuine local terminal and one leaked `<machine>/<id>` mirror terminal from paired gpu.pve.
	mt.Terminals["core-mac"] = map[string]*transport.TerminalInfo{
		"t1": {
			Address: "t1", State: "live", Cwd: "/Users/liuk/src/loomr", Argv: []string{"zsh"},
		},
		"10.140.109.159/t30": {
			Address: "10.140.109.159/t30", State: "live", Cwd: "/mnt/src/strata_serv", Argv: []string{"pi"},
			Status: &transport.OSCStatus{State: "working"},
		},
	}

	revHub := transport.NewReverseWorkerHub(10 * time.Second)
	coord := api.NewCoordinator(st, mt, dir)
	coord.ReverseHub = revHub
	if err := st.UpsertHost(ctx, domain.Host{
		ID: "core-mac", Name: "liuks-mbp", TransportMode: "local_hc", Online: true, TotalResources: domain.ResourceSpec{Slots: 2},
	}); err != nil {
		t.Fatal(err)
	}
	revHub.RegisterSession("core-mac", macID, 10*time.Second)

	// ListPanels MUST exclude `10.140.109.159/t30` and keep only `t1`.
	listed, err := coord.ListPanels(ctx, "core-mac", false)
	if err != nil {
		t.Fatalf("ListPanels: %v", err)
	}
	if len(listed.Panels) != 1 || listed.Panels[0].Address != "t1" {
		t.Fatalf("expected only bare local panel t1 (remote mirror dropped), got %+v", listed.Panels)
	}

	// handleWorkerEvents MUST drop `10.140.109.159/t30` events and accept only bare `t1` events.
	tokens := api.ServerTokens{HumanToken: "h-tok-loop", AgentToken: "a-tok-loop", ClusterSecret: "c-sec-loop"}
	srv := httptest.NewServer(api.NewServer(coord, tokens).Handler())
	defer srv.Close()

	evCh, err := revHub.SubscribeEvents(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	cli := api.NewClient(api.ClientConfig{CoordinatorURL: srv.URL, Token: tokens.HumanToken, Role: domain.RoleHuman, ActorName: "mac"})
	if err := cli.WorkerPostEvents(ctx, "core-mac", []transport.TerminalEvent{
		{Seq: 1, Type: "status", Terminal: "10.140.109.159/t30"},
		{Seq: 2, Type: "status", Terminal: "t1"},
	}); err != nil {
		t.Fatalf("WorkerPostEvents: %v", err)
	}
	select {
	case ev := <-evCh:
		if ev.Terminal != "t1" {
			t.Fatalf("expected only local event t1, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for filtered local event t1")
	}
	select {
	case extra := <-evCh:
		t.Fatalf("unexpected leaked mirror event: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestConfigFallbackAndClientEnvPrecedence(t *testing.T) {
	home := t.TempDir()
	xdg := filepath.Join(home, ".config")
	cfgDir := filepath.Join(xdg, "cohere-hc")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COHERE_HC_CLIENT_CONFIG", "")
	t.Setenv("COHERE_HC_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", xdg)

	clientPath := filepath.Join(cfgDir, "client.json")
	agentPath := filepath.Join(cfgDir, "agent.json")

	// Neither exists -> defaults to client.json.
	if got := api.DefaultClientConfigPath(); got != clientPath {
		t.Fatalf("expected default %s, got %s", clientPath, got)
	}

	// Only agent.json exists -> automatically falls back to agent.json.
	if err := os.WriteFile(agentPath, []byte(`{"token":"a","role":"agent"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := api.DefaultClientConfigPath(); got != agentPath {
		t.Fatalf("expected fallback to %s, got %s", agentPath, got)
	}

	// Both exist -> client.json wins.
	if err := os.WriteFile(clientPath, []byte(`{"token":"h","role":"human"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := api.DefaultClientConfigPath(); got != clientPath {
		t.Fatalf("expected client.json %s when both exist, got %s", clientPath, got)
	}

	// Explicit COHERE_HC_CLIENT_CONFIG overrides COHERE_HC_CONFIG and files.
	t.Setenv("COHERE_HC_CONFIG", "/tmp/old.json")
	t.Setenv("COHERE_HC_CLIENT_CONFIG", "/tmp/override.json")
	if got := api.DefaultClientConfigPath(); got != "/tmp/override.json" {
		t.Fatalf("expected COHERE_HC_CLIENT_CONFIG override, got %s", got)
	}
}

func TestNoPanelExecHostResolutionAndAutoClean(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "cohere.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mt := transport.NewMockTransport()
	mt.AddHost(transport.HostIdentity{CoreID: "core-alpha-123456", CoreName: "gpu.pve", Online: true}, "")
	mt.AddHost(transport.HostIdentity{CoreID: "core-beta-654321", CoreName: "macbook", Online: true}, "")

	coord := api.NewCoordinator(st, mt, dir)
	coord.SetLocalCoreID("core-alpha-123456")
	if err := st.UpsertHost(ctx, domain.Host{ID: "core-alpha-123456", Name: "gpu.pve", TransportMode: "local_hc", Online: true, TotalResources: domain.ResourceSpec{Slots: 2}}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertHost(ctx, domain.Host{ID: "core-beta-654321", Name: "macbook", TransportMode: "ssh_hc", SSHTarget: "u@macbook", Online: true, TotalResources: domain.ResourceSpec{Slots: 2}}); err != nil {
		t.Fatal(err)
	}

	tokens := api.ServerTokens{HumanToken: "h-tok-np", AgentToken: "a-tok-np", ClusterSecret: "c-sec-np"}
	srv := httptest.NewServer(api.NewServer(coord, tokens).Handler())
	defer srv.Close()

	agentCli := api.NewClient(api.ClientConfig{
		CoordinatorURL: srv.URL,
		Token:          tokens.AgentToken,
		Role:           domain.RoleAgent,
		ActorName:      "agent-caller",
	})

	// 1. panel.exec allowed for agent role; accepts host name, ID prefix, and self.
	sampleFile := filepath.Join(dir, "probe.txt")
	if err := os.WriteFile(sampleFile, []byte("nopanel-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"gpu.pve", "core-beta-", "self"} {
		resp, err := agentCli.Command(ctx, "exec-"+target, "panel.exec", api.ExecPanelRequest{
			HostID: target,
			Argv:   []string{"cat", sampleFile},
		})
		if err != nil {
			t.Fatalf("panel.exec target=%q failed: %v", target, err)
		}
		var er api.ExecPanelResult
		if err := json.Unmarshal(resp.Result, &er); err != nil {
			t.Fatal(err)
		}
		if er.ExitCode != 0 || er.Stdout != "nopanel-ok" {
			t.Fatalf("unexpected panel.exec result for %q: %+v", target, er)
		}
		if target == "core-beta-" && er.HostID != "core-beta-654321" {
			t.Fatalf("expected prefix core-beta- to resolve to core-beta-654321, got %s", er.HostID)
		}
		if target == "self" && er.HostID != "core-alpha-123456" {
			t.Fatalf("expected self to resolve to local core-alpha-123456, got %s", er.HostID)
		}
	}

	// Human approval gates remain strictly forbidden for agent role.
	if _, err := agentCli.Command(ctx, "deny-appr", "plan.approve", map[string]any{"approval_id": "a1"}); err == nil || !strings.Contains(err.Error(), "agent_role_forbidden") {
		t.Fatalf("expected agent_role_forbidden on plan.approve, got %v", err)
	}

	// 2. AutoClean on an existing terminal must be rejected.
	existing, err := mt.RunTerminal(ctx, transport.HostTarget{HostID: "core-beta-654321"}, transport.RunTerminalReq{
		Argv: []string{"sh"}, Name: "keep-me",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agentCli.Command(ctx, "bad-autoclean", "panel.call", api.CallPanelRequest{
		TargetHostID:   "macbook",
		TargetTerminal: existing.Address,
		AutoClean:      true,
		Prompt:         "should fail",
	}); err == nil || !strings.Contains(err.Error(), "auto_clean") {
		t.Fatalf("expected auto_clean rejection for existing terminal, got %v", err)
	}

	// 3. Headless NoPanel call with AutoClean=true & empty SourceTerminal (NoPanel caller).
	callResp, err := agentCli.Command(ctx, "nopanel-call", "panel.call", api.CallPanelRequest{
		TargetHostID: "macbook",
		SpawnArgv:    []string{"claude"},
		SpawnName:    "temp-worker",
		HerdrSpace:   "sp-should-be-ignored",
		NoPanel:      true,
		AutoClean:    true,
		AutoReply:    false,
		Prompt:       "Check status",
	})
	if err != nil {
		t.Fatalf("nopanel call failed: %v", err)
	}
	var pc domain.PanelCall
	if err := json.Unmarshal(callResp.Result, &pc); err != nil {
		t.Fatal(err)
	}
	ti, err := mt.GetTerminal(ctx, transport.HostTarget{HostID: "core-beta-654321"}, pc.TargetTerminal)
	if err != nil {
		t.Fatal(err)
	}
	if ti.Labels["cohere.nopanel"] != "1" || ti.Labels["cohere.auto_clean"] != "1" || ti.Labels["herdr.space"] != "" {
		t.Fatalf("expected nopanel+auto_clean labels without herdr.space, got %+v", ti.Labels)
	}

	// Simulate target finishing with output -> ReconcilePanelCalls captures reply and auto-kills spawned terminal.
	mt.SetScreen("core-beta-654321", pc.TargetTerminal, "headless summary ready")
	mt.EmitOSC("core-beta-654321", pc.TargetTerminal, transport.OSCStatus{State: "done", Msg: "complete"})
	if err := coord.ReconcilePanelCalls(ctx); err != nil {
		t.Fatalf("ReconcilePanelCalls: %v", err)
	}
	finalPC, err := st.GetPanelCall(ctx, pc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finalPC.Status != domain.PanelCallReplied || !strings.Contains(finalPC.ReplyText, "headless summary ready") {
		t.Fatalf("expected replied panel call with captured output, got %+v", finalPC)
	}
	tiAfter, err := mt.GetTerminal(ctx, transport.HostTarget{HostID: "core-beta-654321"}, pc.TargetTerminal)
	if err != nil {
		t.Fatal(err)
	}
	if tiAfter.State != "finished" {
		t.Fatalf("expected auto-cleaned temporary terminal to be finished/killed, got state=%s", tiAfter.State)
	}
}

func TestBuildAgentSpawnArgvMultiAgentCLIs(t *testing.T) {
	cases := []struct {
		name   string
		argv   []string
		prompt string
		want   []string
	}{
		{"claude", []string{"claude"}, "Fix bug", []string{"claude", "Fix bug"}},
		{"codex", []string{"codex", "--no-daemon"}, "Review diff", []string{"codex", "--no-daemon", "Review diff"}},
		{"grok", []string{"grok"}, "Refactor auth", []string{"grok", "Refactor auth"}},
		{"copilot interactive", []string{"copilot"}, "Check tests", []string{"copilot", "-i", "Check tests"}},
		{"copilot explicit -p preserved", []string{"copilot", "-p", "existing"}, "ignored", []string{"copilot", "-p", "existing"}},
		{"gemini interactive", []string{"gemini"}, "Summarize", []string{"gemini", "-i", "Summarize"}},
		{"opencode", []string{"opencode"}, "Run checks", []string{"opencode", "--prompt", "Run checks"}},
		{"aider", []string{"aider"}, "Update docs", []string{"aider", "--message", "Update docs"}},
		{"custom path binary", []string{"/usr/local/bin/custom-agent", "--fast"}, "Do work", []string{"/usr/local/bin/custom-agent", "--fast", "Do work"}},
		{"empty prompt", []string{"copilot"}, "   ", []string{"copilot"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := api.BuildAgentSpawnArgv(tc.argv, tc.prompt)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("arg[%d]: got %q, want %q (full %v)", i, got[i], tc.want[i], got)
				}
			}
		})
	}
}

func TestExtractPanelCallAnswerAndUTF8RuneSafety(t *testing.T) {
	// Reproduce the exact real-world screen capture with Chinese benchmark history + request anchor + TUI footer.
	rawScreen := strings.Join([]string{
		"HLE 纯文本评测已完成 1,976 / 2,158 题（91.6%），还剩 182 题。当前运行的是 Qwen4-35B-A3B。",
		"┌──────────────┬─────────────────────┐",
		"│ SciBench     │ 50.00%（346 / 692） │",
		"└──────────────┴─────────────────────┘",
		"",
		"[cohere-request id=pcall_demo123 from=gpuPVE/t23]",
		"现在空闲可用的GPU有几块？",
		"",
		"我会查一下当前的 GPU 占用和预约状态。",
		"现在有 2 块 GPU 空闲且可立即分配：GPU 2 和 GPU 3，都是 GTX 1080 Ti。",
		"GPU 0 正在跑评测，GPU 1 仍被同一评测任务预约。",
		"",
		"────────────────────────────────────────────────────────",
		"",
		"────────────────────────────────────────────────────────",
		"/mnt/leil-ec/data/workspace/src/strata_serv",
		"↑3.2M ↓229k R93M CH99.9% $0.998 43.2%/1.1M (auto)",
	}, "\n")

	got := api.ExtractPanelCallAnswer(rawScreen, "pcall_demo123", "现在空闲可用的GPU有几块？", 3500)
	if strings.ContainsRune(got, '\uFFFD') {
		t.Fatalf("expected zero UTF-8 replacement chars, got %q", got)
	}
	if strings.Contains(got, "Qwen4-35B") || strings.Contains(got, "SciBench") {
		t.Fatalf("expected prior history stripped, got %q", got)
	}
	if strings.Contains(got, "strata_serv") || strings.Contains(got, "CH99.9%") {
		t.Fatalf("expected trailing TUI footer stripped, got %q", got)
	}
	if !strings.Contains(got, "现在有 2 块 GPU 空闲且可立即分配") || !strings.Contains(got, "GPU 1 仍被同一评测任务预约") {
		t.Fatalf("expected full clean answer retained, got %q", got)
	}

	// Verify rune-safe truncation on long Chinese text never splits a multi-byte character.
	longCN := strings.Repeat("完成评测结果正常！", 200)
	// Inject a deliberate invalid UTF-8 byte sequence to ensure sanitization.
	dirty := string([]byte{0xe5, 0xae}) + longCN
	trimmed := api.ExtractPanelCallAnswer(dirty, "", "", 50)
	if strings.ContainsRune(trimmed, '\uFFFD') {
		t.Fatalf("expected sanitized valid UTF-8 after truncation, got %q", trimmed)
	}
	if !strings.HasPrefix(trimmed, "...(truncated)\n") {
		t.Fatalf("expected truncation prefix, got %q", trimmed)
	}

	// Verify <cohere-result> tag extraction takes precedence over surrounding noise.
	tagged := "old noise\n[cohere-request id=pcall_t1]\nq\n<cohere-result>\nGPU 2 & 3 free\n</cohere-result>\nfooter"
	if res := api.ExtractPanelCallAnswer(tagged, "pcall_t1", "q", 500); res != "GPU 2 & 3 free" {
		t.Fatalf("expected tagged inner result, got %q", res)
	}
}

func TestCrossTopologyReverseHCChildrenWaitAndPanelReply(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Simulated topology:
	// - MacBook (core-mac) connected solely via outbound reverse_hc (no SSH, behind NAT)
	// - Isolated compute nodes B (core-b) and C (core-c) reachable only by coordinator
	macMT := transport.NewMockTransport()
	macMT.AddHost(transport.HostIdentity{CoreID: "core-mac", CoreName: "macbook", Online: true}, "")
	macTerm, err := macMT.RunTerminal(ctx, transport.HostTarget{HostID: "core-mac"}, transport.RunTerminalReq{
		Argv: []string{"claude"}, Name: "lead",
	})
	if err != nil {
		t.Fatal(err)
	}
	macMT.EmitOSC("core-mac", macTerm.Address, transport.OSCStatus{State: "working"})

	serverMT := transport.NewMockTransport()
	serverMT.AddHost(transport.HostIdentity{CoreID: "core-b", CoreName: "node-b", Online: true}, "")
	serverMT.AddHost(transport.HostIdentity{CoreID: "core-c", CoreName: "node-c", Online: true}, "")

	revHub := transport.NewReverseWorkerHub(10 * time.Second)
	router := &reverseTestRouter{gpu: serverMT, rev: revHub}

	st, err := store.Open(filepath.Join(t.TempDir(), "cohere.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	coord := api.NewCoordinator(st, router, t.TempDir())
	coord.ReverseHub = revHub

	tokens := api.ServerTokens{HumanToken: "h-tok-xt", AgentToken: "a-tok-xt", ClusterSecret: "c-sec-xt"}
	srv := httptest.NewServer(api.NewServer(coord, tokens).Handler())
	defer srv.Close()

	macWorkerCli := api.NewClient(api.ClientConfig{CoordinatorURL: srv.URL, Token: tokens.HumanToken, Role: domain.RoleHuman, ActorName: "mac-worker"})
	if _, err := macWorkerCli.WorkerRegister(ctx, api.WorkerRegisterRequest{
		Identity: transport.HostIdentity{CoreID: "core-mac", CoreName: "macbook", Online: true},
	}); err != nil {
		t.Fatalf("register mac reverse worker: %v", err)
	}
	// Run MacBook reverse worker poll loop in background.
	go func() {
		for ctx.Err() == nil {
			req, pErr := macWorkerCli.WorkerPoll(ctx, "core-mac", 3000)
			if pErr != nil || req == nil {
				continue
			}
			resp := transport.ExecuteReverseRPC(ctx, macMT, "core-mac", *req)
			_ = macWorkerCli.WorkerRespond(ctx, "core-mac", resp)
		}
	}()

	// Register node-b and node-c in coordinator.
	for _, h := range []domain.Host{
		{ID: "core-b", Name: "node-b", Online: true, TransportMode: "ssh_hc", SSHTarget: "u@node-b", TotalResources: domain.ResourceSpec{Slots: 2}},
		{ID: "core-c", Name: "node-c", Online: true, TransportMode: "ssh_hc", SSHTarget: "u@node-c", TotalResources: domain.ResourceSpec{Slots: 2}},
	} {
		if err := st.UpsertHost(ctx, h); err != nil {
			t.Fatal(err)
		}
	}

	agentCli := api.NewClient(api.ClientConfig{CoordinatorURL: srv.URL, Token: tokens.AgentToken, Role: domain.RoleAgent, ActorName: "agent-mac"})

	// 1. MacBook dispatches two parallel NoPanel calls (B & C) with auto result files and pull-first default (auto_reply=false).
	respB, err := agentCli.Command(ctx, "xt-call-b", "panel.call", api.CallPanelRequest{
		SourceHostID:   "core-mac",
		SourceTerminal: macTerm.Address,
		TargetHostID:   "node-b",
		SpawnArgv:      []string{"claude"},
		NoPanel:        true,
		AutoClean:      true,
		ResultFile:     "auto",
		Prompt:         "Check GPU status on B",
	})
	if err != nil {
		t.Fatalf("call B: %v", err)
	}
	var callB domain.PanelCall
	_ = json.Unmarshal(respB.Result, &callB)
	if !strings.HasPrefix(callB.ResultFile, "/tmp/cohere-hc-result-"+callB.ID) {
		t.Fatalf("expected auto result_file allocated, got %q", callB.ResultFile)
	}

	respC, err := agentCli.Command(ctx, "xt-call-c", "panel.call", api.CallPanelRequest{
		SourceHostID:   "core-mac",
		SourceTerminal: macTerm.Address,
		TargetHostID:   "node-c",
		SpawnArgv:      []string{"grok"},
		NoPanel:        true,
		AutoClean:      true,
		Prompt:         "Check disk on C",
	})
	if err != nil {
		t.Fatalf("call C: %v", err)
	}
	var callC domain.PanelCall
	_ = json.Unmarshal(respC.Result, &callC)

	// 2. While both B and C are still working, panel.wait returns healthy check-in (ended=false, check_in=true, should_wait=true).
	serverMT.EmitOSC("core-b", callB.TargetTerminal, transport.OSCStatus{State: "working"})
	serverMT.EmitOSC("core-c", callC.TargetTerminal, transport.OSCStatus{State: "working"})
	checkIn, err := agentCli.WaitPanelCalls(ctx, api.WaitPanelCallsRequest{
		SourceHostID:   "core-mac",
		SourceTerminal: macTerm.Address,
		ChildrenMode:   "any",
		TimeoutSec:     1,
	})
	if err != nil || checkIn.Ended || !checkIn.CheckIn || !checkIn.ShouldWait || checkIn.RecommendedAction != "wait" {
		t.Fatalf("expected healthy check-in, got res=%+v err=%v", checkIn, err)
	}

	// 3. Node B reports cleanly via HTTP side-channel `panel.reply` -> wakes `wait --children any` immediately!
	waitAnyCh := make(chan api.WaitPanelCallsResponse, 1)
	go func() {
		r, _ := agentCli.WaitPanelCalls(ctx, api.WaitPanelCallsRequest{
			SourceHostID:   "core-mac",
			SourceTerminal: macTerm.Address,
			ChildrenMode:   "any",
			TimeoutSec:     5,
		})
		waitAnyCh <- r
	}()
	time.Sleep(150 * time.Millisecond)
	if _, err := agentCli.Command(ctx, "xt-reply-b", "panel.reply", api.ReplyPanelCallRequest{
		CallID: callB.ID,
		Text:   "GPU 2 & GPU 3 free on node-b",
	}); err != nil {
		t.Fatalf("panel.reply B: %v", err)
	}
	select {
	case resAny := <-waitAnyCh:
		if !resAny.Ended || resAny.Reason != "completed" || resAny.RecommendedAction != "consume_result" {
			t.Fatalf("unexpected wait --children any result: %+v", resAny)
		}
		var sawB bool
		for _, cv := range resAny.Calls {
			if cv.Call.ID == callB.ID && cv.Call.ReplyText == "GPU 2 & GPU 3 free on node-b" {
				sawB = true
			}
		}
		if !sawB {
			t.Fatalf("expected call B reply in wait result: %+v", resAny.Calls)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for wait --children any wakeup after panel.reply")
	}

	// 4. Node C hits blocked -> `wait --children all` wakes up immediately with escalate_blocked!
	serverMT.EmitOSC("core-c", callC.TargetTerminal, transport.OSCStatus{State: "blocked", Msg: "Approve rm?"})
	resBlk, err := agentCli.WaitPanelCalls(ctx, api.WaitPanelCallsRequest{
		CallIDs:    []string{callB.ID, callC.ID},
		Mode:       "all",
		TimeoutSec: 5,
	})
	if err != nil || !resBlk.Ended || resBlk.Reason != "blocked" || resBlk.RecommendedAction != "escalate_blocked" {
		t.Fatalf("expected immediate escalate_blocked wakeup, got res=%+v err=%v", resBlk, err)
	}

	// 5. Verify idle-gated FIFO delivery for explicit AutoReply=true calls targeting busy reverse_hc MacBook terminal.
	r1, err := agentCli.Command(ctx, "fifo-1", "panel.call", api.CallPanelRequest{
		SourceHostID:   "core-mac",
		SourceTerminal: macTerm.Address,
		TargetHostID:   "node-b",
		SpawnArgv:      []string{"claude"},
		NoPanel:        true,
		AutoReply:      true,
		Prompt:         "First FIFO task",
	})
	if err != nil {
		t.Fatal(err)
	}
	var fifo1 domain.PanelCall
	_ = json.Unmarshal(r1.Result, &fifo1)
	time.Sleep(25 * time.Millisecond)

	r2, err := agentCli.Command(ctx, "fifo-2", "panel.call", api.CallPanelRequest{
		SourceHostID:   "core-mac",
		SourceTerminal: macTerm.Address,
		TargetHostID:   "node-c",
		SpawnArgv:      []string{"grok"},
		NoPanel:        true,
		AutoReply:      true,
		Prompt:         "Second FIFO task",
	})
	if err != nil {
		t.Fatal(err)
	}
	var fifo2 domain.PanelCall
	_ = json.Unmarshal(r2.Result, &fifo2)

	// Second finishes FIRST while MacBook source panel is still WORKING -> must hold in pending_reply!
	if _, err := agentCli.Command(ctx, "fifo-reply-2", "panel.reply", api.ReplyPanelCallRequest{
		CallID: fifo2.ID,
		Text:   "ANSWER-SECOND",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := agentCli.Command(ctx, "fifo-reply-1", "panel.reply", api.ReplyPanelCallRequest{
		CallID: fifo1.ID,
		Text:   "ANSWER-FIRST",
	}); err != nil {
		t.Fatal(err)
	}
	if err := coord.ReconcilePanelCalls(ctx); err != nil {
		t.Fatal(err)
	}
	if msgs := macMT.GetSentMessages(); len(msgs) != 0 {
		t.Fatalf("expected zero messages delivered while macOS source panel is working, got %+v", msgs)
	}

	// MacBook source panel becomes idle -> FIFO delivers ANSWER-FIRST before ANSWER-SECOND with <cohere-reply> envelope!
	macMT.EmitOSC("core-mac", macTerm.Address, transport.OSCStatus{State: "idle"})
	if err := coord.ReconcilePanelCalls(ctx); err != nil {
		t.Fatal(err)
	}
	msgs := macMT.GetSentMessages()
	if len(msgs) != 2 {
		t.Fatalf("expected 2 FIFO auto-reply messages on idle, got %d: %+v", len(msgs), msgs)
	}
	if !strings.Contains(msgs[0].Text, "ANSWER-FIRST") || !strings.Contains(msgs[0].Text, "<cohere-reply>") {
		t.Fatalf("expected FIRST FIFO message first in <cohere-reply>, got %q", msgs[0].Text)
	}
	if !strings.Contains(msgs[1].Text, "ANSWER-SECOND") || !strings.Contains(msgs[1].Text, "<cohere-reply>") {
		t.Fatalf("expected SECOND FIFO message second in <cohere-reply>, got %q", msgs[1].Text)
	}
}

func TestDeletePanelCallAndAgentRoleGuard(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	st, err := store.Open(filepath.Join(stateDir, "cohere.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	tokens := api.ServerTokens{HumanToken: "h-del-tok", AgentToken: "a-del-tok", ClusterSecret: "c-del-sec"}
	mt := transport.NewMockTransport()
	mt.AddHost(transport.HostIdentity{CoreID: "core-a", CoreName: "node-a", Online: true}, "")
	if err := st.UpsertHost(ctx, domain.Host{
		ID:             "core-a",
		Name:           "node-a",
		TransportMode:  "local_hc",
		Online:         true,
		TotalResources: domain.ResourceSpec{Slots: 2},
	}); err != nil {
		t.Fatal(err)
	}
	term, err := mt.RunTerminal(ctx, transport.HostTarget{HostID: "core-a"}, transport.RunTerminalReq{
		Argv: []string{"bash"}, Name: "target",
	})
	if err != nil {
		t.Fatal(err)
	}

	coord := api.NewCoordinator(st, mt, stateDir)
	srv := httptest.NewServer(api.NewServer(coord, tokens).Handler())
	defer srv.Close()

	humanCli := api.NewClient(api.ClientConfig{
		CoordinatorURL: srv.URL,
		Token:          tokens.HumanToken,
		ClusterSecret:  tokens.ClusterSecret,
		Role:           domain.RoleHuman,
		ActorName:      "ops",
	})
	agentCli := api.NewClient(api.ClientConfig{
		CoordinatorURL: srv.URL,
		Token:          tokens.AgentToken,
		Role:           domain.RoleAgent,
		ActorName:      "agent-a",
	})

	createdResp, err := humanCli.Command(ctx, "del-create-1", "panel.call", api.CallPanelRequest{
		TargetHostID:   "core-a",
		TargetTerminal: term.Address,
		Prompt:         "Temporary test call",
		AutoReply:      false,
	})
	if err != nil {
		t.Fatalf("panel.call failed: %v", err)
	}
	var pc domain.PanelCall
	if err := json.Unmarshal(createdResp.Result, &pc); err != nil {
		t.Fatal(err)
	}

	// Verify it appears in Snapshot.
	snap1, err := humanCli.Snapshot(ctx, "", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap1.PanelCalls) != 1 || snap1.PanelCalls[0].ID != pc.ID {
		t.Fatalf("expected created call %s in snapshot, got %+v", pc.ID, snap1.PanelCalls)
	}

	// Agent role MUST be rejected (403).
	rawBody := `{"command_id":"agent-del-1","action":"panel.call_delete","payload":{"call_id":"` + pc.ID + `"}}`
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/commands", strings.NewReader(rawBody))
	req.Header.Set("Authorization", "Bearer "+tokens.AgentToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for agent panel.call_delete, got %d", resp.StatusCode)
	}
	_ = agentCli

	// Human role deletes successfully (200) and removes from Snapshot + appends panel_call.deleted event.
	if _, err := humanCli.Command(ctx, "human-del-1", "panel.call_delete", map[string]any{
		"call_id": pc.ID,
	}); err != nil {
		t.Fatalf("human panel.call_delete failed: %v", err)
	}
	snap2, err := humanCli.Snapshot(ctx, "", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap2.PanelCalls) != 0 {
		t.Fatalf("expected 0 panel calls after delete, got %+v", snap2.PanelCalls)
	}
	events, err := st.ListEventsSince(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	foundDeleted := false
	for _, ev := range events {
		if ev.Type == "panel_call.deleted" && strings.Contains(ev.PayloadJSON, pc.ID) {
			foundDeleted = true
			break
		}
	}
	if !foundDeleted {
		t.Fatalf("expected panel_call.deleted event for %s, got %+v", pc.ID, events)
	}

	// Repeat delete returns 404.
	req2, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/commands", strings.NewReader(
		`{"command_id":"human-del-2","action":"panel.call_delete","payload":{"call_id":"`+pc.ID+`"}}`,
	))
	req2.Header.Set("Authorization", "Bearer "+tokens.HumanToken)
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for repeat panel.call_delete, got %d", resp2.StatusCode)
	}
}

func TestExtractPanelCallConclusionAndAutoReplyCleanEnvelope(t *testing.T) {
	piReply := strings.Join([]string{
		"PY",
		`run=$(python3 -c 'print(1)'); tail -18 run.log`,
		"[strata] still starting (283 s) - please wait ...",
		"Took 1.4s",
		"",
		"$ ps -p 3035305 -o pid,etimes,comm",
		"3035305 378 strata",
		"Took 0.3s",
		"",
		"$ echo ready",
		"server ready False trial progress False",
		"Took 0.1s",
		"",
		"通过 strata-gpu-scheduler skill 确认，GPU 0 正在加载模型。",
		"┌──────────────┬────────────────────────┐",
		"│ GPU          │ 当前状态               │",
		"├──────────────┼────────────────────────┤",
		"│ 2、3 · 1080Ti│ 均空闲可分配           │",
		"└──────────────┴────────────────────────┘",
		"HLE 纯文本上一轮已跑完，得分 5.61%（121/2,158）。",
	}, "\n")

	conc := api.ExtractPanelCallConclusion(piReply)
	if strings.Contains(conc, "[strata] still starting") || strings.Contains(conc, "3035305") || strings.Contains(conc, "Took 0.1s") {
		t.Fatalf("expected tool logs stripped from Pi conclusion, got:\n%s", conc)
	}
	if !strings.Contains(conc, "通过 strata-gpu-scheduler skill 确认") || !strings.Contains(conc, "2、3 · 1080Ti") || !strings.Contains(conc, "5.61%") {
		t.Fatalf("expected summary prose and table preserved, got:\n%s", conc)
	}

	codexReply := "Checking logs...\n> Ran 4 commands\nAll 12 tests passed and staging dir is clean."
	if got := api.ExtractPanelCallConclusion(codexReply); got != "All 12 tests passed and staging dir is clean." {
		t.Fatalf("unexpected codex conclusion: %q", got)
	}

	plain := "Clean direct summary from panel.reply"
	if got := api.ExtractPanelCallConclusion(plain); got != plain {
		t.Fatalf("expected plain reply preserved, got %q", got)
	}

	cmdOnly := "$ ls\nfile.txt\nTook 0.1s\n"
	if got := api.ExtractPanelCallConclusion(cmdOnly); !strings.Contains(got, "file.txt") {
		t.Fatalf("expected command-only output preserved when nothing follows boundary, got %q", got)
	}

	// Verify auto_reply delivers clean conclusion while SQLite keeps full reply_text.
	ctx := context.Background()
	stateDir := t.TempDir()
	st, err := store.Open(filepath.Join(stateDir, "cohere.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tokens := api.ServerTokens{HumanToken: "h-conc", AgentToken: "a-conc", ClusterSecret: "c-conc"}
	mt := transport.NewMockTransport()
	mt.AddHost(transport.HostIdentity{CoreID: "core-a", CoreName: "node-a", Online: true}, "")
	if err := st.UpsertHost(ctx, domain.Host{
		ID: "core-a", Name: "node-a", TransportMode: "local_hc", Online: true,
		TotalResources: domain.ResourceSpec{Slots: 4},
	}); err != nil {
		t.Fatal(err)
	}
	srcTerm, _ := mt.RunTerminal(ctx, transport.HostTarget{HostID: "core-a"}, transport.RunTerminalReq{Argv: []string{"bash"}, Name: "lead"})
	dstTerm, _ := mt.RunTerminal(ctx, transport.HostTarget{HostID: "core-a"}, transport.RunTerminalReq{Argv: []string{"pi"}, Name: "worker"})
	mt.EmitOSC("core-a", srcTerm.Address, transport.OSCStatus{State: "idle"})

	coord := api.NewCoordinator(st, mt, stateDir)
	srv := httptest.NewServer(api.NewServer(coord, tokens).Handler())
	defer srv.Close()
	cli := api.NewClient(api.ClientConfig{
		CoordinatorURL: srv.URL, Token: tokens.HumanToken, ClusterSecret: tokens.ClusterSecret,
		Role: domain.RoleHuman, ActorName: "ops",
	})
	resp, err := cli.Command(ctx, "conc-call-1", "panel.call", api.CallPanelRequest{
		SourceHostID: "core-a", SourceTerminal: srcTerm.Address,
		TargetHostID: "core-a", TargetTerminal: dstTerm.Address,
		Prompt: "Check GPUs", AutoReply: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var pc domain.PanelCall
	_ = json.Unmarshal(resp.Result, &pc)

	if _, err := cli.Command(ctx, "conc-reply-1", "panel.reply", api.ReplyPanelCallRequest{
		CallID: pc.ID, Text: piReply,
	}); err != nil {
		t.Fatal(err)
	}

	stored, err := st.GetPanelCall(ctx, pc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored.ReplyText, "[strata] still starting") {
		t.Fatalf("expected full raw reply preserved in store, got:\n%s", stored.ReplyText)
	}

	var autoMsg string
	for _, m := range mt.GetSentMessages() {
		if m.Terminal == srcTerm.Address && strings.Contains(m.Text, "<cohere-reply>") {
			autoMsg = m.Text
		}
	}
	if autoMsg == "" {
		t.Fatalf("expected <cohere-reply> delivered to source terminal %s", srcTerm.Address)
	}
	if strings.Contains(autoMsg, "[strata] still starting") || strings.Contains(autoMsg, "Took 1.4s") {
		t.Fatalf("expected clean conclusion in auto-reply envelope, got:\n%s", autoMsg)
	}
	if !strings.Contains(autoMsg, "通过 strata-gpu-scheduler skill 确认") || !strings.Contains(autoMsg, "5.61%") {
		t.Fatalf("expected summary conclusion in auto-reply envelope, got:\n%s", autoMsg)
	}
}
