package tools

// bash_delete.go asks the owner before a Bash call that clearly deletes
// files. Telling the model to ask first is not enough: it still removes
// files the owner never named.
//
// This is a safety net, not a sandbox. It recognises delete commands the
// shell would run (deleteCommands, find -delete, git clean, rsync --delete).
// It does not see a file removed by a script or an interpreter, overwritten
// by a redirect, or moved away with mv.

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"conduit/internal/approval"
	"conduit/internal/tools/approvalgate"
	"conduit/internal/tools/types"
)

// deleteCommands remove every file or directory they are given.
var deleteCommands = map[string]bool{"rm": true, "rmdir": true, "unlink": true, "shred": true}

// deleteTextRe finds a delete in text the lexer could not take apart.
var deleteTextRe = regexp.MustCompile(`(?i)(?:^|[^\w.-])(?:rm|rmdir|unlink|shred)\s|\s-delete\b`)

// deletingCommand returns the part of command that deletes files ("rm",
// "find -delete"), or "" when no part clearly does. Deletes that only touch
// files under a temporary directory do not count: agents clean up after
// themselves there, and a prompt for each would teach the owner to say yes
// without reading.
func deletingCommand(command, workspace string) string {
	var a shAnalysis
	analyzeShell(command, 0, &a)

	stdinArgs, stdinScript := false, false
	for _, inv := range a.invocations {
		stdinArgs = stdinArgs || inv.name == "xargs"
		if shellInterpreters[inv.name] {
			_, hasScript := shellCommandString(inv.args)
			stdinScript = stdinScript || (!hasScript && (inv.afterPipe || strings.Contains(command, "<<")))
		}
	}
	for _, inv := range a.invocations {
		what := deletingInvocation(inv.name, inv.args, stdinArgs, 0)
		if what == "" {
			continue
		}
		if deleteCommands[inv.name] && !stdinArgs && onlyTempOperands(command, inv.args, workspace) {
			continue
		}
		return what
	}
	texts := a.legacyTexts
	if stdinScript {
		texts = append(texts, command)
	}
	for _, text := range texts {
		if deleteTextRe.MatchString(text) {
			return "a delete command"
		}
	}
	return ""
}

// deletingInvocation names the delete one command performs, or "".
// stdinArgs says that the operands may come from xargs.
func deletingInvocation(name string, args []string, stdinArgs bool, depth int) string {
	if depth > maxShellDepth {
		return ""
	}
	switch {
	case deleteCommands[name]:
		if stdinArgs || len(shellOperands(args)) > 0 {
			return name
		}
	case name == "find":
		for i, arg := range args {
			switch arg {
			case "-delete":
				return "find -delete"
			case "-exec", "-execdir", "-ok", "-okdir":
				if what := deletingExec(args[i+1:], depth); what != "" {
					return "find " + arg + " " + what
				}
			}
		}
	case name == "git":
		if sub, rest := gitSubcommand(args); sub == "clean" && !hasFlag(rest, 'n', "--dry-run") {
			return "git clean"
		}
	case name == "rsync":
		if hasFlag(args, 'n', "--dry-run") {
			return ""
		}
		for _, arg := range args {
			if arg == "--del" || strings.HasPrefix(arg, "--delete") || arg == "--remove-source-files" {
				return "rsync " + arg
			}
		}
	}
	return ""
}

// deletingExec judges the command of a find -exec: words up to ";" or "+".
func deletingExec(words []string, depth int) string {
	for i, w := range words {
		if w == ";" || w == "+" {
			words = words[:i]
			break
		}
	}
	if len(words) == 0 {
		return ""
	}
	// Quote each word so the lexer sees the same argument list again.
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
	}
	var a shAnalysis
	analyzeShell(strings.Join(quoted, " "), depth+1, &a)
	for _, inv := range a.invocations {
		if what := deletingInvocation(inv.name, inv.args, false, depth+1); what != "" {
			return what
		}
	}
	return ""
}

// shellOperands returns the arguments that are not options.
func shellOperands(args []string) []string {
	var out []string
	for i, arg := range args {
		if arg == "--" {
			return append(out, args[i+1:]...)
		}
		if len(arg) < 2 || arg[0] != '-' {
			out = append(out, arg)
		}
	}
	return out
}

func hasFlag(args []string, short byte, long string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		if arg == long || (len(arg) > 1 && arg[0] == '-' && arg[1] != '-' && strings.IndexByte(arg, short) > 0) {
			return true
		}
	}
	return false
}

