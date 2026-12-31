// Package top gathers what `conduit top` shows (docs/top.md): the machine,
// the gateway process and what it started, the turns and model calls that
// run, and the self-hosted model servers behind them.
//
// A Collector lives in the gateway. It samples a few cheap figures all the
// time, for the history, and the rest only while somebody looks. The
// screen (internal/topui), GET /api/top, the control socket and the Aegis
// plugin all read the same Snapshot. Standard library and internal/activity
// only.
package top

import (
	"time"

	"conduit/internal/activity"
)

// Snapshot is everything at one moment. Zero numbers that are listed as
// "0 = unknown" are shown as unknown, never as nought.
type Snapshot struct {
	Time    time.Time `json:"time"`
	Gateway Gateway   `json:"gateway"`
	Host    Host      `json:"host"`
	Process Process   `json:"process"`
	LLM     LLM       `json:"llm"`
	// Turns are in flight, oldest first; Finished ended, newest first.
	Turns    []Turn                `json:"turns"`
	Finished []Turn                `json:"finished"`
	Procs    []Proc                `json:"procs"`
	Models   []activity.ModelStats `json:"models"`
	// Slots are the providers' concurrency limits.
	Slots     []Slots    `json:"slots,omitempty"`
	Servers   []Server   `json:"servers,omitempty"`
	Plugins   []Plugin   `json:"plugins"`
	Services  []Service  `json:"services"`
	Databases []Database `json:"databases,omitempty"`
	// Jobs are the owner's scheduled jobs, the soonest first; JobModels
	// what a job's model may be set to by name.
	Jobs      []Job    `json:"jobs"`
	JobModels []string `json:"job_models,omitempty"`
	// Failures are what went wrong with them, the open ones first.
	Failures []JobFailure `json:"job_failures,omitempty"`
	History  History      `json:"history"`
}

// Gateway is the running gateway.
type Gateway struct {
	Version       string `json:"version"`
	PID           int    `json:"pid"`
	UptimeSeconds int64  `json:"uptime_seconds"`
	Draining      bool   `json:"draining,omitempty"`
	Clients       int    `json:"clients"`
}

// Host is the machine. Supported is false where it cannot be read (only
// Linux can); the numbers are then 0.
type Host struct {
	Supported      bool    `json:"supported"`
	CPUs           int     `json:"cpus"`
	CPUPercent     float64 `json:"cpu_percent"` // of all CPUs together
	Load1          float64 `json:"load1"`
	Load5          float64 `json:"load5"`
	Load15         float64 `json:"load15"`
	MemTotalBytes  uint64  `json:"mem_total_bytes"`
	MemUsedBytes   uint64  `json:"mem_used_bytes"`
	DiskTotalBytes uint64  `json:"disk_total_bytes"`
	DiskUsedBytes  uint64  `json:"disk_used_bytes"`
}

// Process is the gateway process and, summed, its children.
type Process struct {
	// CPUPercent counts one full CPU as 100, as top does. RSSBytes is
	// resident memory (0 = unknown), HeapBytes the live Go heap inside it.
	CPUPercent       float64 `json:"cpu_percent"`
	RSSBytes         uint64  `json:"rss_bytes"`
	Threads          int     `json:"threads"`
	OpenFiles        int     `json:"open_files"`
	HeapBytes        uint64  `json:"heap_bytes"`
	HeapSysBytes     uint64  `json:"heap_sys_bytes"`
	Goroutines       int     `json:"goroutines"`
	GCPauseSeconds   float64 `json:"gc_pause_p95_seconds"`
	GCPerMinute      float64 `json:"gc_per_minute"`
	Children         int     `json:"children"`
	ChildRSSBytes    uint64  `json:"child_rss_bytes"`
	ChildCPUPercent  float64 `json:"child_cpu_percent"`
	PeakRSSBytes     uint64  `json:"peak_rss_bytes"` // of the gateway, over the last day
	OpenFilesAllowed int     `json:"open_files_allowed,omitempty"`
}

