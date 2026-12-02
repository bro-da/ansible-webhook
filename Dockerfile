FROM golang:1.26-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -mod=vendor -trimpath -o /out/webhook .

FROM python:3.12-slim-bookworm
LABEL org.opencontainers.image.source="https://github.com/bro-da/ansible-webhook" \
      org.opencontainers.image.description="Webhook service for authenticated Ansible playbook jobs" \
      org.opencontainers.image.licenses="MIT"
RUN apt-get update \
    && apt-get upgrade -y --no-install-recommends \
    && apt-get install -y --no-install-recommends ca-certificates openssh-client \
    && rm -rf /var/lib/apt/lists/* \
    && python -m pip install --no-cache-dir ansible-core==2.20.12 \
    && groupadd --gid 10001 webhook \
    && useradd --uid 10001 --gid 10001 --create-home webhook \
    && install -d -o webhook -g webhook /ansible \
    && install -d /etc/ansible-webhook
COPY --from=build /out/webhook /usr/local/bin/webhook
COPY LICENSE /usr/share/doc/ansible-webhook/LICENSE
USER 10001:10001
WORKDIR /ansible
EXPOSE 9000
ENTRYPOINT ["/usr/local/bin/webhook"]
CMD ["-hooks", "/etc/ansible-webhook/hooks.yaml", "-verbose"]
