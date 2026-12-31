package topui

import (
	"math"
	"time"

	"conduit/internal/activity"
	"conduit/internal/top"
)

var sampleNow = time.Date(2027, 1, 1, 18, 42, 7, 0, time.UTC)

const mib = 1 << 20

// sample is an invented gateway in the middle of its work.
func sample() top.Snapshot {
	glm := func(c activity.CallView) *activity.CallView { return &c }
	stats := func(calls, prompt, cached, out int) activity.TurnStats {
		return activity.TurnStats{Calls: calls, PromptTokens: prompt, CachedTokens: cached, OutputTokens: out, Provider: "studio", Model: "GLM-Flash"}
	}
	at := func(sec float64) time.Time { return sampleNow.Add(-time.Duration(sec * float64(time.Second))) }
	s := top.Snapshot{
		Time:    sampleNow,
		Gateway: top.Gateway{Version: "v0.48.0", PID: 2817, UptimeSeconds: 3*86400 + 4*3600 + 12*60, Clients: 5},
		Host: top.Host{Supported: true, CPUs: 8, CPUPercent: 23.1, Load1: .84, Load5: .71, Load15: .66,
			MemTotalBytes: 156 * gib / 10, MemUsedBytes: 59 * gib / 10, DiskTotalBytes: 234 * gib, DiskUsedBytes: 61 * gib},
		Process: top.Process{CPUPercent: 6.2, RSSBytes: 214 * mib, Threads: 19, OpenFiles: 143, HeapBytes: 96 * mib, HeapSysBytes: 141 * mib, Goroutines: 412,
			GCPauseSeconds: .0004, GCPerMinute: 11, Children: 4, ChildRSSBytes: 77 * mib, ChildCPUPercent: 15.5, PeakRSSBytes: 219 * mib, OpenFilesAllowed: 1024},
		LLM: top.LLM{TokensPerSecond: 102, Peak: 148, Active: 4, Waiting: 1, SlotLimit: 4, SlotsUsed: 4, Calls: 218, Errors: 2, PromptTokens: 530_000, CachedTokens: 5_350_000,
			OutputTokens: 86_000, ReplySpeed: 43.7, FirstP50: .9, FirstP95: 4.1},
		Turns: []top.Turn{
			{ID: "t1", Session: "s1", Name: "Main", Kind: "app", Request: "Compare the two backup plans and pick one", State: top.StateWriting, StartedAt: at(19), Seconds: 19,
				Stats: stats(1, 3100, 35000, 148), ContextTokens: 38100, ContextWindow: 200000, Call: glm(activity.CallView{Stage: activity.StageWriting, OutputTokens: 464, TokensPerSecond: 41.8, Measured: true, Seconds: 11.1}),
				Steps: []activity.Step{{Kind: "call", Name: "GLM-Flash", Seconds: 3.4, OutputTokens: 148, TokensPerSecond: 43.1}, {Kind: "tool", Name: "Read", Seconds: .1}, {Kind: "tool", Name: "SessionsSpawn", Failed: true, Seconds: .05}}},
			{ID: "t2", Session: "s2", Parent: "s1", Name: "release-notes", Kind: "sub", Request: "Collect merged changes since the last tag", State: top.StateWriting, StartedAt: at(15), Seconds: 15,
				Stats: stats(0, 0, 0, 0), ContextTokens: 61400, ContextWindow: 200000, Call: glm(activity.CallView{Stage: activity.StageWriting, OutputTokens: 434, TokensPerSecond: 36.2, Seconds: 15})},
			{ID: "t3", Session: "s3", Name: "Telegram", Kind: "chat", Request: "What did the porch camera see today?", State: top.StateReading, StartedAt: at(19), Seconds: 19,
				Stats: stats(0, 0, 0, 0), ContextWindow: 200000, Call: glm(activity.CallView{Stage: activity.StageReading, PromptDone: 23800, PromptTotal: 38400, PromptTokensPerSecond: 1240, Measured: true})},
			{ID: "t4", Session: "s4", Name: "(member)", Private: true, Kind: "app", State: top.StateWriting, StartedAt: at(8), Seconds: 8,
				Stats: stats(0, 0, 0, 0), ContextTokens: 12700, ContextWindow: 200000, Call: glm(activity.CallView{Stage: activity.StageWriting, Thinking: true, OutputTokens: 188, TokensPerSecond: 24, Measured: true})},
			{ID: "t5", Session: "s5", Name: "system-tile", Kind: "cron", Request: "Refresh the system tile", State: top.StateTool, Tool: "Bash", StartedAt: at(7), Seconds: 7,
				Stats: stats(1, 2000, 20000, 96), ContextTokens: 22000, ContextWindow: 200000},
			{ID: "t6", Session: "s6", Name: "Garden plan", Kind: "app", Request: "Add the raised beds to the plan", State: top.StateWaiting, StartedAt: at(3), Seconds: 3, Stats: stats(0, 0, 0, 0)},
			{ID: "t7", Session: "s1", Name: "Main", Kind: "app", Request: "And how much space does it need?", State: top.StateQueued, StartedAt: at(1), Seconds: 1},
		},
		Finished: []top.Turn{
			{ID: "f1", Session: "s1", Name: "Main", Kind: "app", Request: "How large are the nightly backups?", State: top.StateDone, Seconds: 31, StartedAt: at(90), ContextTokens: 36900, ContextWindow: 200000,
				Stats: activity.TurnStats{Calls: 2, PromptTokens: 36900, OutputTokens: 1120, TokensPerSecond: 43.9, Provider: "studio", Model: "GLM-Flash"}},
			{ID: "f2", Session: "s3", Name: "Telegram", Kind: "chat", Request: "Summarise the week 日本語 ✅ and then some more words to cut", State: top.StateFailed, Seconds: 120, StartedAt: at(300),
				Stats: activity.TurnStats{Provider: "acme", Model: "big-model"}},
		},
		Procs: []top.Proc{
			{PID: 2817, Owner: "gateway", CPUPercent: 6.2, RSSBytes: 214 * mib, Threads: 19, OpenFiles: 143, Seconds: 6728, Age: 273000, Command: "conduit server --config config.json"},
			{PID: 48211, PPID: 2817, Depth: 1, Owner: "Bash", Session: "s5", SessionTag: "system-tile", TurnID: "t5", CPUPercent: .1, RSSBytes: 2 * mib, Threads: 1, OpenFiles: 4, Seconds: 0, Command: "sh -c ./bin/system-report --json"},
			{PID: 48212, PPID: 48211, Depth: 2, Owner: "Bash", Session: "s5", SessionTag: "system-tile", TurnID: "t5", CPUPercent: 11.3, RSSBytes: 36 * mib, Threads: 9, OpenFiles: 12, Seconds: 7, Command: "system-report --json"},
			{PID: 48230, PPID: 2817, Depth: 1, Owner: "plugin music", CPUPercent: 3.1, RSSBytes: 21 * mib, Threads: 8, OpenFiles: 9, Command: "music conduit call tick"},
			{PID: 48231, PPID: 2817, Depth: 1, Owner: "plugin health", CPUPercent: 1, RSSBytes: 18 * mib, Threads: 7, OpenFiles: 8, Command: "health conduit view today"},
		},
		Models: []activity.ModelStats{
			{Provider: "studio", Model: "GLM-Flash", Active: 4, Waiting: 1, Calls: 164, PromptTokens: 400_000, CachedTokens: 4_800_000, OutputTokens: 71_000, LiveTokensPerSecond: 102, TokensPerSecond: 43.7, PromptTokensPerSecond: 1240, FirstTokenP50: .9, FirstTokenP95: 4.1},
			{Provider: "studio", Model: "Small-9B", Calls: 48, PromptTokens: 75_000, CachedTokens: 395_000, OutputTokens: 11_000, TokensPerSecond: 87.9, PromptTokensPerSecond: 3910, FirstTokenP50: .3},
			{Provider: "acme", Model: "big-model", Calls: 6, Errors: 2, PromptTokens: 61_000, CachedTokens: 149_000, OutputTokens: 4000, TokensPerSecond: 38.2, FirstTokenP50: 2.4},
		},
		Slots: []top.Slots{{Provider: "studio", Used: 4, Limit: 4, Waiting: 1}, {Provider: "acme", Limit: 5}},
		Servers: []top.Server{{Name: "studio", Kind: "oMLX", Version: "0.8.9", MemoryUsedBytes: 712 * gib / 10, MemoryMaxBytes: 96 * gib, Active: 4,
			Models: []top.ServerModel{{ID: "GLM-Flash", SizeBytes: 589 * gib / 10, Pinned: true}, {ID: "Small-9B", SizeBytes: 98 * gib / 10, UnloadSeconds: 720}},
			Requests: []top.ServerRequest{
				{ID: "7f31aa", Stage: top.StateWriting, Done: 464, Total: 4096, Speed: 41.8, Seconds: 11, Session: "s1", Name: "Main"},
				{ID: "7f35cc", Stage: top.StateReading, Done: 23800, Total: 38400, Speed: 1240, Seconds: 19, Session: "s3", Name: "Telegram"},
				{ID: "7f36dd", Stage: top.StateWriting, Done: 188, Speed: 24, Seconds: 8, Session: "s4", Name: "(member)", Private: true},
				{ID: "9900ee", Stage: top.StateWaiting, Total: 900, Seconds: 1},
			}}},
		Plugins: []top.Plugin{
			{Name: "health", Version: "0.9.0", State: "ok", Tools: 14, Tiles: 6, Runs: activity.RunStats{Runs: 210, LastAt: at(4), LastSeconds: .2, SlowSeconds: .4}},
			{Name: "music", Version: "1.2.0", State: "ok", Tools: 9, Tiles: 3, Every: 30, Running: true, Runs: activity.RunStats{Runs: 1440, Errors: 3, LastAt: at(1), LastSeconds: .3, SlowSeconds: 1.1}},
			{Name: "old", State: "disabled"},
			{Name: "radar", State: "error", Detail: "the manifest is not JSON", Health: top.Health{Since: ptr(at(7200)),
				Facts:    []top.Fact{{Name: "Program", Text: "/opt/acme/radar conduit"}, {Name: "Time limit", Text: "30s for one call"}, {Name: "Env", Text: "RADAR_KEY (names only)"}},
				Problems: []top.Problem{{State: "crit", Text: "It did not load: the manifest is not JSON", Do: "`conduit plugins describe radar` runs the same check in a shell."}},
				Fixes:    []top.Fix{{ID: "reload", Label: "Load the plugins again", Helps: true}, {ID: "disable", Label: "Switch it off", Ask: "Its tools, tiles and timer stop until you switch it on again. This writes the config file."}},
				Last:     &top.FixResult{Label: "Load the plugins again", State: top.FixFailed, Text: "3 loaded, 1 not: radar: the manifest is not JSON", At: at(60)}}},
		},
		Services: []top.Service{
			{Name: "telegram", State: "ok", Detail: "online"}, {Name: "scheduler", State: "ok", Detail: "14 jobs, next mail-triage at 18:43:00"},
			{Name: "home", State: "warn", Detail: "no device list yet", Health: top.Health{Since: ptr(at(400)),
				Facts: []top.Fact{{Name: "Entities", Text: "41, 39 available, 22 controllable"}, {Name: "Over MQTT", Text: "last message 3s ago"}},
				Problems: []top.Problem{{State: "warn", Text: "no zigbee2mqtt device list yet",
					Do: "zigbee2mqtt keeps its list on the broker: is it running, and is home.zigbee2mqtt.base_topic its topic?"}},
				Fixes:   []top.Fix{{ID: "mqtt", Label: "Connect to the MQTT broker again", Helps: true, Ask: "It is connected now. Messages of the next moment are missed; the retained ones come again."}},
				Changes: []top.Change{{At: at(90000), State: "ok", Detail: "41 entities"}}}},
			{Name: "search", State: "ok", Detail: "by words", Health: top.Health{Fixes: []top.Fix{{ID: "reindex", Label: "Bring the index up to date"}}}},
		},
		Databases: []top.Database{{Name: "gateway.db", Bytes: 412 * mib, WALBytes: 31 * mib / 10}, {Name: "search.db", Bytes: 188 * mib, WALBytes: 400 << 10}, {Name: "brain.db", Bytes: 24 * mib}},
	}
	in := func(d time.Duration) *time.Time { t := sampleNow.Add(d).Truncate(time.Minute); return &t }
	s.JobModels = []string{"acme/big-model", "fast", "studio/GLM-Flash"}
	s.Jobs = []top.Job{
		{ID: "system-tile", Name: "system-tile", Kind: "prompt", Schedule: "0 */15 * * * *", When: "every 15 min", Edit: "every 15 min", Prompt: "Refresh the system tile", Enabled: true, Running: true,
			Next: in(3 * time.Minute), Last: in(-12 * time.Minute), Seconds: 21, Runs: 1440, Rev: "r1"},
		{ID: "job-a", Name: "Job A", Kind: "prompt", Schedule: "0 0 7 * * *", When: "daily 7:00", Edit: "daily 7:00", Prompt: "Collect the news of the day and write a", Clipped: true, Model: "fast", Target: "123456789", Enabled: true,
			Next: in(12*time.Hour + 18*time.Minute), Last: in(-11 * time.Hour), Seconds: 94, Runs: 61, Failures: 2, Error: "AI execution failed: the model server did not answer", Rev: "r2"},
		{ID: "agent_heartbeat_main", Name: "Heartbeat", Kind: "prompt", Schedule: "0 */30 * * * *", When: "every 30 min", Edit: "every 30 min", Prompt: "Read HEARTBEAT.md", Enabled: true,
			Next: in(18 * time.Minute), Last: in(-12 * time.Minute), Seconds: 6, Runs: 900, Fixed: []string{"name", "prompt"}, Note: "The config sets this job (agent_heartbeat): a change here lasts until the gateway restarts, and a removed job is back then.", Rev: "r3"},
		{ID: "copy", Name: "Copy to Acme", Kind: "shell", Unreported: true, Schedule: "30 3 * * 0", When: "sun 3:30", Edit: "sun 3:30", Prompt: "/opt/acme/copy --all", Enabled: true, Next: in(32*time.Hour + 48*time.Minute),
			Fixed: []string{"prompt", "model", "run", "stop"}, Note: "The system's cron runs this command, not Conduit.", Rev: "r4"},
		{ID: "once", Name: "Call Rex", Kind: "prompt", Schedule: "0 0 9 4 3 *", When: "once, Mar 4 9:00", Edit: "0 9 4 3 *", Prompt: "Remind me to call Rex", Enabled: true, Once: true, Next: in(62 * 24 * time.Hour), Rev: "r5"},
		{ID: "old", Name: "Old report", Kind: "prompt", Schedule: "0 0 18 * * 1-5", When: "weekdays 18:00", Edit: "weekdays 18:00", Prompt: "Write the report", Last: in(-90 * 24 * time.Hour), Seconds: 40, Runs: 12, Rev: "r6"},
		{ID: "rem", Name: "REM", Kind: "builtin", Schedule: "0 0 3 * * *", When: "daily 3:00", Edit: "daily 3:00", Prompt: "Run the REM cycle", Enabled: true, Next: in(32*time.Hour + 18*time.Minute), Last: in(-16 * time.Hour), Seconds: 8, Runs: 40,
			Fixed: []string{"prompt", "model", "stop"}, Note: "Tidies the brain at night, without a model.", Rev: "r7"},
	}
	for i := range s.Jobs {
		s.Jobs[i].SetKind(s.Jobs[i].Kind)
	}
	fr := func(h float64, sec float64, e string) top.FailedRun {
		return top.FailedRun{At: sampleNow.Add(-time.Duration(h * float64(time.Hour))), Seconds: sec, Error: e}
	}
	s.Failures = []top.JobFailure{
		{ID: "0a11b2c3", JobID: "job-a", Name: "Job A", Kind: "prompt", Cause: "network", Error: "AI execution failed: dial tcp 192.0.2.10:8000: connect: connection refused", Hint: "A server could not be reached or broke off. Look whether it runs (Models, Services), then retry.",
			First: *in(-35 * time.Hour), Last: *in(-11 * time.Hour), Count: 2, State: "open", Changed: *in(-35 * time.Hour), Rev: "f1",
			Runs: []top.FailedRun{fr(11, 94, "AI execution failed: dial tcp 192.0.2.10:8000: connect: connection refused"), fr(35, 3, "AI execution failed: dial tcp 192.0.2.10:8000: connect: connection refused")}},
		{ID: "0b11b2c3", JobID: "once-2", Name: "Water the plants", Kind: "prompt", Cause: "limit", Error: "AI execution failed: 429 too many requests", First: *in(-50 * time.Hour), Last: *in(-50 * time.Hour), Count: 1, State: "open", Changed: *in(-50 * time.Hour), Job: "gone", Rev: "f2"},
		{ID: "0c11b2c3", JobID: "copy", Name: "Copy to Acme", Kind: "shell", Cause: "exit", Error: "exit status 1: rsync: mkdir failed: No space left on device (28)", First: *in(-15 * 24 * time.Hour), Last: *in(-24 * time.Hour), Count: 3, State: "seen", Changed: *in(-20 * time.Hour),
			Note: "Bigger disk ordered", NoRetry: "The system's cron starts this script; it runs again when it comes up.", Rev: "f3"},
		{ID: "0d11b2c3", JobID: "rem", Name: "REM", Kind: "builtin", Cause: "interrupted", Error: "the gateway stopped", First: *in(-80 * time.Hour), Last: *in(-80 * time.Hour), Count: 1, State: "resolved", By: "run", Changed: *in(-56 * time.Hour), Reopened: 1, Rev: "f4"},
	}
	wave := func(n int, base, amp float64) []float64 {
		out := make([]float64, n)
		for i := range out {
			out[i] = math.Max(base+amp*math.Sin(float64(i)/5), 0)
		}
		return out
	}
	s.History = top.History{
		Tokens: top.Track{Live: wave(top.LivePoints, 80, 25), Hour: wave(top.HourPoints, 40, 60), Day: wave(top.DayPoints, 20, 30)},
		CPU:    top.Track{Live: wave(top.LivePoints, 20, 5), Hour: wave(top.HourPoints, 20, 5), Day: wave(top.DayPoints, 20, 5)},
		Memory: top.Track{Live: wave(top.LivePoints, 214*mib, mib), Hour: wave(top.HourPoints, 214*mib, mib), Day: wave(top.DayPoints, 180*mib, 30*mib)},
	}
	return s
}

func ptr[T any](v T) *T { return &v }
