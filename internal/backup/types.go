package backup

import (
	"io"
	"time"

	"conduit/internal/backup/statedir"
)

// BackupComponents is a bitmask of which components are included in a backup.
type BackupComponents uint32

const (
	ComponentDatabase BackupComponents = 1 << iota
	ComponentConfig
	ComponentWorkspace
	ComponentSSHKeys
	ComponentSkills
	ComponentBrainDB
	// ComponentDataDir: the data directory (datadir/ entries).
	ComponentDataDir
	// ComponentExternal: credential files the config places outside the
	// data directory (external/ entries).
	ComponentExternal
)

func (c BackupComponents) Has(flag BackupComponents) bool {
	return c&flag != 0
}

func (c BackupComponents) String() string {
	var parts []string
	if c.Has(ComponentDatabase) {
		parts = append(parts, "database")
	}
	if c.Has(ComponentConfig) {
		parts = append(parts, "config")
	}
	if c.Has(ComponentWorkspace) {
		parts = append(parts, "workspace")
	}
	if c.Has(ComponentSSHKeys) {
		parts = append(parts, "ssh_keys")
	}
	if c.Has(ComponentSkills) {
		parts = append(parts, "skills")
	}
	if c.Has(ComponentBrainDB) {
		parts = append(parts, "brain_db")
	}
	if c.Has(ComponentDataDir) {
		parts = append(parts, "data_dir")
	}
	if c.Has(ComponentExternal) {
		parts = append(parts, "external")
	}
	if len(parts) == 0 {
		return "none"
	}
	result := parts[0]
	for _, p := range parts[1:] {
		result += ", " + p
	}
	return result
}

// BackupManifest describes the contents and origin of a backup archive.
type BackupManifest struct {
	Version        string           `json:"version"`
	Timestamp      time.Time        `json:"timestamp"`
	GatewayVersion string           `json:"gateway_version"`
	Components     BackupComponents `json:"components"`
	OriginalPaths  OriginalPaths    `json:"original_paths"`
	DatabaseInfo   DatabaseInfo     `json:"database_info"`

	// ContainsSecrets says the archive holds credentials (token-signing
	// key, OAuth tokens, TLS/SSH/tailnet private keys, .env). Version 2.0.
	ContainsSecrets bool `json:"contains_secrets,omitempty"`
	// External lists the external/ entries: files or directories the
	// config places outside the data directory. Version 2.0.
	External []ExternalPath `json:"external,omitempty"`
	// Excluded lists what was deliberately left out of the data directory
	// (and external credentials left out by --no-secrets), with the reason.
	// Version 2.0.
	Excluded []statedir.Exclusion `json:"excluded,omitempty"`
	// SecretEntries are the archive entries that hold credentials; restore
	// writes them 0600 (directories 0700). Version 2.0.
	SecretEntries []string `json:"secret_entries,omitempty"`
	// AccessEntries are entries that grant access when restored (SSH
	// authorized_keys); restore skips them without --restore-ssh-keys.
	AccessEntries []string `json:"access_entries,omitempty"`
	// Warnings are files that could not be archived. Version 2.0.
	Warnings []string `json:"warnings,omitempty"`
	// FormatMinor is the 2.x revision: 1 adds EntrySHA256. Readers that do
	// not know it ignore both fields, so Version stays "2.0" and older
	// binaries still restore the archive.
	FormatMinor int `json:"format_minor,omitempty"`
	// EntrySHA256 maps every regular entry except manifest.json to the
	// SHA-256 of its content, written at create time (VerifyArchive).
	EntrySHA256 map[string]string `json:"entry_sha256,omitempty"`
}

// ExternalPath is one external/<Name> entry of an archive.
type ExternalPath struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Dir  bool   `json:"dir,omitempty"`
}

// OriginalPaths records where files were located on the source system.
type OriginalPaths struct {
	Config   string `json:"config"`
	Database string `json:"database"`
	// BrainDatabase is the brain DB actually backed up (cfg.Brain.Path, or
	// the path derived from Database). conduit-31jg.9
	BrainDatabase string `json:"brain_database,omitempty"`
	WorkspaceDir  string `json:"workspace_dir"`
	// DataDir is the data directory archived under datadir/. Version 2.0.
	DataDir string `json:"data_dir,omitempty"`
	// DataDirAlias is the data directory as the config names it, recorded
	// only when symlinks make it differ from DataDir (which is resolved).
	// The other paths here are as the config names them, so a restore with
	// --data-dir needs it to see that they lay inside the data directory.
	DataDirAlias string `json:"data_dir_alias,omitempty"`
	// ConfigSnapshot is the approved-config snapshot next to the config
	// file (config.ApprovedSnapshotPath), archived as config/.<name>.approved.
	ConfigSnapshot string   `json:"config_snapshot,omitempty"`
	SSHHostKey     string   `json:"ssh_host_key,omitempty"`
	SSHAuthKeys    string   `json:"ssh_authorized_keys,omitempty"`
	SkillsPaths    []string `json:"skills_paths,omitempty"`
}

