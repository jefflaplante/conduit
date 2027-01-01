package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"conduit/internal/ai"
	"conduit/internal/taskrun"
)

// Run control (docs/task-runs.md) keeps a multi-step turn on its task and
// out of wasted steps. It is active when the turn's ctx carries a
// taskrun.Run, which the turn pipeline attaches for the owner's turns and
// sub-agents. Without one the loop only has its plain limits.
//
//   - finish check: a final reply goes back when tasks are still open or
//     changed code was not checked (finishGap).
//   - economy: a repeated read whose result did not change is answered with
//     a pointer to the first one, and a run of repeats is called out.
//   - circuit breaker: round and time limits move while work gets finished,
//     up to a ceiling; when one trips, the model writes a hand-off.
const (
	// runMaxRoundsFactor times max_tool_chains is the most rounds a turn
	// can earn.
	runMaxRoundsFactor = 4
	// runMaxExtensions is the most time extensions a turn can earn.
	runMaxExtensions = 6
	// maxFinishChecks bounds how often one turn is sent back to finish.
	maxFinishChecks = 3
	// repeatWindow is how many rounds back a repeated read is pointed to
	// its earlier result: older ones may have left the model's context.
	repeatWindow = 6
	// minRepeatChars: a shorter result is simply sent again.
	minRepeatChars = 400
	// staleHint and staleStop are the rounds in a row that brought nothing
	// new before the model is told, and before the breaker trips.
	staleHint = 3
	staleStop = 10
	// recallEvery is how many rounds pass before the task list is shown to
	// the model again.
	recallEvery = 10
	// planHintAt is the round at which a turn that changes files without a
	// task list is asked for one.
	planHintAt = 6
	// windDownReserve is kept of a turn's deadline for the hand-off.
	windDownReserve = 90 * time.Second
)

// tasksToolName is the tool that edits the turn's task list.
const tasksToolName = "Tasks"

// runControl is the loop's state for one controlled turn.
type runControl struct {
	run      *taskrun.Run
	hasBash  bool
	hasTasks bool

	limit, ceiling int // rounds allowed now, and the most that can be earned
	reserve        time.Duration

	// earned counts finished tasks, changed files and passed checks;
	// roundsAt and timeAt are its value at the last extension of each kind.
	earned, roundsAt, timeAt int
	finished                 int // tasks finished, as last counted

	seen      map[string]seenCall
	stale     int
	lastList  int // round the model last saw the task list
	budgetFor int // limit the budget notice was given for
	planHint  bool

	unchecked   []string // code files changed since the last passed check
	checkFailed bool     // the last check failed, after changes

	checks   int // finish checks made
	earnedAt int // earned at the last finish check

	pending []string // guidance for the next round trip
}

// seenCall is the last result of one exact call.
type seenCall struct {
	hash    uint64
	round   int
	pointed bool // the last repeat was answered with a pointer
}

// newRunControl returns nil when the turn has no run.
func newRunControl(ctx context.Context, tools []ai.Tool, maxChains int, memberCap bool) *runControl {
	run := taskrun.From(ctx)
	if run == nil {
		return nil
	}
	rc := &runControl{run: run, limit: maxChains, ceiling: maxChains * runMaxRoundsFactor, seen: map[string]seenCall{}, reserve: windDownReserve}
	if memberCap {
		rc.ceiling = maxChains
	}
	for _, t := range tools {
		switch t.Name {
		case "Bash":
			rc.hasBash = true
		case tasksToolName:
			rc.hasTasks = true
		}
	}
	rc.finished = run.Snapshot().FinishedTasks()
	if dl, ok := ctx.Deadline(); ok {
		// A short turn keeps a fifth of its time instead.
		rc.reserve = min(rc.reserve, time.Until(dl)/5)
	}
	run.SetRound(0, rc.limit)
	return rc
}

// breaker reports why the run must stop before round depth, "" to go on.
// It moves the round limit when work was finished since it last moved.
func (rc *runControl) breaker(ctx context.Context, depth int) string {
	if depth >= rc.limit {
		if rc.limit >= rc.ceiling || rc.earned == rc.roundsAt {
			return fmt.Sprintf("the limit of %d steps", rc.limit)
		}
		step := rc.ceiling / runMaxRoundsFactor
		rc.limit = min(rc.limit+max(step, 1), rc.ceiling)
		rc.roundsAt = rc.earned
		log.Printf("[RunControl] round limit moved to %d of at most %d at depth %d: work is being finished", rc.limit, rc.ceiling, depth)
	}
	if rc.stale >= staleStop {
		return fmt.Sprintf("%d steps in a row that brought nothing new", rc.stale)
	}
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < rc.reserve {
		return "the time limit"
	}
	rc.run.SetRound(depth+1, rc.limit)
	return ""
}

