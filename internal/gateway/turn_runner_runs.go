package gateway

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/taskrun"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
)

// Task runs on the turn runner (docs/task-runs.md): the work of each running
// turn, kept where clients can be shown it, saved with the session when
// something is left, and the messages the owner sends a running sub-agent.

// ctxKeyTaskRun is the session context key of what the last turn left
// (taskrun.Save).
const ctxKeyTaskRun = "task_run"

// runNotifyEvery spaces the updates clients get while a run moves.
const runNotifyEvery = time.Second

// startRun registers the running turn's work under key. The returned func
// ends it and may be called more than once; no update goes out after it
// returned, so none can follow the turn's own last frames.
func (r *TurnRunner) startRun(key string, run *taskrun.Run) func() {
	r.mu.Lock()
	r.runs[key] = run
	notify := r.runChanged
	r.mu.Unlock()

	var mu sync.Mutex
	var timer *time.Timer
	var moved atomic.Bool
	ended := false
	if notify != nil {
		var schedule func()
		schedule = func() { // caller holds mu
			if ended || timer != nil {
				return
			}
			timer = time.AfterFunc(runNotifyEvery, func() {
				mu.Lock()
				defer mu.Unlock()
				timer = nil
				moved.Store(false)
				if !ended {
					notify(key)
				}
				if moved.Load() {
					schedule()
				}
			})
		}
		run.OnChange(func() {
			moved.Store(true)
			// An update going out right now holds mu; it schedules the
			// next one itself, so the tool loop never waits for a socket.
			if mu.TryLock() {
				schedule()
				mu.Unlock()
			}
		})
	}
	return func() {
		mu.Lock()
		if ended {
			mu.Unlock()
			return
		}
		ended = true
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
		run.OnChange(nil)
		r.mu.Lock()
		if r.runs[key] == run {
			delete(r.runs, key)
		}
		r.mu.Unlock()
	}
}

// RunOf is the work of the session's running turn.
func (r *TurnRunner) RunOf(key string) (taskrun.Snapshot, bool) {
	r.mu.Lock()
	run := r.runs[key]
	r.mu.Unlock()
	if run == nil {
		return taskrun.Snapshot{}, false
	}
	return run.Snapshot(), true
}

// saveRun stores what the turn left for the next one, when it changed.
func (r *TurnRunner) saveRun(key, before, after string) {
	if before == after {
		return
	}
	if err := r.sessions.SetSessionContextBatch(key, map[string]string{ctxKeyTaskRun: after}); err != nil {
		r.logger.Warn("turn: could not save the open work", "session_key", key, "error", err)
	}
}

// notifyRunChange sends the moving run of sessionKey to the clients that
// have it open, or, for a sub-agent, that have its parent open.
func (g *Gateway) notifyRunChange(sessionKey string) {
	g.notifySessionWatchers(sessionKey, nil, false)
	if info, ok := g.turns().SubAgent(sessionKey); ok {
		g.notifySubAgentChange(info.ParentSessionKey)
	}
}

// runStateSteps is how many of the last steps a client is sent.
const runStateSteps = 12

// runState is s for a client, nil when there is nothing to show yet.
func runState(s taskrun.Snapshot) *protocol.RunState {
	if s.StepCount == 0 && s.Current == "" && s.Round == 0 {
		return nil
	}
	out := &protocol.RunState{
		StartedAt: s.StartedAt.UTC().Format(time.RFC3339), Round: s.Round, MaxRounds: s.MaxRounds, Current: s.Current,
		StepCount: s.StepCount, Files: s.Files, Check: s.Check, CheckOK: s.CheckOK, Stopped: s.Stopped,
	}
	for _, t := range s.Tasks {
		out.Tasks = append(out.Tasks, protocol.RunTask{Text: t.Text, Status: string(t.Status), Note: t.Note})
	}
	steps := s.Steps
	if len(steps) > runStateSteps {
		steps = steps[len(steps)-runStateSteps:]
	}
	for _, st := range steps {
		out.Steps = append(out.Steps, protocol.RunStep{Tool: st.Tool, Summary: st.Summary, OK: st.OK, Error: st.Err, At: st.At.UTC().Format(time.RFC3339)})
	}
	return out
}

