package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	ErrInvalidLogicalURI = errors.New("invalid logical URI")
	ErrPathEscape        = errors.New("path escapes mount root")
	ErrMountNotFound     = errors.New("mount directory does not exist")
	ErrMountEmpty        = errors.New("mount point is empty (possible unmounted filesystem)")
	ErrMountNotDir       = errors.New("mount path is not a directory")
	ErrSentinelMismatch  = errors.New("mount sentinel verification failed")
)

var identPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

// LogicalURI represents `domain/root:relative/path` (relative path may be empty for the root itself).
type LogicalURI struct {
	DomainID string
	RootID   string
	RelPath  string
}

func (u LogicalURI) String() string {
	if u.RelPath == "" {
		return fmt.Sprintf("%s/%s", u.DomainID, u.RootID)
	}
	return fmt.Sprintf("%s/%s:%s", u.DomainID, u.RootID, u.RelPath)
}

// ParseLogicalURI strictly validates and normalizes a logical storage URI.
func ParseLogicalURI(raw string) (LogicalURI, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return LogicalURI{}, fmt.Errorf("%w: empty or surrounding whitespace", ErrInvalidLogicalURI)
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return LogicalURI{}, fmt.Errorf("%w: illegal character in %q", ErrInvalidLogicalURI, raw)
		}
	}

	prefix := raw
	rel := ""
	if idx := strings.IndexByte(raw, ':'); idx >= 0 {
		prefix = raw[:idx]
		rel = raw[idx+1:]
		if strings.ContainsRune(rel, ':') {
			return LogicalURI{}, fmt.Errorf("%w: multiple colons in %q", ErrInvalidLogicalURI, raw)
		}
	}

	parts := strings.Split(prefix, "/")
	if len(parts) != 2 || !identPattern.MatchString(parts[0]) || !identPattern.MatchString(parts[1]) {
		return LogicalURI{}, fmt.Errorf("%w: expected domain/root[:rel/path], got %q", ErrInvalidLogicalURI, raw)
	}

	if rel != "" {
		if strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") {
			return LogicalURI{}, fmt.Errorf("%w: relative path must not start or end with '/': %q", ErrInvalidLogicalURI, raw)
		}
		segs := strings.Split(rel, "/")
		for _, seg := range segs {
			if seg == "" || seg == "." || seg == ".." {
				return LogicalURI{}, fmt.Errorf("%w: forbidden path segment %q in %q", ErrInvalidLogicalURI, seg, raw)
			}
		}
	}

	return LogicalURI{
		DomainID: parts[0],
		RootID:   parts[1],
		RelPath:  rel,
	}, nil
}

// ResolveLexicalPath joins mount.LocalPath with a validated relative path without touching the filesystem.
func ResolveLexicalPath(mount HostMount, relPath string) (string, error) {
	if mount.LocalPath == "" || !filepath.IsAbs(mount.LocalPath) {
		return "", fmt.Errorf("%w: mount local path must be absolute: %q", ErrPathEscape, mount.LocalPath)
	}
	cleanRoot := filepath.Clean(mount.LocalPath)
	if relPath == "" {
		return cleanRoot, nil
	}
	if strings.HasPrefix(relPath, "/") || strings.ContainsRune(relPath, '\\') || strings.ContainsRune(relPath, 0) {
		return "", fmt.Errorf("%w: invalid relative path %q", ErrPathEscape, relPath)
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: forbidden segment %q in %q", ErrPathEscape, seg, relPath)
		}
	}
	joined := filepath.Clean(filepath.Join(cleanRoot, filepath.FromSlash(relPath)))
	if !isWithin(cleanRoot, joined) {
		return "", fmt.Errorf("%w: %q is outside %q", ErrPathEscape, joined, cleanRoot)
	}
	return joined, nil
}

// VerifyLocalMount validates that a local mount directory exists, is non-empty,
// and passes sentinel containment + SHA-256 checks. It NEVER creates directories.
func VerifyLocalMount(mount HostMount) error {
	if mount.LocalPath == "" || !filepath.IsAbs(mount.LocalPath) {
		return fmt.Errorf("%w: %q", ErrMountNotFound, mount.LocalPath)
	}
	info, err := os.Stat(mount.LocalPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %s", ErrMountNotFound, mount.LocalPath)
		}
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s", ErrMountNotDir, mount.LocalPath)
	}
	entries, err := os.ReadDir(mount.LocalPath)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return fmt.Errorf("%w: %s", ErrMountEmpty, mount.LocalPath)
	}

	if mount.SentinelRelPath != "" {
		sentinelPath, err := ResolveLexicalPath(mount, mount.SentinelRelPath)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrSentinelMismatch, err)
		}
		resolved, err := VerifyPathWithinMount(mount.LocalPath, sentinelPath, true)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrSentinelMismatch, err)
		}
		if mount.SentinelSHA256 != "" {
			got, err := FileSHA256(resolved)
			if err != nil {
				return fmt.Errorf("%w: %v", ErrSentinelMismatch, err)
			}
			if !strings.EqualFold(got, mount.SentinelSHA256) {
				return fmt.Errorf("%w: sentinel sha256 mismatch (got %s, want %s)", ErrSentinelMismatch, got, mount.SentinelSHA256)
			}
		}
	}
	return nil
}

// VerifyPathWithinMount evaluates symlinks and guarantees targetPath stays strictly inside mountRoot.
// When mustExist is false, it resolves the deepest existing ancestor to catch symlink escapes even for future output files.
func VerifyPathWithinMount(mountRoot, targetPath string, mustExist bool) (string, error) {
	realRoot, err := filepath.EvalSymlinks(mountRoot)
	if err != nil {
		return "", fmt.Errorf("%w: cannot resolve mount root %q: %v", ErrMountNotFound, mountRoot, err)
	}
	realRoot = filepath.Clean(realRoot)

	if mustExist {
		realTarget, err := filepath.EvalSymlinks(targetPath)
		if err != nil {
			return "", err
		}
		realTarget = filepath.Clean(realTarget)
		if !isWithin(realRoot, realTarget) {
			return "", fmt.Errorf("%w: %q resolves to %q outside %q", ErrPathEscape, targetPath, realTarget, realRoot)
		}
		return realTarget, nil
	}

	// Walk up until we find an existing path component, resolve symlinks there,
	// then re-append the non-existent tail and verify containment.
	cleanTarget := filepath.Clean(targetPath)
	var tail []string
	cur := cleanTarget
	for {
		if _, err := os.Lstat(cur); err == nil {
			realAncestor, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", err
			}
			realAncestor = filepath.Clean(realAncestor)
			if !isWithin(realRoot, realAncestor) {
				return "", fmt.Errorf("%w: ancestor %q resolves to %q outside %q", ErrPathEscape, cur, realAncestor, realRoot)
			}
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, realAncestor)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			resolved := filepath.Clean(filepath.Join(parts...))
			if !isWithin(realRoot, resolved) {
				return "", fmt.Errorf("%w: %q resolves to %q outside %q", ErrPathEscape, targetPath, resolved, realRoot)
			}
			return resolved, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("%w: no existing ancestor for %q", ErrPathEscape, targetPath)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isWithin(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// FileSHA256 computes the lowercase hex SHA-256 of a local file.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