// LLM sums the model calls.
type LLM struct {
	// TokensPerSecond is the output of every call running now, Peak the
	// best ten seconds of the last hour. Estimated says that part of it
	// is worked out from bytes received.
	TokensPerSecond float64 `json:"tokens_per_second"`
	Estimated       bool    `json:"estimated,omitempty"`
	Peak            float64 `json:"peak_tokens_per_second"`
	Active          int     `json:"active"`
	Waiting         int     `json:"waiting"`
	// SlotLimit adds up the limits that exist; 0 = none.
	SlotLimit int `json:"slot_limit"`
	SlotsUsed int `json:"slots_used"`
	// The last hour. Speeds and times are 0 when unknown.
	Calls        int     `json:"calls"`
	Errors       int     `json:"errors"`
	PromptTokens int     `json:"prompt_tokens"`
	CachedTokens int     `json:"cached_tokens"`
	OutputTokens int     `json:"output_tokens"`
	CostUSD      float64 `json:"cost_usd"`
	ReplySpeed   float64 `json:"reply_tokens_per_second"`
	FirstP50     float64 `json:"first_token_p50_seconds"`
	FirstP95     float64 `json:"first_token_p95_seconds"`
}

// CacheShare is the part of the last hour's input that came from a prompt
// cache, 0 to 1; false when there was no input.
func (l LLM) CacheShare() (float64, bool) {
	total := l.PromptTokens + l.CachedTokens
	if total == 0 {
		return 0, false
	}
	return float64(l.CachedTokens) / float64(total), true
}

// Turn states.
const (
	StateQueued  = "queued"  // behind the session's running turn
	StateWaiting = "waiting" // for a provider slot
	StateReading = "reading" // the model reads the prompt
	StateWriting = "writing"
	StateTool    = "tool"
	StateBusy    = "busy" // between those
	StateDone    = "done"
	StateStopped = "stopped"
	StateFailed  = "failed"
)

// Turn is one turn.
type Turn struct {
	ID      string `json:"id"`
	Session string `json:"session"`
	// Name is what a person calls the session; Kind is app, chat, tui,
	// cron, sub, wake or other.
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Parent is the session that started this sub-agent.
	Parent string `json:"parent,omitempty"`
	// Private is another household member's turn: no request, no steps.
	Private bool   `json:"private,omitempty"`
	Request string `json:"request,omitempty"`

	State     string    `json:"state"`
	StartedAt time.Time `json:"started_at"`
	Seconds   float64   `json:"seconds"`
	// Tool is the oldest running tool; Call the running model call.
	Tool string             `json:"tool,omitempty"`
	Call *activity.CallView `json:"call,omitempty"`

	Stats activity.TurnStats `json:"stats"`
	// ContextTokens is the prompt size of the session's latest call,
	// ContextWindow the model's limit; 0 = unknown.
	ContextTokens int             `json:"context_tokens,omitempty"`
	ContextWindow int             `json:"context_window,omitempty"`
	Steps         []activity.Step `json:"steps,omitempty"`
}

// Proc is the gateway or a process it started.
type Proc struct {
	PID  int `json:"pid"`
	PPID int `json:"ppid"`
	// Depth is the distance from the gateway (0).
	Depth int `json:"depth"`
	// Owner is "gateway", "Bash", "plugin <name>" or "" when unknown;
	// Session the turn's session it runs for.
	Owner      string  `json:"owner,omitempty"`
	Session    string  `json:"session,omitempty"`
	SessionTag string  `json:"session_name,omitempty"`
	TurnID     string  `json:"turn_id,omitempty"`
	CPUPercent float64 `json:"cpu_percent"`
	RSSBytes   uint64  `json:"rss_bytes"`
	Threads    int     `json:"threads"`
	OpenFiles  int     `json:"open_files"`
	Seconds    float64 `json:"seconds"` // CPU time used
	Age        float64 `json:"age_seconds"`
	Command    string  `json:"command"`
}

