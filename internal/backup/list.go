package backup

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"conduit/internal/backup/statedir"
)

// ListBackup inspects a backup archive and returns its contents.
func ListBackup(opts ListOptions) (*ListResult, error) {
	f, err := os.Open(opts.BackupPath)
	if err != nil {
		return nil, fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	gr, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("open gzip: %w", err)
	}
	defer gr.Close()

	tr := tar.NewReader(gr)

	result := &ListResult{}
	var manifestFound bool

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar entry: %w", err)
		}

		if hdr.Name == "manifest.json" {
			if manifestFound {
				return nil, fmt.Errorf("archive has more than one manifest.json")
			}
			data, err := io.ReadAll(io.LimitReader(tr, maxManifestSize+1))
			if err != nil {
				return nil, fmt.Errorf("read manifest: %w", err)
			}
			if len(data) > maxManifestSize {
				return nil, fmt.Errorf("manifest.json is larger than %d bytes", maxManifestSize)
			}
			m, err := UnmarshalManifest(data)
			if err != nil {
				return nil, fmt.Errorf("parse manifest: %w", err)
			}
			result.Manifest = *m
			manifestFound = true
		}

		result.Files = append(result.Files, FileEntry{
			Path: hdr.Name,
			Size: hdr.Size,
			Mode: fmt.Sprintf("%04o", hdr.Mode),
		})
	}

	if !manifestFound {
		return nil, fmt.Errorf("manifest.json not found in archive")
	}

	return result, nil
}

// PrintListResult outputs the listing in human-readable or JSON format.
func PrintListResult(result *ListResult, opts ListOptions) error {
	if opts.JSONOutput {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(result)
	}

	m := result.Manifest
	fmt.Printf("Backup: %s\n", opts.BackupPath)
	fmt.Printf("Created: %s\n", m.Timestamp.Format("2006-01-02 15:04:05 UTC"))
	fmt.Printf("Gateway version: %s\n", m.GatewayVersion)
	fmt.Printf("Components: %s\n", m.Components)
	fmt.Printf("Database size: %s\n", formatBytes(m.DatabaseInfo.Size))
	fmt.Printf("Tables: %d\n", m.DatabaseInfo.TableCount)
	fmt.Printf("Files: %d\n", len(result.Files))
	if m.OriginalPaths.DataDir != "" {
		fmt.Printf("Data directory: %s\n", m.OriginalPaths.DataDir)
	}
	for _, e := range m.External {
		fmt.Printf("External: %s -> %s\n", e.Name, e.Path)
	}
	if m.ContainsSecrets {
		fmt.Printf("Contains credentials: yes, %d entries (token-signing key, OAuth tokens and/or private keys; keep the archive private)\n", len(m.SecretEntries))
	} else if m.Version != ManifestVersionV1 {
		fmt.Println("Contains credentials: no (created with --no-secrets, or none present)")
	}
	if m.Version == ManifestVersionV1 {
		fmt.Println("Format 1.0: databases, config, workspace and optional SSH keys/skills only; the data directory (token secret, OAuth, TLS, media) is not in this archive.")
	}
	if len(m.External) > 0 {
		fmt.Println("External credentials are restored only with `backup restore --restore-external`.")
	}
	for _, w := range m.Warnings {
		fmt.Printf("Warning: %s\n", w)
	}
	if len(m.Excluded) > 0 {
		fmt.Println("\nLeft out:")
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		for _, x := range m.Excluded {
			fmt.Fprintf(w, "  %s\t%s\n", x.Path, x.Reason)
		}
		w.Flush()
	}
	if m.Version != ManifestVersionV1 && opts.Verbose {
		fmt.Println("\nData-directory exclusion rules:")
		for _, r := range statedir.Rules {
			fmt.Printf("  %s\n", r)
		}
	}

	if opts.Verbose {
		fmt.Println()
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "MODE\tSIZE\tPATH")
		fmt.Fprintln(w, "----\t----\t----")
		for _, f := range result.Files {
			fmt.Fprintf(w, "%s\t%s\t%s\n", f.Mode, formatBytes(f.Size), f.Path)
		}
		w.Flush()
	}

	return nil
}

func formatBytes(b int64) string {
	switch {
	case b >= 1024*1024*1024:
		return fmt.Sprintf("%.1f GB", float64(b)/(1024*1024*1024))
	case b >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(b)/(1024*1024))
	case b >= 1024:
		return fmt.Sprintf("%.1f KB", float64(b)/1024)
	default:
		return fmt.Sprintf("%d B", b)
	}
}
