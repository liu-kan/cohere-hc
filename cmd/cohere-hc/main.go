package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/liu-kan/cohere-hc/internal/api"
	"github.com/liu-kan/cohere-hc/internal/cluster"
	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

const version = "0.2.0"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]
	var err error
	switch sub {
	case "version", "-v", "--version":
		fmt.Printf("cohere-hc %s\n", version)
		return
	case "help", "-h", "--help":
		printUsage()
		return
	case "--skill", "skill":
		err = cmdSkill(args)
	case "coord":
		err = cmdCoord(args)
	case "worker":
		err = cmdWorker(args)
	case "host":
		err = cmdHost(args)
	case "domain":
		err = cmdDomain(args)
	case "mount":
		err = cmdMount(args)
	case "project":
		err = cmdProject(args)
	case "goal":
		err = cmdGoal(args)
	case "plan":
		err = cmdPlan(args)
	case "task":
		err = cmdTask(args)
	case "approve":
		err = cmdApprove(args)
	case "transfer":
		err = cmdTransfer(args)
	case "artifact":
		err = cmdArtifact(args)
	case "panel":
		err = cmdPanel(args)
	case "mod":
		err = cmdMod(args)
	case "run-wrapper":
		err = cmdRunWrapper(args)
	case "doctor":
		err = cmdDoctor(args)
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", sub)
		printUsage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`cohere-hc - elastic multi-node research & agent task coordinator built on hc + embedded Raft

Usage: cohere-hc <command> [options]

Coordinator & Cluster:
  coord serve [--mode single|cluster] [--listen ADDR] [--state-dir DIR] [--local] [--config FILE]
              [--transport auto|hc|ssh] [--ssh-bin PATH] [--ssh-port PORT] [--node-id ID] [--raft-addr ADDR]
              [--advertise-http URL] [--bootstrap] [--join SEED_URL] [--witness]
              [--lt-torr 50] [--lt-times 2] [--lt-timeout 60s]
  coord cluster status | remove --node-id <id> | transfer-leader | rtt-policy [--lt-torr N] [--lt-times N] [--lt-timeout 60s]
  coord recover-single --state-dir DIR --node-id ID --raft-addr ADDR
  coord write-agent-config [--state-dir DIR] [--dest FILE] [--urls URL1,URL2] [--actor NAME]
  coord backup --dest <path>
  doctor                                   Check hc, Raft cluster, SQLite WAL, SSH & coordinator
  --skill | skill install [--target all]   Print or install agent coordination skill & herdr templates

Nodes & Storage Domains:
  worker [serve] [--name NAME] [--hc-binary PATH] [--ephemeral=true] [--schedule-mode overflow|normal|manual_only]
                 [--slots N] [--cpu N] [--gpu N] [--tools ...] [--models ...]
                 Outbound reverse bridge (no inbound sshd required; ideal for macOS/laptops)
  host add --ssh <user@ts-host[:port]> [--ssh-port PORT] [--name NAME] [--ephemeral] [--schedule-mode normal|overflow|manual_only]
           [--slots N] [--gpu N] [--tools ...] [--models ...]
  host sync | ls | configure ...
  domain create --id <id> [--name NAME] [--restricted]
  mount add --host <id> --domain <d> --root <r> --path <abs> [--rw rw|ro] [--sentinel rel] [--sentinel-sha sha]
  mount verify --host <id> --domain <d> --root <r>
  mount ls [--host <id>]

Projects, Plans, Tasks & Approvals:
  project create --name <name> [--hosts h1,h2] [--models m1,m2] [--restricted]
  project ls
  goal create --project <id> --title <title>
  plan create --file <plan.json>
  task ls [--project <id>]
  task cancel <task_id>
  task resolve-unknown <task_id> --resolution fail|retry [--note TEXT]
  approve ls
  approve plan <approval_id>
  approve busy <approval_id> --host <host_id>
  approve transfer <approval_id> [--execute]
  approve review <approval_id> [--reject] [--note TEXT]
  approve reject <approval_id> [--reason TEXT]
  transfer prepare-in <task_id> --host <host_id> [--only uri1,uri2] [--dest-dir DIR]
  transfer execute <transfer_id>
  artifact ls [--task <id>]

Herdr Mod Thin Client & Cross-Node Agent Panels / NoPanel:
  panel ls [--host <id|name|self>] [--all]
  panel spawn [--host <id|name|self>] [--name NAME] [--cwd DIR] [--no-panel] [--space ID] [--tab ID] [--prompt TEXT] -- <argv...>
  panel exec [--host <id|name|self>] [--cwd DIR] [--timeout 120s] [--raw] -- <argv...>
  panel rename [--host <id|name|self>] --terminal <addr> --name <new-name>
  panel read [--host <id|name|self>] --terminal <addr> [--lines 80]
  panel send [--host <id|name|self>] --terminal <addr> [--if idle|working] [--force] --text <msg>
  panel handoff [--from-host <id>] [--from <addr>] [--to-host <id|name|self>] --to <addr> [--note TEXT] [--lines 60]
  panel call [--from-host <id>] [--from <addr>] [--to-host <id|name|self>] [--to <addr> | --spawn-argv '["claude"]' | -- <argv...>]
             [--name NAME] [--cwd DIR] [--no-panel] [--auto-clean] [--wait] [--timeout 180s] [--result-file auto|PATH]
             [--auto-reply=false] --prompt <msg>
  panel status <call_id> [--no-tail]
  panel reply [<call_id>] [--text <msg>] [--file <path>] [--blocked <reason>]
  panel wait [<call_id...>] [--any|--all] [--children any|all] [--from-host <id>] [--from <addr>] [--timeout 60s]
  panel calls | cancel <call_id> [--kill] | interrupt --host <id|name|self> --terminal <addr> | kill --host <id|name|self> --terminal <addr>
  mod snapshot [--project <id>] [--limit 100] [--offset 0]
  mod events --since <seq> [--limit 200]
  mod panels [--host <id>] [--all]
  mod action --command-id <id> --action <name> [--payload '{...}']

Execution Helper:
  run-wrapper --spec <spec.json>
`)
}