// maxExtensions is the time extensions the turn may use now: the standard
// ones, then one more at a time while work gets finished.
func (rc *runControl) maxExtensions(used int) int {
	if used < turnMaxExtensions {
		return turnMaxExtensions
	}
	if used < runMaxExtensions && rc.earned > rc.timeAt {
		return used + 1
	}
	return used
}

func (rc *runControl) extended() { rc.timeAt = rc.earned }

// codeExts are the files a change to which should be checked.
var codeExts = map[string]bool{
	".go": true, ".swift": true, ".m": true, ".mm": true, ".c": true, ".h": true, ".cc": true, ".cpp": true, ".hpp": true,
	".rs": true, ".py": true, ".rb": true, ".php": true, ".java": true, ".kt": true, ".scala": true, ".cs": true,
	".js": true, ".jsx": true, ".mjs": true, ".cjs": true, ".ts": true, ".tsx": true, ".vue": true, ".svelte": true,
	".sh": true, ".bash": true, ".zsh": true, ".pl": true, ".lua": true, ".ex": true, ".exs": true, ".zig": true, ".sql": true,
}

var (
	// checkCmdRe finds a command that tests, builds or checks code.
	checkCmdRe = regexp.MustCompile(`\b(?:go\s+(?:test|build|vet|run)|make|cmake|ninja|bazel|ctest|` +
		`(?:npm|pnpm|yarn|bun)\s+(?:test|run|build|t\b)|npx|node|deno|tsc|eslint|jest|vitest|` +
		`pytest|python3?|uv\s+run|ruff|mypy|tox|cargo\s+\w+|swift\s+(?:test|build|run)|swiftc|xcodebuild|xcrun|` +
		`gradlew?|mvn|dotnet\s+(?:test|build|run)|rspec|rake|ruby|phpunit|php|javac|gcc|clang|g\+\+|` +
		`(?:ba|z)?sh\s+-n|shellcheck|(?:ba|z)?sh\s+\S+\.sh|sqlite3|psql)\b|(?:^|[\s;&|])\./\S+`)
	// checkFailRe finds a failed check whose exit status was lost in a pipe.
	checkFailRe = regexp.MustCompile(`(?m)^(?:--- FAIL|FAIL\b|npm ERR!|make(?:\[\d+\])?: \*\*\*|\*\* (?:TEST|BUILD) FAILED|error(?:\[E\d+\])?: |=+ .*\b\d+ failed\b)`)
)

// observe takes in a round's results: what was finished and changed, and
// whether anything was new. notes[i] replaces or follows result i's text
// for the model.
func (rc *runControl) observe(round int, results []*ExecutionResult, texts []string) []string {
	fresh := false
	for i, r := range results {
		rec, ok := ledgerRecord(r)
		if !ok {
			continue
		}
		name, args := r.ToolCall.Name, r.ToolCall.Args
		if name != tasksToolName {
			rc.run.AddStep(taskrun.Step{Tool: rec.Tool, Summary: rec.Summary, OK: rec.OK, Err: rec.Err, At: r.ExecutedAt})
		} else if rec.OK {
			rc.lastList = round
		}
		rc.trackChange(name, args, rec, texts[i])

		key := callKey(name, args)
		h := fnv.New64a()
		h.Write([]byte(texts[i]))
		sum := h.Sum64()
		prev, again := rc.seen[key]
		same := again && prev.hash == sum
		now := seenCall{hash: sum, round: round}
		if !same {
			fresh = true
		} else if !rec.OK {
			texts[i] += fmt.Sprintf("\n\n[Gateway: this is the same call with the same error as step %d. Change something before you try it again.]", prev.round+1)
		} else if rec.Kind == ai.ToolKindRead && !prev.pointed && round > prev.round && round-prev.round <= repeatWindow && len(texts[i]) >= minRepeatChars {
			texts[i] = fmt.Sprintf("[Gateway: the result is the same as for your identical call in step %d; nothing changed since. Use that result. Call once more only if you can no longer see it.]", prev.round+1)
			now.round, now.pointed = prev.round, true
		}
		rc.seen[key] = now
	}
	if n := rc.run.Snapshot().FinishedTasks(); n != rc.finished {
		rc.earned += max(n-rc.finished, 0)
		rc.finished = n
		fresh = true
	}
	if fresh {
		rc.stale = 0
	} else {
		rc.stale++
	}
	rc.queueGuidance(round)
	return texts
}

