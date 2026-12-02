# Connect webhook providers

Use an HTTPS URL that the provider can reach. Start with a test playbook
and inventory before pointing a provider at deployment automation.
Each provider's request shape and authentication method determines which
hook mode to use.

| Provider | Hook mode | Delivery checks |
| --- | --- | --- |
| GitHub | Signed GitHub job | HMAC-SHA256, delivery ID, push event, repository, and branch. SQLite preserves deduplication. |
| GitLab | Fixed playbook | Shared `X-Gitlab-Token`, event header, and branch. |
| Docker Hub | Fixed playbook | Operator-configured callback token, repository name, and image tag. |
| Gitea | Fixed playbook | HMAC-SHA256 in `X-Gitea-Signature`, event header, and branch. |

## GitHub

Use the [signed GitHub job example](Ansible-Setup.md#accept-signed-github-pushes-as-queued-jobs)
and start webhook with `-ansible-state-db`. In the repository webhook
settings, use the deployed `/hooks/github-production` URL, choose
`application/json`, and set the signing secret to the value supplied
to the server. Subscribe to push events.

The job must match the configured repository and branch before it can be
queued. To test a duplicate, redeliver a previously accepted push from the
provider's delivery history and compare the job IDs. The endpoint's
GitHub push policy can reject the initial `ping` event. Use a push delivery
to verify the configured hook. [GitHub signature reference](https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries)

## GitLab, Docker Hub, and Gitea

Save the following as `providers.yaml`. For each enabled webhook,
provide the referenced test or deployment playbook and inventory.
The examples pass a commit SHA or image tag to Ansible as an environment
variable. Let each deployment playbook validate the values it uses.

```yaml
- id: gitlab-push
  execute-playbook: deploy-gitlab.yml
  ansible-inventory: inventory.ini
  http-methods: [POST]
  trigger-rule-mismatch-http-response-code: 403
  trigger-rule:
    and:
      - match:
          type: value
          value: '{{ getenv "GITLAB_WEBHOOK_TOKEN" | js }}'
          parameter: {source: header, name: X-Gitlab-Token}
      - match:
          type: value
          value: Push Hook
          parameter: {source: header, name: X-Gitlab-Event}
      - match:
          type: value
          value: refs/heads/main
          parameter: {source: payload, name: ref}
  pass-environment-to-command:
    - {source: payload, name: checkout_sha, envname: HOOK_REVISION}

- id: dockerhub-push
  execute-playbook: deploy-image.yml
  ansible-inventory: inventory.ini
  http-methods: [POST]
  trigger-rule-mismatch-http-response-code: 403
  trigger-rule:
    and:
      - match:
          type: value
          value: '{{ getenv "DOCKERHUB_CALLBACK_TOKEN" | js }}'
          parameter: {source: query, name: token}
      - match:
          type: value
          value: example/web
          parameter: {source: payload, name: repository.repo_name}
      - match:
          type: value
          value: stable
          parameter: {source: payload, name: push_data.tag}
  pass-environment-to-command:
    - {source: payload, name: push_data.tag, envname: HOOK_IMAGE_TAG}

- id: gitea-push
  execute-playbook: deploy-gitea.yml
  ansible-inventory: inventory.ini
  http-methods: [POST]
  trigger-rule-mismatch-http-response-code: 403
  trigger-rule:
    and:
      - match:
          type: payload-hmac-sha256
          secret: '{{ getenv "GITEA_WEBHOOK_SECRET" | js }}'
          parameter: {source: header, name: X-Gitea-Signature}
      - match:
          type: value
          value: push
          parameter: {source: header, name: X-Gitea-Event}
      - match:
          type: value
          value: refs/heads/main
          parameter: {source: payload, name: ref}
  pass-environment-to-command:
    - {source: payload, name: after, envname: HOOK_REVISION}
```

With the values exported to the service account, start webhook from the
Ansible directory. Use URL-safe random tokens such as hex strings.

```sh
: "${GITLAB_WEBHOOK_TOKEN:?Set the GitLab webhook token}"
: "${DOCKERHUB_CALLBACK_TOKEN:?Set the Docker Hub callback token}"
: "${GITEA_WEBHOOK_SECRET:?Set the Gitea webhook secret}"
/path/to/webhook -hooks providers.yaml -template -verbose
```

- **GitLab** sends its shared token in `X-Gitlab-Token`. Configure the same
  token on the provider and use `/hooks/gitlab-push`. [GitLab webhook documentation](https://docs.gitlab.com/user/project/integrations/webhooks/)
- **Docker Hub** sends the image metadata in its JSON body. Use a URL
  such as `https://webhook.example.com/hooks/dockerhub-push?token=YOUR_TOKEN`
  and replace `example/web` and `stable` with your repository and tag.
  A proxy or relay handling this URL should omit query strings from its
  logs. [Docker Hub webhook documentation](https://docs.docker.com/docker-hub/repos/manage/webhooks/)
- **Gitea** sends its signature in `X-Gitea-Signature`. Enter the configured
  signing secret and select push events for `/hooks/gitea-push`. [Gitea webhook documentation](https://docs.gitea.com/usage/repository/webhooks/)

These fixed hooks execute directly and return immediately by default. To
use queued jobs for a provider that supports custom headers, configure a
bearer job and supply its selected target's bearer token and selectors.
Providers that supply only their own credentials can use an authenticated
relay to submit an internal bearer job.

## Simulate a delivery in tests

From the repository root, run the provider regression tests:

```sh
go test -run TestWebhookProviderDeliveries -v .
```

The tests send representative payloads to a local HTTPS test server
and check which deliveries reach the playbook runner. To exercise
real Ansible inside the container, use the [Molecule scenario](Ansible-Setup.md#run-the-molecule-scenario).