func mustClient() (*api.Client, error) {
	cfg, err := api.LoadClientConfig("")
	if err != nil {
		return nil, err
	}
	return api.NewClient(cfg), nil
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func cmdCoord(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: cohere-hc coord serve|cluster|recover-single|backup ...")
	}
	switch args[0] {
	case "serve":
		fs := flag.NewFlagSet("coord serve", flag.ContinueOnError)
		mode := fs.String("mode", "single", "Coordinator mode: single or cluster (auto-set to cluster when --bootstrap/--join/--witness is given)")
		listen := fs.String("listen", "127.0.0.1:7420", "HTTP listen address (auto-detected from --join CIDR / Tailscale IP in cluster mode)")
		stateDir := fs.String("state-dir", api.DefaultStateDir(), "Local SQLite/Raft state directory (must not be NFS/SMB)")
		cfgPath := fs.String("config", "", "Optional coordinator config JSON (default <state-dir>/coord.json if present)")
		localMode := fs.Bool("local", false, "Local single-host mode: auto-register local hc and write client config")
		writeClientCfg := fs.Bool("write-client-config", false, "Write human client config (0600) to default config path")
		transportMode := fs.String("transport", "auto", "Node transport: auto (local hc + ssh), hc (local hc only), ssh (zero local hc)")
		hcBin := fs.String("hc", "hc", "Path to local hc binary (ignored when --transport ssh)")
		defaultSSH := os.Getenv("COHERE_HC_SSH_BIN")
		if defaultSSH == "" {
			defaultSSH = "ssh"
		}
		sshBin := fs.String("ssh-bin", defaultSSH, "Path to system ssh binary (or env COHERE_HC_SSH_BIN)")
		defaultSSHPort := 0
		if envPort := strings.TrimSpace(os.Getenv("COHERE_HC_SSH_PORT")); envPort != "" {
			if p, pErr := strconv.Atoi(envPort); pErr == nil {
				defaultSSHPort = p
			}
		}
		sshPort := fs.Int("ssh-port", defaultSSHPort, "Announced local SSH port for this node (1..65535; persisted in cluster after join; or env COHERE_HC_SSH_PORT)")
		nodeID := fs.String("node-id", "", "Unique Raft node ID (default hostname)")
		raftAddr := fs.String("raft-addr", "127.0.0.1:7421", "Raft TCP listen/advertise address (auto-detected from --listen / --join CIDR / Tailscale IP in cluster mode)")
		advHTTP := fs.String("advertise-http", "", "Advertised HTTP URL for peer forwarding (default http://<listen>)")
		bootstrap := fs.Bool("bootstrap", false, "Bootstrap a new Raft cluster as initial leader")
		joinURL := fs.String("join", "", "Existing cluster seed HTTP URL to join on startup")
		witness := fs.Bool("witness", false, "Lightweight voting witness node (participates in quorum, never schedules or stages files)")
		ltTorr := fs.Int64("lt-torr", 50, "Auto-transfer Raft leader if improvement >= lt_torr ms (<=0 disables; overrides cluster lt_torr when explicitly set)")
		ltTimes := fs.Int("lt-times", 2, "Required consecutive RTT evaluation rounds meeting lt_torr (overrides cluster lt_times when explicitly set)")
		ltTimeout := fs.Duration("lt-timeout", 60*time.Second, "Interval between RTT evaluation rounds (overrides cluster lt_timeout when explicitly set)")
		interval := fs.Duration("interval", 2*time.Second, "Reconcile/schedule tick interval")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}

		// Track explicitly provided flags so omitted flags preserve existing cluster policy values.
		setFlags := make(map[string]bool)
		fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })

		// Load optional coordinator config file (<state-dir>/coord.json unless --config is explicitly passed).
		coordCfgPath := *cfgPath
		coordCfgRequired := coordCfgPath != ""
		if coordCfgPath == "" {
			coordCfgPath = filepath.Join(*stateDir, "coord.json")
		}
		coordCfg, err := api.LoadCoordConfig(coordCfgPath, coordCfgRequired)
		if err != nil {
			return err
		}
		if !setFlags["transport"] && coordCfg.Transport != "" {
			*transportMode = coordCfg.Transport
		}
		if !setFlags["ssh-bin"] && coordCfg.SSHBinary != "" {
			*sshBin = coordCfg.SSHBinary
		}
		explicitSSHPort := setFlags["ssh-port"] || strings.TrimSpace(os.Getenv("COHERE_HC_SSH_PORT")) != ""
		if !explicitSSHPort && coordCfg.SSHPort != nil {
			*sshPort = *coordCfg.SSHPort
			explicitSSHPort = true
		}
		if *sshPort < 0 || *sshPort > 65535 {
			return fmt.Errorf("invalid --ssh-port %d (must be 0..65535)", *sshPort)
		}

		// Build partial named-parameter patch: ONLY explicitly configured parameters (CLI > coord.json)
		// override matching parameters in the existing cluster.
		startupPatch := domain.ClusterRTTPolicyPatch{
			UpdatedAt: time.Now().UTC(),
		}
		if setFlags["lt-torr"] {
			v := *ltTorr
			startupPatch.LTTorrMS = &v
		} else if coordCfg.LTTorrMS != nil {
			v := *coordCfg.LTTorrMS
			startupPatch.LTTorrMS = &v
		}
		if setFlags["lt-times"] {
			v := *ltTimes
			startupPatch.LTTimes = &v
		} else if coordCfg.LTTimes != nil {
			v := *coordCfg.LTTimes
			startupPatch.LTTimes = &v
		}
		if setFlags["lt-timeout"] {
			v := ltTimeout.Milliseconds()
			startupPatch.LTTimeoutMS = &v
		} else if coordCfg.LTTimeout != "" {
			d, pErr := time.ParseDuration(coordCfg.LTTimeout)
			if pErr != nil {
				return fmt.Errorf("invalid lt_timeout %q in %s: %w", coordCfg.LTTimeout, coordCfgPath, pErr)
			}
			v := d.Milliseconds()
			startupPatch.LTTimeoutMS = &v
		} else if coordCfg.LTTimeoutMS != nil {
			v := *coordCfg.LTTimeoutMS
			startupPatch.LTTimeoutMS = &v
		}

		if *nodeID == "" {
			hn, _ := os.Hostname()
			if hn == "" {
				hn = "coord-1"
			}
			*nodeID = hn
		}

		// Auto-enable cluster mode whenever --bootstrap, --join, --witness is supplied,
		// OR when existing Raft state already exists in <state-dir>/raft/raft.db.
		hasRaftDB := false
		if _, statErr := os.Stat(filepath.Join(*stateDir, "raft", "raft.db")); statErr == nil {
			hasRaftDB = true
		}
		if !setFlags["mode"] && (*bootstrap || *joinURL != "" || *witness || (hasRaftDB && !*localMode)) {
			*mode = "cluster"
		}

		dbPath := filepath.Join(*stateDir, "cohere.db")
		st, err := store.Open(dbPath)
		if err != nil {
			return err
		}
		defer st.Close()

		// Load any previously persisted cluster peer record for this node (restores ssh_port, witness,
		// raft_addr, and http_url cleanly across restarts even if flags are omitted).
		var storedSelf domain.ClusterPeer
		var hasStoredSelf bool
		if storedPeers, pErr := st.ListClusterPeers(context.Background()); pErr == nil {
			for _, sp := range storedPeers {
				if sp.NodeID == *nodeID {
					storedSelf = sp
					hasStoredSelf = true
					break
				}
			}
		}
		if hasStoredSelf {
			if !explicitSSHPort && *sshPort == 0 && storedSelf.SSHPort > 0 {
				*sshPort = storedSelf.SSHPort
			}
			if !setFlags["witness"] && storedSelf.Witness {
				*witness = true
			}
		}

		// Witness nodes default to pure SSH transport (zero local hc required).
		if *witness && !setFlags["transport"] {
			*transportMode = "ssh"
		}

		// Require explicit --advertise-http when bootstrapping a brand-new cluster so the initial
		// leader never ambiguously advertises the wrong interface/IP.
		if *bootstrap && !hasRaftDB && strings.TrimSpace(*advHTTP) == "" {
			return errors.New("--advertise-http is required with --bootstrap (e.g. --advertise-http http://100.64.0.1:7420)")
		}

		// Auto-detect (or restore from persisted peer state) local bind IP in cluster mode.
		if *mode == "cluster" {
			if hasStoredSelf {
				if !setFlags["advertise-http"] && *advHTTP == "" && storedSelf.HTTPURL != "" {
					*advHTTP = storedSelf.HTTPURL
				}
				if !setFlags["listen"] && storedSelf.HTTPURL != "" {
					if u, uErr := url.Parse(storedSelf.HTTPURL); uErr == nil && u.Host != "" {
						*listen = u.Host
						setFlags["listen"] = true
					}
				}
				if !setFlags["raft-addr"] && storedSelf.RaftAddr != "" {
					*raftAddr = storedSelf.RaftAddr
					setFlags["raft-addr"] = true
				}
			}
			autoIP := ""
			httpPort := "7420"
			if !setFlags["listen"] || !setFlags["raft-addr"] {
				if setFlags["listen"] {
					if h, p, err := net.SplitHostPort(*listen); err == nil {
						if h != "" && h != "0.0.0.0" && h != "::" {
							autoIP = h
						}
						if p != "" {
							httpPort = p
						}
					}
				}
				if autoIP == "" && *advHTTP != "" {
					if u, err := url.Parse(*advHTTP); err == nil {
						if p := u.Port(); p != "" {
							httpPort = p
						}
					}
					autoIP = cluster.DetectLocalBindIP(*advHTTP)
				}
				if autoIP == "" {
					autoIP = cluster.DetectLocalBindIP(*joinURL)
				}
			}
			if !setFlags["listen"] {
				*listen = net.JoinHostPort(autoIP, httpPort)
			}
			if !setFlags["raft-addr"] {
				*raftAddr = net.JoinHostPort(autoIP, "7421")
			}
		}

		tokens, err := api.LoadOrCreateServerTokens(*stateDir)
		if err != nil {
			return err
		}

		ln, err := net.Listen("tcp", *listen)
		if err != nil {
			return err
		}
		baseURL := "http://" + ln.Addr().String()
		if *advHTTP != "" {
			baseURL = strings.TrimRight(*advHTTP, "/")
		}

		// Build transport layer: pure SSH mode needs ZERO local hc binary on coordinator!
		var localTr *transport.HCTargetTransport
		var sshTr *transport.SSHDirectTransport
		resolvedHC := transport.ResolveHCBinary(*hcBin)
		switch *transportMode {
		case "ssh":
			sshTr = transport.NewSSHDirectTransport(*sshBin, nil)
		case "hc":
			localTr = transport.NewHCTargetTransport(resolvedHC)
		default: // "auto"
			if _, err := exec.LookPath(resolvedHC); err == nil {
				localTr = transport.NewHCTargetTransport(resolvedHC)
			}
			sshTr = transport.NewSSHDirectTransport(*sshBin, nil)
		}
		revHub := transport.NewReverseWorkerHub(transport.DefaultWorkerLeaseTTL)
		hybTr := transport.NewHybridTransport(localTr, sshTr)
		hybTr.Reverse = revHub

		startupPatch.UpdatedBy = *nodeID
		var patchPtr *domain.ClusterRTTPolicyPatch
		if !startupPatch.IsEmpty() {
			patchPtr = &startupPatch
		}

		var applier cluster.Applier
		if *mode == "cluster" {
			rn, err := cluster.StartRaftNode(st, cluster.RaftConfig{
				NodeID:         *nodeID,
				RaftAddr:       *raftAddr,
				HTTPURL:        baseURL,
				SSHPort:        *sshPort,
				StateDir:       *stateDir,
				Bootstrap:      *bootstrap,
				Witness:        *witness,
				CommitTimeout:  coordCfg.RaftCommitTimeout.Duration,
				ElectionTimout: coordCfg.RaftElectionTimeout.Duration,
				RTTPolicyPatch: patchPtr,
			})
			if err != nil {
				return err
			}
			defer rn.Close()
			applier = rn
		} else {
			sa := cluster.NewSingleApplier(st, *nodeID, baseURL)
			sa.SSHPort = *sshPort
			applier = sa
		}

		coord := api.NewClusterCoordinator(st, hybTr, *stateDir, applier)
		coord.ReverseHub = revHub
		coord.PeerToken = tokens.HumanToken
		if sshTr != nil {
			sshTr.PeersFn = coord.SSHHostTargets
		}

		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer cancel()

		if *localMode || *writeClientCfg {
			cfgPath := api.DefaultClientConfigPath()
			if err := api.SaveClientConfig(cfgPath, api.ClientConfig{
				CoordinatorURL:  baseURL,
				CoordinatorURLs: []string{baseURL},
				Token:           tokens.HumanToken,
				ClusterSecret:   tokens.ClusterSecret,
				Role:            domain.RoleHuman,
				ActorName:       os.Getenv("USER"),
			}); err != nil {
				return err
			}
		}

		// Auto-maintain a local scoped agent.json (0600, role="agent", never touching client.json)
		// on non-witness coordinator hosts so existing agents on this node work out of the box.
		if !*witness {
			seenURL := map[string]bool{baseURL: true}
			agentURLs := []string{baseURL}
			if peers, pErr := st.ListClusterPeers(ctx); pErr == nil {
				for _, peer := range peers {
					u := strings.TrimRight(strings.TrimSpace(peer.HTTPURL), "/")
					if u != "" && !seenURL[u] {
						seenURL[u] = true
						agentURLs = append(agentURLs, u)
					}
				}
			}
			_ = api.SaveClientConfig(api.DefaultAgentConfigPath(), api.ClientConfig{
				CoordinatorURL:  baseURL,
				CoordinatorURLs: agentURLs,
				Token:           tokens.AgentToken,
				Role:            domain.RoleAgent,
				ActorName:       "agent-" + *nodeID,
			})
		}

		if *mode == "single" {
			if _, err := coord.SyncHosts(ctx); err != nil {
				fmt.Fprintf(os.Stderr, "warning: initial host sync failed: %v\n", err)
			}
		} else {
			rn := applier.(*cluster.RaftNode)
			if *joinURL != "" && !rn.HasExistingState() {
				seedCli := api.NewClient(api.ClientConfig{
					CoordinatorURL: *joinURL,
					Token:          tokens.HumanToken,
					ClusterSecret:  tokens.ClusterSecret,
					Role:           domain.RoleHuman,
					ActorName:      *nodeID,
				})
				peerObj := domain.ClusterPeer{
					NodeID:   *nodeID,
					RaftAddr: rn.RaftAddr(),
					HTTPURL:  baseURL,
					SSHPort:  *sshPort,
					Voter:    true,
					Witness:  *witness,
				}
				log.Printf("[cluster] joining via %s as node=%s (raft=%s, http=%s, witness=%t, ssh_port=%d)...",
					*joinURL, *nodeID, rn.RaftAddr(), baseURL, *witness, *sshPort)
				var joinErr error
				joinDeadline := time.Now().Add(15 * time.Second)
				for attempt := 1; ctx.Err() == nil; attempt++ {
					joinErr = seedCli.ClusterJoinWithPolicy(ctx, peerObj, patchPtr)
					if joinErr == nil {
						break
					}
					msg := joinErr.Error()
					transient := strings.Contains(msg, "503") || strings.Contains(msg, "no_quorum_leader") || strings.Contains(msg, "leader_unreachable") || strings.Contains(msg, "connection refused")
					if !transient || time.Now().After(joinDeadline) {
						break
					}
					log.Printf("[cluster] join attempt %d waiting for cluster leader (%v); retrying in 1s...", attempt, joinErr)
					select {
					case <-time.After(1 * time.Second):
					case <-ctx.Done():
					}
				}
				if joinErr != nil {
					if strings.Contains(joinErr.Error(), "no_quorum_leader") {
						return fmt.Errorf("join cluster via %s: %w (hint: if this node's state dir was wiped in a 2-node cluster, run 'cohere-hc coord recover-single' on the surviving node first)", *joinURL, joinErr)
					}
					return fmt.Errorf("join cluster via %s: %w", *joinURL, joinErr)
				}
				log.Printf("[cluster] joined cluster via %s successfully (node=%s)", *joinURL, *nodeID)
			} else if rn.HasExistingState() {
				if *joinURL != "" {
					log.Printf("[cluster] existing Raft state found for node=%s; skipping initial --join and reconnecting to cluster peers (raft=%s)", *nodeID, rn.RaftAddr())
				}
				peerMetaChanged := (explicitSSHPort && *sshPort > 0 && (!hasStoredSelf || storedSelf.SSHPort != *sshPort)) ||
					(hasStoredSelf && (storedSelf.HTTPURL != baseURL || storedSelf.RaftAddr != rn.RaftAddr() || storedSelf.Witness != *witness)) ||
					(setFlags["witness"] && (!hasStoredSelf || storedSelf.Witness != *witness))
				wantPeerSync := peerMetaChanged || *joinURL != ""
				if patchPtr != nil || wantPeerSync {
					// Restarted existing cluster node: once quorum is available, sync RTT policy patch
					// and/or updated peer metadata (witness, ssh_port, http_url, raft_addr) with the Leader.
					go func() {
						deadline := time.Now().Add(30 * time.Second)
						policyDone := patchPtr == nil
						peerDone := !wantPeerSync
						for time.Now().Before(deadline) && ctx.Err() == nil && (!policyDone || !peerDone) {
							cst := applier.Status()
							if cst.LeaderID != "" {
								if applier.IsLeader() {
									if !policyDone {
										if _, err := applier.MergeRTTPolicy(ctx, *patchPtr); err == nil {
											policyDone = true
										}
									}
									if !peerDone {
										if err := applier.JoinPeer(ctx, domain.ClusterPeer{
											NodeID: *nodeID, RaftAddr: rn.RaftAddr(), HTTPURL: baseURL, SSHPort: *sshPort, Voter: true, Witness: *witness,
										}); err == nil {
											log.Printf("[cluster] synced peer metadata as leader (node=%s, witness=%t, ssh_port=%d)", *nodeID, *witness, *sshPort)
											peerDone = true
										}
									}
								} else if cst.LeaderHTTPURL != "" {
									lCli := api.NewClient(api.ClientConfig{
										CoordinatorURL: cst.LeaderHTTPURL,
										Token:          tokens.HumanToken,
										ClusterSecret:  tokens.ClusterSecret,
										Role:           domain.RoleHuman,
										ActorName:      *nodeID,
									})
									if !policyDone {
										if _, err := lCli.ClusterPatchRTTPolicy(ctx, *patchPtr); err == nil {
											policyDone = true
										}
									}
									if !peerDone {
										if err := lCli.ClusterJoin(ctx, domain.ClusterPeer{
											NodeID: *nodeID, RaftAddr: rn.RaftAddr(), HTTPURL: baseURL, SSHPort: *sshPort, Voter: true, Witness: *witness,
										}); err == nil {
											log.Printf("[cluster] synced peer metadata with leader %s (node=%s, witness=%t, ssh_port=%d)", cst.LeaderID, *nodeID, *witness, *sshPort)
											peerDone = true
										}
									}
								}
							}
							time.Sleep(500 * time.Millisecond)
						}
					}()
				}
			}
		}

		coord.StartLoop(ctx, *interval)
		srv := &http.Server{Handler: api.NewServer(coord, tokens).Handler()}
		go func() {
			<-ctx.Done()
			// If this node holds a local_hc-only host without SSH fallback, mark it offline before stepping down.
			preCtx, preCancel := context.WithTimeout(context.Background(), 2*time.Second)
			coord.MarkLocalHostOfflineOnShutdown(preCtx)
			preCancel()
			// Hand off Raft leadership cleanly BEFORE stopping HTTP so peers & clients
			// fail over immediately without an election outage.
			if rn, ok := applier.(*cluster.RaftNode); ok {
				_ = rn.Close()
			}
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutCancel()
			_ = srv.Shutdown(shutCtx)
		}()

		if *mode == "cluster" {
			log.Printf("cohere-hc coordinator listening on %s (mode=%s, raft=%s, transport=%s, node=%s, witness=%t, ssh_port=%d, state=%s)",
				baseURL, *mode, *raftAddr, *transportMode, *nodeID, *witness, *sshPort, *stateDir)
		} else {
			log.Printf("cohere-hc coordinator listening on %s (mode=%s, transport=%s, node=%s, ssh_port=%d, state=%s)",
				baseURL, *mode, *transportMode, *nodeID, *sshPort, *stateDir)
		}
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil

	case "cluster":
		if len(args) < 2 {
			return errors.New("usage: cohere-hc coord cluster status|remove|transfer-leader")
		}
		cli, err := mustClient()
		if err != nil {
			return err
		}
		ctx := context.Background()
		switch args[1] {
		case "status":
			st, err := cli.ClusterStatus(ctx)
			if err != nil {
				return err
			}
			return printJSON(st)
		case "remove":
			fs := flag.NewFlagSet("coord cluster remove", flag.ContinueOnError)
			nid := fs.String("node-id", "", "Node ID to remove")
			if err := fs.Parse(args[2:]); err != nil {
				return err
			}
			if *nid == "" {
				return errors.New("--node-id is required")
			}
			if err := cli.ClusterRemove(ctx, *nid); err != nil {
				return err
			}
			return printJSON(map[string]any{"removed": *nid})
		case "transfer-leader":
			if err := cli.ClusterTransferLeader(ctx); err != nil {
				return err
			}
			return printJSON(map[string]any{"transferred": true})
		case "rtt-policy":
			fs := flag.NewFlagSet("coord cluster rtt-policy", flag.ContinueOnError)
			ltTorr := fs.Int64("lt-torr", 50, "Set lt_torr improvement threshold in ms (0 disables auto transfer)")
			ltTimes := fs.Int("lt-times", 2, "Set lt_times consecutive evaluation rounds")
			ltTimeout := fs.Duration("lt-timeout", 60*time.Second, "Set lt_timeout interval between evaluation rounds")
			if err := fs.Parse(args[2:]); err != nil {
				return err
			}
			setFlags := make(map[string]bool)
			fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })
			if len(setFlags) == 0 {
				st, err := cli.ClusterStatus(ctx)
				if err != nil {
					return err
				}
				return printJSON(map[string]any{"rtt_policy": st.RTTPolicy, "rtt_report": st.RTTReport})
			}
			patch := domain.ClusterRTTPolicyPatch{
				UpdatedBy: os.Getenv("USER"),
				UpdatedAt: time.Now().UTC(),
			}
			if setFlags["lt-torr"] {
				v := *ltTorr
				patch.LTTorrMS = &v
			}
			if setFlags["lt-times"] {
				v := *ltTimes
				patch.LTTimes = &v
			}
			if setFlags["lt-timeout"] {
				v := ltTimeout.Milliseconds()
				patch.LTTimeoutMS = &v
			}
			merged, err := cli.ClusterPatchRTTPolicy(ctx, patch)
			if err != nil {
				return err
			}
			return printJSON(merged)
		default:
			return fmt.Errorf("unknown cluster subcommand %q", args[1])
		}

	case "recover-single":
		fs := flag.NewFlagSet("coord recover-single", flag.ContinueOnError)
		stateDir := fs.String("state-dir", api.DefaultStateDir(), "Local Raft state directory")
		nodeID := fs.String("node-id", "", "This node's Raft ID")
		raftAddr := fs.String("raft-addr", "127.0.0.1:7421", "This node's Raft TCP address")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *nodeID == "" {
			return errors.New("--node-id is required")
		}
		st, err := store.Open(filepath.Join(*stateDir, "cohere.db"))
		if err != nil {
			return err
		}
		defer st.Close()
		if err := cluster.RecoverSingleNode(st, *stateDir, *nodeID, *raftAddr); err != nil {
			return err
		}
		return printJSON(map[string]any{"recovered": true, "node_id": *nodeID, "raft_addr": *raftAddr})

	case "write-agent-config":
		fs := flag.NewFlagSet("coord write-agent-config", flag.ContinueOnError)
		stateDir := fs.String("state-dir", api.DefaultStateDir(), "Coordinator state directory containing tokens.json")
		dest := fs.String("dest", api.DefaultAgentConfigPath(), "Destination path for scoped agent client config (0600)")
		urls := fs.String("urls", "", "Comma-separated coordinator URLs (default from existing client.json or http://127.0.0.1:7420)")
		actor := fs.String("actor", "herdr-agent", "Agent actor name recorded in audit events")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		tokens, err := api.LoadOrCreateServerTokens(*stateDir)
		if err != nil {
			return err
		}
		eps := splitCSV(*urls)
		if len(eps) == 0 {
			if existing, err := api.LoadClientConfig(""); err == nil && len(existing.Endpoints()) > 0 {
				eps = existing.Endpoints()
			}
		}
		if len(eps) == 0 {
			eps = []string{"http://127.0.0.1:7420"}
		}
		cfg := api.ClientConfig{
			CoordinatorURL:  eps[0],
			CoordinatorURLs: eps,
			Token:           tokens.AgentToken,
			Role:            domain.RoleAgent,
			ActorName:       *actor,
		}
		if err := api.SaveClientConfig(*dest, cfg); err != nil {
			return err
		}
		return printJSON(map[string]any{
			"written":          *dest,
			"role":             cfg.Role,
			"actor_name":       cfg.ActorName,
			"coordinator_urls": cfg.CoordinatorURLs,
		})

	case "backup":
		fs := flag.NewFlagSet("coord backup", flag.ContinueOnError)
		dest := fs.String("dest", "", "Destination SQLite backup path")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *dest == "" {
			return errors.New("--dest is required")
		}
		cli, err := mustClient()
		if err != nil {
			return err
		}
		resp, err := cli.Command(context.Background(), "", "coord.backup", map[string]any{"dest_path": *dest})
		if err != nil {
			return err
		}
		return printJSON(resp)
	default:
		return fmt.Errorf("unknown coord subcommand %q", args[0])
	}
}

