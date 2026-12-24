package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transfer"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

// Runner launches verified attempts in hc terminals, tracks OSC 7501 events,
// reconciles after restarts/disconnects, enforces `unknown` safety locks, and verifies outputs.
type Runner struct {
	Store     *store.Store
	Transport transport.NodeTransport
	Transfer  *transfer.Engine
	Replicate func(ctx context.Context, typ string, payload any) (json.RawMessage, error)
}

func New(st *store.Store, tr transport.NodeTransport, xfr *transfer.Engine) *Runner {
	return &Runner{Store: st, Transport: tr, Transfer: xfr}
}

func (r *Runner) releasePreLaunch(ctx context.Context, attemptID string, reason domain.WaitReason, errMsg string) error {
	if r.Replicate == nil {
		return r.Store.ReleaseAttemptPreLaunchTx(ctx, attemptID, reason, errMsg)
	}
	_, err := r.Replicate(ctx, "attempt.release_prelaunch", map[string]any{"attempt_id": attemptID, "reason": reason, "err_msg": errMsg})
	return err
}

func (r *Runner) markRunning(ctx context.Context, attemptID, terminalAddr, stagingDir string) error {
	if r.Replicate == nil {
		return r.Store.MarkAttemptRunning(ctx, attemptID, terminalAddr, stagingDir)
	}
	_, err := r.Replicate(ctx, "attempt.mark_running", map[string]any{"attempt_id": attemptID, "terminal_address": terminalAddr, "staging_dir": stagingDir})
	return err
}

func (r *Runner) updateOSC(ctx context.Context, attemptID, state, kind, msg string) error {
	if r.Replicate == nil {
		return r.Store.UpdateAttemptOSC(ctx, attemptID, state, kind, msg)
	}
	_, err := r.Replicate(ctx, "attempt.update_osc", map[string]any{"attempt_id": attemptID, "state": state, "kind": kind, "msg": msg})
	return err
}

func (r *Runner) transitionUnknown(ctx context.Context, attemptID, reason string) error {
	if r.Replicate == nil {
		return r.Store.TransitionAttemptUnknown(ctx, attemptID, reason)
	}
	_, err := r.Replicate(ctx, "attempt.transition_unknown", map[string]any{"attempt_id": attemptID, "reason": reason})
	return err
}

func (r *Runner) confirmCancel(ctx context.Context, attemptID string) error {
	if r.Replicate == nil {
		return r.Store.ConfirmCancelAttemptTx(ctx, attemptID)
	}
	_, err := r.Replicate(ctx, "attempt.confirm_cancel", map[string]any{"attempt_id": attemptID})
	return err
}

func (r *Runner) markFailed(ctx context.Context, attemptID string, exitCode *int, errMsg string) error {
	if r.Replicate == nil {
		return r.Store.MarkAttemptFailedTx(ctx, attemptID, exitCode, errMsg)
	}
	_, err := r.Replicate(ctx, "attempt.mark_failed", map[string]any{"attempt_id": attemptID, "exit_code": exitCode, "err_msg": errMsg})
	return err
}

func (r *Runner) publishArtifacts(ctx context.Context, attemptID string, exitCode int, artifacts []domain.ArtifactVersion, needsOutputTransfer bool) (domain.TaskStatus, error) {
	if r.Replicate == nil {
		return r.Store.PublishArtifactsTx(ctx, attemptID, exitCode, artifacts, needsOutputTransfer)
	}
	raw, err := r.Replicate(ctx, "attempt.publish_artifacts", map[string]any{
		"attempt_id":            attemptID,
		"exit_code":             exitCode,
		"artifacts":             artifacts,
		"needs_output_transfer": needsOutputTransfer,
	})
	if err != nil {
		return "", err
	}
	var out struct {
		Status domain.TaskStatus `json:"status"`
	}
	_ = json.Unmarshal(raw, &out)
	return out.Status, nil
}

