package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

var (
	ErrNotApproved       = errors.New("transfer has not been explicitly approved")
	ErrTransferExpired   = errors.New("transfer approval has expired")
	ErrPolicyChanged     = errors.New("project policy version changed since approval")
	ErrManifestChanged   = errors.New("transfer manifest hash does not match approval")
	ErrChecksumMismatch  = errors.New("file SHA-256 verification failed during transfer")
	ErrNoSourceHostFound = errors.New("no online host with verified mount found for source file")
)

// Engine manages explicit-approval cross-domain file staging with chunked resumable transfer,
// SHA-256 verification, atomic publish, and automatic TTL cleanup.
type Engine struct {
	Store       *store.Store
	Transport   transport.NodeTransport
	StagingRoot string
	ChunkSize   int64
	DefaultTTL  time.Duration
	Replicate   func(ctx context.Context, typ string, payload any) (json.RawMessage, error)
}

func NewEngine(st *store.Store, tr transport.NodeTransport, stagingRoot string) *Engine {
	return &Engine{
		Store:       st,
		Transport:   tr,
		StagingRoot: stagingRoot,
		ChunkSize:   1024 * 1024, // 1 MiB (safely below hc's 8 MiB limit)
		DefaultTTL:  30 * time.Minute,
	}
}

// RequiresInboundTransfer determines whether targetHostID lacks a verified mount for any required input.
// When all inputs live in a shared StorageDomain already mounted on targetHostID, returns false (0 bytes copied).
func (e *Engine) RequiresInboundTransfer(ctx context.Context, task domain.Task, targetHostID string) (bool, []domain.TaskInput, error) {
	mounts, err := e.Store.ListHostMounts(ctx, targetHostID)
	if err != nil {
		return false, nil, err
	}
	mountIdx := make(map[string]domain.HostMount, len(mounts))
	for _, m := range mounts {
		mountIdx[m.DomainID+"/"+m.RootID] = m
	}

	var missing []domain.TaskInput
	for _, in := range task.Inputs {
		u, err := domain.ParseLogicalURI(in.URI)
		if err != nil {
			return false, nil, err
		}
		if _, ok := mountIdx[u.DomainID+"/"+u.RootID]; !ok {
			missing = append(missing, in)
		}
	}
	return len(missing) > 0, missing, nil
}

