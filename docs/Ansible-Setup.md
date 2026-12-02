# Set up Ansible webhook

This walkthrough builds the fork, runs a playbook against localhost, and
checks the job result over HTTP. It uses an authenticated `ansible-jobs` hook.
Use the [hook reference](Hook-Definition.md) if you want a fixed playbook
that returns output in the HTTP response.

## Install the controller tools

Use a machine that can run the Ansible control node, such as Linux or
macOS. Install Git, Go 1.26 or later, Python with virtual environment support,
curl, and OpenSSL. Use a Python version supported by your chosen
`ansible-core` release. Both webhook and `ansible-playbook` run on this machine.

```sh
git clone https://github.com/bro-da/ansible-webhook.git
cd ansible-webhook
go build -o webhook .
cd ..
mkdir -p ansible-webhook-demo
cd ansible-webhook-demo
python3 -m venv .venv
. .venv/bin/activate
python -m pip install ansible-core
ansible-playbook --version
```

If you already manage Ansible separately, use that installation and ensure
`ansible-playbook` is on the webhook process's `PATH`. Install any collections,
roles, and Python dependencies required by your playbooks in that environment.

## Configure a local run

Create `inventory.ini` in `ansible-webhook-demo`.

```ini
[local]
localhost ansible_connection=local
```

Create `verify.yml`. It checks that the request supplied a revision and
prints a message using Ansible's built-in modules.

```yaml
- name: Verify the webhook setup
  hosts: local
  gather_facts: false
  vars:
    revision: "{{ lookup('ansible.builtin.env', 'HOOK_REVISION') }}"
  tasks:
    - name: Check the revision parameter
      ansible.builtin.assert:
        that:
          - revision | length > 0
    - name: Report the revision
      ansible.builtin.debug:
        msg: "Verified revision {{ revision }}"
```

Create `hooks.yaml` in the same directory. The two allowlists map the public
aliases `verify` and `local` to a playbook file and an inventory limit.

```yaml
- id: run-ansible
  ansible-inventory: inventory.ini
  ansible-jobs:
    timeout: 2m
    playbooks:
      verify: verify.yml
    targets:
      local:
        limit: local
        secret-env: WEBHOOK_LOCAL_TOKEN
  pass-environment-to-command:
    - source: payload
      name: revision
      envname: HOOK_REVISION
```

Generate a token file with restricted permissions in this demo directory,
load it, then start webhook on loopback. The hook loader checks that every
target's token variable is populated.

```sh
(umask 077; printf 'export WEBHOOK_LOCAL_TOKEN=%s\n' "$(openssl rand -hex 32)" > webhook.env)
. ./webhook.env
../ansible-webhook/webhook -ip 127.0.0.1 -port 9000 -hooks hooks.yaml -verbose
```

Relative playbook and inventory paths resolve from the webhook working
directory. For a service started elsewhere, set `command-working-directory`
to the absolute directory containing the Ansible files.

## Submit and check a job

Open a second terminal in `ansible-webhook-demo`. Send the token in the
`Authorization` header and select the playbook and target by query parameter.

```sh
. ./webhook.env
curl -i -X POST 'http://127.0.0.1:9000/hooks/run-ansible?playbook=verify&target=local' \
  -H "Authorization: Bearer $WEBHOOK_LOCAL_TOKEN" \
  -H 'Content-Type: application/json' \
  --data '{"revision":"release-1"}'
```

You can send the selectors as headers instead. Use one source per selector.

```sh
curl -i -X POST 'http://127.0.0.1:9000/hooks/run-ansible' \
  -H "Authorization: Bearer $WEBHOOK_LOCAL_TOKEN" \
  -H 'X-Ansible-Playbook: verify' \
  -H 'X-Ansible-Target: local' \
  -H 'Content-Type: application/json' \
  --data '{"revision":"release-1"}'
```

Each POST submits a new run. HTTP `202 Accepted` means the job was queued.
Copy the `Location` header from the response and use it for the status request.

```sh
JOB_PATH='/hooks/_ansible/jobs/JOB_ID'
curl -i "http://127.0.0.1:9000${JOB_PATH}" \
  -H "Authorization: Bearer $WEBHOOK_LOCAL_TOKEN"
```