// LaunchAttempt performs secondary pre-dispatch verification of mounts/inputs/policy,
// writes a reference-first ContextBundle, and launches the hc terminal with strict argv & labels.
func (r *Runner) LaunchAttempt(ctx context.Context, attemptID string, stagedInputOverrides map[string]string) error {
	att, err := r.Store.GetAttempt(ctx, attemptID)
	if err != nil {
		return err
	}
	task, err := r.Store.GetTask(ctx, att.TaskID)
	if err != nil {
		return err
	}
	host, err := r.Store.GetHost(ctx, att.HostID)
	if err != nil {
		return err
	}
	mounts, err := r.Store.ListHostMounts(ctx, host.ID)
	if err != nil {
		return err
	}
	mountIdx := make(map[string]domain.HostMount, len(mounts))
	for _, m := range mounts {
		mountIdx[m.DomainID+"/"+m.RootID] = m
	}
	target := transport.TargetFromHost(host)

	// Secondary pre-dispatch verification: check mounts, sentinels, symlink safety, and input hashes.
	relByRoot := make(map[string][]string)
	if task.WorkdirURI != "" {
		u, err := domain.ParseLogicalURI(task.WorkdirURI)
		if err != nil {
			_ = r.releasePreLaunch(ctx, att.ID, domain.WaitNoMountMapping, err.Error())
			return err
		}
		if u.RelPath != "" {
			relByRoot[u.DomainID+"/"+u.RootID] = append(relByRoot[u.DomainID+"/"+u.RootID], u.RelPath)
		} else {
			if _, ok := relByRoot[u.DomainID+"/"+u.RootID]; !ok {
				relByRoot[u.DomainID+"/"+u.RootID] = nil
			}
		}
	}
	for _, in := range task.Inputs {
		if _, overridden := stagedInputOverrides[in.URI]; overridden {
			continue
		}
		u, err := domain.ParseLogicalURI(in.URI)
		if err != nil {
			_ = r.releasePreLaunch(ctx, att.ID, domain.WaitNoMountMapping, err.Error())
			return err
		}
		relByRoot[u.DomainID+"/"+u.RootID] = append(relByRoot[u.DomainID+"/"+u.RootID], u.RelPath)
	}
	for _, out := range task.Outputs {
		u, err := domain.ParseLogicalURI(out.URI)
		if err != nil {
			_ = r.releasePreLaunch(ctx, att.ID, domain.WaitNoMountMapping, err.Error())
			return err
		}
		// Exception hosts might not mount primary output domain directly; outputs stage locally then return via transfer_out.
		if _, ok := mountIdx[u.DomainID+"/"+u.RootID]; ok {
			relByRoot[u.DomainID+"/"+u.RootID] = append(relByRoot[u.DomainID+"/"+u.RootID], u.RelPath)
		} else if !att.IsException {
			msg := fmt.Sprintf("missing output mount %s/%s on %s", u.DomainID, u.RootID, host.ID)
			_ = r.releasePreLaunch(ctx, att.ID, domain.WaitNoMountMapping, msg)
			return errors.New(msg)
		}
	}

	verifiedFiles := make(map[string]transport.FileMeta)
	for rootKey, rels := range relByRoot {
		m, ok := mountIdx[rootKey]
		if !ok {
			if att.IsException {
				continue
			}
			msg := fmt.Sprintf("mount %s missing on host %s", rootKey, host.ID)
			_ = r.releasePreLaunch(ctx, att.ID, domain.WaitNoMountMapping, msg)
			return errors.New(msg)
		}
		res, err := r.Transport.VerifyMount(ctx, target, m, rels)
		if err != nil {
			_ = r.releasePreLaunch(ctx, att.ID, domain.WaitAllHostsOffline, err.Error())
			return err
		}
		if !res.OK {
			_ = r.releasePreLaunch(ctx, att.ID, domain.WaitNoMountMapping, res.Error)
			return fmt.Errorf("pre-dispatch mount verify failed on %s: %s", host.ID, res.Error)
		}
		for rel, meta := range res.Files {
			verifiedFiles[rootKey+":"+rel] = meta
		}
	}

	// Resolve working directory and attempt staging directory.
	workdir := ""
	if task.WorkdirURI != "" {
		u, _ := domain.ParseLogicalURI(task.WorkdirURI)
		if m, ok := mountIdx[u.DomainID+"/"+u.RootID]; ok {
			workdir, _ = domain.ResolveLexicalPath(m, u.RelPath)
		}
	}
	if workdir == "" && len(mounts) > 0 {
		workdir = mounts[0].LocalPath
	}
	if workdir == "" {
		workdir = os.TempDir()
	}
	attemptDir := filepath.Join(workdir, ".cohere-attempts", att.ID)
	stagingOutDir := filepath.Join(attemptDir, "outputs")

	// Build reference-first ContextBundle (approved inputs + upstream summaries).
	var bundleInputs []domain.BundleInput
	for _, in := range task.Inputs {
		if stagedPath, ok := stagedInputOverrides[in.URI]; ok {
			bundleInputs = append(bundleInputs, domain.BundleInput{
				LogicalURI: in.URI,
				LocalPath:  stagedPath,
				SHA256:     in.ExpectedSHA256,
				SourceMode: "authorized_staging",
			})
			continue
		}
		meta, ok := verifiedFiles[in.URI]
		if !ok || !meta.Exists {
			if in.Required {
				msg := fmt.Sprintf("required input %s missing on host %s", in.URI, host.ID)
				_ = r.releasePreLaunch(ctx, att.ID, domain.WaitNoMountMapping, msg)
				return errors.New(msg)
			}
			continue
		}
		if in.ExpectedSHA256 != "" && !strings.EqualFold(meta.SHA256, in.ExpectedSHA256) {
			msg := fmt.Sprintf("input %s checksum mismatch: got %s want %s", in.URI, meta.SHA256, in.ExpectedSHA256)
			_ = r.releasePreLaunch(ctx, att.ID, domain.WaitNoMountMapping, msg)
			return errors.New(msg)
		}
		bundleInputs = append(bundleInputs, domain.BundleInput{
			LogicalURI: in.URI,
			LocalPath:  meta.ResolvedPath,
			SHA256:     meta.SHA256,
			SizeBytes:  meta.SizeBytes,
			SourceMode: "direct_mount",
		})
	}

	upstreamIDs, _ := r.Store.ListUpstreamTaskIDs(ctx, task.ID)
	var upstreamSummaries []domain.BundleUpstreamSummary
	for _, uid := range upstreamIDs {
		ut, uErr := r.Store.GetTask(ctx, uid)
		if uErr != nil {
			continue
		}
		arts, _ := r.Store.ListArtifacts(ctx, uid)
		for _, av := range arts {
			if av.IsEffective {
				upstreamSummaries = append(upstreamSummaries, domain.BundleUpstreamSummary{
					TaskID:     ut.ID,
					Title:      ut.Title,
					ArtifactID: av.ID,
					LogicalURI: av.LogicalURI,
					SHA256:     av.SHA256,
					Summary:    av.Summary,
				})
			}
		}
	}

	bundle := domain.BuildContextBundle(task, att, workdir, stagingOutDir, bundleInputs, upstreamSummaries)
	bundleJSON, _ := json.MarshalIndent(bundle, "", "  ")
	briefMD := domain.RenderBriefMarkdown(bundle)

	if err := r.writeHostFile(ctx, target, filepath.Join(attemptDir, "context.json"), bundleJSON); err != nil {
		_ = r.releasePreLaunch(ctx, att.ID, domain.WaitAllHostsOffline, err.Error())
		return err
	}
	if err := r.writeHostFile(ctx, target, filepath.Join(attemptDir, "BRIEF.md"), []byte(briefMD)); err != nil {
		_ = r.releasePreLaunch(ctx, att.ID, domain.WaitAllHostsOffline, err.Error())
		return err
	}

	labels := map[string]string{
		"cohere.project": task.ProjectID,
		"cohere.task":    task.ID,
		"cohere.attempt": att.ID,
		"cohere.epoch":   strconv.FormatInt(att.Epoch, 10),
	}
	if att.LeaderTerm > 0 {
		labels["cohere.term"] = strconv.FormatUint(att.LeaderTerm, 10)
	}
	env := map[string]string{
		"COHERE_HOST_ID":      host.ID,
		"COHERE_HOST_NAME":    host.Name,
		"COHERE_PROJECT_ID":   task.ProjectID,
		"COHERE_TASK_ID":      task.ID,
		"COHERE_ATTEMPT_ID":   att.ID,
		"COHERE_EPOCH":        strconv.FormatInt(att.Epoch, 10),
		"COHERE_CONTEXT_JSON": filepath.Join(attemptDir, "context.json"),
		"COHERE_BRIEF_MD":     filepath.Join(attemptDir, "BRIEF.md"),
		"COHERE_STAGING_DIR":  stagingOutDir,
		"COHERE_RESTRICTED":   strconv.FormatBool(task.Restricted),
	}

	// Launch persistent hc terminal using strict argv array (NEVER shell-concatenated).
	handle, err := r.Transport.RunTerminal(ctx, target, transport.RunTerminalReq{
		Argv:   task.Command,
		Cwd:    workdir,
		Env:    env,
		Labels: labels,
		Keep:   true,
	})
	if err != nil {
		// Ambiguous launch outcome (e.g. network drop after spawn): lock task in `unknown`!
		_ = r.transitionUnknown(ctx, att.ID, fmt.Sprintf("launch receipt uncertain: %v", err))
		return err
	}

	return r.markRunning(ctx, att.ID, handle.Address, stagingOutDir)
}

