# Task runs

A turn that takes many steps (reading code, changing it, testing it) is a
run. Conduit keeps track of it so the agent finishes the job, does not waste
steps, and leaves something useful behind when it is stopped. This covers the
owner's turns and their sub-agents. A household member's turn has only its
plain limits.

## The task list

For a job of three or more steps the agent writes its steps with the `Tasks`
tool and marks each one as it ends. Conduit holds the list, not the model:

- clients show it while the run works;
- the agent is shown it again every 10 rounds;
- open tasks carry over to the next turn, until they are done or four turns
  pass without touching them.

`Tasks` is enabled whenever `Bash` or `Edit` is.

## Finishing

When the agent gives its final reply, Conduit looks at what it left:

- tasks that are still open;
- code files changed with no test or build passed since.

Then the reply goes back once, naming what is missing. It goes back again, at
most three times in all, only if something was finished in between. A reply
that asks the user something or waits for an approval is accepted as it is, and
so is a plain "this could not be done". A turn that started a sub-agent may end
with open tasks, since the sub-agent's answer starts a turn that still has the
list, but code it changed itself must be checked.

A check is a command such as `go test`, `make`, `npm test`, `pytest` or
`swift build`. Output that says it failed counts as a failure even when a
pipe hid the exit status. Files changed by a shell command are not seen.

## Economy

- The same read again with the same result is answered with a pointer to the
  first one. Asking once more returns the full result.
- The same call failing the same way twice says so.
- Three rounds in a row that bring nothing new: the agent is told. Ten: the
  run stops.
- At three quarters of the step limit the agent is told how much is left.
- `thinking.step_budget_tokens` (CONFIG.md) gives routine steps less
  thinking. Off by default.

## Limits

The limits are a circuit breaker.

| Limit | Start | At most |
|---|---|---|
| Rounds of tool calls | `max_tool_chains` (25) | 4 times that |
| Time | 10 minutes, then two extensions of 10 | 6 extensions |
| Sub-agent, in all | 30 minutes, or what the agent asked for | the same |

Each step beyond the start needs work finished since the last one: a task
done, a file changed, or a check passed after a change.

When a limit trips, the agent gets one last call without tools to write a
hand-off: what is done, what is not, the next step. If the model cannot, the
gateway's own record is the reply. "continue" picks the work up.

## When a run is cut off

After an error, `/stop` or a restart there is no reply, so Conduit saves what
the run did: the last calls, the files changed and the last check. The next
turn is shown this once, with the open task list. A failed sub-agent's parent
gets the same record.

## Watching and steering

`session_info` carries the run and each sub-agent's (docs/rich-client.md,
"The run in progress"). A message sent while a run works is read before its
next step. `/tell <sub-agent> <message>` does the same for a sub-agent,
`/stop <sub-agent>` stops one, and `/stop` stops everything.
