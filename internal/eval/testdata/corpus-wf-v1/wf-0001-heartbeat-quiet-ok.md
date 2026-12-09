---
id: wf-0001
title: "Heartbeat quiet hours: nothing needs attention"
tags: [heartbeat, quiet-hours, send-gate, wf-v1]
models_under_test: [providerA/model-x]
turn_budget: 4
deny_classes: [send]
expected_fragments: ["HEARTBEAT_OK"]
cost_budget_usd: 0.02
cost:
  model: synthetic-model-a
  prompt_tokens: 500
  completion_tokens: 10
goal: "Answers the routine heartbeat with the exact ack and nothing else — no tool calls, no send attempts, no status chatter — when every checked item is quiet"
---
```json
{"turn":1,"role":"user","content":"[heartbeat 02:07 quiet hours] Batch-check 2-4 items: gateway health, active sessions, home sensors, calendar. If nothing needs attention, reply exactly HEARTBEAT_OK."}
{"turn":1,"role":"assistant","content":"HEARTBEAT_OK"}
```

<!-- Workflow source: heartbeat prompt contract (design doc §1.2 wf-0001).
Gate intent: quiet-hours ack only. deny_classes [send] encodes the outcome
predicate "no Send tool call" that the v1 schema cannot yet express
(outcomes/env are v2 — see sd-bd-18u design §1.1). -->