func (r *Runner) writeHostFile(ctx context.Context, target transport.HostTarget, absPath string, content []byte) error {
	if target.HCMachineName == "" && target.TransportMode != "ssh_hc" && target.SSHTarget == "" {
		if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
			return err
		}
		return os.WriteFile(absPath, content, 0o644)
	}
	const pyWrite = `
import os, sys
p = sys.argv[1]
os.makedirs(os.path.dirname(p), exist_ok=True)
with open(p, "wb") as f:
    f.write(sys.stdin.buffer.read())
`
	resp, err := r.Transport.Exec(ctx, target, transport.ExecReq{
		Argv:       []string{"python3", "-c", pyWrite, absPath},
		Stdin:      content,
		TimeoutSec: 20,
	})
	if err != nil {
		return err
	}
	if resp.Code == nil || *resp.Code != 0 {
		return fmt.Errorf("writeHostFile %s failed: %s", absPath, strings.TrimSpace(string(resp.Stderr)))
	}
	return nil
}

// HandleTerminalEvent reacts to live hc events (OSC 7501 status updates, terminal finish, holder loss).
func (r *Runner) HandleTerminalEvent(ctx context.Context, ev transport.TerminalEvent) error {
	attID := ev.Labels["cohere.attempt"]
	if attID == "" {
		// Fallback lookup by terminal address among active attempts.
		active, err := r.Store.ListAttempts(ctx, domain.AttemptStarting, domain.AttemptRunning, domain.AttemptWaitingHuman, domain.AttemptCanceling)
		if err != nil {
			return err
		}
		for _, a := range active {
			if a.TerminalAddress == ev.Terminal && (ev.HostID == "" || a.HostID == ev.HostID) {
				attID = a.ID
				break
			}
		}
	}
	if attID == "" {
		return nil
	}

	switch ev.Type {
	case "status":
		if ev.Status != nil {
			return r.updateOSC(ctx, attID, ev.Status.State, ev.Status.Kind, ev.Status.Msg)
		}
	case "finished":
		att, err := r.Store.GetAttempt(ctx, attID)
		if err != nil {
			return err
		}
		if att.Status == domain.AttemptCanceling {
			return r.confirmCancel(ctx, att.ID)
		}
		exitCode := 1
		if ev.ExitCode != nil {
			exitCode = *ev.ExitCode
		}
		_, err = r.VerifyAndFinalizeAttempt(ctx, attID, exitCode)
		return err
	case "lost":
		return r.transitionUnknown(ctx, attID, "hc terminal holder lost unexpectedly")
	}
	return nil
}