// ComputeManifestSHA256 deterministically hashes the exact transfer specification so any tampering
// or change in source/target/files/hashes invalidates prior approvals.
func ComputeManifestSHA256(dir domain.TransferDirection, sourceHostID, targetHostID string, items []domain.TransferItem) string {
	sorted := make([]domain.TransferItem, len(items))
	copy(sorted, items)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].LogicalURI < sorted[j].LogicalURI
	})
	h := sha256.New()
	fmt.Fprintf(h, "dir=%s\nsrc=%s\ndst=%s\n", dir, sourceHostID, targetHostID)
	for _, it := range sorted {
		fmt.Fprintf(h, "uri=%s|sha=%s|size=%d|src=%s|dst=%s\n",
			it.LogicalURI, strings.ToLower(it.ExpectedSHA256), it.SizeBytes, it.SourceLocalPath, it.TargetLocalPath)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// PrepareInboundTransfer inspects each missing input file on its authoritative source host,
// builds a manifest with exact SHA-256s and sizes, and creates a pending `transfer_in` approval card.
// ZERO bytes are copied until the human explicitly approves the generated approval card.
func (e *Engine) PrepareInboundTransfer(
	ctx context.Context,
	task domain.Task,
	targetHostID string,
	targetStagingInputDir string,
	onlyURIs map[string]bool, // optional subset filter (e.g. only desensitized CSV, excluding raw papers)
) (domain.Transfer, domain.Approval, error) {
	proj, err := e.Store.GetProject(ctx, task.ProjectID)
	if err != nil {
		return domain.Transfer{}, domain.Approval{}, err
	}
	hosts, err := e.Store.ListHosts(ctx)
	if err != nil {
		return domain.Transfer{}, domain.Approval{}, err
	}
	hostMap := make(map[string]domain.Host, len(hosts))
	for _, h := range hosts {
		hostMap[h.ID] = h
	}
	allMounts, err := e.Store.ListHostMounts(ctx, "")
	if err != nil {
		return domain.Transfer{}, domain.Approval{}, err
	}

	_, missingInputs, err := e.RequiresInboundTransfer(ctx, task, targetHostID)
	if err != nil {
		return domain.Transfer{}, domain.Approval{}, err
	}

	var items []domain.TransferItem
	sourceHostID := ""
	transferID := store.NewID("xfr")
	coordStageDir := filepath.Join(e.StagingRoot, transferID)

	for _, in := range missingInputs {
		if len(onlyURIs) > 0 && !onlyURIs[in.URI] {
			continue
		}
		u, err := domain.ParseLogicalURI(in.URI)
		if err != nil {
			return domain.Transfer{}, domain.Approval{}, err
		}
		// Find an online source host with a verified mount for (domain, root).
		var srcHost domain.Host
		var srcMount domain.HostMount
		found := false
		for _, m := range allMounts {
			if m.DomainID == u.DomainID && m.RootID == u.RootID && m.HostID != targetHostID {
				if h, ok := hostMap[m.HostID]; ok && h.Online {
					srcHost = h
					srcMount = m
					found = true
					break
				}
			}
		}
		if !found {
			return domain.Transfer{}, domain.Approval{}, fmt.Errorf("%w: %s", ErrNoSourceHostFound, in.URI)
		}
		if sourceHostID == "" {
			sourceHostID = srcHost.ID
		}
		res, err := e.Transport.VerifyMount(ctx, transport.TargetFromHost(srcHost), srcMount, []string{u.RelPath})
		if err != nil {
			return domain.Transfer{}, domain.Approval{}, err
		}
		if !res.OK {
			return domain.Transfer{}, domain.Approval{}, fmt.Errorf("source mount verification failed on %s: %s", srcHost.ID, res.Error)
		}
		meta, ok := res.Files[u.RelPath]
		if !ok || !meta.Exists {
			return domain.Transfer{}, domain.Approval{}, fmt.Errorf("source input file missing on %s: %s", srcHost.ID, in.URI)
		}
		if in.ExpectedSHA256 != "" && !strings.EqualFold(meta.SHA256, in.ExpectedSHA256) {
			return domain.Transfer{}, domain.Approval{}, fmt.Errorf("%w: source %s has sha %s want %s", ErrChecksumMismatch, in.URI, meta.SHA256, in.ExpectedSHA256)
		}

		itemID := store.NewID("xfri")
		targetDest := filepath.Join(targetStagingInputDir, u.DomainID, u.RootID, filepath.FromSlash(u.RelPath))
		items = append(items, domain.TransferItem{
			ID:              itemID,
			TransferID:      transferID,
			LogicalURI:      u.String(),
			SourceLocalPath: meta.ResolvedPath,
			TargetLocalPath: targetDest,
			StagingPath:     filepath.Join(coordStageDir, itemID+".part"),
			ExpectedSHA256:  meta.SHA256,
			SizeBytes:       meta.SizeBytes,
			Status:          "pending",
		})
	}

	if len(items) == 0 {
		return domain.Transfer{}, domain.Approval{}, errors.New("no transfer items selected")
	}

	manifestSHA := ComputeManifestSHA256(domain.TransferIn, sourceHostID, targetHostID, items)
	tr := domain.Transfer{
		ID:             transferID,
		Direction:      domain.TransferIn,
		Status:         domain.TransferPendingApproval,
		ProjectID:      task.ProjectID,
		PlanRevisionID: task.PlanRevisionID,
		TaskID:         task.ID,
		SourceHostID:   sourceHostID,
		TargetHostID:   targetHostID,
		ManifestSHA256: manifestSHA,
		PolicyVersion:  proj.PolicyVersion,
		StagingDir:     coordStageDir,
		ExpiresAt:      time.Now().UTC().Add(e.DefaultTTL),
	}
	return e.createTransfer(ctx, tr, items)
}

// PrepareOutboundTransfer creates an independent `transfer_out` approval card to return verified
// outputs from an exception host back into a primary storage domain host.
func (e *Engine) PrepareOutboundTransfer(
	ctx context.Context,
	task domain.Task,
	attempt domain.Attempt,
	artifacts []domain.ArtifactVersion,
	destHostID string,
) (domain.Transfer, domain.Approval, error) {
	proj, err := e.Store.GetProject(ctx, task.ProjectID)
	if err != nil {
		return domain.Transfer{}, domain.Approval{}, err
	}
	destMounts, err := e.Store.ListHostMounts(ctx, destHostID)
	if err != nil {
		return domain.Transfer{}, domain.Approval{}, err
	}
	mountIdx := make(map[string]domain.HostMount, len(destMounts))
	for _, m := range destMounts {
		mountIdx[m.DomainID+"/"+m.RootID] = m
	}

	transferID := store.NewID("xfr")
	coordStageDir := filepath.Join(e.StagingRoot, transferID)
	var items []domain.TransferItem

	for _, av := range artifacts {
		u, err := domain.ParseLogicalURI(av.LogicalURI)
		if err != nil {
			return domain.Transfer{}, domain.Approval{}, err
		}
		m, ok := mountIdx[u.DomainID+"/"+u.RootID]
		if !ok || m.RWMode != "rw" {
			return domain.Transfer{}, domain.Approval{}, fmt.Errorf("destination host %s lacks rw mount for %s", destHostID, av.LogicalURI)
		}
		destPath, err := domain.ResolveLexicalPath(m, u.RelPath)
		if err != nil {
			return domain.Transfer{}, domain.Approval{}, err
		}
		itemID := store.NewID("xfri")
		items = append(items, domain.TransferItem{
			ID:              itemID,
			TransferID:      transferID,
			LogicalURI:      av.LogicalURI,
			SourceLocalPath: av.LocalPath,
			TargetLocalPath: destPath,
			StagingPath:     filepath.Join(coordStageDir, itemID+".part"),
			ExpectedSHA256:  av.SHA256,
			SizeBytes:       av.SizeBytes,
			Status:          "pending",
		})
	}
	if len(items) == 0 {
		return domain.Transfer{}, domain.Approval{}, errors.New("no outbound artifacts to transfer")
	}

	manifestSHA := ComputeManifestSHA256(domain.TransferOut, attempt.HostID, destHostID, items)
	tr := domain.Transfer{
		ID:             transferID,
		Direction:      domain.TransferOut,
		Status:         domain.TransferPendingApproval,
		ProjectID:      task.ProjectID,
		PlanRevisionID: task.PlanRevisionID,
		TaskID:         task.ID,
		AttemptID:      attempt.ID,
		SourceHostID:   attempt.HostID,
		TargetHostID:   destHostID,
		ManifestSHA256: manifestSHA,
		PolicyVersion:  proj.PolicyVersion,
		StagingDir:     coordStageDir,
		ExpiresAt:      time.Now().UTC().Add(e.DefaultTTL),
	}
	return e.createTransfer(ctx, tr, items)
}

// ExecuteTransfer performs resumable chunked pull -> coordinator SHA-256 check -> chunked push ->
// atomic target finalize -> immediate staging cleanup. Strictly refuses unapproved, expired,
// policy-invalidated, or manifest-mismatched transfers.
func (e *Engine) ExecuteTransfer(ctx context.Context, transferID string) error {
	tr, err := e.Store.GetTransfer(ctx, transferID)
	if err != nil {
		return err
	}
	if tr.Status != domain.TransferApproved && tr.Status != domain.TransferInProgress {
		return fmt.Errorf("%w: status=%s", ErrNotApproved, tr.Status)
	}
	app, err := e.Store.GetApproval(ctx, tr.ApprovalID)
	if err != nil {
		return err
	}
	if app.Status != domain.ApprovalApproved {
		return fmt.Errorf("%w: approval %s status=%s", ErrNotApproved, app.ID, app.Status)
	}
	if time.Now().UTC().After(tr.ExpiresAt) {
		e.updateProgress(ctx, tr.ID, domain.TransferExpired, tr.MovedBytes, "", 0, 0, "", "expired")
		_ = e.cleanDir(tr.StagingDir)
		return ErrTransferExpired
	}
	proj, err := e.Store.GetProject(ctx, tr.ProjectID)
	if err != nil {
		return err
	}
	if proj.PolicyVersion != tr.PolicyVersion {
		e.updateProgress(ctx, tr.ID, domain.TransferInvalidated, tr.MovedBytes, "", 0, 0, "", "policy changed")
		_ = e.cleanDir(tr.StagingDir)
		return ErrPolicyChanged
	}
	recomputed := ComputeManifestSHA256(tr.Direction, tr.SourceHostID, tr.TargetHostID, tr.Items)
	if recomputed != tr.ManifestSHA256 || app.TargetSHA256 != tr.ManifestSHA256 {
		e.updateProgress(ctx, tr.ID, domain.TransferInvalidated, tr.MovedBytes, "", 0, 0, "", "manifest mismatch")
		_ = e.cleanDir(tr.StagingDir)
		return ErrManifestChanged
	}

	srcHost, err := e.Store.GetHost(ctx, tr.SourceHostID)
	if err != nil {
		return err
	}
	dstHost, err := e.Store.GetHost(ctx, tr.TargetHostID)
	if err != nil {
		return err
	}
	srcTarget := transport.TargetFromHost(srcHost)
	dstTarget := transport.TargetFromHost(dstHost)

	if err := os.MkdirAll(tr.StagingDir, 0o700); err != nil {
		return err
	}
	defer func() {
		// Always clean coordinator staging directory once completed/failed.
		latest, gErr := e.Store.GetTransfer(context.Background(), tr.ID)
		if gErr == nil && (latest.Status == domain.TransferCompleted || latest.Status == domain.TransferFailed || latest.Status == domain.TransferExpired || latest.Status == domain.TransferCanceled || latest.Status == domain.TransferInvalidated) {
			_ = e.cleanDir(tr.StagingDir)
		}
	}()

	chunkSize := e.ChunkSize
	if chunkSize <= 0 || chunkSize > transport.MaxChunkBytes {
		chunkSize = 1024 * 1024
	}

	var movedTotal int64
	for _, it := range tr.Items {
		if it.Status == "verified" || it.Status == "cleaned" {
			movedTotal += it.SizeBytes
			continue
		}

		// Phase 1: Pull source -> coordinator staging (resumable from PulledOffset).
		if it.Status != "staged" && it.Status != "pushing" {
			if err := os.MkdirAll(filepath.Dir(it.StagingPath), 0o700); err != nil {
				return err
			}
			f, err := os.OpenFile(it.StagingPath, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				return err
			}
			offset := it.PulledOffset
			if _, err := f.Seek(offset, io.SeekStart); err != nil {
				f.Close()
				return err
			}
			for offset < it.SizeBytes {
				toRead := min(chunkSize, it.SizeBytes-offset)
				chunk, err := e.Transport.PullFileChunk(ctx, srcTarget, it.SourceLocalPath, offset, toRead)
				if err != nil {
					f.Close()
					_ = e.Store.UpdateTransferProgress(ctx, tr.ID, domain.TransferInProgress, movedTotal, it.ID, offset, it.PushedOffset, "pulling", err.Error())
					return err
				}
				if len(chunk) == 0 {
					break
				}
				if _, err := f.Write(chunk); err != nil {
					f.Close()
					return err
				}
				offset += int64(len(chunk))
				_ = e.Store.UpdateTransferProgress(ctx, tr.ID, domain.TransferInProgress, movedTotal, it.ID, offset, it.PushedOffset, "pulling", "")
			}
			_ = f.Sync()
			f.Close()

			// Verify coordinator staged SHA-256 before touching destination!
			gotSHA, err := domain.FileSHA256(it.StagingPath)
			if err != nil {
				return err
			}
			if !strings.EqualFold(gotSHA, it.ExpectedSHA256) {
				_ = os.Remove(it.StagingPath)
				_ = e.Store.UpdateTransferProgress(ctx, tr.ID, domain.TransferFailed, movedTotal, it.ID, 0, 0, "failed", "source checksum mismatch")
				return fmt.Errorf("%w: pulled %s got %s want %s", ErrChecksumMismatch, it.LogicalURI, gotSHA, it.ExpectedSHA256)
			}
			it.PulledOffset = offset
			it.Status = "staged"
			_ = e.Store.UpdateTransferProgress(ctx, tr.ID, domain.TransferInProgress, movedTotal, it.ID, offset, it.PushedOffset, "staged", "")
		}

		// Phase 2: Push coordinator staging -> destination .part (resumable from PushedOffset).
		remotePart := it.TargetLocalPath + ".cohere.part"
		f, err := os.Open(it.StagingPath)
		if err != nil {
			return err
		}
		offset := it.PushedOffset
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			f.Close()
			return err
		}
		buf := make([]byte, chunkSize)
		for offset < it.SizeBytes {
			toRead := min(chunkSize, it.SizeBytes-offset)
			n, rErr := io.ReadFull(f, buf[:toRead])
			if rErr != nil && !errors.Is(rErr, io.EOF) && !errors.Is(rErr, io.ErrUnexpectedEOF) {
				f.Close()
				return rErr
			}
			if n == 0 {
				break
			}
			if err := e.Transport.PushFileChunk(ctx, dstTarget, remotePart, offset, buf[:n]); err != nil {
				f.Close()
				_ = e.Store.UpdateTransferProgress(ctx, tr.ID, domain.TransferInProgress, movedTotal, it.ID, it.PulledOffset, offset, "pushing", err.Error())
				return err
			}
			offset += int64(n)
			_ = e.Store.UpdateTransferProgress(ctx, tr.ID, domain.TransferInProgress, movedTotal+offset, it.ID, it.PulledOffset, offset, "pushing", "")
		}
		f.Close()

		// Phase 3: Target SHA-256 verification + atomic rename.
		if err := e.Transport.FinalizeStagedFile(ctx, dstTarget, remotePart, it.TargetLocalPath, it.ExpectedSHA256); err != nil {
			_ = e.Store.UpdateTransferProgress(ctx, tr.ID, domain.TransferFailed, movedTotal, it.ID, it.PulledOffset, offset, "failed", err.Error())
			return fmt.Errorf("%w: target finalize %s: %v", ErrChecksumMismatch, it.LogicalURI, err)
		}

		// Immediately delete staged part file on coordinator.
		_ = os.Remove(it.StagingPath)
		movedTotal += it.SizeBytes
		_ = e.Store.UpdateTransferProgress(ctx, tr.ID, domain.TransferInProgress, movedTotal, it.ID, it.PulledOffset, offset, "verified", "")
	}

	if err := e.updateProgress(ctx, tr.ID, domain.TransferCompleted, movedTotal, "", 0, 0, "", ""); err != nil {
		return err
	}
	return e.cleanDir(tr.StagingDir)
}

