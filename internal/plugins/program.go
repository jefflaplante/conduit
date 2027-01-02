package plugins

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
)

// Program is a plugin's executable at one moment, to tell whether the file
// was replaced since. The zero value is a file that was not there.
type Program struct{ info fs.FileInfo }

// programAt looks at the file path leads to.
func programAt(path string) Program {
	fi, err := os.Stat(path)
	if err != nil {
		return Program{}
	}
	return Program{fi}
}

// Exists reports whether there was a file.
func (p Program) Exists() bool { return p.info != nil }

// Same reports whether both are the same file, unchanged. The mode counts:
// a program refused for its mode (checkExecutable) loads once it is fixed.
func (p Program) Same(o Program) bool {
	if p.info == nil || o.info == nil {
		return p.info == nil && o.info == nil
	}
	return os.SameFile(p.info, o.info) && p.info.Size() == o.info.Size() &&
		p.info.ModTime().Equal(o.info.ModTime()) && p.info.Mode() == o.info.Mode()
}

// Program is the executable p's manifest was read from.
func (p *Plugin) Program() Program { return p.program }

// ProgramNow is the executable as it is now.
func (p *Plugin) ProgramNow() Program { return programAt(p.r.entry.Path) }

// Renew reads the manifest of the program now at p's path into a new
// Plugin that takes p's place. p is left as it is.
func (p *Plugin) Renew(ctx context.Context) (*Plugin, error) {
	n := p.successor()
	return n, n.LoadManifest(ctx)
}

// successor is an unloaded Plugin for p's entry, sharing p's call gate.
func (p *Plugin) successor() *Plugin {
	n := &Plugin{Entry: p.Entry, r: runner{entry: p.r.entry}, gate: p.gate, private: p.private, dataRoot: p.dataRoot}
	n.failure.Store(p.failure.Load())
	return n
}

// WithRenewed is prev with the plugins in renewed in place of those of
// their names. Every plugin of the new set is a new one, with the manifest
// it had, so prev stays whole for the calls that run on it.
func WithRenewed(prev []*Plugin, renewed map[string]*Plugin, logger *slog.Logger) []*Plugin {
	out := make([]*Plugin, len(prev))
	for i, p := range prev {
		if n := renewed[p.Name()]; n != nil {
			out[i] = n
			logger.Info("plugin loaded", "plugin", n.Name(), "version", n.Manifest.Version,
				"tools", len(n.EnabledTools()), "views", len(n.Manifest.Views))
			continue
		}
		n := p.successor()
		n.Manifest, n.Err, n.program, n.r = p.Manifest, p.Err, p.program, p.r
		out[i] = n
	}
	joinPeers(out)
	return out
}
