---
title: Run in a container
description: Build and run stock Docbank with environment settings, mounted secrets, and a persistent vault.
---

# Run in a container

The repository Dockerfile runs stock Docbank as UID/GID `1000:1000` on Debian
with glibc and the compiled web application. CI builds and starts this image on
Linux amd64, and the repository does not publish an image.

For a watched inbox and optional HTTPS proxy, see [Run with Compose](#run-with-compose).

The image listens on `0.0.0.0:8485`. Supply an explicit API key or startup
fails. The ordinary binary still defaults to loopback with an ephemeral key.

## Choose the network boundary

Binding to a non-loopback address means you are opting in to sending the API
key and vault contents across that network. Docbank serves plain HTTP and does
not authenticate remote servers or encrypt traffic. Use a private container
network you trust, an encrypted tunnel, or an HTTPS proxy, and do not expose
this listener directly to an untrusted network. An API key grants full
authority over one vault, and Docbank remains a single-owner service.

The Host allowlist rejects unconfigured names, including on wildcard binds,
though it does not authenticate peers. List the name and port clients use, such
as `docbank:8485`, in `DOCBANK_ALLOWED_HOSTS`.

Server-path ingest and preflight, backup restore, and explicit backup
repository paths still require a loopback peer, regardless of its key, Host, or
forwarding headers. Remote clients send document bytes to
`POST /api/v1/uploads` and back up only to the configured `[backup] repo`. They
cannot use the API to read or write other container-local paths. When you need
local imports or restores, run them with `docker exec`. A proxy on loopback
makes its upstream requests local, so its own access policy must protect these
routes.

## Build and start

From the repository root, build the image, create the network, volumes, and
secret file, and start the container:

```bash
docker build --build-arg VERSION=dev --build-arg COMMIT="$(git rev-parse --short HEAD)" \
  -t docbank:local .
docker network create docbank-private
docker volume create docbank-data
docker volume create docbank-locks
mkdir -p secrets
openssl rand -hex 32 > secrets/api-key
chmod 0400 secrets/api-key
# The container user must be able to read the mounted key.
sudo chown 1000:1000 secrets/api-key

docker run -d --name docbank --network docbank-private \
  --mount source=docbank-data,target=/data \
  --mount source=docbank-locks,target=/var/lib/docbank-locks \
  --mount type=bind,src="$(pwd)/secrets/api-key",dst=/run/secrets/api-key,readonly \
  -e DOCBANK_API_KEY_FILE=/run/secrets/api-key \
  -e DOCBANK_ALLOWED_HOSTS=docbank:8485 \
  docbank:local
```

You do not need a config file, shell entrypoint, or forwarding sidecar, and
this example publishes no host port. If a local client needs one, add a
loopback-only port mapping such as `-p 127.0.0.1:8485:8485`.

If you bind-mount `/data`, make sure UID/GID `1000:1000` can write to it.
Docbank makes the vault owner-private. Keep configuration and secret mounts
outside the build context, and keep secret values out of image layers and
command flags. Mounted secrets follow the
[secret file rule](../configuration.md#secret-files): owned by UID `1000` with
mode `0400` or `0600`, or owned by root and not writable by others. The second
form covers Kubernetes Secret volumes and Docker Swarm secrets, provided UID
`1000` can read them. Restart the daemon after you rotate a key.

## Run with Compose

From `deploy/compose`, create a private `.env` without overwriting an existing
one. Replace the inbox path with an absolute path outside the repository.

```bash
(umask 077 && set -C && printf 'DOCBANK_INBOX=%s\nDOCBANK_API_KEY=%s\n' '/absolute/path' "$(openssl rand -hex 32)" > .env)
docker compose up -d --build
```

If the inbox path contains `$`, write each `$` as `$$` in `.env`.
The container UID 1000 must also be able to read `deploy/compose/config.toml`.

Compose supplies the key as a root-owned `0444` file at `/run/secrets/api-key`;
Docbank accepts this under its [secret file rule](../configuration.md#secret-files).
After editing `.env`, including when rotating the key or changing the port, run
`docker compose up -d --force-recreate` to apply them. If the proxy is running,
include its profile: `docker compose --profile proxy up -d --force-recreate`.
A restart keeps the old values.

The daemon runs as UID 1000 and must be able to read the inbox. With rootful
Docker without user namespace remapping, this is host UID 1000. With rootless
Docker, container UID 1000 maps to a subordinate host UID. Find the mapping
with `docker compose exec docbank cat /proc/self/uid_map`: for the row containing
1000 in its container UID range, add the difference between 1000 and the first
column to the host UID in the second column. With the usual rootless mapping,
this is the first subordinate UID in `/etc/subuid` plus 999.

Grant that host UID read and directory access with ACLs, replacing `HOST_UID`
with the mapped number:

```bash
setfacl -R -m u:HOST_UID:rX /absolute/path
find /absolute/path -type d -exec setfacl -m d:u:HOST_UID:rX {} +
```

The default ACL applies to new entries, subject to the permissions requested by
the program creating them; files created with mode `0600` still need an explicit
ACL. Check existing ACLs first: changing the ACL mask can also enable permissions
on existing group or named entries. `ls -l` shows the ACL mask as group bits;
use `getfacl` to inspect individual entries.

The inbox is mounted read-only, so Docbank cannot change the originals. Each nested
mount needs its own watch; see [watched inboxes](../configuration.md#watched-inboxes).

The first start copies `config.toml` into the data volume. Edit that copy for
later changes, for example:

```bash
docker compose exec docbank sed -i 's/docbank.localhost/docs.example.com/' /data/config.toml
docker compose restart docbank
```

Back up the configuration with the data and lock volumes. `docker compose down`
keeps them; do not use `down -v`.

Start the optional HTTPS proxy with `docker compose --profile proxy up -d`.
`https://docbank.localhost` resolves to the browser's own machine. On the server,
copy Caddy's certificate with `docker compose cp proxy:/data/caddy/pki/authorities/local/root.crt .`
and trust it in the browser. For another computer, use a real domain that resolves
to the server in both `Caddyfile` and `public_origin`, then run
`docker compose --profile proxy up -d --force-recreate`. A public certificate
requires Caddy to be reachable on port 443.

Rootless Docker cannot publish port 443. Set `DOCBANK_HTTPS_PORT=8443` in `.env`;
for local access, include `:8443` in `public_origin` and the browser URL. For a
public domain, forward external port 443 to 8443 and leave the port out of
`public_origin`. For subpaths, see [Serve Docbank under a path](web.md#serve-docbank-under-a-path).

## Check from a second container

A container on the same network can check liveness without a credential:

```bash
docker run --rm --network docbank-private curlimages/curl:latest \
  --fail http://docbank:8485/health
```

To access the vault, supply the same key through an owner-controlled client
secret. This example lets curl read the header from standard input:

```bash
{ printf 'Authorization: Bearer '; sudo cat secrets/api-key; } | \
  docker run --rm -i --network docbank-private curlimages/curl:latest \
    --fail --header @- http://docbank:8485/api/v1/info
```

The URL sends `Host: docbank:8485`. Without the key, the info request returns
`401`. An unconfigured Host returns `403`, even with a valid key. `/health`
checks liveness; see [Probe liveness and readiness](#probe-liveness-and-readiness).

## Probe liveness and readiness

Use an external HTTP probe of `/health`, or no probe, for restart decisions. The image's built-in health check waits for the vault upgrade to finish and the full handler to serve requests. It doesn't check database health. Compose can wait for it before starting a dependent service:

```yaml
services:
  client:
    depends_on:
      docbank:
        condition: service_healthy
```

Not in the latest release yet: run `docbank daemon status --ready` for the same check. It prints `ready` and exits 0 when ready, `vault upgrading` and exits 5 during an upgrade, or `daemon not running` or `not ready` and exits 1 otherwise. The image's start period is 10 minutes. A longer upgrade can outlast it and cause the container to be marked unhealthy. Compose can override it for longer upgrades:

```yaml
services:
  docbank:
    healthcheck:
      start_period: 30m
```

For an orchestrator that restarts unhealthy containers, disable the image health check to prevent a long upgrade from triggering a restart. In Compose:

```yaml
services:
  docbank:
    healthcheck:
      disable: true
```

With `docker run`, pass `--no-healthcheck`. Once disabled, the image health check can't signal readiness to dependents.

## Keep ownership and backups coherent

`DOCBANK_LOCK_DIR` names the persistent lock registry outside the vault, and
the image sets it to `/var/lib/docbank-locks` by default. Every process that
can own or restore overlapping vault trees must share that registry and the
same filesystem view. Persist the registry even for a single container so
recreating it preserves the lock identities. When separate containers
participate, mount the same persistent registry rather than running independent
registries against shared vault trees. Stop all participating processes before
changing its location, and never delete its identities.

The Dockerfile supplies the ordinary binary. To run a local command inside the
running container, use `docker exec docbank docbank vault info`. It discovers
and authenticates to the daemon through the private runtime record. Background
start and foreground run follow the same ownership rules. Follow the documented
[backup and restore workflow](backup.md), and save configuration separately.
For startup settings and secret-file failure behavior, see
[Configuration](../configuration.md#environment-variables).

## Run MCP in the same container

The daemon can host authenticated, read-only MCP tools at `/mcp` on its API
port. Create a second random secret owned and readable by UID `1000`, mount it
at `/run/secrets/mcp-bearer` when you create the container, and add these
environment settings to the `docker run` command:

```text
-e DOCBANK_MCP_HTTP_ENABLED=true
-e DOCBANK_MCP_HTTP_TOKEN_FILE=/run/secrets/mcp-bearer
-e DOCBANK_MCP_HTTP_ALLOWED_HOSTS=docbank:8485
```

A client on `docbank-private` connects to `http://docbank:8485/mcp` with that
bearer and sends `Host: docbank:8485`. The hosted catalog is read-only, with no
daemon flags to enable MCP writes, and you do not need a second process, port,
or proxy. Because the image binds a network address, hosting stays off until
you set `DOCBANK_MCP_HTTP_ENABLED`. The MCP bearer authorizes only `/mcp`, and
`/mcp` rejects the API key.

An invalid selected credential, or a bearer equal to the effective daemon API
key, stops daemon startup. When you stop the daemon, in-flight MCP reads get up
to five seconds to finish before the API closes. The container's restart policy
supervises the single daemon. Restart the daemon after you change MCP settings
or rotate the bearer.

This endpoint uses plain HTTP. Use the trusted private network above, an
encrypted tunnel, or an HTTPS proxy. For exact request headers, see
[Model Context Protocol](mcp.md). For mounted secrets and named bindings, see
the [configuration reference](../configuration.md#mcp-http-credential).