func cmdWorker(args []string) error {
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]
	}
	fs := flag.NewFlagSet("worker", flag.ContinueOnError)
	name := fs.String("name", "", "Optional display name (defaults to existing host name or local hostname)")
	overrideName := fs.Bool("override-name", false, "Override an existing custom host name in coordinator")
	hcBin := fs.String("hc-binary", "hc", "Local hc binary path (auto-detected if omitted)")
	hcSession := fs.String("hc-session", "", "Optional local HC_SESSION")
	ephemeral := fs.Bool("ephemeral", true, "Mark this node as ephemeral/intermittent (laptop/macOS)")
	schedMode := fs.String("schedule-mode", "", "Schedule mode: overflow|normal|manual_only (default overflow when ephemeral)")
	slots := fs.Int("slots", 0, "Total concurrent slots (0 keeps existing or defaults to 2)")
	cpu := fs.Int("cpu", 0, "Total CPU cores")
	gpu := fs.Int("gpu", 0, "Total GPUs")
	tools := fs.String("tools", "", "Comma-separated available tools")
	models := fs.String("models", "", "Comma-separated allowed models")
	if err := fs.Parse(args); err != nil {
		return err
	}
	setFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })

	cli, err := mustClient()
	if err != nil {
		return err
	}

	resolvedHC := transport.ResolveHCBinary(*hcBin)
	var extraEnv []string
	if *hcSession != "" {
		extraEnv = append(extraEnv, "HC_SESSION="+*hcSession)
	}
	localTr := transport.NewHCTargetTransport(resolvedHC, extraEnv...)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Probe local herdr-core (auto-starting it once if not yet running).
	probeLocal := func(pCtx context.Context) (transport.HostIdentity, error) {
		return localTr.ProbeHost(pCtx, transport.HostTarget{TransportMode: "local_hc"})
	}
	pCtx, pCancel := context.WithTimeout(ctx, 5*time.Second)
	id, err := probeLocal(pCtx)
	pCancel()
	if err != nil {
		startCmd := exec.CommandContext(ctx, resolvedHC, "server", "start")
		if *hcSession != "" {
			startCmd.Env = append(os.Environ(), "HC_SESSION="+*hcSession)
		}
		_ = startCmd.Run()
		time.Sleep(500 * time.Millisecond)
		pCtx2, pCancel2 := context.WithTimeout(ctx, 5*time.Second)
		id, err = probeLocal(pCtx2)
		pCancel2()
		if err != nil {
			return fmt.Errorf("probe local herdr-core (%s): %w", resolvedHC, err)
		}
	}

	displayName := strings.TrimSpace(*name)
	if displayName == "" && (id.CoreName == "" || id.CoreName == "localhost") {
		if hn, hErr := os.Hostname(); hErr == nil && hn != "" {
			displayName = strings.TrimSuffix(hn, ".local")
		}
	}

	ephem := *ephemeral
	var totalRes *domain.ResourceSpec
	if setFlags["slots"] || setFlags["cpu"] || setFlags["gpu"] {
		s := *slots
		if s <= 0 {
			s = 2
		}
		totalRes = &domain.ResourceSpec{Slots: s, CPU: *cpu, GPU: *gpu}
	}
	var availTools, allowModels []string
	if setFlags["tools"] {
		availTools = splitCSV(*tools)
	}
	if setFlags["models"] {
		allowModels = splitCSV(*models)
	}

	buildRegReq := func(curID transport.HostIdentity) api.WorkerRegisterRequest {
		var ephemPtr *bool
		if setFlags["ephemeral"] {
			v := ephem
			ephemPtr = &v
		}
		return api.WorkerRegisterRequest{
			Identity:       curID,
			Name:           displayName,
			OverrideName:   *overrideName,
			Ephemeral:      ephemPtr,
			ScheduleMode:   domain.HostScheduleMode(*schedMode),
			TotalResources: totalRes,
			AvailableTools: availTools,
			AllowedModels:  allowModels,
			LeaseTTLMS:     transport.DefaultWorkerLeaseTTL.Milliseconds(),
		}
	}

	register := func() (api.WorkerRegisterResponse, error) {
		if refreshed, pErr := probeLocal(ctx); pErr == nil && refreshed.CoreID != "" {
			id = refreshed
		}
		return cli.WorkerRegister(ctx, buildRegReq(id))
	}

	regResp, err := register()
	if err != nil {
		return fmt.Errorf("register worker with coordinator: %w", err)
	}
	log.Printf("[worker] connected reverse_hc bridge: id=%s name=%s ephemeral=%t schedule_mode=%s hc=%s",
		regResp.Host.ID, regResp.Host.Name, regResp.Host.Ephemeral, regResp.Host.EffectiveScheduleMode(), resolvedHC)

	// Cleanly unregister on exit so coordinator marks this node offline immediately (unless SSH fallback is reachable).
	defer func() {
		uCtx, uCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer uCancel()
		if err := cli.WorkerUnregister(uCtx, id.CoreID); err == nil {
			log.Printf("[worker] unregistered cleanly: id=%s", id.CoreID)
		}
	}()

	// Stream local hc events outward to the active Leader in the background.
	go func() {
		for ctx.Err() == nil {
			evCh, sErr := localTr.SubscribeEvents(ctx, nil)
			if sErr != nil {
				select {
				case <-time.After(2 * time.Second):
					continue
				case <-ctx.Done():
					return
				}
			}
			for ev := range evCh {
				if ctx.Err() != nil {
					return
				}
				// Drop remote `<machine>/<id>` mirror events so paired `hc machine` peers never loop back.
				if strings.Contains(ev.Terminal, "/") {
					continue
				}
				ev.HostID = id.CoreID
				pErr := cli.WorkerPostEvents(ctx, id.CoreID, []transport.TerminalEvent{ev})
				if pErr != nil && strings.Contains(pErr.Error(), "worker_not_registered") {
					_, _ = register()
				}
			}
			select {
			case <-time.After(1 * time.Second):
			case <-ctx.Done():
				return
			}
		}
	}()

	// Long-poll loop: handle coordinator RPCs concurrently and re-register automatically across Leader failover.
	for ctx.Err() == nil {
		req, pErr := cli.WorkerPoll(ctx, id.CoreID, 6000)
		if pErr != nil {
			if ctx.Err() != nil {
				return nil
			}
			if strings.Contains(pErr.Error(), "worker_not_registered") || strings.Contains(pErr.Error(), "410") {
				log.Printf("[worker] session expired on leader; re-registering...")
			} else {
				log.Printf("[worker] poll warning: %v; reconnecting...", pErr)
				select {
				case <-time.After(1500 * time.Millisecond):
				case <-ctx.Done():
					return nil
				}
			}
			if _, rErr := register(); rErr != nil {
				log.Printf("[worker] re-register failed: %v", rErr)
				select {
				case <-time.After(2 * time.Second):
				case <-ctx.Done():
					return nil
				}
			}
			continue
		}
		if req == nil {
			continue
		}
		go func(r transport.ReverseRPCRequest) {
			rCtx, rCancel := context.WithTimeout(ctx, 60*time.Second)
			defer rCancel()
			resp := transport.ExecuteReverseRPC(rCtx, localTr, id.CoreID, r)
			if err := cli.WorkerRespond(rCtx, id.CoreID, resp); err != nil {
				log.Printf("[worker] respond call=%s method=%s failed: %v", r.CallID, r.Method, err)
			}
		}(*req)
	}
	return nil
}

