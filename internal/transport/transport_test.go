package transport

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
)

func TestHCTargetTransportRealSession(t *testing.T) {
	if _, err := exec.LookPath("hc"); err != nil {
		t.Skip("hc not installed in PATH")
	}

	tmp, err := os.MkdirTemp("/tmp", "chc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	for _, sub := range []string{"st", "cf", "rn", "mnt", "stg", "dst"} {
		if err := os.MkdirAll(filepath.Join(tmp, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sess := "t1"
	env := []string{
		"XDG_STATE_HOME=" + filepath.Join(tmp, "st"),
		"XDG_CONFIG_HOME=" + filepath.Join(tmp, "cf"),
		"XDG_RUNTIME_DIR=" + filepath.Join(tmp, "rn"),
		"HC_SESSION=" + sess,
	}
	tr := NewHCTargetTransport("hc", env...)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() {
		cmd := tr.command(context.Background(), "server", "stop")
		_ = cmd.Run()
	})

	id, err := tr.ProbeHost(ctx, HostTarget{})
	if err != nil {
		t.Fatalf("ProbeHost failed: %v", err)
	}
	if id.CoreID == "" || !id.Online {
		t.Fatalf("unexpected identity: %+v", id)
	}

	// Test RunTerminal + ListTerminals with labels + OSC 7501 + finished state.
	handle, err := tr.RunTerminal(ctx, HostTarget{HostID: id.CoreID}, RunTerminalReq{
		Argv: []string{"/bin/sh", "-c", `printf "\033]7501;state=working\007"; echo hi > out.txt; printf "\033]7501;state=done\007"`},
		Cwd:  filepath.Join(tmp, "mnt"),
		Labels: map[string]string{
			"cohere.project": "p1",
			"cohere.attempt": "att1",
			"cohere.epoch":   "1",
		},
	})
	if err != nil {
		t.Fatalf("RunTerminal failed: %v", err)
	}
	if handle.Address == "" {
		t.Fatalf("expected non-empty terminal address")
	}

	// Poll until finished.
	var found *TerminalInfo
	for i := 0; i < 40; i++ {
		terms, err := tr.ListTerminals(ctx, HostTarget{HostID: id.CoreID}, map[string]string{"cohere.attempt": "att1"}, true)
		if err != nil {
			t.Fatalf("ListTerminals failed: %v", err)
		}
		if len(terms) == 1 && terms[0].State == "finished" {
			found = &terms[0]
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if found == nil || found.ExitCode == nil || *found.ExitCode != 0 {
		t.Fatalf("terminal did not finish cleanly: %+v", found)
	}

	// Verify chunked pull/push/finalize on > 2 MiB file.
	bigData := make([]byte, 2*1024*1024+12345)
	if _, err := rand.Read(bigData); err != nil {
		t.Fatal(err)
	}
	srcPath := filepath.Join(tmp, "mnt", "big.bin")
	if err := os.WriteFile(srcPath, bigData, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(bigData)
	wantSHA := hex.EncodeToString(sum[:])

	stagePath := filepath.Join(tmp, "stg", "big.bin.part")
	destPath := filepath.Join(tmp, "dst", "big.bin")

	var offset int64
	for offset < int64(len(bigData)) {
		chunk, err := tr.PullFileChunk(ctx, HostTarget{}, srcPath, offset, 1024*1024)
		if err != nil {
			t.Fatalf("PullFileChunk at %d failed: %v", offset, err)
		}
		if len(chunk) == 0 {
			break
		}
		if err := tr.PushFileChunk(ctx, HostTarget{}, stagePath, offset, chunk); err != nil {
			t.Fatalf("PushFileChunk at %d failed: %v", offset, err)
		}
		offset += int64(len(chunk))
	}
	if err := tr.FinalizeStagedFile(ctx, HostTarget{}, stagePath, destPath, wantSHA); err != nil {
		t.Fatalf("FinalizeStagedFile failed: %v", err)
	}
	gotBytes, err := os.ReadFile(destPath)
	if err != nil || !bytes.Equal(gotBytes, bigData) {
		t.Fatalf("roundtripped file mismatch (len=%d vs %d, err=%v)", len(gotBytes), len(bigData), err)
	}

	// Verify mount check catches sentinel and valid file.
	res, err := tr.VerifyMount(ctx, HostTarget{}, domain.HostMount{
		HostID:    id.CoreID,
		DomainID:  "lab",
		RootID:    "data",
		LocalPath: filepath.Join(tmp, "mnt"),
		RWMode:    "rw",
	}, []string{"big.bin"})
	if err != nil || !res.OK || !res.Files["big.bin"].Exists || res.Files["big.bin"].SHA256 != wantSHA {
		t.Fatalf("VerifyMount mismatch: res=%+v err=%v", res, err)
	}
}
