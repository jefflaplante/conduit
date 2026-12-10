package backup

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// RestoreBackup restores an archive. It builds one plan (PlanRestore) that
// --dry-run prints, that is printed before every real restore (with or
// without --force) and that the restore then follows entry by entry.
func RestoreBackup(opts RestoreOptions) (*RestoreResult, error) {
	plan, err := PlanRestore(opts)
	if err != nil {
		return nil, err
	}
	result := &RestoreResult{Components: plan.Manifest.Components}
	out := opts.PlanOutput
	if out == nil {
		out = os.Stdout
	}

	if opts.DryRun {
		fmt.Fprintf(out, "Dry-run restore of: %s\n", opts.BackupPath)
		plan.Print(out)
		result.FilesRestored = plan.Writes
		result.FilesSkipped = plan.Skipped + plan.Rejected
		return result, nil
	}

	// conduit-31jg.9: never overwrite files under a running gateway (its open
	// DB handles and WAL would corrupt the restored databases). --force only
	// skips the prompt below; it does not bypass this check.
	if err := CheckGatewayStopped(opts.PidfilePath, opts.GatewayAddr); err != nil {
		return nil, err
	}

	fmt.Fprintf(out, "Restore of: %s\n", opts.BackupPath)
	plan.Print(out)
	if !opts.Force {
		fmt.Fprintln(out, "\nThe gateway must be stopped. Existing files at the destinations above are overwritten.")
		fmt.Fprint(out, "Continue? [y/N] ")
		reader := bufio.NewReader(os.Stdin)
		answer, _ := reader.ReadString('\n')
		answer = strings.TrimSpace(strings.ToLower(answer))
		if answer != "y" && answer != "yes" {
			return nil, fmt.Errorf("restore cancelled by user")
		}
	}

	if err := executePlan(plan, opts, result); err != nil {
		return nil, err
	}
	return result, nil
}

// executePlan reads the archive again and carries out each planned step.
// The archive must still be the one that was planned (same entries in the
// same order); containment is checked again before every write.
func executePlan(plan *RestorePlan, opts RestoreOptions, result *RestoreResult) error {
	f, err := os.Open(opts.BackupPath)
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open gzip: %w", err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)

	var written int64
	for i := 0; ; i++ {
		hdr, err := tr.Next()
		if err == io.EOF {
			if i != len(plan.entries) {
				return errArchiveChanged
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("read tar entry: %w", err)
		}
		if i >= len(plan.entries) || !plan.entries[i].matches(hdr) {
			return errArchiveChanged
		}
		step := plan.entries[i].step
		if step == nil {
			continue
		}
		switch step.Action {
		case ActSkip:
			result.FilesSkipped++
			if opts.Verbose {
				result.Warnings = append(result.Warnings, fmt.Sprintf("skipped: %s (%s)", hdr.Name, step.Reason))
			}
		case ActReject:
			result.FilesSkipped++
			result.Warnings = append(result.Warnings, fmt.Sprintf("rejected %s: %s", hdr.Name, step.Reason))
		case ActKeep:
		case ActMkdir:
			if !step.target.isRoot {
				if err := validateTarEntry(hdr, step.target.root, step.Dest); err != nil {
					result.Warnings = append(result.Warnings, fmt.Sprintf("rejected %s: %v", hdr.Name, err))
					continue
				}
			}
			if err := createDir(step.Dest, step.Mode, step.target.parentMode()); err != nil {
				if step.target.isRoot {
					return fmt.Errorf("create %s: %w", step.Dest, err)
				}
				result.Warnings = append(result.Warnings, fmt.Sprintf("failed to restore %s: %v", hdr.Name, err))
			}
		case ActChmod:
			if err := validateTarEntry(hdr, step.target.root, step.Dest); err != nil {
				result.Warnings = append(result.Warnings, fmt.Sprintf("rejected %s: %v", hdr.Name, err))
				continue
			}
			if err := os.Chmod(step.Dest, step.Mode); err != nil {
				result.Warnings = append(result.Warnings, fmt.Sprintf("failed to restore %s: %v", hdr.Name, err))
			}
		case ActWrite:
			written += hdr.Size
			if written > plan.maxTotal {
				return fmt.Errorf("archive writes more than %d bytes; raise --max-total-size if this is expected", plan.maxTotal)
			}
			if err := validateTarEntry(hdr, step.target.root, step.Dest); err != nil {
				result.Warnings = append(result.Warnings, fmt.Sprintf("rejected %s: %v", hdr.Name, err))
				result.FilesSkipped++
				continue
			}
			if err := extractFileMode(tr, hdr, step.Dest, step.Mode, step.target.parentMode()); err != nil {
				result.Warnings = append(result.Warnings, fmt.Sprintf("failed to restore %s: %v", hdr.Name, err))
				result.FilesSkipped++
				continue
			}
			result.FilesRestored++
		}
	}
}

// errArchiveChanged: the archive differs from the one that was planned.
var errArchiveChanged = errors.New("archive changed since the restore plan was made; nothing further restored")

// createDir creates dir with mode (parents with parentMode). A directory
// that exists by now is left as it is: restore changes the mode only of
// directories it created.
func createDir(dir string, mode, parentMode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dir), parentMode); err != nil {
		return err
	}
	if err := os.Mkdir(dir, mode); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}
	return os.Chmod(dir, mode) // the umask applied to Mkdir
}