func cmdHost(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: cohere-hc host add|sync|ls|configure")
	}
	cli, err := mustClient()
	if err != nil {
		return err
	}
	ctx := context.Background()
	switch args[0] {
	case "add":
		fs := flag.NewFlagSet("host add", flag.ContinueOnError)
		sshTarget := fs.String("ssh", "", "Tailscale/SSH target (e.g. user@node-c.tailnet.ts.net or user@100.64.0.2:2222)")
		sshPort := fs.Int("ssh-port", 0, "Optional non-22 SSH port (overrides port in --ssh; inherits from cluster peer if omitted)")
		name := fs.String("name", "", "Display name")
		hcBin := fs.String("hc-binary", "hc", "Remote hc binary path")
		hcSession := fs.String("hc-session", "", "Optional remote HC_SESSION")
		ephemeral := fs.Bool("ephemeral", false, "Mark host as intermittent/laptop (fast offline detection & wake)")
		schedMode := fs.String("schedule-mode", "", "Schedule mode: normal|overflow|manual_only (default overflow if --ephemeral)")
		slots := fs.Int("slots", 2, "Total concurrent slots")
		cpu := fs.Int("cpu", 0, "Total CPU cores")
		gpu := fs.Int("gpu", 0, "Total GPUs")
		tools := fs.String("tools", "", "Comma-separated available tools")
		models := fs.String("models", "", "Comma-separated allowed models")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *sshTarget == "" {
			return errors.New("--ssh is required")
		}
		resp, err := cli.Command(ctx, "", "host.add_ssh", map[string]any{
			"ssh_target":      *sshTarget,
			"ssh_port":        *sshPort,
			"name":            *name,
			"hc_binary":       *hcBin,
			"hc_session":      *hcSession,
			"ephemeral":       *ephemeral,
			"schedule_mode":   *schedMode,
			"total_resources": domain.ResourceSpec{Slots: *slots, CPU: *cpu, GPU: *gpu},
			"available_tools": splitCSV(*tools),
			"allowed_models":  splitCSV(*models),
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "sync":
		resp, err := cli.Command(ctx, "", "host.sync", nil)
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "ls":
		snap, err := cli.Snapshot(ctx, "", 1, 0)
		if err != nil {
			return err
		}
		return printJSON(snap.Hosts)
	case "configure":
		fs := flag.NewFlagSet("host configure", flag.ContinueOnError)
		id := fs.String("id", "", "Host permanent core.id")
		name := fs.String("name", "", "Display name")
		machine := fs.String("machine", "", "hc machine alias")
		sshTarget := fs.String("ssh", "", "Tailscale/SSH target (e.g. user@host or user@host:2222)")
		sshPort := fs.Int("ssh-port", 0, "Optional non-22 SSH port (1..65535)")
		mode := fs.String("transport", "", "Transport mode: local_hc|hc_machine|ssh_hc|reverse_hc")
		ephemeral := fs.Bool("ephemeral", false, "Mark host as ephemeral/intermittent workstation")
		schedMode := fs.String("schedule-mode", "", "Schedule mode: normal|overflow|manual_only")
		slots := fs.Int("slots", 2, "Total concurrent slots")
		cpu := fs.Int("cpu", 0, "Total CPU cores")
		gpu := fs.Int("gpu", 0, "Total GPUs")
		tools := fs.String("tools", "", "Comma-separated available tools")
		models := fs.String("models", "", "Comma-separated allowed models")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *id == "" {
			return errors.New("--id is required")
		}
		setFlags := make(map[string]bool)
		fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })
		payload := map[string]any{
			"host_id":         *id,
			"name":            *name,
			"hc_machine_name": *machine,
			"transport_mode":  *mode,
			"ssh_target":      *sshTarget,
		}
		if setFlags["ephemeral"] {
			payload["ephemeral"] = *ephemeral
		}
		if setFlags["schedule-mode"] {
			payload["schedule_mode"] = *schedMode
		}
		if setFlags["slots"] || setFlags["cpu"] || setFlags["gpu"] {
			payload["total_resources"] = domain.ResourceSpec{Slots: *slots, CPU: *cpu, GPU: *gpu}
		}
		if setFlags["tools"] {
			payload["available_tools"] = splitCSV(*tools)
		}
		if setFlags["models"] {
			payload["allowed_models"] = splitCSV(*models)
		}
		if setFlags["ssh-port"] {
			payload["ssh_port"] = *sshPort
		}
		resp, err := cli.Command(ctx, "", "host.configure", payload)
		if err != nil {
			return err
		}
		return printJSON(resp)
	default:
		return fmt.Errorf("unknown host subcommand %q", args[0])
	}
}

