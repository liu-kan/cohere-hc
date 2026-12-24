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

// TestSSHDirectTransportZeroLocalHC verifies that SSHDirectTransport + HybridTransport(Local=nil)
// can probe, run terminals, verify mounts, and transfer >2 MiB files against a remote hc core
// without the coordinator ever invoking a local hc binary directly.
func TestSSHDirectTransportZeroLocalHC(t *testing.T) {
	hcPath, err := exec.LookPath("hc")
	if err != nil {
		t.Skip("hc not installed in PATH")
	}

	tmp, err := os.MkdirTemp("/tmp", "chc-ssh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	for _, sub := range []string{"st", "cf", "rn", "mnt", "stg", "dst"} {
		if err := os.MkdirAll(filepath.Join(tmp, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Build a tiny fake `ssh` wrapper script that simulates reaching remote host "node-c.ts"
	// with its own isolated HC_SESSION and XDG directories.
	sshWrapper := filepath.Join(tmp, "fake-ssh.sh")
	script := "#!/bin/sh\n" +
		"shift\n" + // drop target hostname
		"export XDG_STATE_HOME=" + filepath.Join(tmp, "st") + "\n" +
		"export XDG_CONFIG_HOME=" + filepath.Join(tmp, "cf") + "\n" +
		"export XDG_RUNTIME_DIR=" + filepath.Join(tmp, "rn") + "\n" +
		"export HC_SESSION=r1\n" +
		"exec \"$@\"\n"
	if err := os.WriteFile(sshWrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		cmd := exec.Command(sshWrapper, "node-c.ts", hcPath, "server", "stop")
		_ = cmd.Run()
	})

	target := HostTarget{
		HostID:        "pending",
		TransportMode: "ssh_hc",
		SSHTarget:     "node-c.ts",
		HCBinary:      hcPath,
	}

	sshTr := &SSHDirectTransport{
		SSHBinary: sshWrapper,
		SSHArgs:   nil,
		PeersFn: func(_ context.Context) ([]HostTarget, error) {
			return []HostTarget{target}, nil
		},
	}
	// Pure zero-Herdr coordinator mode: Local == nil!
	hyb := NewHybridTransport(nil, sshTr)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Local hc calls must fail cleanly in pure SSH mode.
	if _, err := hyb.ProbeHost(ctx, HostTarget{TransportMode: "local_hc"}); err == nil {
		t.Fatalf("expected error for local_hc when Local is nil")
	}

	id, err := hyb.ProbeHost(ctx, target)
	if err != nil || id.CoreID == "" || !id.Online {
		t.Fatalf("SSH ProbeHost failed: id=%+v err=%v", id, err)
	}
	target.HostID = id.CoreID

	// Run a terminal via SSH hc connect and verify labels + exit code.
	handle, err := hyb.RunTerminal(ctx, target, RunTerminalReq{
		Argv:   []string{"/bin/sh", "-c", "echo remote-ok > out.txt"},
		Cwd:    filepath.Join(tmp, "mnt"),
		Labels: map[string]string{"cohere.attempt": "att-ssh-1", "cohere.term": "2"},
	})
	if err != nil || handle.Address == "" {
		t.Fatalf("SSH RunTerminal failed: handle=%+v err=%v", handle, err)
	}

	var done bool
	for i := 0; i < 40; i++ {
		terms, err := hyb.ListTerminals(ctx, target, map[string]string{"cohere.attempt": "att-ssh-1"}, true)
		if err != nil {
			t.Fatalf("SSH ListTerminals failed: %v", err)
		}
		if len(terms) == 1 && terms[0].State == "finished" && terms[0].ExitCode != nil && *terms[0].ExitCode == 0 {
			done = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !done {
		t.Fatalf("SSH terminal did not finish cleanly")
	}

	// Verify >2 MiB chunked pull/push/finalize + remote mount verification over SSH!
	big := make([]byte, 2*1024*1024+4321)
	_, _ = rand.Read(big)
	srcPath := filepath.Join(tmp, "mnt", "ssh_big.bin")
	_ = os.WriteFile(srcPath, big, 0o644)
	sum := sha256.Sum256(big)
	wantSHA := hex.EncodeToString(sum[:])

	mv, err := hyb.VerifyMount(ctx, target, domain.HostMount{
		HostID:    id.CoreID,
		DomainID:  "lab",
		RootID:    "data",
		LocalPath: filepath.Join(tmp, "mnt"),
		RWMode:    "rw",
	}, []string{"ssh_big.bin"})
	if err != nil || !mv.OK || mv.Files["ssh_big.bin"].SHA256 != wantSHA {
		t.Fatalf("SSH VerifyMount mismatch: mv=%+v err=%v", mv, err)
	}

	stagePath := filepath.Join(tmp, "stg", "ssh_big.part")
	destPath := filepath.Join(tmp, "dst", "ssh_big.bin")
	var off int64
	for off < int64(len(big)) {
		chunk, err := hyb.PullFileChunk(ctx, target, srcPath, off, 1024*1024)
		if err != nil {
			t.Fatalf("SSH PullFileChunk failed: %v", err)
		}
		if err := hyb.PushFileChunk(ctx, target, stagePath, off, chunk); err != nil {
			t.Fatalf("SSH PushFileChunk failed: %v", err)
		}
		off += int64(len(chunk))
	}
	if err := hyb.FinalizeStagedFile(ctx, target, stagePath, destPath, wantSHA); err != nil {
		t.Fatalf("SSH FinalizeStagedFile failed: %v", err)
	}
	got, err := os.ReadFile(destPath)
	if err != nil || !bytes.Equal(got, big) {
		t.Fatalf("SSH transferred file mismatch")
	}
}

func TestParseSSHTargetAndNonDefaultPort(t *testing.T) {
	cases := []struct {
		raw      string
		explicit int
		wantDest string
		wantPort int
	}{
		{"liuk@100.64.0.2", 0, "liuk@100.64.0.2", 0},
		{"liuk@100.64.0.2", 2222, "liuk@100.64.0.2", 2222},
		{"liuk@100.64.0.2:2222", 0, "liuk@100.64.0.2", 2222},
		{"ssh://liuk@100.64.0.2:2222", 0, "liuk@100.64.0.2", 2222},
		{"liuk@100.64.0.2:2222", 2299, "liuk@100.64.0.2", 2299},
		{"liuk@[::1]:2200", 0, "liuk@::1", 2200},
	}
	for _, tc := range cases {
		dest, port := ParseSSHTarget(tc.raw, tc.explicit)
		if dest != tc.wantDest || port != tc.wantPort {
			t.Errorf("ParseSSHTarget(%q, %d) = (%q, %d), want (%q, %d)",
				tc.raw, tc.explicit, dest, port, tc.wantDest, tc.wantPort)
		}
	}

	sshTr := NewSSHDirectTransport("ssh", nil)
	args, err := sshTr.remoteCommand(HostTarget{
		HostID:    "h1",
		SSHTarget: "liuk@100.64.0.2",
		SSHPort:   2222,
	}, "connect")
	if err != nil {
		t.Fatalf("remoteCommand failed: %v", err)
	}
	foundPortFlag := false
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "-p" && args[i+1] == "2222" && args[i+2] == "liuk@100.64.0.2" {
			foundPortFlag = true
			break
		}
	}
	if !foundPortFlag {
		t.Fatalf("expected '-p 2222 liuk@100.64.0.2' in ssh args, got %v", args)
	}
}
