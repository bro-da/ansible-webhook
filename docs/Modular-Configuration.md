# Split webhook configuration across files

Webhook accepts the existing YAML or JSON list of hooks. To compose
a larger configuration, use a root file with `include`, `hooks`, or both.
An include can be a single path or a list of paths. Included files can
be YAML or JSON, and can include files of their own.

## Put whole hooks in separate files

In this example, `hooks.yaml` loads two files and also defines a hook
inline.

```yaml
include:
  - hooks/deploy.yaml
  - hooks/verify.yaml
hooks:
  - id: status-check
    execute-playbook: status-check.yml
    http-methods: [POST]
```

Each included whole-hook file can contain a list of hooks or another
`include` and `hooks` object. Hook IDs must be unique across all loaded
files. Relative include paths start in the directory of the file that
declares them.

For example, `hooks/verify.yaml` can be a plain hook list.

```yaml
- id: verify
  execute-playbook: verify.yml
  http-methods: [POST]
```

## Share settings between hooks

To share part of a hook, put `include` inside the hook itself. This file,
`hooks/deploy.yaml`, loads common settings and adds a local playbook
and target.

```yaml
- id: deploy
  include: ../shared/ansible.yaml
  ansible-jobs:
    playbooks:
      deploy: deploy.yml
    targets:
      staging:
        limit: staging
        secret-env: STAGING_TOKEN
        playbooks: [deploy]
```

The reusable file, `shared/ansible.yaml`, contains a settings mapping.
Set the working directory to wherever you keep the playbooks and
inventory on the controller.

```yaml
http-methods: [POST]
command-working-directory: /srv/automation
ansible-inventory: inventory.ini
ansible-jobs:
  timeout: 15m
```

Webhook reads reusable settings in list order. Later settings override
earlier ones, and the hook's inline values take precedence. Mappings
merge by key. Lists replace earlier lists, so a new playbook allowlist
can narrow the inherited list. A new `trigger-rule` replaces the whole
inherited rule. Use `null` to clear an inherited optional setting.

For an existing modular request hook, you can move its
`ansible-jobs.request.playbooks` definitions into a shared settings file
and keep its target credentials and inventory choices on the hook.
Webhook validates the combined hook, so a settings file can hold just
the part you want to reuse.

## Start webhook and reload changes

```sh
webhook -ip 127.0.0.1 -hooks hooks.yaml -hotreload \
  -ansible-state-db /srv/automation/state/webhook.sqlite -verbose
```

For this example, export the target token and make the state directory
writable by the webhook service. Include paths follow the declaring
file. Playbook and inventory paths follow the hook's working directory.

With `-hotreload`, changes to native includes reload the entry file.
If the new configuration has a missing include, a cycle, or invalid
hook settings, webhook keeps the last valid configuration for that
entry file. Existing repeated `-hooks` flags can also load independent
entry files.

If you already use `-template`, webhook renders each included file
before reading its YAML or JSON. See the [template reference](Templates.md)
and the [Ansible hook reference](Hook-Definition.md) for available settings.
