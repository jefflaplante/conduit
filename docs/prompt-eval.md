# Measuring the system prompt and the tool schemas

`conduit eval prompt` answers three questions about a change to the prompt or
a schema: what is sent now, does the model do the right thing more often, and
is it faster. (`conduit eval run` scores conversations with a two-line system
message and no tools, so a prompt change cannot move it.)

## Compare two versions

In the repository, on a machine whose config has the model:

```bash
conduit eval prompt capture --ref main --out before.json   # builds main, then captures it
conduit eval prompt capture --out after.json               # this binary
conduit eval prompt diff before.json after.json            # sizes, tools, parameters; free
conduit --config ~/path/config.json eval prompt run before.json after.json \
    --model provider/model --out run.json
```

`run` asks 63 cases 5 times with each capture: 630 conversations of one to ten
model calls. Start with `--trials 1 --speed-rounds 1` to see what that costs
and how long it takes on your model. `--only efficiency,delegate` picks
categories or cases. Ctrl-C reports on what has finished. `eval prompt report
run.json before.json after.json` prints the report again.

After a new version is installed, compare real traffic around that moment. This
reads the LLM call log and calls no model:

```bash
conduit --config ~/path/config.json eval prompt calls --split 2026-01-31T09:00:00-08:00
```

## What is measured

**Capture.** The build runs in a throwaway directory with its own home, data
directory and config, and a fake model as its only provider. One chat message
is sent as a client with a screen would, and the request the model receives is
saved: system prompt, the text put around the user's message, tools. Because
the binary is a black box, any version that has the WebSocket protocol can be
captured. The time, the date and the model name become placeholders.

**Plugins.** A capture loads nine invented plugins with some 200 tools
(`internal/prompteval/plugins/synthetic.yaml`), as many as a well-used install
has, because choosing among 200 tools is a different task from choosing among
30. Several overlap on purpose: water, weight and medication each fit two
plugins. The cases in `plugins.yaml` ask for them; captures without the tools
skip those cases. `--plugins none` leaves plugins out, and `--plugins DIR`
loads your own from their manifests, without running them. Their text is
longer than the synthetic set's, so measure sizes with those:

```bash
mkdir manifests && acme conduit manifest > manifests/acme.json   # each plugin
conduit eval prompt capture --plugins manifests --out mine.json
```

`--on-demand` captures the same plugins with `on_demand` set. The run then
answers `describe` and checks calls the way the gateway does, with this
build's code.

**Cases** (`internal/prompteval/cases/*.yaml`). Each is a message, scripted
tool results and what a good turn looks like: which calls must or must not be
made, with which arguments, in how many model calls, and what the reply must
or must not say. No tool is ever run. Every call is checked against the
capture's own schema; an invalid one is counted and answered with the error.
The turn runs at a fixed time, Tuesday 2026-03-10 15:20 UTC.

**Speed.** Six fixed turns, a minute apart, in a conversation that already holds
about 20,000 tokens, the same for both captures. It reports the tokens the
provider served from its prefix cache, the tokens it had to read anew and the
time to the first text. That time includes any thinking, which varies from run
to run; the token counts do not.

## Reading the report

- The range is a 95% bootstrap over cases and trials. "Clear" means it excludes
  zero. "Not clear" means no difference was shown, not that there is none: 55
  cases find a large change in the pass rate, not one of a few points. For a
  smaller one add cases first; more trials of the same cases help less.
- Eight measures at 95% give a false "clear" now and then. Trust one that
  repeats, and look at the listed cases.
- Cases state outcomes, not prompt wording, but somebody chose them. If one
  expects something you do not want, change the case.
- Provider errors are left out of all rates and counted separately.
- "Seconds in model calls" is taken with several conversations in flight. Use
  the speed table for latency.
- `calls` compares different conversations. It shows whether caching and speed
  moved, not whether answers got better.

## Limits

- By default the workspace and tool list are synthetic. `--workspace DIR` and
  `--from-config` use your own `.md` files, agent section and enabled tools.
  Such a capture, and a run made with it, holds private text: both files are
  written readable by you only and must not be committed.
- Skills, MQTT, Home and other tools that need a service are not in a capture.
- A manifest from a private plugin makes a private capture: do not commit it.
- Between tool calls the model gets its own thinking back, as in the gateway.
  Runs made before that change are not comparable with later ones.
- The gateway's own help during a turn (claim check, retry of empty replies,
  stall watchdog) is not simulated, so this measures the prompt and the schemas
  alone.

## Adding a case

Add it to the file of its category, and a good turn to
`internal/prompteval/testdata/ideal.yaml`. The tests then prove that the case
can be passed, that a reply of "Done!" fails it, and that the good turn's calls
are valid in this build.

```yaml
- id: read-a-note
  why: optional, for the reader
  user: What does notes/alpha.md say about the deadline?
  world:                       # the first match answers; args is a pattern over the JSON
    - {tool: "Read|Bash", args: "alpha", result: "Deadline: May 1"}
  expect:
    calls: [{tool: "Read|Bash", args: "alpha"}]
    reply: ["may 1"]           # patterns, any case
```

`requires: [tool, …]` skips the case for captures without those tools;
`history` gives earlier messages; `world` entries take `error: true` and
`once: true`, and `after: {tool, args}` to apply only once such a call was made; `expect` also has `no_calls`, `forbid`, `once`, `max_rounds`,
`reply_not` and `max_chars`.
