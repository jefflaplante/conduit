package threads

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// AuditFile is the thread audit log under <data_dir>/logs: one JSON line
// per thread or memo deletion and per memo written, by the gateway and the
// CLI alike. Lines hold ids, principals and counts, never titles or text.
const AuditFile = "threads.jsonl"

var auditMu sync.Mutex

// AppendAudit appends ev (with a time added) to <logsDir>/threads.jsonl,
// creating the directory 0700 and the file 0600.
func AppendAudit(logsDir string, ev map[string]any) error {
	auditMu.Lock()
	defer auditMu.Unlock()
	if err := os.MkdirAll(logsDir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(logsDir, AuditFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	line := map[string]any{"time": time.Now().UTC().Format(time.RFC3339)}
	for k, v := range ev {
		line[k] = v
	}
	return json.NewEncoder(f).Encode(line)
}
