package tools

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"conduit/internal/camera/detections"
	"conduit/internal/config"
	"conduit/internal/house"
	"conduit/internal/sandbox"
)

// Bash and members' own files (multi-user design, phase 2). The file tools
// refuse <data_dir>/members in code (sandbox.DenyTree), and likewise
// <data_dir>/plugin-data once a plugin entry sets private_data. A shell cannot be
// confined that way, so this is a best-effort tripwire like
// protectedPathDenial: a command that names a denied tree (its absolute or
// canonical path, ~ or $HOME forms, the "<parent>/members" tail, any
// "members/m_..." path), or that runs inside the tree or names it from its
// parent directory, is refused, for reading as well as writing. Paths built
// at run time are not seen; the owner, as the host's administrator, can
// always read the files.

// memberPathRe matches a path into a member's directory in any form.
var memberPathRe = regexp.MustCompile(`(^|[^A-Za-z0-9_.-])members/m_`)

// deniedTreeDenial returns why command may touch a denied tree, or "".
func deniedTreeDenial(command, cwd string) string {
	trees := sandbox.DeniedTrees()
	if len(trees) == 0 {
		return ""
	}
	flat := strings.NewReplacer(`"`, "", "'", "", `\`, "").Replace(command)
	const membersWhy = "the command names household members' private files, which the agent may not read or change"
	if memberPathRe.MatchString(flat) {
		return membersWhy
	}
	home := os.Getenv("HOME")
	for _, t := range trees {
		why := membersWhy
		if filepath.Base(t) == config.PluginDataDirName {
			why = "the command names a plugin's private data, which the agent may not read or change"
		}
		if filepath.Base(t) == detections.DirName {
			why = "the command names the pictures of the cameras' detections, which the agent may not read or change"
		}
		if filepath.Base(t) == house.DirName {
			why = "the command names the owner's house plans, which the agent may not read or change"
		}
		spellings := []string{t, filepath.Base(filepath.Dir(t)) + "/" + filepath.Base(t)}
		if real, err := sandbox.Canonicalize(t); err == nil && real != t {
			spellings = append(spellings, real)
		}
		if home != "" && sandbox.Within(home, t) {
			if rel, err := filepath.Rel(home, t); err == nil {
				spellings = append(spellings, "~/"+rel, "$HOME/"+rel, "${HOME}/"+rel)
			}
		}
		for _, s := range spellings {
			if strings.Contains(flat, s) {
				return why
			}
		}
		if cwd == "" {
			continue
		}
		realCwd, err := sandbox.Canonicalize(cwd)
		if err != nil {
			realCwd = cwd
		}
		if sandbox.IsDenied(realCwd) {
			return why
		}
		// From the tree's parent, a relative "members" names it.
		if sandbox.Within(filepath.Dir(t), realCwd) && mentionsWord(flat, filepath.Base(t)) {
			return why
		}
	}
	return ""
}

// mentionsWord reports whether word appears in s as a path component.
func mentionsWord(s, word string) bool {
	re := regexp.MustCompile(`(^|[^A-Za-z0-9_.-])` + regexp.QuoteMeta(word) + `($|[^A-Za-z0-9_-])`)
	return re.MatchString(s)
}