func (e *Engine) createTransfer(ctx context.Context, tr domain.Transfer, items []domain.TransferItem) (domain.Transfer, domain.Approval, error) {
	if e.Replicate == nil {
		return e.Store.CreateTransferWithApprovalTx(ctx, tr, items)
	}
	raw, err := e.Replicate(ctx, "transfer.create_with_approval", map[string]any{"transfer": tr, "items": items})
	if err != nil {
		return domain.Transfer{}, domain.Approval{}, err
	}
	var out struct {
		Transfer domain.Transfer `json:"transfer"`
		Approval domain.Approval `json:"approval"`
	}
	_ = json.Unmarshal(raw, &out)
	return out.Transfer, out.Approval, nil
}

func (e *Engine) updateProgress(ctx context.Context, transferID string, trStatus domain.TransferStatus, movedBytes int64, itemID string, pulledOffset, pushedOffset int64, itemStatus, errMsg string) error {
	if e.Replicate == nil {
		return e.Store.UpdateTransferProgress(ctx, transferID, trStatus, movedBytes, itemID, pulledOffset, pushedOffset, itemStatus, errMsg)
	}
	_, err := e.Replicate(ctx, "transfer.update_progress", map[string]any{
		"transfer_id":   transferID,
		"status":        trStatus,
		"moved_bytes":   movedBytes,
		"item_id":       itemID,
		"pulled_offset": pulledOffset,
		"pushed_offset": pushedOffset,
		"item_status":   itemStatus,
		"err_msg":       errMsg,
	})
	return err
}