// DatabaseInfo records basic database metadata.
type DatabaseInfo struct {
	Size       int64 `json:"size"`
	TableCount int   `json:"table_count"`
}

// BackupOptions configures backup creation.
type BackupOptions struct {
	ConfigPath string
	OutputPath string
	// IncludeSSHKeys is kept for compatibility: SSH keys are now included
	// unless NoSecrets is set. Combined with NoSecrets it is an error.
	IncludeSSHKeys bool
	IncludeSkills  bool
	// NoSecrets leaves credential files out (statedir.IsSecret, external
	// credentials, SSH keys named by the config). The config file is still
	// archived as it is, with any secret written into it.
	NoSecrets bool
	// IncludeLogs keeps <data_dir>/logs.
	IncludeLogs bool
	// IncludePluginData keeps <data_dir>/plugin-data, the private
	// directories of plugins. Left out by default: what a plugin keeps
	// there (health figures, say) should not travel with every archive.
	IncludePluginData bool
	Verbose           bool
}

// RestoreOptions configures backup restoration.
type RestoreOptions struct {
	BackupPath     string
	DryRun         bool
	Force          bool
	SkipConfig     bool
	RestoreSSHKeys bool
	ConfigPath     string
	DatabasePath   string
	WorkspacePath  string
	// DataDirPath restores datadir/ entries into this directory instead of
	// the archived data directory. Databases, config and workspace that
	// were inside the archived data directory move with it unless their own
	// override is set.
	DataDirPath string
	// RestoreExternal restores external/ entries: credential files written
	// to absolute paths taken from the archive's manifest. Off by default,
	// also under Force.
	RestoreExternal bool
	// MaxEntries and MaxTotalBytes bound the archive (entries read, bytes
	// written); 0 means DefaultMaxEntries / DefaultMaxTotalBytes.
	MaxEntries    int
	MaxTotalBytes int64
	// PlanOutput receives the printed plan and prompt (nil = stdout).
	PlanOutput io.Writer
	Verbose    bool

	// conduit-31jg.9: when set, a non-dry-run restore refuses to run while
	// the gateway looks live — PidfilePath names a live process, or
	// GatewayAddr (host:port) accepts TCP connections. Force does not
	// bypass this; it only skips the confirmation prompt.
	PidfilePath string
	GatewayAddr string
}

// ListOptions configures backup inspection.
type ListOptions struct {
	BackupPath string
	JSONOutput bool
	Verbose    bool
}

// BackupResult is returned by CreateBackup.
type BackupResult struct {
	ArchivePath string           `json:"archive_path"`
	FileCount   int              `json:"file_count"`
	TotalSize   int64            `json:"total_size"`
	Components  BackupComponents `json:"components"`
	Duration    time.Duration    `json:"duration"`
	Warnings    []string         `json:"warnings,omitempty"`
	// DataDir is the data directory that was archived ("" if none).
	DataDir         string `json:"data_dir,omitempty"`
	ContainsSecrets bool   `json:"contains_secrets"`
	// SecretPaths is how many archive entries hold credentials.
	SecretPaths int                  `json:"secret_paths"`
	Excluded    []statedir.Exclusion `json:"excluded,omitempty"`
}

// RestoreResult is returned by RestoreBackup.
type RestoreResult struct {
	FilesRestored int              `json:"files_restored"`
	FilesSkipped  int              `json:"files_skipped"`
	Components    BackupComponents `json:"components"`
	Warnings      []string         `json:"warnings,omitempty"`
}

// ListResult is returned by ListBackup.
type ListResult struct {
	Manifest BackupManifest `json:"manifest"`
	Files    []FileEntry    `json:"files"`
}

// FileEntry describes a single file in the backup archive.
type FileEntry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	Mode string `json:"mode"`
}