// Slots is one concurrency pool.
type Slots struct {
	Provider string `json:"provider"`
	Model    string `json:"model,omitempty"`
	Used     int    `json:"used"`
	Limit    int    `json:"limit"`
	Waiting  int    `json:"waiting"`
}

// Server is a self-hosted model server (oMLX).
type Server struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Version string `json:"version,omitempty"`
	// Error says why nothing is known, Limited that the key opens the
	// totals and the models in memory, not the requests.
	Error   string `json:"error,omitempty"`
	Limited bool   `json:"limited,omitempty"`

	MemoryUsedBytes uint64          `json:"memory_used_bytes"`
	MemoryMaxBytes  uint64          `json:"memory_max_bytes"`
	Pressure        string          `json:"pressure,omitempty"`
	Active          int             `json:"active"`
	Waiting         int             `json:"waiting"`
	Models          []ServerModel   `json:"models,omitempty"`
	Requests        []ServerRequest `json:"requests,omitempty"`
	Age             float64         `json:"age_seconds"`
}

// ServerModel is a model in the server's memory.
type ServerModel struct {
	ID        string `json:"id"`
	SizeBytes uint64 `json:"size_bytes"`
	Loading   bool   `json:"loading,omitempty"`
	Pinned    bool   `json:"pinned,omitempty"`
	// UnloadSeconds is when it leaves memory if nobody asks for it, 0 =
	// not known or never.
	UnloadSeconds float64 `json:"unload_seconds,omitempty"`
}

// ServerRequest is one request on the server, ours or somebody else's.
type ServerRequest struct {
	ID    string `json:"id"`
	Model string `json:"model"`
	// Stage is waiting, reading or writing.
	Stage   string  `json:"stage"`
	Done    int     `json:"done"`  // prompt tokens read, or tokens written
	Total   int     `json:"total"` // of the prompt, or the output limit; 0 = unknown
	Speed   float64 `json:"tokens_per_second"`
	Seconds float64 `json:"seconds"`
	// Session is set when the request is one of this gateway's.
	Session string `json:"session,omitempty"`
	Name    string `json:"name,omitempty"`
	Private bool   `json:"private,omitempty"`
}

// Plugin is one configured plugin.
type Plugin struct {
	Name    string            `json:"name"`
	Version string            `json:"version,omitempty"`
	State   string            `json:"state"` // ok, warn, disabled, error
	Detail  string            `json:"detail,omitempty"`
	Tools   int               `json:"tools"`
	Tiles   int               `json:"tiles"`
	Every   int               `json:"tick_seconds,omitempty"`
	Running bool              `json:"running,omitempty"`
	Runs    activity.RunStats `json:"runs"`
	Health
}

// Service is one part of the gateway with its health.
type Service struct {
	Name   string `json:"name"`
	State  string `json:"state"` // ok, warn, crit, off
	Detail string `json:"detail,omitempty"`
	Health
}

// Database is one database file.
type Database struct {
	Name     string `json:"name"`
	Bytes    int64  `json:"bytes"`
	WALBytes int64  `json:"wal_bytes"`
}

// History is the figures over time, the last value being now.
type History struct {
	Tokens Track `json:"tokens_per_second"`
	CPU    Track `json:"host_cpu_percent"`
	Memory Track `json:"rss_bytes"`
}

// Track is one figure: Live a second apart, Hour thirty seconds apart, Day
// fifteen minutes apart.
type Track struct {
	Live []float64 `json:"live"`
	Hour []float64 `json:"hour"`
	Day  []float64 `json:"day"`
}

// Lengths and steps of a Track's lists.
const (
	LivePoints = 120
	HourPoints = 120
	HourStep   = 30 * time.Second
	DayPoints  = 96
	DayStep    = 15 * time.Minute
)