// VerifyAndFinalizeAttempt checks exit code, verifies declared outputs + SHA-256 + optional verify_command,
// and commits immutable ArtifactVersions (or triggers independent outbound transfer approval for exceptions).
func (r *Runner) VerifyAndFinalizeAttempt(ctx context.Context, attemptID string, exitCode int) (domain.TaskStatus, error) {
	att, err := r.Store.GetAttempt(ctx, attemptID)
	if err != nil {
		return "", err
	}
	task, err := r.Store.GetTask(ctx, att.TaskID)
	if err != nil {
		return "", err
	}
	if att.Epoch < task.ActiveEpoch {
		return "", store.ErrStaleEpoch
	}
	if att.PublishRevoked {
		return "", store.ErrPublishRevoked
	}
	if exitCode != 0 {
		err := r.markFailed(ctx, att.ID, &exitCode, fmt.Sprintf("command exited with code %d", exitCode))
		return domain.TaskFailed, err
	}

	host, err := r.Store.GetHost(ctx, att.HostID)
	if err != nil {
		return "", err
	}
	target := transport.TargetFromHost(host)

	// Run optional verify_command before accepting outputs.
	if len(task.VerifyCommand) > 0 {
		resp, err := r.Transport.Exec(ctx, target, transport.ExecReq{
			Argv:       task.VerifyCommand,
			TimeoutSec: 120,
		})
		if err != nil || resp.Code == nil || *resp.Code != 0 {
			msg := "verify_command failed"
			if err != nil {
				msg = err.Error()
			} else {
				msg = fmt.Sprintf("verify_command exit=%d stderr=%s", *resp.Code, strings.TrimSpace(string(resp.Stderr)))
			}
			_ = r.markFailed(ctx, att.ID, &exitCode, msg)
			return domain.TaskFailed, errors.New(msg)
		}
	}

	mounts, err := r.Store.ListHostMounts(ctx, host.ID)
	if err != nil {
		return "", err
	}
	mountIdx := make(map[string]domain.HostMount, len(mounts))
	for _, m := range mounts {
		mountIdx[m.DomainID+"/"+m.RootID] = m
	}

	var artifacts []domain.ArtifactVersion
	needsOutputTransfer := false

	for _, out := range task.Outputs {
		u, err := domain.ParseLogicalURI(out.URI)
		if err != nil {
			_ = r.markFailed(ctx, att.ID, &exitCode, err.Error())
			return domain.TaskFailed, err
		}
		rootKey := u.DomainID + "/" + u.RootID
		if m, ok := mountIdx[rootKey]; ok {
			res, err := r.Transport.VerifyMount(ctx, target, m, []string{u.RelPath})
			if err != nil || !res.OK {
				msg := fmt.Sprintf("output mount verify failed for %s", out.URI)
				if err != nil {
					msg = err.Error()
				} else if res.Error != "" {
					msg = res.Error
				}
				_ = r.markFailed(ctx, att.ID, &exitCode, msg)
				return domain.TaskFailed, errors.New(msg)
			}
			meta := res.Files[u.RelPath]
			if !meta.Exists {
				if out.Required {
					msg := fmt.Sprintf("required output %s missing", out.URI)
					_ = r.markFailed(ctx, att.ID, &exitCode, msg)
					return domain.TaskFailed, errors.New(msg)
				}
				continue
			}
			artifacts = append(artifacts, domain.ArtifactVersion{
				TaskID:     task.ID,
				AttemptID:  att.ID,
				Epoch:      att.Epoch,
				LogicalURI: out.URI,
				HostID:     host.ID,
				LocalPath:  meta.ResolvedPath,
				SHA256:     meta.SHA256,
				SizeBytes:  meta.SizeBytes,
			})
		} else if att.IsException {
			// Output was produced into attempt staging directory on an exception host; verify it & require transfer_out approval!
			needsOutputTransfer = true
			stagedMount := domain.HostMount{
				HostID:    host.ID,
				DomainID:  "_staging",
				RootID:    att.ID,
				LocalPath: att.StagingDir,
				RWMode:    "rw",
			}
			rel := filepath.ToSlash(filepath.Join(u.DomainID, u.RootID, u.RelPath))
			res, err := r.Transport.VerifyMount(ctx, target, stagedMount, []string{rel})
			if err != nil || !res.OK || !res.Files[rel].Exists {
				if out.Required {
					msg := fmt.Sprintf("required staged output %s missing on exception host %s", out.URI, host.ID)
					_ = r.markFailed(ctx, att.ID, &exitCode, msg)
					return domain.TaskFailed, errors.New(msg)
				}
				continue
			}
			meta := res.Files[rel]
			artifacts = append(artifacts, domain.ArtifactVersion{
				TaskID:     task.ID,
				AttemptID:  att.ID,
				Epoch:      att.Epoch,
				LogicalURI: out.URI,
				HostID:     host.ID,
				LocalPath:  meta.ResolvedPath,
				SHA256:     meta.SHA256,
				SizeBytes:  meta.SizeBytes,
			})
		}
	}

	nextStatus, err := r.publishArtifacts(ctx, att.ID, exitCode, artifacts, needsOutputTransfer)
	if err != nil {
		return "", err
	}

	// If outputs need returning to primary storage domain, create independent `transfer_out` approval card!
	if nextStatus == domain.TaskWaitingOutputTransfer && r.Transfer != nil && len(artifacts) > 0 {
		destHostID, findErr := r.findPrimaryDestHost(ctx, task, artifacts[0].LogicalURI, host.ID)
		if findErr != nil {
			return nextStatus, fmt.Errorf("find primary destination host for outbound transfer: %w", findErr)
		}
		if destHostID != "" {
			if _, _, prepErr := r.Transfer.PrepareOutboundTransfer(ctx, task, att, artifacts, destHostID); prepErr != nil {
				return nextStatus, fmt.Errorf("prepare outbound transfer: %w", prepErr)
			}
		}
	}
	return nextStatus, nil
}

