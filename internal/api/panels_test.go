package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	}

	listed, err := coord.ListPanels(ctx, "core-a", false)
	if err != nil {
		t.Fatalf("ListPanels: %v", err)
	}
	if len(listed.Panels) != 1 || listed.Panels[0].Cwd != "/mnt/leil-ec/data/workspace/src/cohere-hc" {
		t.Fatalf("expected live foreground cwd, got %+v", listed.Panels)
	}
}
