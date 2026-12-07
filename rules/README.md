# Event rules

These three files describe the MQTT event pipeline's rules: what each rule
matches and the constants it uses. They are the written contract for
`internal/mqttevents` (see `docs/pipeline-consolidation.md`).

The gateway does not load them. The Go engine carries the same rules in
code, configured through the `mqtt.events` section of the gateway config.
`scripts/test-event-rules.py` reads these files and checks the rule
semantics against them, so a change to a rule is made in both places: here
and in the engine.