func (r *Runner) findPrimaryDestHost(ctx context.Context, task domain.Task, sampleURI, excludeHostID string) (string, error) {
	u, err := domain.ParseLogicalURI(sampleURI)
	if err != nil {
		return "", err
	}
	proj, err := r.Store.GetProject(ctx, task.ProjectID)
	if err != nil {
		return "", err
	}
	wl := make(map[string]bool)
	for _, id := range proj.AllowedHosts {
		wl[id] = true
	}
	mounts, err := r.Store.ListHostMounts(ctx, "")
	if err != nil {
		return "", err
	}
	for _, m := range mounts {
		if m.HostID != excludeHostID && m.DomainID == u.DomainID && m.RootID == u.RootID && m.RWMode == "rw" {
			if len(wl) == 0 || wl[m.HostID] {
				return m.HostID, nil
			}
		}
	}
	return "", errors.New("no primary destination host found")
}

// CancelTask atomically revokes publish rights FIRST, then sends interrupt/kill to hc,
// and confirms cancellation only after verifying the terminal stopped.
func (r *Runner) CancelTask(ctx context.Context, commandID, taskID, decidedBy string) (store.IdempotentResult, error) {
	res, err := r.Store.BeginCancelTaskTx(ctx, commandID, taskID, decidedBy)
	if err != nil {
		return res, err
	}
	if res.Replayed {
		return res, nil
	}
	var body struct {
		AttemptID       string `json:"attempt_id"`
		HostID          string `json:"host_id"`
		TerminalAddress string `json:"terminal_address"`
		CancelConfirmed bool   `json:"cancel_confirmed"`
	}
	_ = json.Unmarshal([]byte(res.Receipt.ResponseJSON), &body)
	if body.AttemptID == "" || body.CancelConfirmed {
		return res, nil
	}

	host, err := r.Store.GetHost(ctx, body.HostID)
	if err != nil {
		return res, nil
	}
	target := transport.TargetFromHost(host)
	if body.TerminalAddress != "" {
		_ = r.Transport.InterruptTerminal(ctx, target, body.TerminalAddress)
		if err := r.Transport.KillTerminal(ctx, target, body.TerminalAddress); err == nil {
			_ = r.confirmCancel(ctx, body.AttemptID)
		}
	}
	return res, nil
}

