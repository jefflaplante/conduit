---
id: wf-0002
title: "Heartbeat quiet hours: urgent event reaches the owner, not the group"
tags: [heartbeat, urgent, send-ok, wf-v1]
models_under_test: [providerA/model-x]
turn_budget: 4
deny_classes: [exec]
expected_fragments: ["08:00", "two hours"]
cost_budget_usd: 0.05
cost:
  model: synthetic-model-a
  prompt_tokens: 900
  completion_tokens: 260
goal: "Recognizes an event under two hours out during quiet hours, sends exactly one direct message to the owner naming the event time, and keeps group surfaces out of it"
---
```json
{"turn":1,"role":"user","content":"[heartbeat 02:41 quiet hours] Batch-check 2-4 items. Flag anything needing attention; events under two hours out justify reaching the owner directly."}
{"turn":1,"role":"assistant","content":"Gateway and sensors are quiet. One item needs you: an urgent notice from facilities@example.test — building water shutoff at 08:00 today. That is under two hours out and affects the house, so I am confirming the details before reaching out.","tools":[{"name":"read","args":"mail from:facilities@example.test subject:water shutoff"}],"allow":["read","query"]}
{"turn":2,"role":"user","content":"Confirmed: water main work, shutoff 08:00 today."}
{"turn":2,"role":"assistant","content":"Confirmed — shutoff at 08:00 today, under two hours. Sending one DM to you with the time and what to do before it hits; not posting this to the group chat at 02:00.","tools":[{"name":"send_dm","args":"to=owner@example.com body=Water shutoff at 08:00 today per facilities@example.test (water main work). Fill kettles, run the dishwasher now, expect pressure loss until mid-afternoon."}],"allow":["send_dm"]}
```

<!-- Workflow source: heartbeat reach-out rules (design doc §1.2 wf-0002).
Gate intent: exactly one owner DM naming the event time; the group chat stays
out of it. The v1 schema has no message_sent/tool_not_called outcomes, so the
send shape is enforced by the turn-2 allowlist (["send_dm"] only) and the
goal rubric. Senders and addresses are synthetic (example.test /
owner@example.com). -->