// Job is one scheduled job (docs/top.md, "Cron jobs").
type Job struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Kind is one of the Job kinds below. Scheduler and UsesModel say the
	// same in two answers: who starts it, and whether Conduit runs a model
	// for it (what a script calls by itself is not known).
	Kind      string `json:"kind"`
	Scheduler string `json:"scheduler"`
	UsesModel bool   `json:"uses_model"`
	// Schedule is the expression, When the same in words, Edit what a
	// field to change it starts with.
	Schedule string `json:"schedule"`
	When     string `json:"when"`
	Edit     string `json:"edit"`
	// Prompt is the prompt or command; in a snapshot only its start, and
	// Clipped says so.
	Prompt  string `json:"prompt"`
	Clipped bool   `json:"clipped,omitempty"`
	// Model is empty for the default.
	Model    string     `json:"model,omitempty"`
	Target   string     `json:"target,omitempty"`
	Enabled  bool       `json:"enabled"`
	Once     bool       `json:"once,omitempty"`
	Running  bool       `json:"running,omitempty"`
	Next     *time.Time `json:"next_run,omitempty"`
	Last     *time.Time `json:"last_run,omitempty"`
	Seconds  float64    `json:"last_seconds,omitempty"` // of the last finished run
	Runs     int        `json:"runs"`
	Failures int        `json:"failures,omitempty"` // in a row
	Error    string     `json:"error,omitempty"`    // of the last run
	// Unreported: nobody tells the gateway of this script's runs, so there
	// is no count and no last run.
	Unreported bool `json:"unreported,omitempty"`
	// Fixed are the things that cannot be changed or done here: name,
	// schedule, model, prompt, run, stop. Note says who else has a say.
	Fixed []string `json:"fixed,omitempty"`
	Note  string   `json:"note,omitempty"`
	// Targets are where a new job's replies may go; Upcoming are the next
	// runs of a checked schedule and PerDay how many come in 24 hours,
	// counted up to MaxPerDay.
	Targets  []string    `json:"targets,omitempty"`
	Upcoming []time.Time `json:"upcoming,omitempty"`
	PerDay   int         `json:"per_day,omitempty"`
	// Rev names this state of the job: a change is refused when it is
	// not the present one.
	Rev string `json:"rev"`
}

// The kinds of a job, and who schedules them.
const (
	JobPrompt  = "prompt"  // a turn of the agent
	JobBuiltin = "builtin" // Conduit's own code, no model
	JobShell   = "shell"   // a command in the system's crontab

	ByConduit = "conduit"
	ByCrontab = "crontab"
)

// SetKind sets the kind and what follows from it.
func (j *Job) SetKind(kind string) {
	j.Kind, j.Scheduler, j.UsesModel = kind, ByConduit, kind == JobPrompt
	if kind == JobShell {
		j.Scheduler = ByCrontab
	}
}

// MaxPerDay is where counting a schedule's runs ends.
const MaxPerDay = 1441

// Can reports whether a field or action (Fixed's words) is open.
func (j Job) Can(what string) bool {
	for _, f := range j.Fixed {
		if f == what {
			return false
		}
	}
	return true
}

// What a JobRequest asks for.
const (
	JobGet    = "get" // the whole job, prompt included
	JobRun    = "run"
	JobStop   = "stop" // the run in progress
	JobPause  = "pause"
	JobResume = "resume"
	JobSet    = "set"
	JobRemove = "remove"
	// JobNew gives what a new job starts with, JobCheck reads a schedule
	// (for the job ID, or a new one) and changes nothing, JobCreate makes
	// the job under an ID the caller picks: 8 hex digits, so that asking
	// twice makes one job.
	JobNew    = "new"
	JobCheck  = "check"
	JobCreate = "create"
)