// trackChange follows changed code files and the checks that cover them.
func (rc *runControl) trackChange(name string, args map[string]interface{}, rec ai.ToolRecord, text string) {
	switch name {
	case "Write", "Edit":
		path, _ := args["path"].(string)
		if path == "" {
			path, _ = args["file_path"].(string)
		}
		if !rec.OK || path == "" {
			return
		}
		rc.run.AddFile(path)
		rc.earned++
		if codeExts[strings.ToLower(filepath.Ext(path))] {
			for _, p := range rc.unchecked {
				if p == path {
					return
				}
			}
			rc.unchecked = append(rc.unchecked, path)
		}
	case "Bash":
		cmd, _ := args["command"].(string)
		if !checkCmdRe.MatchString(cmd) {
			return
		}
		passed := rec.OK && !checkFailRe.MatchString(text)
		rc.run.SetCheck(strings.Trim(rec.Summary, "`"), passed)
		if passed {
			if len(rc.unchecked) > 0 {
				rc.earned++
			}
			rc.unchecked, rc.checkFailed = nil, false
		} else {
			rc.checkFailed = len(rc.unchecked) > 0
		}
	}
}

// callKey identifies an exact call. Map keys are marshalled in order.
func callKey(name string, args map[string]interface{}) string {
	b, err := json.Marshal(args)
	if err != nil {
		return name + fmt.Sprint(args)
	}
	return name + string(b)
}

// queueGuidance collects what the model should be told with this round's
// results. Each notice is rare: it costs tokens in one request only.
func (rc *runControl) queueGuidance(round int) {
	s := rc.run.Snapshot()
	switch {
	case rc.stale >= staleHint && (rc.stale-staleHint)%3 == 0:
		rc.pending = append(rc.pending, fmt.Sprintf(
			"The last %d steps brought nothing new. Do not repeat them. Either take a different step, or finish with what you have and say what is missing.", rc.stale))
	case len(s.OpenTasks()) > 0 && rc.run.Touched() && round-rc.lastList >= recallEvery:
		rc.lastList = round
		rc.pending = append(rc.pending, "Your task list, as it stands:\n"+taskrun.RenderTasks(s.Tasks)+
			"\nMark what is finished with Tasks, together with your next call.")
	case rc.hasTasks && !rc.planHint && !rc.run.Touched() && round+1 >= planHintAt && len(s.Files) > 0:
		rc.planHint = true
		rc.pending = append(rc.pending, "This has become a job of several steps. Write the steps that are left with Tasks, together with your next call.")
	}
	if used := round + 1; rc.budgetFor != rc.limit && used*4 >= rc.limit*3 && used < rc.limit {
		rc.budgetFor = rc.limit
		rc.pending = append(rc.pending, fmt.Sprintf(
			"%d of %d steps are used. More are given only while work gets finished. Finish the current task first, put independent calls in one step, and skip what the request does not need.", used, rc.limit))
	}
}

// takeGuidance returns the queued notices.
func (rc *runControl) takeGuidance() string {
	if rc == nil || len(rc.pending) == 0 {
		return ""
	}
	out := strings.Join(rc.pending, "\n\n")
	rc.pending = nil
	return out
}