Poll until the status is `succeeded`, `failed`, or `timed-out`. The sample
should finish with `"status":"succeeded"` and `"exit_code":0`. The job status
includes timestamps and an exit code when available. A terminal status
describes the playbook run. The HTTP status of the GET describes the lookup.

## Configure deployment targets

- Put your hosts or inventory groups in a controller-side inventory. Create a
  target alias for each environment and set its `limit` to the Ansible host
  pattern you want to pass to `--limit`. The playbook's own `hosts` pattern
  also applies.
- Store each environment's bearer token outside the repository and inject it
  into the service environment. Use different tokens for staging and
  production if their callers differ. Submit jobs and check their status
  over HTTPS when calling from another machine.
- Give the service account access to the playbooks, inventory, and any
  required SSH or vault credentials. Keep webhook authorization tokens
  separate from Ansible connection credentials.
- Continue to use `trigger-rule` if your webhook sender supports a signature
  or you require additional request checks. Use `HOOK_` names to pass
  selected request data through the environment. The playbook can read them
  with the `ansible.builtin.env` lookup on the controller. Validate values
  in the playbook before using them in a deployment.

See the [Ansible hook reference](Hook-Definition.md#queue-authenticated-ansible-jobs)
for configuration keys and the [webhook flags](Webhook-Parameters.md)
for listener and TLS settings.

## Queues, timeouts, and logs

Each webhook process runs one job at a time per queue, in submission order.
Targets use the configured `limit` as their queue name by default. Set the
same explicit `queue` on targets that share infrastructure and should run
serially, even when they are defined in different hooks. Different queues
can run at the same time.

The timeout defaults to 30 minutes and starts when the job runs. A terminal
job releases its queue. On Unix, a timeout terminates the local Ansible
process group. Cancellation of remote work depends on the task and connection.

Use `-ansible-state-db` to keep both bearer-authenticated and signed
GitHub jobs in a durable SQLite queue. Webhook returns HTTP 202 after
committing the job, and Ansible claims it when its queue is free.
After a restart, pending jobs resume in order with the configuration
and request inputs captured when they were accepted. A job already
claimed at shutdown becomes `interrupted`. Review what it changed
before submitting another run.

Without the flag, bearer-authenticated jobs use the in-memory queue.
It keeps up to 128 job records and discards finished records after
one hour or when space is needed. A restart clears that state.
SQLite retains job status and GitHub delivery history. Each managed
request body can be up to 1 MiB.

Managed jobs discard Ansible output. Webhook logs the hook, target, status,
duration, and exit code when available. To diagnose a playbook failure,
start by checking its syntax and selected hosts as the webhook service user,
with the same working directory and Ansible environment.

```sh
ansible-playbook -i inventory.ini --limit local --syntax-check verify.yml
ansible-playbook -i inventory.ini --limit local --list-hosts verify.yml
```

## Troubleshooting

| Symptom | What to check |
| --- | --- |
| Hook configuration fails to load | Confirm `ansible-jobs.targets` is populated and all named token variables are available to the webhook process. Check that each hook configures either a fixed `execute-playbook` or an `ansible-jobs.playbooks` map. |
| POST returns `400` | Check that the configured aliases match the request and that each selector is sent once. Send only the target selector when the hook uses a fixed playbook. |
| POST or status GET returns `401` | Supply the selected target's token in `Authorization: Bearer …`. Status lookup requires the same target credential as submission. |
| POST returns `403` | A configured trigger rule can reject a request even when its bearer token is valid. Check the rule and the request signature or parameters. |
| POST returns `503` | The in-memory queue may be full, or webhook could not write the SQLite queue. Check the service logs and retry after the queue frees up or storage is available. |
| Status GET returns `404` | Check the exact `Location` path. The job may have expired, been evicted, or been lost on restart. |
| Job fails or reports no exit code | Verify that the service can find `ansible-playbook`, read the inventory and playbook paths, and reach the expected hosts. |

## Run the container

GitHub Actions builds the image and runs the Molecule scenario. Successful
runs on `main` publish the tested image to GitHub Container Registry with
the `latest` tag and a `sha-<full-commit-sha>` tag.

From the demo directory above, use the same hook configuration, inventory,
playbook, and exported token:

```sh
. ./webhook.env
docker pull ghcr.io/bro-da/ansible-webhook:latest
docker run --rm --name ansible-webhook \
  --publish 127.0.0.1:9000:9000 \
  --env WEBHOOK_LOCAL_TOKEN \
  --mount "type=bind,source=$PWD,target=/ansible,readonly" \
  --mount "type=bind,source=$PWD/hooks.yaml,target=/etc/ansible-webhook/hooks.yaml,readonly" \
  ghcr.io/bro-da/ansible-webhook:latest
```

If the package requires authentication, sign in to `ghcr.io` with an account
that has package read access before pulling. Stop any local webhook process
using port 9000 before starting the container.

The container runs as UID and GID `10001`. Grant that account read access
to the mounted configuration, playbooks, and inventory. Mount SSH or Vault
credentials separately with restrictive permissions and reference their
container paths in the Ansible configuration. For playbooks that write
artifacts on the controller, mount a writable directory owned by that UID.
If you use `pass-file-to-command`, its temporary file directory also needs
to be writable by that account.

## Run the Molecule scenario

From the repository root, use Docker and Python 3.12:

```sh
python3 -m venv .venv
. .venv/bin/activate
python -m pip install -r molecule/requirements.txt
molecule test
```

Molecule builds the image, starts a test container on a random loopback port,
and cleans up the container afterward. It checks the runtime user, rejects
unauthenticated submissions and status requests, and runs a real playbook
that loads encrypted Vault variables. It also verifies idempotence, failure
reporting, and that test secrets stay out of job responses and container logs.
To test a specific image already available to Docker, set
`WEBHOOK_TEST_IMAGE` to its tag before running `molecule test`.

## Accept signed GitHub pushes as queued jobs

Give each GitHub webhook endpoint its own signing secret and configure
GitHub to send JSON push events. The server picks the playbook and target
from the hook configuration. The signature covers the raw body, and the
hook checks the repository and branch in that signed body.

```yaml
- id: github-production
  ansible-inventory: inventory.ini
  ansible-jobs:
    playbooks:
      release: deploy-production.yml
    targets:
      production:
        limit: production
        secret-env: PRODUCTION_STATUS_TOKEN
        playbooks: [release]
    github:
      secret-env: GITHUB_PRODUCTION_SIGNING_SECRET
      repository: example/web
      ref: refs/heads/main
      target: production
      playbook: release
```

Set both environment variables in the service. Use
`GITHUB_PRODUCTION_SIGNING_SECRET` in the GitHub webhook settings and send
deliveries to `/hooks/github-production`. Use `PRODUCTION_STATUS_TOKEN` as
a bearer token to read job status. For staging, use a distinct hook ID,
signing secret, status token, and deployment policy. Additional
`trigger-rule` checks still apply.

Start the service with `-ansible-state-db` pointing to a SQLite file in
a writable, private directory. For Docker, persist the directory on a
volume writable by UID and GID `10001` and add the flag, for example
`-ansible-state-db /state/webhook.sqlite`. Run one webhook process per
database, keep it on local storage, and preserve it across restarts.

For example, with the config and token variables already available:

```sh
docker run --rm --name ansible-webhook \
  --publish 127.0.0.1:9000:9000 \
  --env WEBHOOK_LOCAL_TOKEN \
  --mount "type=bind,source=$PWD,target=/ansible,readonly" \
  --mount "type=bind,source=$PWD/hooks.yaml,target=/etc/ansible-webhook/hooks.yaml,readonly" \
  --mount type=volume,source=ansible-webhook-state,target=/state \
  "${WEBHOOK_IMAGE}" \
  -hooks /etc/ansible-webhook/hooks.yaml -verbose -ansible-state-db /state/webhook.sqlite
```

Create the volume and grant UID/GID `10001` write access before first
use. Pass the status token and signing secret as environment variables
for GitHub hooks, using the names from your own hook configuration.

A new accepted GitHub delivery returns HTTP `202`. A redelivery or an
identical signed body sent under a new delivery ID returns HTTP `200` and
the original job ID and status URL. Reusing an accepted delivery ID with
a different signed body returns `409`. The database stores delivery IDs, body hashes, and job metadata. It
also stores the selected execution settings and mapped request values
needed by queued jobs. Webhook clears those inputs when a job finishes
or is marked interrupted. Keep the SQLite directory private and keep
deployment secrets in Ansible Vault or a secret manager. Back up the
database to preserve replay protection and queued work.

## Review and deploy an immutable image

The Container workflow generates a CycloneDX SBOM and blocks publication
when the image contains a high or critical vulnerability with an available
fix. The publish job creates a build provenance attestation and records
the exact `image@sha256:…` reference in its run summary. The SBOM is
available as the `container-sbom` workflow artifact.

Copy the reviewed digest reference from the workflow run into your
production deployment configuration. For example, set `WEBHOOK_IMAGE`
to that full reference and verify it before pulling with a GitHub CLI
version that supports `gh attestation verify`:

```sh
gh attestation verify "oci://${WEBHOOK_IMAGE}" --repo bro-da/ansible-webhook --bundle-from-oci \
  --signer-workflow bro-da/ansible-webhook/.github/workflows/container.yml
docker pull "${WEBHOOK_IMAGE}"
```

Use the same `WEBHOOK_IMAGE` reference in your container service definition
or in place of the image tag in the Docker command above. Keep the
configuration and SQLite state mounts when replacing the container.

## Define a modular playbook endpoint

For callers that can set headers, opt into `ansible-jobs.request`. Use
the headers to choose a playbook, a target, and a named execution profile.
Each playbook declares the inputs it accepts and which profiles run on
which targets. You can add a playbook, profile, or input in YAML.

```yaml
- id: automation
  ansible-inventory: inventory.ini
  ansible-jobs:
    playbooks:
      deploy: deploy.yml
    targets:
      staging:
        limit: staging
        secret-env: STAGING_TOKEN
        playbooks: [deploy]
    request:
      playbooks:
        deploy:
          path-inputs: [service]
          inputs:
            service: {type: string, pattern: '^[a-z][a-z0-9-]*$'}
            revision: {type: string, required: true}
            replicas: {type: integer}
            restart: {type: boolean}
          profiles:
            preview:
              targets: [staging]
              timeout: 5m
              options:
                check: true
                tags: [deploy]
                forks: 2
            apply:
              targets: [staging]
```

```sh
curl -i -X POST 'http://127.0.0.1:9000/hooks/_ansible/run/automation/billing' \
  -H "Authorization: Bearer $STAGING_TOKEN" \
  -H 'X-Ansible-Playbook: deploy' \
  -H 'X-Ansible-Target: staging' \
  -H 'X-Ansible-Profile: preview' \
  -H 'Content-Type: application/json' \
  --data '{"revision":"release-42","replicas":3,"restart":true}'
```

The path value `billing` fills the first declared path input, `service`.
List additional path inputs in their URL order. Paths carry strings.
JSON body inputs support `string`, `integer`, `number`, `boolean`,
`array`, and `object`. Input names must be declared. Webhook rejects
missing required inputs, duplicate names, and invalid types before
queuing the job. For a playbook with no path inputs, end the URL at the
hook ID. The status response includes the selected profile.

Read all inputs into a named variable in the playbook:

```yaml
vars:
  requested: "{{ lookup('ansible.builtin.file', lookup('ansible.builtin.env', 'HOOK_INPUTS_FILE')) | from_json }}"
```

Use values such as `requested.revision` in the relevant tasks. Webhook
provides the validated object as a private temporary JSON file on the
controller and deletes it after the run. The file keeps caller inputs
separate from Ansible's connection variables. Keep credentials in
Vault or the controller's secret store. With `-ansible-state-db` enabled,
SQLite preserves the selected profile and validated inputs for queued
jobs across restarts.

Profiles can set `check`, `tags`, `skip-tags`, and `forks` under
`options`, plus a `timeout` no longer than the hook's timeout. A target
can set `inventory` to use its own inventory file. These settings come
from the hook configuration. The request selects names through the
three headers. Signed GitHub hooks retain their configured provider
endpoint and server-selected execution settings.