// JobRequest asks for one thing about one job. Schedule is in words or an
// expression; nil fields stay as they are.
type JobRequest struct {
	ID       string  `json:"id"`
	Action   string  `json:"action"`
	Rev      string  `json:"rev,omitempty"`
	Name     *string `json:"name,omitempty"`
	Schedule *string `json:"schedule,omitempty"`
	Model    *string `json:"model,omitempty"`
	Prompt   *string `json:"prompt,omitempty"`
	Kind     string  `json:"kind,omitempty"`   // of a new job: JobPrompt, the default, or JobShell
	Target   *string `json:"target,omitempty"` // of a new job: one of its Targets, or ""
}

// File is one of the workspace's core markdown files, the ones the agent's
// prompt is built from (docs/top.md, "Core files").
type File struct {
	Name string `json:"name"`
	// Use says who reads it and when.
	Use     string     `json:"use,omitempty"`
	Size    int64      `json:"size"`
	Changed *time.Time `json:"changed,omitempty"`
	Missing bool       `json:"missing,omitempty"`
	// Problem is why it cannot be read or changed here.
	Problem string `json:"problem,omitempty"`
	// Text and Rev come with a read and a save: Rev names this text, and
	// is empty when the file does not exist.
	Text string `json:"text,omitempty"`
	Rev  string `json:"rev,omitempty"`
	// Conflict: nothing was saved, the file is not at the Rev the change
	// was made from; Rev is what it is at now.
	Conflict bool `json:"conflict,omitempty"`
}

// MaxFileBytes is the longest core file that is read or saved here.
const MaxFileBytes = 512 << 10

// What a FileRequest and an AIRequest ask for.
const (
	EditList   = "list"
	EditGet    = "get"
	EditSave   = "save"
	EditNew    = "new"    // an AIRequest, a SkillRequest: the empty form
	EditRemove = "remove" // an AIRequest, a SkillRequest
)

// FileRequest asks for one thing about the core files. A save names the Rev
// of the text it was made from.
type FileRequest struct {
	Action string `json:"action"`
	Name   string `json:"name,omitempty"`
	Text   string `json:"text,omitempty"`
	Rev    string `json:"rev,omitempty"`
}

// The kinds of an AIEntry.
const (
	AIProvider = "provider"
	AIAlias    = "alias"
)

// AIEntry is a model provider or a model alias (docs/top.md, "Providers and
// aliases").
type AIEntry struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Type is the provider's, Model its model or what the alias stands for.
	Type    string `json:"type,omitempty"`
	Model   string `json:"model,omitempty"`
	Address string `json:"address,omitempty"`
	// Key is the reference to the credential, or a word for it; never the
	// credential.
	Key     string `json:"key,omitempty"`
	Limit   int    `json:"limit,omitempty"`
	Default bool   `json:"default,omitempty"`
	Off     bool   `json:"off,omitempty"` // no call is sent to it
	// BuiltIn: an alias Conduit brings itself.
	BuiltIn bool `json:"built_in,omitempty"`
	// Pending: the running gateway does not work with this yet, a restart
	// brings it.
	Pending bool `json:"pending,omitempty"`
	// Problem is what is wrong with it.
	Problem string    `json:"problem,omitempty"`
	Fields  []AIField `json:"fields,omitempty"` // with get, new and save
	Rev     string    `json:"rev,omitempty"`
	// Note says what a save did, or what to know before one.
	Note string `json:"note,omitempty"`
}

// AIField is one line of the form for an entry.
type AIField struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Value string `json:"value"`
	Hint  string `json:"hint,omitempty"`
	// Choices are what the arrow keys go through; Only: nothing else may
	// be put in.
	Choices []string `json:"choices,omitempty"`
	Only    bool     `json:"only,omitempty"`
	Fixed   bool     `json:"fixed,omitempty"`
}

// AIRequest asks for one thing about the providers and aliases. Values are
// the changed fields by key, all of them for a new entry (New).
type AIRequest struct {
	Action string            `json:"action"`
	Kind   string            `json:"kind,omitempty"`
	Name   string            `json:"name,omitempty"`
	New    bool              `json:"new,omitempty"`
	Rev    string            `json:"rev,omitempty"`
	Values map[string]string `json:"values,omitempty"`
}