// finishGap returns the gateway's message when the final reply content
// leaves work undone, "" to accept it. A turn is sent back again only when
// it finished something since the last time.
func (rc *runControl) finishGap(content string, ledger []ai.ToolRecord) string {
	if rc == nil || rc.checks >= maxFinishChecks || (rc.checks > 0 && rc.earned == rc.earnedAt) || waitsForUser(content, ledger) {
		return ""
	}
	var gaps []string
	s := rc.run.Snapshot()
	// Open tasks may be what a sub-agent works on: its answer starts the next
	// turn, which still has the list. Changed code is this turn's own to check.
	if open := s.OpenTasks(); len(open) > 0 && rc.run.Touched() && !waitsForSubAgent(ledger) {
		gaps = append(gaps, "These tasks are still open:\n"+taskrun.RenderTasks(s.Tasks)+
			"\nDo what is left. Mark finished ones done, ones you cannot finish blocked with the reason, and ones that are not needed dropped.")
	}
	if rc.hasBash && len(rc.unchecked) > 0 {
		files := strings.Join(rc.unchecked, ", ")
		if rc.checkFailed {
			gaps = append(gaps, fmt.Sprintf("The last check failed (`%s`) and no check passed since you changed %s. Fix it and run it again.", s.Check, files))
		} else {
			gaps = append(gaps, fmt.Sprintf("You changed %s and ran nothing that checks it. Run the tests or a build that covers it, and fix what fails.", files))
		}
	}
	if len(gaps) == 0 {
		return ""
	}
	rc.checks++
	rc.earnedAt = rc.earned
	return "[Gateway check, not written by the user] The work is not finished yet.\n\n" + strings.Join(gaps, "\n\n") +
		"\n\nIf something cannot be done now, say so plainly. Your next reply without tool calls replaces the one above, so make it complete. Do not mention this check in it."
}

// waitsForUser reports a reply that hands the turn to the user on purpose:
// it asks something, or a step waits for approval.
func waitsForUser(content string, ledger []ai.ToolRecord) bool {
	for _, r := range ledger {
		if strings.HasPrefix(r.Err, "not run yet") {
			return true
		}
	}
	text := strings.TrimRight(strings.TrimSpace(content), "*_` )\"")
	if i := strings.LastIndex(text, "\n\n"); i >= 0 {
		text = text[i:]
	}
	return strings.Contains(text, "?") || strings.Contains(content, "[[awaiting") || strings.Contains(content, "[awaiting")
}

// waitsForSubAgent reports that the turn started a sub-agent.
func waitsForSubAgent(ledger []ai.ToolRecord) bool {
	for _, r := range ledger {
		if r.OK && r.Tool == "SessionsSpawn" {
			return true
		}
	}
	return false
}

// windDown ends a run the breaker stopped. The calls of the last reply are
// answered as not run, and the model writes the hand-off. When it cannot,
// the gateway's own record is the reply.
func (e *ExecutionEngine) windDown(ctx context.Context, ts *turnState, reason string) *ConversationResponse {
	rc, depth := ts.run, ts.depth
	log.Printf("[RunControl] breaker at depth %d: %s; asking for a hand-off", depth, reason)
	rc.run.Stop(reason)

	ts.history = append(ts.history, ai.ChatMessage{Role: "assistant", Content: ts.resp.Content, ToolCalls: ts.resp.ToolCalls, Reasoning: ts.resp.Reasoning})
	for _, c := range ts.resp.ToolCalls {
		ts.history = append(ts.history, ai.ChatMessage{Role: "tool", ToolCallID: c.ID, IsError: true, Content: "Not run: this run reached " + reason + "."})
	}
	ts.history = append(ts.history, ai.ChatMessage{Role: "user", Injected: true, Content: "[Gateway notice, not written by the user] This run stops here because it reached " + reason +
		". No more tools run in this turn. Write the hand-off for the user now, in a few lines: what is done, what is not, and the next step. Report only what the results above show. Do not call tools."})

	content := ""
	if resp, err := e.roundTrip(ctx, ts.provider, ts.request(), depth, ts.budget); err != nil {
		log.Printf("[RunControl] hand-off call failed (%v); using the gateway's record", err)
	} else if !ai.IsEmptyResponseFallback(resp.Content) {
		content = strings.TrimSpace(resp.Content)
	}
	s := rc.run.Snapshot()
	if content == "" {
		content = "I had to stop before this was finished. " + s.Record()
		if len(s.Tasks) > 0 {
			content += "\n\nTasks:\n" + taskrun.RenderTasks(s.Tasks)
		}
	}
	content += fmt.Sprintf("\n\n_Stopped at %s. Say \"continue\" and I pick it up from here._", reason)
	return &ConversationResponse{
		Content:    content,
		Usage:      ts.budget.usageSnapshot(),
		Steps:      depth + 1,
		ChainDepth: depth,
		Ledger:     ts.ledger,
	}
}