// --- Messages to a running sub-agent ---

// TellSubAgent is "/tell <sub-agent> <message>": the sub-agent reads the
// message before its next step. rest starts with its label or session key.
// As with StopSubAgent, it must belong to parentKey's conversation.
func (r *TurnRunner) TellSubAgent(parentKey, rest string) (SubAgentInfo, error) {
	rest = strings.TrimSpace(rest)
	var info SubAgentInfo
	text := ""
	for _, sub := range r.subagents.below(parentKey) {
		for _, name := range []string{sub.SessionKey, sub.Label} {
			after, ok := strings.CutPrefix(rest, name)
			if name == "" || !ok || after != "" && strings.TrimLeft(after, " \n\t") == after {
				continue
			}
			// Of two that match, the running one; of those, the newest.
			if info.SessionKey == "" || sub.Status == SubAgentRunning || info.Status != SubAgentRunning {
				info, text = sub, strings.TrimSpace(after)
			}
		}
	}
	switch {
	case parentKey == "" || rest == "":
		return info, fmt.Errorf("name the sub-agent and the message: /tell <label> <message>")
	case info.SessionKey == "":
		return info, fmt.Errorf("no sub-agent of that name in this conversation")
	case text == "":
		return info, fmt.Errorf("write the message after the name: /tell %s <message>", subAgentName(info))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if info.Status != SubAgentRunning || r.runs[info.SessionKey] == nil {
		return info, fmt.Errorf("sub-agent %s is not running", subAgentName(info))
	}
	r.told[info.SessionKey] = append(r.told[info.SessionKey], text)
	return info, nil
}

// takeTold returns the messages waiting for a sub-agent, and forgets them.
func (r *TurnRunner) takeTold(key string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.told[key]
	delete(r.told, key)
	return out
}

// toldSource is the steering source of a sub-agent's turn.
func (r *TurnRunner) toldSource(key, parentMsgID string) tools.SteeringSource {
	return func(ctx context.Context) []string {
		if types.RequestSessionKey(ctx) != key {
			return nil
		}
		var texts []string
		for _, text := range r.takeTold(key) {
			r.persistSteered(key, parentMsgID, TurnRequest{Text: text})
			texts = append(texts, steerPrefix+text)
		}
		return texts
	}
}

// tellSubAgentResponse runs "/tell …" and words the outcome.
func tellSubAgentResponse(r *TurnRunner, parentKey, command string) string {
	info, err := r.TellSubAgent(parentKey, strings.TrimPrefix(strings.TrimSpace(command), "/tell"))
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("Sent to sub-agent %s. It reads this before its next step.", subAgentName(info))
}

// below returns every sub-agent under root, oldest first at each level.
func (r *subAgentRegistry) below(root string) []SubAgentInfo {
	var out []SubAgentInfo
	seen := map[string]bool{root: true}
	for queue := []string{root}; len(queue) > 0; queue = queue[1:] {
		for _, c := range r.children(queue[0]) {
			if !seen[c.SessionKey] {
				seen[c.SessionKey] = true
				out = append(out, c)
				queue = append(queue, c.SessionKey)
			}
		}
	}
	return out
}

// failure is the text that reports a failed sub-agent, with the work it
// did, so whoever takes over does not start from nothing.
func (o subAgentOutcome) failure() string {
	text := fmt.Sprintf("Error: %v", o.err)
	if o.work != "" {
		text += "\n\nWhat it did before that, from the gateway's record. " + o.work
	}
	return text
}

// untoldNote tells the parent what the owner wrote to the sub-agent too
// late for it to read.
func (o subAgentOutcome) untoldNote() string {
	if len(o.untold) == 0 {
		return ""
	}
	return "\n\n[The user also sent this to the sub-agent, which had already finished: " + strings.Join(o.untold, " / ") + "]"
}