func cmdDomain(args []string) error {
	if len(args) == 0 || args[0] != "create" {
		return errors.New("usage: cohere-hc domain create --id <id> [--name NAME] [--restricted]")
	}
	fs := flag.NewFlagSet("domain create", flag.ContinueOnError)
	id := fs.String("id", "", "Domain ID")
	name := fs.String("name", "", "Domain name")
	restricted := fs.Bool("restricted", false, "Mark storage domain restricted")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	cli, err := mustClient()
	if err != nil {
		return err
	}
	resp, err := cli.Command(context.Background(), "", "domain.create", domain.StorageDomain{
		ID: *id, Name: *name, Restricted: *restricted,
	})
	if err != nil {
		return err
	}
	return printJSON(resp)
}

func cmdMount(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: cohere-hc mount add|verify|ls")
	}
	cli, err := mustClient()
	if err != nil {
		return err
	}
	ctx := context.Background()
	switch args[0] {
	case "add":
		fs := flag.NewFlagSet("mount add", flag.ContinueOnError)
		hostID := fs.String("host", "", "Host ID")
		domainID := fs.String("domain", "", "Storage domain ID")
		rootID := fs.String("root", "", "Root ID")
		localPath := fs.String("path", "", "Absolute path on host")
		rwMode := fs.String("rw", "rw", "rw or ro")
		sentinel := fs.String("sentinel", "", "Sentinel relative path")
		sentinelSHA := fs.String("sentinel-sha", "", "Expected sentinel SHA-256")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		resp, err := cli.Command(ctx, "", "mount.add", domain.HostMount{
			HostID: *hostID, DomainID: *domainID, RootID: *rootID,
			LocalPath: *localPath, RWMode: *rwMode,
			SentinelRelPath: *sentinel, SentinelSHA256: *sentinelSHA,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "verify":
		fs := flag.NewFlagSet("mount verify", flag.ContinueOnError)
		hostID := fs.String("host", "", "Host ID")
		domainID := fs.String("domain", "", "Storage domain ID")
		rootID := fs.String("root", "", "Root ID")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		resp, err := cli.Command(ctx, "", "mount.verify", map[string]any{
			"host_id": *hostID, "domain_id": *domainID, "root_id": *rootID,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "ls":
		snap, err := cli.Snapshot(ctx, "", 1, 0)
		if err != nil {
			return err
		}
		return printJSON(snap.Mounts)
	default:
		return fmt.Errorf("unknown mount subcommand %q", args[0])
	}
}

func cmdProject(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: cohere-hc project create|ls")
	}
	cli, err := mustClient()
	if err != nil {
		return err
	}
	ctx := context.Background()
	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("project create", flag.ContinueOnError)
		name := fs.String("name", "", "Project name")
		desc := fs.String("desc", "", "Description")
		hosts := fs.String("hosts", "", "Comma-separated allowed host IDs")
		models := fs.String("models", "", "Comma-separated allowed model services")
		restricted := fs.Bool("restricted", false, "Mark project restricted")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		resp, err := cli.Command(ctx, "", "project.create", domain.Project{
			Name: *name, Description: *desc,
			AllowedHosts: splitCSV(*hosts), AllowedModels: splitCSV(*models),
			Restricted: *restricted,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "ls":
		snap, err := cli.Snapshot(ctx, "", 1, 0)
		if err != nil {
			return err
		}
		return printJSON(snap.Projects)
	default:
		return fmt.Errorf("unknown project subcommand %q", args[0])
	}
}

func cmdGoal(args []string) error {
	if len(args) == 0 || args[0] != "create" {
		return errors.New("usage: cohere-hc goal create --project <id> --title <title>")
	}
	fs := flag.NewFlagSet("goal create", flag.ContinueOnError)
	projID := fs.String("project", "", "Project ID")
	title := fs.String("title", "", "Goal title")
	desc := fs.String("desc", "", "Goal description")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	cli, err := mustClient()
	if err != nil {
		return err
	}
	resp, err := cli.Command(context.Background(), "", "goal.create", domain.Goal{
		ProjectID: *projID, Title: *title, Description: *desc,
	})
	if err != nil {
		return err
	}
	return printJSON(resp)
}

func cmdPlan(args []string) error {
	if len(args) == 0 || args[0] != "create" {
		return errors.New("usage: cohere-hc plan create --file <plan.json>")
	}
	fs := flag.NewFlagSet("plan create", flag.ContinueOnError)
	file := fs.String("file", "", "JSON plan file")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *file == "" {
		return errors.New("--file is required")
	}
	raw, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	cli, err := mustClient()
	if err != nil {
		return err
	}
	resp, err := cli.Command(context.Background(), "", "plan.create", json.RawMessage(raw))
	if err != nil {
		return err
	}
	return printJSON(resp)
}

func cmdTask(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: cohere-hc task ls|cancel|resolve-unknown")
	}
	cli, err := mustClient()
	if err != nil {
		return err
	}
	ctx := context.Background()
	switch args[0] {
	case "ls":
		fs := flag.NewFlagSet("task ls", flag.ContinueOnError)
		proj := fs.String("project", "", "Filter by project ID")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		snap, err := cli.Snapshot(ctx, *proj, 200, 0)
		if err != nil {
			return err
		}
		return printJSON(snap.Tasks)
	case "cancel":
		if len(args) < 2 {
			return errors.New("usage: cohere-hc task cancel <task_id>")
		}
		resp, err := cli.Command(ctx, "", "task.cancel", map[string]any{"task_id": args[1]})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "resolve-unknown":
		if len(args) < 2 {
			return errors.New("usage: cohere-hc task resolve-unknown <task_id> --resolution fail|retry")
		}
		taskID := args[1]
		fs := flag.NewFlagSet("task resolve-unknown", flag.ContinueOnError)
		res := fs.String("resolution", "", "fail or retry")
		note := fs.String("note", "", "Audit note")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		resp, err := cli.Command(ctx, "", "task.resolve_unknown", map[string]any{
			"task_id": taskID, "resolution": *res, "note": *note,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	default:
		return fmt.Errorf("unknown task subcommand %q", args[0])
	}
}

func cmdApprove(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: cohere-hc approve ls|plan|busy|transfer|review|reject")
	}
	cli, err := mustClient()
	if err != nil {
		return err
	}
	ctx := context.Background()
	switch args[0] {
	case "ls":
		snap, err := cli.Snapshot(ctx, "", 1, 0)
		if err != nil {
			return err
		}
		return printJSON(snap.Approvals)
	case "plan":
		if len(args) < 2 {
			return errors.New("approval_id required")
		}
		resp, err := cli.Command(ctx, "", "plan.approve", map[string]any{"approval_id": args[1]})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "busy":
		if len(args) < 2 {
			return errors.New("approval_id required")
		}
		appID := args[1]
		fs := flag.NewFlagSet("approve busy", flag.ContinueOnError)
		hostID := fs.String("host", "", "Exception host ID")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		resp, err := cli.Command(ctx, "", "busy_exception.approve", map[string]any{"approval_id": appID, "host_id": *hostID})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "transfer":
		if len(args) < 2 {
			return errors.New("approval_id required")
		}
		appID := args[1]
		fs := flag.NewFlagSet("approve transfer", flag.ContinueOnError)
		execNow := fs.Bool("execute", false, "Execute transfer immediately after approving")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		resp, err := cli.Command(ctx, "", "transfer.approve", map[string]any{"approval_id": appID, "execute_now": *execNow})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "review":
		if len(args) < 2 {
			return errors.New("approval_id required")
		}
		appID := args[1]
		fs := flag.NewFlagSet("approve review", flag.ContinueOnError)
		reject := fs.Bool("reject", false, "Reject instead of approving")
		note := fs.String("note", "", "Review note")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		resp, err := cli.Command(ctx, "", "artifact.review", map[string]any{
			"approval_id": appID, "approve": !*reject, "note": *note,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "reject":
		if len(args) < 2 {
			return errors.New("approval_id required")
		}
		appID := args[1]
		fs := flag.NewFlagSet("approve reject", flag.ContinueOnError)
		reason := fs.String("reason", "", "Rejection reason")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		resp, err := cli.Command(ctx, "", "approval.reject", map[string]any{"approval_id": appID, "reason": *reason})
		if err != nil {
			return err
		}
		return printJSON(resp)
	default:
		return fmt.Errorf("unknown approve subcommand %q", args[0])
	}
}

func cmdTransfer(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: cohere-hc transfer prepare-in|execute")
	}
	cli, err := mustClient()
	if err != nil {
		return err
	}
	ctx := context.Background()
	switch args[0] {
	case "prepare-in":
		if len(args) < 2 {
			return errors.New("task_id required")
		}
		taskID := args[1]
		fs := flag.NewFlagSet("transfer prepare-in", flag.ContinueOnError)
		hostID := fs.String("host", "", "Target exception host ID")
		only := fs.String("only", "", "Comma-separated subset of logical URIs to include")
		destDir := fs.String("dest-dir", "", "Target staging base directory")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		resp, err := cli.Command(ctx, "", "transfer.prepare_in", map[string]any{
			"task_id": taskID, "host_id": *hostID, "target_base_dir": *destDir, "only_uris": splitCSV(*only),
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "execute":
		if len(args) < 2 {
			return errors.New("transfer_id required")
		}
		resp, err := cli.Command(ctx, "", "transfer.execute", map[string]any{"transfer_id": args[1]})
		if err != nil {
			return err
		}
		return printJSON(resp)
	default:
		return fmt.Errorf("unknown transfer subcommand %q", args[0])
	}
}

func cmdArtifact(args []string) error {
	if len(args) == 0 || args[0] != "ls" {
		return errors.New("usage: cohere-hc artifact ls [--task <id>]")
	}
	fs := flag.NewFlagSet("artifact ls", flag.ContinueOnError)
	taskID := fs.String("task", "", "Filter by task ID")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	cli, err := mustClient()
	if err != nil {
		return err
	}
	snap, err := cli.Snapshot(context.Background(), "", 1, 0)
	if err != nil {
		return err
	}
	if *taskID == "" {
		return printJSON(snap.Artifacts)
	}
	var filtered []domain.ArtifactVersion
	for _, a := range snap.Artifacts {
		if a.TaskID == *taskID {
			filtered = append(filtered, a)
		}
	}
	return printJSON(filtered)
}

func detectLocalHostID(ctx context.Context) string {
	if envID := strings.TrimSpace(os.Getenv("COHERE_HOST_ID")); envID != "" {
		return envID
	}
	hcBin := transport.ResolveHCBinary("hc")
	available := false
	if filepath.IsAbs(hcBin) {
		if _, err := os.Stat(hcBin); err == nil {
			available = true
		}
	} else if _, err := exec.LookPath(hcBin); err == nil {
		available = true
	}
	if !available {
		return ""
	}
	pCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	if id, err := transport.NewHCTargetTransport(hcBin).ProbeHost(pCtx, transport.HostTarget{TransportMode: "local_hc"}); err == nil && id.CoreID != "" {
		return id.CoreID
	}
	return ""
}

func detectCallerIdentity(ctx context.Context, explicitHost, explicitTerm string) (string, string) {
	term := strings.TrimSpace(explicitTerm)
	if term == "" {
		term = strings.TrimSpace(os.Getenv("HC_TERMINAL_ID"))
	}
	host := strings.TrimSpace(explicitHost)
	if host == "" || strings.EqualFold(host, "self") || strings.EqualFold(host, "local") {
		host = detectLocalHostID(ctx)
	}
	return host, term
}

func resolveTargetHost(ctx context.Context, explicitHost string) string {
	h := strings.TrimSpace(explicitHost)
	if h == "" || strings.EqualFold(h, "self") || strings.EqualFold(h, "local") {
		return detectLocalHostID(ctx)
	}
	return h
}

func cmdPanel(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: cohere-hc panel ls|spawn|exec|rename|read|send|handoff|call|status|reply|wait|calls|cancel|delete-call|interrupt|kill ...")
	}
	cli, err := mustClient()
	if err != nil {
		return err
	}
	ctx := context.Background()
	switch args[0] {
	case "ls":
		fs := flag.NewFlagSet("panel ls", flag.ContinueOnError)
		hostID := fs.String("host", "", "Filter by host ID, name, or self/local")
		all := fs.Bool("all", false, "Include finished terminals")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		filterHost := strings.TrimSpace(*hostID)
		if strings.EqualFold(filterHost, "self") || strings.EqualFold(filterHost, "local") {
			filterHost = resolveTargetHost(ctx, filterHost)
		}
		res, err := cli.Panels(ctx, filterHost, *all)
		if err != nil {
			return err
		}
		return printJSON(res)
	case "spawn":
		fs := flag.NewFlagSet("panel spawn", flag.ContinueOnError)
		hostID := fs.String("host", "", "Target host ID, name, or self/local (default local host)")
		name := fs.String("name", "", "Optional unique terminal name")
		cwd := fs.String("cwd", "", "Working directory on target host")
		noPanel := fs.Bool("no-panel", false, "Headless background mode (never attach herdr.space/herdr.tab)")
		space := fs.String("space", "", "Optional herdr.space ID to surface in herdr-app")
		tab := fs.String("tab", "", "Optional herdr.tab ID")
		prompt := fs.String("prompt", "", "Optional initial prompt passed as final argv")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		argv := fs.Args()
		if len(argv) == 0 {
			return errors.New("argv required after flags (e.g. -- claude)")
		}
		resp, err := cli.Command(ctx, "", "panel.spawn", api.SpawnPanelRequest{
			HostID:     resolveTargetHost(ctx, *hostID),
			Name:       *name,
			Argv:       argv,
			Prompt:     *prompt,
			Cwd:        *cwd,
			NoPanel:    *noPanel,
			HerdrSpace: *space,
			HerdrTab:   *tab,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "exec":
		fs := flag.NewFlagSet("panel exec", flag.ContinueOnError)
		hostID := fs.String("host", "", "Target host ID, name, or self/local (default local host)")
		cwd := fs.String("cwd", "", "Working directory on target host")
		timeout := fs.Duration("timeout", 120*time.Second, "Execution timeout (capped at 600s)")
		raw := fs.Bool("raw", false, "Write stdout/stderr directly and exit with remote exit code")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		argv := fs.Args()
		if len(argv) == 0 {
			return errors.New("argv required after flags (e.g. -- uname -a)")
		}
		timeoutSec := int(timeout.Seconds())
		if timeoutSec <= 0 {
			timeoutSec = 120
		}
		resp, err := cli.Command(ctx, "", "panel.exec", api.ExecPanelRequest{
			HostID:     resolveTargetHost(ctx, *hostID),
			Argv:       argv,
			Cwd:        *cwd,
			TimeoutSec: timeoutSec,
		})
		if err != nil {
			return err
		}
		if *raw {
			var res api.ExecPanelResult
			if err := json.Unmarshal(resp.Result, &res); err != nil {
				return err
			}
			if res.Stdout != "" {
				_, _ = os.Stdout.WriteString(res.Stdout)
			}
			if res.Stderr != "" {
				_, _ = os.Stderr.WriteString(res.Stderr)
			}
			if res.ExitCode != 0 {
				os.Exit(res.ExitCode)
			}
			return nil
		}
		return printJSON(resp)
	case "rename":
		fs := flag.NewFlagSet("panel rename", flag.ContinueOnError)
		hostID := fs.String("host", "", "Target host ID, name, or self/local")
		term := fs.String("terminal", "", "Target terminal address or name")
		name := fs.String("name", "", "New display name (empty string clears custom override)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *term == "" {
			return errors.New("--terminal is required")
		}
		resp, err := cli.Command(ctx, "", "panel.rename", map[string]any{
			"host_id": resolveTargetHost(ctx, *hostID), "terminal": *term, "name": *name,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "read":
		fs := flag.NewFlagSet("panel read", flag.ContinueOnError)
		hostID := fs.String("host", "", "Target host ID, name, or self/local")
		term := fs.String("terminal", "", "Target terminal address or name")
		lines := fs.Int("lines", 80, "History lines above visible screen")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *term == "" {
			return errors.New("--terminal is required")
		}
		resp, err := cli.Command(ctx, "", "panel.read", map[string]any{
			"host_id": resolveTargetHost(ctx, *hostID), "terminal": *term, "lines": *lines,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "send":
		fs := flag.NewFlagSet("panel send", flag.ContinueOnError)
		hostID := fs.String("host", "", "Target host ID, name, or self/local")
		term := fs.String("terminal", "", "Target terminal address or name")
		text := fs.String("text", "", "Message text to paste and submit")
		ifStatus := fs.String("if", "", "Only send if target status matches (idle|working)")
		force := fs.Bool("force", false, "Allow sending even if target is blocked")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *term == "" || *text == "" {
			return errors.New("--terminal and --text are required")
		}
		resp, err := cli.Command(ctx, "", "panel.send", api.SendPanelRequest{
			HostID: resolveTargetHost(ctx, *hostID), Terminal: *term, Text: *text, IfStatus: *ifStatus, Force: *force,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "handoff":
		fs := flag.NewFlagSet("panel handoff", flag.ContinueOnError)
		fromHost := fs.String("from-host", "", "Source host ID (auto-detected from $COHERE_HOST_ID or local hc)")
		fromTerm := fs.String("from", "", "Source terminal address (auto-detected from $HC_TERMINAL_ID)")
		toHost := fs.String("to-host", "", "Target host ID, name, or self/local")
		toTerm := fs.String("to", "", "Target terminal address")
		note := fs.String("note", "", "Optional operator note")
		lines := fs.Int("lines", 60, "Lines to excerpt from source panel")
		ifStatus := fs.String("if", "", "Only deliver if target status matches (idle|working)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		srcHost, srcTerm := detectCallerIdentity(ctx, *fromHost, *fromTerm)
		resp, err := cli.Command(ctx, "", "panel.handoff", api.HandoffPanelRequest{
			SourceHostID: srcHost, SourceTerminal: srcTerm,
			TargetHostID: resolveTargetHost(ctx, *toHost), TargetTerminal: *toTerm,
			Note: *note, Lines: *lines, IfStatus: *ifStatus,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "call":
		fs := flag.NewFlagSet("panel call", flag.ContinueOnError)
		fromHost := fs.String("from-host", "", "Optional source host ID (auto-detected from $COHERE_HOST_ID or local hc)")
		fromTerm := fs.String("from", "", "Optional source terminal address (auto-detected from $HC_TERMINAL_ID)")
		toHost := fs.String("to-host", "", "Target host ID, name, or self/local (default local host)")
		toTerm := fs.String("to", "", "Existing target terminal address (omit with --spawn-argv or trailing -- <argv...>)")
		spawnArgvJSON := fs.String("spawn-argv", "", "Optional JSON argv array to spawn a fresh helper panel")
		spawnName := fs.String("name", "", "Optional name for spawned helper")
		spawnCwd := fs.String("cwd", "", "Optional cwd for spawned helper")
		noPanel := fs.Bool("no-panel", false, "Headless spawn without attaching herdr.space/herdr.tab")
		autoClean := fs.Bool("auto-clean", false, "Auto-terminate temporary spawned sub-agent after capturing reply")
		space := fs.String("space", "", "Optional herdr.space ID for spawned helper")
		resultFile := fs.String("result-file", "", "Optional result file path on target host, or 'auto' for temp file")
		autoReply := fs.Bool("auto-reply", false, "Push idle-gated <cohere-reply> back to source panel stdin on completion")
		waitNow := fs.Bool("wait", false, "Wait for completion (or check-in timeout) and print structured result JSON")
		timeout := fs.Duration("timeout", 180*time.Second, "Maximum wait duration before check-in when --wait is set")
		prompt := fs.String("prompt", "", "Sub-task prompt")
		ifStatus := fs.String("if", "", "Only send if target status matches (idle|working)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		var spawnArgv []string
		if *spawnArgvJSON != "" {
			if err := json.Unmarshal([]byte(*spawnArgvJSON), &spawnArgv); err != nil {
				return fmt.Errorf("invalid --spawn-argv JSON: %w", err)
			}
		} else if *toTerm == "" && len(fs.Args()) > 0 {
			spawnArgv = fs.Args()
		}
		srcHost, srcTerm := detectCallerIdentity(ctx, *fromHost, *fromTerm)
		resp, err := cli.Command(ctx, "", "panel.call", api.CallPanelRequest{
			SourceHostID: srcHost, SourceTerminal: srcTerm,
			TargetHostID: resolveTargetHost(ctx, *toHost), TargetTerminal: *toTerm,
			SpawnArgv: spawnArgv, SpawnName: *spawnName, SpawnCwd: *spawnCwd,
			NoPanel: *noPanel, AutoClean: *autoClean,
			HerdrSpace: *space, Prompt: *prompt, AutoReply: *autoReply,
			ResultFile: *resultFile, IfStatus: *ifStatus,
		})
		if err != nil {
			return err
		}
		if !*waitNow {
			return printJSON(resp)
		}
		var created domain.PanelCall
		if err := json.Unmarshal(resp.Result, &created); err != nil {
			return err
		}
		waitSec := int(timeout.Seconds())
		if waitSec <= 0 {
			waitSec = 60
		}
		waitRes, waitErr := cli.WaitPanelCalls(ctx, api.WaitPanelCallsRequest{
			CallIDs:    []string{created.ID},
			Mode:       "all",
			TimeoutSec: waitSec,
		})
		if waitErr != nil {
			return waitErr
		}
		if err := printJSON(waitRes); err != nil {
			return err
		}
		// Timeout check-in is healthy (exit 0); callers inspect should_wait / recommended_action.
		if waitRes.CheckIn {
			return nil
		}
		if len(waitRes.Calls) > 0 {
			fc := waitRes.Calls[0].Call
			switch fc.Status {
			case domain.PanelCallFailed, domain.PanelCallCanceled, domain.PanelCallBlocked:
				msg := fc.ErrorMessage
				if msg == "" {
					msg = fc.BlockedMessage
				}
				if msg != "" {
					return fmt.Errorf("panel call %s ended with status %s: %s", fc.ID, fc.Status, msg)
				}
				return fmt.Errorf("panel call %s ended with status %s", fc.ID, fc.Status)
			}
		}
		return nil
	case "status":
		if len(args) < 2 {
			return errors.New("call_id required (usage: cohere-hc panel status <call_id> [--no-tail])")
		}
		callID := args[1]
		fs := flag.NewFlagSet("panel status", flag.ContinueOnError)
		noTail := fs.Bool("no-tail", false, "Omit recent terminal output tail")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		view, err := cli.GetPanelCallStatus(ctx, callID, !*noTail)
		if err != nil {
			return err
		}
		return printJSON(view)
	case "reply":
		fs := flag.NewFlagSet("panel reply", flag.ContinueOnError)
		text := fs.String("text", "", "Concise result text to report back")
		file := fs.String("file", "", "Optional result file path on target host to read as reply")
		blocked := fs.String("blocked", "", "Report a blocker/permission prompt instead of a completion")
		rest := args[1:]
		callID := ""
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			callID = rest[0]
			rest = rest[1:]
		}
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if callID == "" {
			callID = strings.TrimSpace(os.Getenv("COHERE_CALL_ID"))
		}
		if callID == "" {
			return errors.New("call_id required (pass positional <call_id> or set $COHERE_CALL_ID)")
		}
		resp, err := cli.Command(ctx, "", "panel.reply", api.ReplyPanelCallRequest{
			CallID:     callID,
			Text:       *text,
			ResultFile: *file,
			Blocked:    *blocked,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "wait":
		fs := flag.NewFlagSet("panel wait", flag.ContinueOnError)
		children := fs.String("children", "", "Wait on all active calls started by this panel: any|all")
		waitAny := fs.Bool("any", false, "Return when any listed call finishes, blocks, or fails")
		waitAll := fs.Bool("all", false, "Return when all listed calls finish (or any blocks/fails)")
		fromHost := fs.String("from-host", "", "Optional source host ID for --children (auto-detected)")
		fromTerm := fs.String("from", "", "Optional source terminal address for --children (auto-detected from $HC_TERMINAL_ID)")
		timeout := fs.Duration("timeout", 60*time.Second, "Maximum wait duration before returning a healthy check-in")
		// Support flags before or after positional call_ids cleanly.
		var rawFlags []string
		var callIDs []string
		for i := 1; i < len(args); i++ {
			a := args[i]
			if strings.HasPrefix(a, "-") {
				rawFlags = append(rawFlags, a)
				if !strings.Contains(a, "=") && i+1 < len(args) && (a == "--children" || a == "-children" || a == "--from-host" || a == "-from-host" || a == "--from" || a == "-from" || a == "--timeout" || a == "-timeout") {
					i++
					rawFlags = append(rawFlags, args[i])
				}
			} else {
				callIDs = append(callIDs, a)
			}
		}
		if err := fs.Parse(rawFlags); err != nil {
			return err
		}
		mode := "all"
		if *waitAny {
			mode = "any"
		} else if *waitAll {
			mode = "all"
		}
		childrenMode := strings.ToLower(strings.TrimSpace(*children))
		if childrenMode != "" && childrenMode != "any" && childrenMode != "all" {
			return errors.New("--children must be 'any' or 'all'")
		}
		if len(callIDs) == 0 && childrenMode == "" {
			return errors.New("usage: cohere-hc panel wait <call_id...> [--any|--all] [--timeout 60s] OR cohere-hc panel wait --children any|all [--timeout 60s]")
		}
		var srcHost, srcTerm string
		if childrenMode != "" {
			srcHost, srcTerm = detectCallerIdentity(ctx, *fromHost, *fromTerm)
		}
		waitSec := int(timeout.Seconds())
		if waitSec <= 0 {
			waitSec = 60
		}
		res, err := cli.WaitPanelCalls(ctx, api.WaitPanelCallsRequest{
			CallIDs:        callIDs,
			SourceHostID:   srcHost,
			SourceTerminal: srcTerm,
			ChildrenMode:   childrenMode,
			Mode:           mode,
			TimeoutSec:     waitSec,
		})
		if err != nil {
			return err
		}
		return printJSON(res)
	case "calls":
		snap, err := cli.Snapshot(ctx, "", 1, 0)
		if err != nil {
			return err
		}
		return printJSON(snap.PanelCalls)
	case "cancel":
		if len(args) < 2 {
			return errors.New("call_id required")
		}
		callID := args[1]
		fs := flag.NewFlagSet("panel cancel", flag.ContinueOnError)
		kill := fs.Bool("kill", false, "Also interrupt and kill the target terminal")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		resp, err := cli.Command(ctx, "", "panel.call_cancel", map[string]any{
			"call_id": callID, "kill_target": *kill,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "delete-call", "call-delete":
		if len(args) < 2 {
			return errors.New("call_id required")
		}
		callID := args[1]
		fs := flag.NewFlagSet("panel delete-call", flag.ContinueOnError)
		kill := fs.Bool("kill", false, "Also interrupt and kill the target terminal")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		resp, err := cli.Command(ctx, "", "panel.call_delete", map[string]any{
			"call_id": callID, "kill_target": *kill,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "interrupt":
		fs := flag.NewFlagSet("panel interrupt", flag.ContinueOnError)
		hostID := fs.String("host", "", "Target host ID, name, or self/local")
		term := fs.String("terminal", "", "Target terminal address")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *term == "" {
			return errors.New("--terminal is required")
		}
		resp, err := cli.Command(ctx, "", "panel.interrupt", map[string]any{
			"host_id": resolveTargetHost(ctx, *hostID), "terminal": *term,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	case "kill":
		fs := flag.NewFlagSet("panel kill", flag.ContinueOnError)
		hostID := fs.String("host", "", "Target host ID, name, or self/local")
		term := fs.String("terminal", "", "Target terminal address")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *term == "" {
			return errors.New("--terminal is required")
		}
		resp, err := cli.Command(ctx, "", "panel.kill", map[string]any{
			"host_id": resolveTargetHost(ctx, *hostID), "terminal": *term,
		})
		if err != nil {
			return err
		}
		return printJSON(resp)
	default:
		return fmt.Errorf("unknown panel subcommand %q", args[0])
	}
}

func cmdMod(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: cohere-hc mod snapshot|events|panels|action")
	}
	cfg, err := api.LoadClientConfig("")
	if err != nil {
		return err
	}
	cli := api.NewClient(cfg)
	ctx := context.Background()
	reportHerdrApp := func(cst *domain.ClusterStatus) {
		if cst == nil || cst.Mode != "cluster" || !cst.HasQuorum {
			return
		}
		stampDir := filepath.Dir(cfg.CachePath)
		if cfg.CachePath == "" || stampDir == "." || stampDir == "" {
			stampDir = os.TempDir()
		}
		stampPath := filepath.Join(stampDir, "herdr_app_hb.stamp")
		if raw, err := os.ReadFile(stampPath); err == nil {
			if fi, statErr := os.Stat(stampPath); statErr == nil &&
				time.Since(fi.ModTime()) < 25*time.Second &&
				strings.TrimSpace(string(raw)) == cst.LeaderID {
				return
			}
		}
		_ = os.MkdirAll(stampDir, 0o700)
		_ = os.WriteFile(stampPath, []byte(cst.LeaderID), 0o600)

		clientID := cfg.HerdrAppID
		if clientID == "" {
			hn, _ := os.Hostname()
			if hn == "" {
				hn = "desktop"
			}
			clientID = "herdr-app-" + hn
		}
		hbCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer cancel()
		_ = cli.ReportHerdrAppHeartbeat(hbCtx, clientID, cfg.HerdrAppProbeAddr, cst.Peers)
	}
	switch args[0] {
	case "snapshot":
		fs := flag.NewFlagSet("mod snapshot", flag.ContinueOnError)
		proj := fs.String("project", "", "Optional project filter")
		limit := fs.Int("limit", 100, "Page limit")
		offset := fs.Int("offset", 0, "Page offset")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		snap, err := cli.Snapshot(ctx, *proj, *limit, *offset)
		if err != nil {
			return err
		}
		reportHerdrApp(snap.ClusterStatus)
		return printJSON(snap)
	case "events":
		fs := flag.NewFlagSet("mod events", flag.ContinueOnError)
		since := fs.Int64("since", 0, "Event sequence cursor")
		limit := fs.Int("limit", 200, "Max events")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		evs, err := cli.Events(ctx, *since, *limit)
		if err != nil {
			return err
		}
		reportHerdrApp(evs.ClusterStatus)
		return printJSON(evs)
	case "panels":
		fs := flag.NewFlagSet("mod panels", flag.ContinueOnError)
		hostID := fs.String("host", "", "Filter by host ID")
		all := fs.Bool("all", false, "Include finished terminals")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		res, err := cli.Panels(ctx, *hostID, *all)
		if err != nil {
			return err
		}
		reportHerdrApp(res.ClusterStatus)
		return printJSON(res)
	case "action":
		fs := flag.NewFlagSet("mod action", flag.ContinueOnError)
		cmdID := fs.String("command-id", "", "Client-generated idempotent command ID")
		action := fs.String("action", "", "Action name")
		payload := fs.String("payload", "{}", "JSON payload")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		resp, err := cli.Command(ctx, *cmdID, *action, json.RawMessage(*payload))
		if err != nil {
			return err
		}
		return printJSON(resp)
	default:
		return fmt.Errorf("unknown mod subcommand %q", args[0])
	}
}

func cmdRunWrapper(args []string) error {
	fs := flag.NewFlagSet("run-wrapper", flag.ContinueOnError)
	specPath := fs.String("spec", "", "Path to JSON run spec")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *specPath == "" {
		return errors.New("--spec is required")
	}
	raw, err := os.ReadFile(*specPath)
	if err != nil {
		return err
	}
	var spec struct {
		Argv        []string `json:"argv"`
		Cwd         string   `json:"cwd"`
		ResultPath  string   `json:"result_path"`
		OutputPaths []string `json:"output_paths"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		return err
	}
	if len(spec.Argv) == 0 {
		return errors.New("spec argv empty")
	}
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir = spec.Cwd
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	runErr := cmd.Run()
	exitCode := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 127
		}
	}
	type manifestFile struct {
		Path      string `json:"path"`
		SHA256    string `json:"sha256"`
		SizeBytes int64  `json:"size_bytes"`
	}
	var files []manifestFile
	for _, p := range spec.OutputPaths {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			if sha, err := domain.FileSHA256(p); err == nil {
				files = append(files, manifestFile{Path: p, SHA256: sha, SizeBytes: st.Size()})
			}
		}
	}
	if spec.ResultPath != "" {
		b, _ := json.MarshalIndent(map[string]any{
			"exit_code":   exitCode,
			"finished_at": time.Now().UTC(),
			"files":       files,
		}, "", "  ")
		tmp := spec.ResultPath + ".tmp"
		_ = os.WriteFile(tmp, b, 0o644)
		_ = os.Rename(tmp, spec.ResultPath)
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
	return nil
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	stateDir := fs.String("state-dir", api.DefaultStateDir(), "State directory to inspect")
	defaultSSH := os.Getenv("COHERE_HC_SSH_BIN")
	if defaultSSH == "" {
		defaultSSH = "ssh"
	}
	sshBin := fs.String("ssh-bin", defaultSSH, "Path to system ssh binary to check (or env COHERE_HC_SSH_BIN)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	report := map[string]any{
		"version":   version,
		"state_dir": *stateDir,
	}

	// 1. Check local hc binary (optional for pure SSH coordinators).
	if _, lookErr := exec.LookPath("hc"); lookErr != nil {
		report["hc"] = map[string]any{"ok": false, "optional_for_ssh_coord": true, "error": "hc not found in PATH"}
	} else {
		tr := transport.NewHCTargetTransport("hc")
		if id, err := tr.ProbeHost(ctx, transport.HostTarget{TransportMode: "local_hc"}); err != nil {
			report["hc"] = map[string]any{"ok": false, "error": err.Error()}
		} else {
			report["hc"] = map[string]any{
				"ok":                         true,
				"core_id":                    id.CoreID,
				"core_name":                  id.CoreName,
				"version":                    id.HCVersion,
				"generation":                 id.Generation,
				"keeps_running_after_logout": id.KeepsRunningAfterLogout,
				"logout_linger_user":         id.LogoutLingerUser,
			}
		}
		if machines, err := tr.ListMachines(ctx); err == nil {
			report["hc_machines"] = machines
		}
	}

	// 2. Check configured system ssh binary for direct SSH transport.
	if sshPath, err := exec.LookPath(*sshBin); err == nil {
		report["ssh"] = map[string]any{"ok": true, "configured": *sshBin, "path": sshPath}
	} else {
		report["ssh"] = map[string]any{"ok": false, "configured": *sshBin, "error": err.Error()}
	}

	// 3. Check SQLite WAL state directory.
	dbPath := filepath.Join(*stateDir, "cohere.db")
	if _, err := os.Stat(dbPath); err == nil {
		if st, err := store.Open(dbPath); err != nil {
			report["sqlite"] = map[string]any{"ok": false, "error": err.Error()}
		} else {
			seq, _ := st.LatestEventSeq(ctx)
			_ = st.Close()
			report["sqlite"] = map[string]any{"ok": true, "path": dbPath, "latest_seq": seq}
		}
	} else {
		report["sqlite"] = map[string]any{"ok": true, "initialized": false, "path": dbPath}
	}

	// 4. Check coordinator connectivity & cluster status.
	if cli, err := mustClient(); err != nil {
		report["coordinator"] = map[string]any{"ok": false, "error": err.Error()}
	} else if health, err := cli.Health(ctx); err != nil {
		report["coordinator"] = map[string]any{"ok": false, "urls": cli.BaseURLs, "error": err.Error()}
	} else {
		report["coordinator"] = map[string]any{"ok": true, "urls": cli.BaseURLs, "health": health}
		if cst, err := cli.ClusterStatus(ctx); err == nil {
			report["cluster"] = cst
		}
	}

	return printJSON(report)
}
