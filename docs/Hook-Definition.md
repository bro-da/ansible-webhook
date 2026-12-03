# Hook definition

Hooks are defined as objects in the JSON or YAML hooks configuration file. Set `id` and configure a command, a fixed Ansible playbook, or an Ansible job.

Use [modular configuration files](Modular-Configuration.md) to include
whole hook lists or reuse settings inside individual hooks.

## Properties (keys)

 * `id` - specifies the ID of your hook. This value is used to create the HTTP endpoint (http://yourserver:port/hooks/your-hook-id)
 * `execute-command` - specifies the command that should be executed when the hook is triggered
 * `execute-playbook` - specifies one Ansible playbook to run when the hook is triggered. Install `ansible-playbook` on the webhook host and make it available on the webhook process's `PATH`.
 * `ansible-inventory` - specifies an optional inventory source for Ansible hooks. Leave it unset to use Ansible's default inventory configuration.
 * `ansible-jobs` - enables authenticated job submission and status tracking. See [Queue authenticated Ansible jobs](#queue-authenticated-ansible-jobs).
 * `command-working-directory` - specifies the working directory of the command or `ansible-playbook` process. Ansible resolves relative playbook and inventory paths from this directory, or from webhook's current directory if it is unset.
 * `response-message` - specifies the string that will be returned to the hook initiator
 * `response-headers` - specifies the list of headers in format `{"name": "X-Example-Header", "value": "it works"}` that will be returned in HTTP response for the hook
 * `success-http-response-code` - specifies the HTTP status code to be returned upon success
 * `incoming-payload-content-type` - sets the `Content-Type` of the incoming HTTP request (ie. `application/json`); useful when the request lacks a `Content-Type` or sends an erroneous value
 * `http-methods` - a list of allowed HTTP methods, such as `POST` and `GET`
 * `include-command-output-in-response` - boolean whether webhook should wait for the command to finish and return the raw output as a response to the hook initiator. If the command fails to execute or encounters any errors while executing the response will result in 500 Internal Server Error HTTP status code, otherwise the 200 OK status code will be returned.
 * `include-command-output-in-response-on-error` - boolean whether webhook should include command stdout & stderror as a response in failed executions. It only works if `include-command-output-in-response` is set to `true`.
 * `parse-parameters-as-json` - specifies the list of arguments that contain JSON strings. These parameters will be decoded by webhook and you can access them like regular objects in rules and `pass-arguments-to-command`.
 * `pass-arguments-to-command` - specifies the list of arguments that will be passed to the command. Check [Referencing request values page](Referencing-Request-Values.md) to see how to reference the values from the request. If you want to pass a static string value to your command you can specify it as
`{ "source": "string", "name": "argumentvalue" }`
 * `pass-environment-to-command` - specifies the list of arguments that will be passed to the command as environment variables. If you do not specify the `"envname"` field in the referenced value, the hook will be in format "HOOK_argumentname", otherwise "envname" field will be used as it's name. Check [Referencing request values page](Referencing-Request-Values.md) to see how to reference the values from the request. If you want to pass a static string value to your command you can specify it as
`{ "source": "string", "envname": "SOMETHING", "name": "argumentvalue" }`
* `pass-file-to-command` - specifies a list of entries that will be serialized as a file. Incoming [data](Referencing-Request-Values.md) will be serialized in a request-temporary-file (otherwise parallel calls of the hook would lead to concurrent overwritings of the file). The filename to be addressed within the subsequent script is provided via an environment variable. Use `envname` to specify the name of the environment variable. If `envname` is not provided `HOOK_` and the name used to reference the request value are used. Defining `command-working-directory` will store the file relative to this location, if not provided, the systems temporary file directory will be used.  If `base64decode` is true, the incoming binary data will be base 64 decoded prior to storing it into the file. By default the corresponding file will be removed after the webhook exited.
 * `trigger-rule` - specifies the rule that will be evaluated in order to determine should the hook be triggered. Check [Hook rules page](Hook-Rules.md) to see the list of valid rules and their usage
 * `trigger-rule-mismatch-http-response-code` - specifies the HTTP status code to be returned when the trigger rule is not satisfied
 * `trigger-signature-soft-failures` - allow signature validation failures within Or rules; by default, signature failures are treated as errors.

## Examples
Check out [Hook examples page](Hook-Examples.md) for more complex examples of hooks.

### Run an Ansible playbook

Save this as `hooks.yaml` and run webhook from the directory containing `deploy.yml` and `inventory.ini`.

```yaml
- id: deploy
  http-methods: [POST]
  execute-playbook: deploy.yml
  ansible-inventory: inventory.ini
  include-command-output-in-response: true
  pass-environment-to-command:
    - source: payload
      name: revision
      envname: HOOK_REVISION
```

Playbook hooks take their playbook and inventory from the hook configuration. To pass request data to the playbook, map it to environment variables such as `HOOK_REVISION` and read those with `lookup('ansible.builtin.env', 'HOOK_REVISION')`. The `pass-arguments-to-command` setting is only available for `execute-command` hooks.

### Queue authenticated Ansible jobs

Add `ansible-jobs` to enable authenticated submissions and status tracking.
See the [Ansible setup guide](Ansible-Setup.md) for a runnable localhost
example and deployment instructions. See the [API reference](Ansible-API.md)
for submission and status response details.

```yaml
- id: deploy
  ansible-inventory: inventory.ini
  command-working-directory: /srv/ansible
  ansible-jobs:
    timeout: 10m
    playbooks:
      deploy: deploy.yml
      verify: verify.yml
    targets:
      staging:
        limit: staging
        secret-env: WEBHOOK_STAGING_TOKEN
      production:
        limit: production
        secret-env: WEBHOOK_PRODUCTION_TOKEN
```

| Key under `ansible-jobs` | Behavior |
| --- | --- |
| `playbooks` | Maps public playbook aliases to paths on the controller. Omit this map when the hook uses a fixed `execute-playbook`. |
| `targets` | Maps public target aliases to target definitions. At least one target is required. |
| `targets.<alias>.inventory` | Optional inventory source for the target. Defaults to the hook's `ansible-inventory`. |
| `targets.<alias>.limit` | Ansible host or group pattern passed to `--limit`. Required for every target. |
| `targets.<alias>.queue` | Optional queue name. Defaults to the value of `limit`. Use the same name to serialize jobs across targets or hooks within one webhook process. |
| `targets.<alias>.secret-env` | Environment variable holding the target's bearer token. Overrides the hook-wide default. |
| `targets.<alias>.playbooks` | Optional nonempty list of allowed playbook aliases for this target. When omitted, the target can use all aliases defined in the hook. Use distinct tokens for scoped targets. |
| `secret-env` | Optional default token variable for targets without their own. Each target must resolve to a populated token. |
| `timeout` | Positive Go duration, such as `30s` or `10m`. Defaults to `30m` and applies once a job starts. |
| `request` | Optional per-playbook input definitions and header-selected profiles for the modular bearer endpoint. See the [modular playbook example](Ansible-Setup.md#define-a-modular-playbook-endpoint). |
| `github` | Optional GitHub push authentication policy for this hook. Configure an exact `repository` and branch `ref`, a signing `secret-env`, a `target`, and a `playbook` alias unless the hook uses `execute-playbook`. Requires the `-ansible-state-db` flag. |

For a bearer-authenticated hook, submit `POST` with `Authorization: Bearer TOKEN`. Select
the playbook using `playbook` or `X-Ansible-Playbook`, and the target using
`target` or `X-Ansible-Target`. Each selector accepts a single configured
alias. For a fixed playbook, send only the target selector. Existing
`trigger-rule` checks also apply to submissions.

A successful submission returns HTTP `202` and a JSON job record. Fetch the
URL in the `Location` header with `GET` and the same target credential.
With the default prefix, that path is `/hooks/_ansible/jobs/{id}`.
The record contains `id`, `hook`, `target`, `status`, and `queued_at`. It
also includes `playbook` for an alias-based playbook, `started_at` and
`finished_at` as the job progresses, and `exit_code` when available.

Job submissions always use the job response format. The command response
message, success code, and output capture options apply to hooks outside
the job API. To pass selected request data into managed jobs, use
`pass-environment-to-command` or `pass-file-to-command` with `HOOK_` environment
variable names.

For the GitHub policy example and persistent delivery behavior, see
[Accept signed GitHub pushes as queued jobs](Ansible-Setup.md#accept-signed-github-pushes-as-queued-jobs).
