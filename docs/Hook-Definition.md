# Hook definition

Hooks are defined as objects in the JSON or YAML hooks configuration file. Set `id` and configure a command, a fixed Ansible playbook, or an Ansible job.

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

Add `ansible-jobs` to enable the job API for a hook. Use a `playbooks` map for
request-selected playbooks, or set `execute-playbook` on the hook to use one
fixed playbook. Each target specifies an Ansible `--limit` pattern and the
name of an environment variable containing its bearer token.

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

Set the named variables in the webhook service environment before loading
the configuration. Use different tokens to grant access to individual targets.
A `secret-env` under `ansible-jobs` supplies the default for targets that omit
it. Existing `trigger-rule` checks still apply to submissions. For remote
requests, use HTTPS to protect bearer tokens in transit.

Submit a job using `POST`. Choose each alias using either a query parameter
(`playbook` or `target`) or its corresponding header
(`X-Ansible-Playbook` or `X-Ansible-Target`). Send each selector once.
For a fixed `execute-playbook`, send only the target selector.

```sh
curl -i -X POST 'https://webhook.example.com/hooks/deploy?playbook=deploy&target=staging' \
  -H "Authorization: Bearer $WEBHOOK_STAGING_TOKEN"
```

The response is HTTP 202 with a job ID, status, and a `Location` header. Send
a GET request to that location with the same bearer token.

```sh
curl 'https://webhook.example.com/hooks/_ansible/jobs/JOB_ID' \
  -H "Authorization: Bearer $WEBHOOK_STAGING_TOKEN"
```

The job moves from `queued` to `running`, then to `succeeded`, `failed`, or
`timed-out`. Status includes timestamps and an exit code when available.
Queue entries run in submission order per queue within a webhook process.
The target's `limit` is its queue name by default. Set the same explicit
`queue` on targets that should serialize together across hooks, including
targets whose inventory patterns overlap.

The timeout starts when Ansible starts running and defaults to 30 minutes.
On Unix, webhook terminates the local Ansible process group when the timeout
expires. Tasks already running on remote hosts depend on Ansible and the
remote connection for cancellation. Job and queue state is kept in memory
and resets on service restart. The server keeps up to 128 job records, expires
finished records after one hour, and evicts the oldest finished record at
capacity. It returns HTTP 503 if the capacity is filled entirely by
unfinished jobs. Managed requests accept up to 1 MiB of body data.

Managed jobs report status and discard playbook output. The application
logs job metadata and omits Ansible request dumps, query strings, passed
environment values, and playbook output. Request values passed to Ansible
through the environment or temporary files use names beginning with
`HOOK_`. Outside the job API, a fixed playbook hook can still return output
when `include-command-output-in-response` is enabled.
