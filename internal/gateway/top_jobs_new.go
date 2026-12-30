package gateway

import (
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"conduit/internal/channels/telegram"
	"conduit/internal/principal"
	"conduit/internal/scheduler"
	"conduit/internal/top"
)

// New jobs from `conduit top`: turns of the agent, or commands in the
// system's crontab. Only the owner gets here (the control socket or an owner
// token), so a command needs no approval and passes no Bash policy; the
// agent's own way, the Cron tool, keeps both.

const topUpcoming = 5

var newJobID = regexp.MustCompile(`^[0-9a-f]{8}$`)

// jobTargets are the chats a new job may answer to, the likeliest first:
// where the present jobs do, then the owner's paired chats.
func (g *Gateway) jobTargets(ed jobEditor) []string {
	uses := map[string]int{}
	var out []string
	for _, s := range ed.States() {
		if t := s.Target; t != "" && s.Type == scheduler.JobTypeGo {
			if uses[t]++; uses[t] == 1 {
				out = append(out, t)
			}
		}
	}
	sort.Slice(out, func(i, k int) bool {
		if uses[out[i]] != uses[out[k]] {
			return uses[out[i]] > uses[out[k]]
		}
		return out[i] < out[k]
	})
	if g.sessions == nil || g.sessions.DB() == nil {
		return out
	}
	chats, err := telegram.PrincipalUserIDs(g.sessions.DB(), principal.Owner.ID)
	if err != nil {
		g.logger.Warn("the owner's chats could not be read for a new job", "component", "top", "error", err)
	}
	for _, id := range chats {
		if uses[id] == 0 && uses["telegram:"+id] == 0 {
			out = append(out, id)
		}
	}
	return out
}

// checkSchedule reads the schedule in req for job, nil for a new one.
func (g *Gateway) checkSchedule(job *scheduler.Job, req top.JobRequest, now time.Time) (top.Job, error) {
	text := ""
	if req.Schedule != nil {
		text = strings.TrimSpace(*req.Schedule)
	}
	if utf8.RuneCountInString(text) > 200 {
		return top.Job{}, jobRefused("the schedule is longer than 200 characters")
	}
	j := scheduler.Job{Type: scheduler.JobTypeGo}
	switch req.Kind {
	case "", top.JobPrompt:
	case top.JobShell:
		j.Type = scheduler.JobTypeSystem
	default:
		return top.Job{}, jobRefused("a new job is a prompt or a shell command")
	}
	var err error
	if job == nil {
		j.Schedule, j.OneShot, err = scheduler.NewSchedule(text, j.Type, now)
	} else {
		j.ID, j.Type, j.OneShot = job.ID, job.Type, job.OneShot
		j.Schedule, err = scheduler.ParseWords(text, job, now)
	}
	if err == nil && job == nil && j.Type == scheduler.JobTypeSystem {
		err = scheduler.CheckCrontabJob(&j)
	}
	if err != nil {
		return top.Job{}, jobRefused("%v", err)
	}
	v := top.Job{ID: j.ID, Schedule: j.Schedule, When: j.Words(), Edit: j.EditText(now), Once: j.OneShot}
	day := now.Add(24 * time.Hour)
	for at := j.NextAfter(now); !at.IsZero(); at = j.NextAfter(at) {
		more := at.Before(day) && v.PerDay < top.MaxPerDay
		if more {
			v.PerDay++
		}
		if len(v.Upcoming) < topUpcoming {
			v.Upcoming = append(v.Upcoming, at)
		} else if !more {
			break
		}
		if j.OneShot {
			break
		}
	}
	if len(v.Upcoming) == 0 {
		return top.Job{}, jobRefused("that schedule never comes up")
	}
	v.Next = &v.Upcoming[0]
	return v, nil
}

func (g *Gateway) createTopJob(ed jobEditor, req top.JobRequest, now time.Time, by string) (top.Job, error) {
	if !newJobID.MatchString(req.ID) {
		return top.Job{}, jobRefused("a new job needs an id of 8 hex digits")
	}
	get := func(s *string) string {
		if s == nil {
			return ""
		}
		return strings.TrimSpace(*s)
	}
	name, prompt, model, target := get(req.Name), get(req.Prompt), get(req.Model), get(req.Target)
	kind := scheduler.JobTypeGo
	shell := req.Kind == top.JobShell
	if shell {
		kind = scheduler.JobTypeSystem
	}
	for _, s := range ed.States() {
		if s.ID != req.ID {
			continue
		}
		if s.Type == kind && s.Name == name && s.Command == prompt { // asked again: the first answer was lost
			return g.topJob(s, now, true), nil
		}
		return top.Job{}, jobRefused("this job was created already, before your last changes: close the form and change it in the list")
	}
	switch {
	case name == "":
		return top.Job{}, jobRefused("a job needs a name")
	case utf8.RuneCountInString(name) > topMaxJobName:
		return top.Job{}, jobRefused("the name is longer than %d characters", topMaxJobName)
	case shell && prompt == "":
		return top.Job{}, jobRefused("a cron script needs a command")
	case shell && (model != "" || target != ""):
		return top.Job{}, jobRefused("a cron script has no model, and its output goes to no chat")
	case prompt == "":
		return top.Job{}, jobRefused("a job needs a prompt: what the agent is to do")
	case utf8.RuneCountInString(prompt) > topMaxPrompt:
		return top.Job{}, jobRefused("the prompt is longer than %d characters", topMaxPrompt)
	case utf8.RuneCountInString(model) > topMaxModel:
		return top.Job{}, jobRefused("the model is longer than %d characters", topMaxModel)
	}
	if err := g.checkJobModel(model); err != nil {
		return top.Job{}, err
	}
	if target != "" {
		known := false
		for _, t := range g.jobTargets(ed) {
			known = known || t == target
		}
		if !known {
			return top.Job{}, jobRefused("replies cannot be sent there: choose one of the known chats, or none")
		}
	}
	sched, err := g.checkSchedule(nil, req, now)
	if err != nil {
		return top.Job{}, err
	}
	job := &scheduler.Job{ID: req.ID, Name: name, Schedule: sched.Schedule, Type: kind, Command: prompt,
		Model: model, Target: target, Enabled: true, OneShot: sched.Once}
	if shell {
		if err := scheduler.CheckCrontabJob(job); err != nil {
			return top.Job{}, jobRefused("%v", err)
		}
	}
	if err := g.scheduler.AddJob(job); err != nil {
		return top.Job{}, jobRefused("%v", err)
	}
	g.logger.Info("scheduled job created from conduit top", "component", "top", "job_id", req.ID, "type", kind, "once", sched.Once, "by", by)
	for _, s := range ed.States() {
		if s.ID == req.ID {
			return g.topJob(s, now, true), nil
		}
	}
	return top.Job{}, scheduler.ErrNoJob
}
