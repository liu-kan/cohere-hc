//go:build linux

package store

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	fsMagicNFS  = 0x6969
	fsMagicSMB  = 0x517B
	fsMagicCIFS = 0xFF534D42
	fsMagicSMB2 = 0xFE534D42
	fsMagic9P   = 0x01021997
)

// rejectNetworkFS refuses to open SQLite on NFS, SMB/CIFS, SSHFS, or 9P mounts.
func rejectNetworkFS(dbPath string) error {
	dir := filepath.Dir(dbPath)
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return err
	}

	var st syscall.Statfs_t
	if err := syscall.Statfs(absDir, &st); err == nil {
		switch uint64(st.Type) {
		case fsMagicNFS, fsMagicSMB, fsMagicCIFS, fsMagicSMB2, fsMagic9P:
			return fmt.Errorf("%w: directory %s resides on network filesystem (magic=0x%x)", ErrNetworkFSUnsupported, absDir, uint64(st.Type))
		}
	}

	// Also inspect /proc/mounts for FUSE network filesystems like fuse.sshfs.
	if f, err := os.Open("/proc/mounts"); err == nil {
		defer f.Close()
		bestLen := -1
		bestType := ""
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 3 {
				continue
			}
			mnt := fields[1]
			fsType := strings.ToLower(fields[2])
			if absDir == mnt || strings.HasPrefix(absDir, strings.TrimRight(mnt, "/")+"/") {
				if len(mnt) > bestLen {
					bestLen = len(mnt)
					bestType = fsType
				}
			}
		}
		if isNetworkFSType(bestType) {
			return fmt.Errorf("%w: directory %s resides on %s mount", ErrNetworkFSUnsupported, absDir, bestType)
		}
	}
	return nil
}

func isNetworkFSType(fsType string) bool {
	switch fsType {
	case "nfs", "nfs4", "cifs", "smb", "smb3", "smbfs", "fuse.sshfs", "sshfs", "9p", "glusterfs", "ceph":
		return true
	}
	return strings.HasPrefix(fsType, "nfs") || strings.Contains(fsType, "sshfs") || strings.Contains(fsType, "cifs")
}
