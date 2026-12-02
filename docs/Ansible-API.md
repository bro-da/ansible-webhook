# Ansible webhook API

## Choose a hook mode

Paths below use the default prefix, `/hooks`. Set `-urlprefix` to change
the prefix on both submission and status URLs.

| Mode | Submission endpoint | Authentication and selection | Result |
| --- | --- | --- | --- |
| Fixed playbook | `/hooks/{id}` | Configure `execute-playbook` and use `trigger-rule` to authenticate or filter requests. Use `http-methods: [POST]` for webhooks. | By default, execution starts in the background and the endpoint returns its configured response. Output capture makes the request wait for the playbook. |
| Bearer job | `POST /hooks/{id}` | Use the selected target's bearer token. Choose `playbook` and `target` by query parameter or with their corresponding Ansible headers. A fixed playbook job requires only the target selector. | Job record and status URL. |
| Modular bearer job | `POST /hooks/_ansible/run/{id}` with optional path input segments | Use the target's bearer token and the playbook, target, and profile headers. Supply declared playbook inputs in the JSON body and URL path. | Job record and status URL. |
| Signed GitHub job | `POST /hooks/{id}` | The GitHub signature authenticates a JSON push. Webhook uses the configured repository, branch, playbook, and target. SQLite is required. | Job record and status URL. Retries can return the existing job. |

The [hook reference](Hook-Definition.md) lists configuration keys.
The [setup guide](Ansible-Setup.md) includes runnable examples.

## Headers and inputs

| Header | Use |
| --- | --- |
| `Authorization: Bearer TOKEN` | Required for bearer job submission and for polling any job. Use the selected target's token. For signed GitHub jobs, use the configured target token to poll. |
| `X-Ansible-Playbook` | Selects a configured playbook alias. The basic bearer endpoint also accepts `?playbook=…`. |
| `X-Ansible-Target` | Selects a configured target alias. The basic bearer endpoint also accepts `?target=…`. |
| `X-Ansible-Profile` | Selects a configured execution profile on the modular endpoint. |
| `Content-Type: application/json` | Use for signed GitHub pushes and modular requests with a body. |
| `X-Hub-Signature-256`, `X-GitHub-Event`, `X-GitHub-Delivery` | Sent by GitHub for signed push jobs. The signature covers the exact request body. |

Supply each selector once. The modular endpoint accepts its selectors
through headers and rejects query parameters. Profile options,
inventory paths, host limits, and credentials come from the server
configuration.

The modular endpoint takes a single JSON object and merges it with the
path values in each playbook's configured `path-inputs` order. You can
declare optional or required strings, 64-bit integers, numbers,
booleans, arrays, and objects. Path inputs are mandatory strings and
have to be supplied in the URL. A pattern on a string input can
restrict its value. Use anchors to match the whole string.

Webhook writes the merged input object to a private controller-side
JSON file. The playbook can read it through `HOOK_INPUTS_FILE`. For
other hook modes, configure `pass-environment-to-command` or
`pass-file-to-command` to map selected request values. Managed
mappings use `HOOK_` environment variable names.

[Modular endpoint example](Ansible-Setup.md#define-a-modular-playbook-endpoint) · [Request value reference](Referencing-Request-Values.md)

## Job lifecycle

New jobs return HTTP `202`. The `Location` header points to
`/hooks/_ansible/jobs/{id}`. Fetch that path using `GET` and the
same target credential. The endpoint returns a JSON job record with
`Cache-Control: no-store`.

```json
{
  "id": "d1438a9c76c947b3b97e4e67d6aa39a2",
  "hook": "automation",
  "playbook": "deploy",
  "profile": "preview",
  "target": "staging",
  "status": "succeeded",
  "queued_at": "2026-12-02T08:00:00Z",
  "started_at": "2026-12-02T08:00:02Z",
  "finished_at": "2026-12-02T08:00:04Z",
  "exit_code": 0
}
```

The record always includes `id`, `hook`, `target`, `status`, and
`queued_at`. Aliased jobs include `playbook`. Modular jobs include
`profile`. Start and finish timestamps appear as the job progresses.
The exit code appears when available.

| State | Meaning |
| --- | --- |
| `queued` | Accepted and waiting for its target queue. |
| `running` | Claimed by a worker. The execution timeout starts here. |
| `succeeded` | Ansible exited successfully. |
| `failed` | Ansible returned an error or could not start. |
| `timed-out` | The run exceeded its timeout. Remote work can depend on the connection and task. |
| `interrupted` | SQLite recorded an unfinished run that cannot resume safely. Review the deployment before rerunning it. |

With `-ansible-state-db`, webhook commits a new job before replying
with `202` and resumes waiting jobs after a restart. A signed GitHub
retry returns the existing job with HTTP `200`, even if the same
signed body arrives under another delivery ID. A fresh bearer
submission queues another job. See [queue and restart behavior](Ansible-Setup.md#queues-timeouts-and-logs).

## HTTP errors

| Status | Common cause |
| --- | --- |
| `400` | Missing or unknown selector, repeated header, malformed modular input, or invalid GitHub delivery ID. |
| `401` | Missing or invalid bearer token or GitHub signature. |
| `403` | The chosen playbook or profile is outside the target's scope, or the signed event fails the configured repository or branch policy. A trigger rule can also reject a delivery. |
| `404` | The hook or job ID is unknown. In-memory records can also expire or disappear after restart. |
| `405` | The job endpoint expects POST to submit or GET to poll. |
| `409` | A previously accepted GitHub delivery ID arrived with different signed content. |
| `413` | The managed request body exceeds 1 MiB. |
| `415` | A signed GitHub or modular request supplied an unsupported content type. |
| `503` | The in-memory queue is full, SQLite could not accept a job, or job status is temporarily unavailable. |

A successful status lookup can return HTTP `200` for a failed or
interrupted job. Use the JSON `status` to decide what happened.
