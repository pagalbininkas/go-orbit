# Connecting Orbit to Pulse

Orbit uses one Pulse client for two jobs:

- **Publishing** its own events (`evt.orbit.<entity>.<action>.<id>`, catalog in [`contracts/events.md`](../contracts/events.md)) from
  the outbox.
- **Consuming** other systems' events with rules ([`contracts/pulse.md`](../contracts/pulse.md)), one durable consumer per distinct
  rule subject.

Both share a single connection.

## 1. Create the client in pulsed

Create a client for Orbit, for example with id `orbit`. Give it these grants:

| Grant | Subject | Name | Why |
|---|---|---|---|
| `publish` | `evt.orbit.>` | | Orbit's own events |
| `durable` | each rule subject, e.g. `evt.github.pr.>` | `orbit-rules-<hash>` | one durable consumer per subject |

The durable name is derived from the subject: `orbit-rules-` plus the first 12 hex characters of the SHA-256 of
the filter text. Rules with the same subject share it. You do not need to compute it yourself, because Orbit
shows it:

- as `durable_name` on every rule (`get-pulse-rule`);
- per consumer in `GET /api/v1/pulse/status` (`consumers[].durable_name`, next to `filter`).

Grant `durable` with exactly that subject and that name. Pulsed names the consumer `<client id>_<name>`. The
creds must carry the client id tag (`pulse-client:<id>`) that pulsed issues, because durable consumers need it.

When the grant is missing, the subscription is refused or times out. The rule keeps its settings, and status
shows the consumer with `running: false` and an `error` such as "timed out: check the client's grants (a missing grant shows up as a timeout) …"
or "Pulse denied the request: check the client's grants …". Orbit retries every reconcile, every 30 s and right after a rule changes, so adding the grant in pulsed
is enough to fix it.

When you change a rule's subject, grant the new subject and its new durable name. Orbit deletes the durable it
no longer needs, and you can then drop the old grant.

## 2. Configure Orbit

```yaml
events:
  pulse:
    enabled: true
    url: tls://pulse.example.net:4222
    creds_file: /run/secrets/orbit.creds   # never logged or returned
    ca_file: ""                            # optional CA bundle
    source: orbit                          # event source and connection name
    poll_interval: 2s                      # how often the publisher checks the outbox
    max_attempts: 20                       # publish attempts before an event is marked failed
    retention: 168h                        # how long published outbox rows are kept
    include_body: false                    # true: item events carry body_md (the bus stores payloads in plain form)
    log_keep: 1000                         # inbound event log rows kept
    log_payload_bytes: 16384               # payload bytes kept per log row (0 keeps none)
```

The same keys are available as environment variables (`ORBIT_EVENTS_PULSE_URL`, `ORBIT_EVENTS_PULSE_CREDS_FILE`,
`ORBIT_EVENTS_PULSE_INCLUDE_BODY`, …). All keys: [configuration.md](configuration.md#events).

## 3. Check it

`GET /api/v1/pulse/status` (or the `get_pulse_status` MCP tool) shows these fields:

- `state`: `connected` or `not_connected`.
- `server`: the host only.
- `last_error`: redacted, with no paths, creds or subjects of the JetStream API.
- each consumer's lag (`pending`, `ack_pending`).
- the outbox counts.

`GET /api/v1/integrations/status` reports Pulse as connected when the connection is up and the last outbox drain
succeeded.

Orbit fails closed. When Pulse is disabled, or the creds or connection are missing, no events are consumed. You
can still write and dry-run rules: `POST /api/v1/pulse/rules/dry-run` with a pasted event shows what a rule would
do before any event arrives.

`/readyz` on the management listener includes a `pulse` check, `degraded` while the last publish failed
([install.md](install.md#readyz)). A Pulse outage does not stop Orbit: events wait in the outbox and are published in
commit order when the connection returns. The metrics are
`orbit_events_published_total{outcome}`, `orbit_events_pending` and `orbit_events_failed`.

## 4. Write rules

The **Pulse** screen in the web UI (permission `automations.manage`) has the connection status, the rule list, a
rule editor and the live event log.

- The editor checks every expression as you type and marks an error at its position.
- **Dry run** tries the draft against a pasted event, or one picked from the log, and shows whether the subject
  matches, the result of `when`, each field's value and the item that would be created. Nothing is saved.
- The event log lists what your rules received, newest first, with the outcome: `matched`, `skipped`, `error` or
  `duplicate`.

![The Pulse rule editor: a subject filter, a when condition marked Compiles, the Create item action, and a dry run panel with an event that reports Would create an item](../../site/public/screenshots/pulse-rule.png "A rule draft with a dry run on a pasted event")

Rules can also be managed by an assistant (`create_pulse_rule`, `dry_run_pulse_rule`, …) and with Terraform
(`orbit_pulse_rule`, [terraform.md](terraform.md)). The rule shape, the expression language and worked examples are
in [`contracts/pulse.md`](../contracts/pulse.md).

Rules belong to the user who created them. Items are created as that user and land in their Inbox with
`source: pulse`.

## Notes

- Rules never subscribe to `evt.orbit.>`, so Orbit cannot loop on its own events.
- An expression is limited to 100 ms, a bounded number of steps and a memory budget. One that runs out is logged as
  `error` for that event. A rule is not disabled automatically after repeated errors: watch the event log.
- Consumers start with *only new* events when they are first created. Events published before a rule existed are
  not replayed. A consumer that already exists resumes where it stopped.
- Redelivered events are recognised by their id and logged as `duplicate`. This works for as long as the log row
  is kept (`log_keep`). For update rules that are not idempotent, keep enough rows to cover the bus's redelivery
  window.