// CleanupStaging expires overdue transfers and removes any leftover staging files on coordinator disk.
func (e *Engine) CleanupStaging(ctx context.Context) (int, error) {
	all, err := e.Store.ListTransfers(ctx)
	if err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	cleaned := 0
	for _, tr := range all {
		if (tr.Status == domain.TransferPendingApproval || tr.Status == domain.TransferApproved) && now.After(tr.ExpiresAt) {
			_ = e.Store.UpdateTransferProgress(ctx, tr.ID, domain.TransferExpired, tr.MovedBytes, "", 0, 0, "", "TTL expired")
			tr.Status = domain.TransferExpired
		}
		if tr.Status == domain.TransferCompleted || tr.Status == domain.TransferFailed || tr.Status == domain.TransferExpired || tr.Status == domain.TransferCanceled || tr.Status == domain.TransferInvalidated {
			if tr.StagingDir != "" {
				if _, err := os.Stat(tr.StagingDir); err == nil {
					if err := e.cleanDir(tr.StagingDir); err == nil {
						cleaned++
					}
				}
			}
		}
	}
	return cleaned, nil
}

func (e *Engine) cleanDir(dir string) error {
	if dir == "" || e.StagingRoot == "" {
		return nil
	}
	cleanRoot, err := filepath.Abs(e.StagingRoot)
	if err != nil {
		return err
	}
	cleanDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(cleanRoot, cleanDir)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("refusing to remove directory outside staging root: %s", dir)
	}
	return os.RemoveAll(cleanDir)
}