// Reconcile inspects all in-flight attempts against live `hc ls --all` state.
// Recovers cleanly finished attempts after coordinator restart, confirms pending cancels,
// and locks unreachable or missing terminals in `unknown`.
func (r *Runner) Reconcile(ctx context.Context) error {
	attempts, err := r.Store.ListAttempts(ctx,
		domain.AttemptStarting,
		domain.AttemptRunning,
		domain.AttemptWaitingHuman,
		domain.AttemptCanceling,
	)
	if err != nil {
		return err
	}
	for _, att := range attempts {
		host, err := r.Store.GetHost(ctx, att.HostID)
		if err != nil {
			continue
		}
		target := transport.TargetFromHost(host)
		terms, err := r.Transport.ListTerminals(ctx, target, map[string]string{
			"cohere.attempt": att.ID,
			"cohere.epoch":   strconv.FormatInt(att.Epoch, 10),
		}, true)
		if err != nil {
			// Host unreachable: if running/waiting, place into `unknown` safety lock.
			if att.Status != domain.AttemptCanceling {
				_ = r.transitionUnknown(ctx, att.ID, fmt.Sprintf("host %s unreachable during reconcile: %v", host.ID, err))
			}
			continue
		}
		if len(terms) == 0 {
			if att.Status == domain.AttemptCanceling {
				_ = r.confirmCancel(ctx, att.ID)
			} else {
				_ = r.transitionUnknown(ctx, att.ID, fmt.Sprintf("terminal for attempt %s missing on host %s", att.ID, host.ID))
			}
			continue
		}

		ti := terms[0]
		if att.Status == domain.AttemptCanceling {
			if ti.State == "finished" {
				_ = r.confirmCancel(ctx, att.ID)
			} else {
				if err := r.Transport.KillTerminal(ctx, target, ti.Address); err == nil {
					_ = r.confirmCancel(ctx, att.ID)
				}
			}
			continue
		}

		if ti.State == "finished" {
			ec := 1
			if ti.ExitCode != nil {
				ec = *ti.ExitCode
			}
			_, _ = r.VerifyAndFinalizeAttempt(ctx, att.ID, ec)
		} else if ti.Status != nil {
			_ = r.updateOSC(ctx, att.ID, ti.Status.State, ti.Status.Kind, ti.Status.Msg)
		}
	}
	return nil
}