// gitSubcommand skips git's global options.
func gitSubcommand(args []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "-C" || arg == "-c" || arg == "--git-dir" || arg == "--work-tree" || arg == "--namespace":
			i++
		case strings.HasPrefix(arg, "-"):
		default:
			return arg, args[i+1:]
		}
	}
	return "", nil
}

// onlyTempOperands reports whether every operand is a literal absolute path
// strictly below a temporary directory, after symlinks in its parent, and
// outside the workspace. Anything the shell would still expand is refused.
func onlyTempOperands(command string, args []string, workspace string) bool {
	if strings.ContainsAny(command, "`") || strings.Contains(command, "$'") {
		return false
	}
	operands := shellOperands(args)
	for _, p := range operands {
		if !filepath.IsAbs(p) || strings.ContainsAny(p, `$*?[]{}\`) {
			return false
		}
		parent, err := filepath.EvalSymlinks(filepath.Dir(filepath.Clean(p)))
		if err != nil {
			return false
		}
		real := filepath.Join(parent, filepath.Base(filepath.Clean(p)))
		if !belowTemp(real) || workspace == "" || overlaps(real, workspace) {
			return false
		}
	}
	return len(operands) > 0
}

func belowTemp(p string) bool {
	for _, root := range []string{"/tmp", "/var/tmp", os.TempDir()} {
		if real, err := filepath.EvalSymlinks(root); err == nil && real != "/" && strictlyBelow(p, real) {
			return true
		}
	}
	return false
}

// overlaps reports whether p is, holds or lies in dir.
func overlaps(p, dir string) bool {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	return p == dir || strictlyBelow(p, dir) || strictlyBelow(dir, p)
}

func strictlyBelow(p, dir string) bool {
	return strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// deleteApproval holds a command that deletes files until the owner says
// yes. It returns nil when the command may run now.
func (t *ExecTool) deleteApproval(ctx context.Context, command, cwd string, args map[string]interface{}) *types.ToolResult {
	what := deletingCommand(command, t.registry.sandboxCfg.WorkspaceDir)
	if what == "" {
		return nil
	}
	shown := approvalgate.RedactCommand(command)
	if approvalgate.OwnerArranged(ctx) {
		log.Printf("[Exec] DELETE without approval (unattended job) command=%q cwd=%q", shown, cwd)
		return nil
	}
	timeout, _ := t.CallTimeout(args)
	op := approvalgate.Operation{
		Kind:  "bash.delete",
		Title: "Run a shell command that deletes files",
		Fields: []approval.Field{
			{Name: "Command", Value: approvalgate.Clip(shown, approvalgate.MaxFieldRunes)},
			{Name: "Directory", Value: cwd},
			{Name: "Deletes with", Value: what},
		},
		Params:  map[string]string{"command": command, "cwd": cwd, "timeout": timeout.String()},
		Audit:   map[string]string{"command": approvalgate.Clip(shown, 200), "cwd": cwd, "match": what},
		Summary: fmt.Sprintf("the whole command %q, which deletes files (%s)", approvalgate.Clip(shown, 120), what),
		Data:    map[string]interface{}{"requires_approval": true},
	}
	frozen := map[string]interface{}{"command": command}
	if v, ok := args["timeout"]; ok {
		frozen["timeout"] = v
	}
	return approvalgate.Request(ctx, t.registry.approver(), op, func(runCtx context.Context) (*types.ToolResult, error) {
		// The rules may have changed while the owner was deciding.
		if m := t.checkCommandPolicy(runCtx, command); m.Pattern != "" {
			return &types.ToolResult{Error: fmt.Sprintf("the command is now blocked by the denylist (%q)", m.Pattern)}, nil
		}
		if why := protectedPathDenial(command, cwd); why != "" {
			return &types.ToolResult{Error: why}, nil
		}
		res, err := t.run(runCtx, command, cwd, frozen)
		if err == nil && !res.Success && res.Content != "" {
			// The approval reports only the error: keep what the command said.
			return &types.ToolResult{Error: res.Error + "\n" + res.Content}, nil
		}
		return res, err
	})
}

// approver is the owner's approval channel, or nil (which refuses).
func (r *Registry) approver() approval.Requester {
	if r.services == nil {
		return nil
	}
	return r.services.Approvals
}