// validateTarEntry checks a tar header for path traversal and unsafe entry types.
// targetDir is the root directory files are being extracted into.
// dest is the resolved destination path for the entry.
func validateTarEntry(hdr *tar.Header, targetDir, dest string) error {
	// Reject symlinks and hard links
	switch hdr.Typeflag {
	case tar.TypeReg, tar.TypeDir, tar.TypeGNUSparse:
		// These are safe entry types. Legacy TypeRegA ('\x00') never reaches
		// here: tar.Reader.Next normalizes it to TypeReg/TypeDir.
	case tar.TypeSymlink:
		return fmt.Errorf("symlink entry not allowed: %s -> %s", hdr.Name, hdr.Linkname)
	case tar.TypeLink:
		return fmt.Errorf("hard link entry not allowed: %s -> %s", hdr.Name, hdr.Linkname)
	default:
		return fmt.Errorf("unsupported tar entry type %d: %s", hdr.Typeflag, hdr.Name)
	}

	// Clean the entry name and reject obviously malicious paths
	cleaned := filepath.Clean(hdr.Name)
	if filepath.IsAbs(cleaned) || strings.HasPrefix(hdr.Name, "/") {
		return fmt.Errorf("absolute path in tar entry: %s", hdr.Name)
	}
	if strings.HasPrefix(cleaned, "..") {
		return fmt.Errorf("path traversal in tar entry: %s", hdr.Name)
	}
	// Validate the resolved destination is within the target directory.
	// conduit-31jg.9: compare symlink-resolved paths so a symlinked
	// directory inside the target cannot redirect the write elsewhere.
	if targetDir != "" {
		cleanDest := resolveExisting(filepath.Clean(dest))
		cleanTarget := resolveExisting(filepath.Clean(targetDir))
		rel, err := filepath.Rel(cleanTarget, cleanDest)
		if err != nil {
			return fmt.Errorf("cannot resolve path %s relative to %s: %w", dest, targetDir, err)
		}
		if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return fmt.Errorf("path escapes target directory: %s resolves to %s", hdr.Name, cleanDest)
		}
	}

	return nil
}

// resolveExisting resolves symlinks in the longest existing prefix of p and
// re-appends the non-existent remainder. conduit-31jg.9.
func resolveExisting(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	var rest []string
	cur := abs
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, rest...)
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
		cur = parent
	}
}

// maxExtractFileSize is the maximum allowed size for a single extracted file (1 GB).
// This prevents decompression bomb attacks where a small compressed file expands to
// an extremely large file on disk.
//
// Declared as a var (not a const) so tests can shrink it to avoid allocating gigabytes
// of memory when exercising the size-limit path under the race detector.
var maxExtractFileSize int64 = 1 << 30 // 1 GB

// extractFile writes a tar entry to disk, creating parent directories as
// needed. File size is capped at the smaller of hdr.Size and
// maxExtractFileSize.
//
// conduit-31jg.9: the content is written to a temp file in the destination
// directory and renamed into place, so a failed/partial restore never leaves
// a truncated file and an existing symlink at dest is replaced rather than
// followed. For SQLite databases (*.db) any stale "-wal"/"-shm" sidecars are
// removed before the rename — otherwise SQLite would replay the old WAL
// frames onto the restored file.
func extractFile(tr *tar.Reader, hdr *tar.Header, dest string) error {
	return extractFileMode(tr, hdr, dest, 0, 0755)
}

// extractFileMode is extractFile with the file's mode (0 = the archived
// mode, else 0644) and the mode of parent directories it creates.
func extractFileMode(tr *tar.Reader, hdr *tar.Header, dest string, mode, parentMode os.FileMode) error {
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, parentMode); err != nil {
		return fmt.Errorf("create parent dir: %w", err)
	}

	if mode == 0 {
		mode = os.FileMode(hdr.Mode).Perm()
	}
	if mode == 0 {
		mode = 0644
	}

	// Determine the size limit: use the smaller of the declared size and our cap
	limit := maxExtractFileSize
	if hdr.Size > 0 && hdr.Size < limit {
		limit = hdr.Size
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dest)+".restore-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			tmp.Close()
			os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		return err
	}

	// Use LimitReader to prevent decompression bombs.
	// Read limit+1 bytes so we can detect if the file exceeds the limit.
	n, err := io.Copy(tmp, io.LimitReader(tr, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("file %s exceeds size limit (%d bytes > %d byte cap)", hdr.Name, n, limit)
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	if isSQLiteDBPath(dest) {
		for _, sfx := range []string{"-wal", "-shm", "-journal"} {
			if err := os.Remove(dest + sfx); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove stale %s: %w", dest+sfx, err)
			}
		}
	}
	if err := os.Rename(tmpName, dest); err != nil {
		return err
	}
	committed = true
	return nil
}

// isSQLiteDBPath reports whether path names a SQLite database file.
func isSQLiteDBPath(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".db", ".sqlite", ".sqlite3":
		return true
	}
	return false
}

// CheckGatewayStopped returns an error when the gateway appears to be
// running: pidfile names a live process, or addr (host:port) accepts a TCP
// connection. Empty arguments skip that check. conduit-31jg.9.
func CheckGatewayStopped(pidfile, addr string) error {
	if pidfile != "" {
		if data, err := os.ReadFile(pidfile); err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(data))); perr == nil && pid > 0 && processAlive(pid) {
				return fmt.Errorf("gateway appears to be running (pid %d from %s); stop it before restoring (if that process is not the gateway, remove the stale pidfile)", pid, pidfile)
			}
		}
	}
	if addr != "" {
		conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err == nil {
			conn.Close()
			return fmt.Errorf("gateway appears to be running (something is listening on %s); stop it before restoring", addr)
		}
	}
	return nil
}

// processAlive reports whether a process with the given PID exists.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// readManifestFromArchive opens the archive and extracts manifest.json
// (wherever it is: 2.0 archives write it last). See readArchiveManifest.
func readManifestFromArchive(archivePath string) (*BackupManifest, error) {
	m, _, err := readArchiveManifest(archivePath, DefaultMaxEntries)
	return m, err
}
