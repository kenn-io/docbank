---
title: Run in a container
description: Build and run stock Docbank with environment settings, mounted secrets, and a persistent vault.
---

# Run in a container

The repository Dockerfile runs stock Docbank as UID/GID `1000:1000` with the
compiled web application. Its base is
[distroless](https://github.com/GoogleContainerTools/distroless) Debian, which
has CA certificates and the C and C++ libraries that Docbank and its built-in
search model need, but no shell or package manager. CI builds and starts this
image on Linux amd64, and the repository does not publish an image.

To run Docbank with a watched inbox and an optional HTTPS proxy, see
[Run with Compose](#run-with-compose).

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
repository paths still require a loopback peer, regardless of its key or Host. A
request carrying a forwarding header is refused too. Remote clients send document bytes to
`POST /api/v1/uploads` and back up only to the configured `[backup] repo`. They
cannot use the API to read or write other container-local paths. When you need
local imports or restores, run them with `docker exec`. A proxy on loopback
that adds no forwarding header makes its upstream requests look local, so its
own access policy must protect these routes.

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

The `deploy/compose` directory includes a Docker Compose setup that mounts a
host directory as a read-only watched inbox, keeps vault data and locks in
named volumes, and adds an optional Caddy HTTPS proxy.

Run these steps from `deploy/compose`:

1. Create a private `.env` file without overwriting an existing one. Replace
   `/absolute/path` with an absolute path to your inbox outside the repository:

   ```bash
   (umask 077 && set -C && printf "DOCBANK_INBOX='%s'\nDOCBANK_API_KEY=%s\n" '/absolute/path' "$(openssl rand -hex 32)" > .env)
   ```

   The inbox path cannot contain a single quote or end with a backslash. Make
   sure container UID `1000` can also read `deploy/compose/config.toml` and, if
   you use the HTTPS proxy, `deploy/compose/Caddyfile`.

2. Grant the container's mapped host UID read and directory access to the inbox.

   The daemon runs as container UID `1000` and needs read access before it
   starts. With rootful Docker and no user namespace remapping, that is host
   UID `1000`. With rootless Docker, container UID `1000` maps to a subordinate
   host UID, usually the first subordinate UID in `/etc/subuid` plus `999`.

   Replace `HOST_UID` with that mapped UID and `/absolute/path` with your inbox
   path, then apply ACLs:

   ```bash
   setfacl -R -m u:HOST_UID:rX /absolute/path
   find /absolute/path -type d -exec setfacl -m d:u:HOST_UID:rX {} +
   ```

   The first command grants access to existing files and directories. The second
   sets a default ACL for new entries when the program creating them permits it,
   though it cannot make files created with mode `0600` readable. Make sure
   anything writing to the inbox grants the mapped UID read access to new files.

3. Build the image and start Docbank:

   ```bash
   docker compose up -d --build
   ```

   If the inbox was unreadable when Docbank started, grant access and run
   `docker compose restart docbank` so the watch resumes. Do the same after you
   fix a later permission error on a folder. If Docbank isn't allowed to read a
   file, or the name of a file or folder isn't valid UTF-8, the watch keeps
   running. Grant access or rename it, and a later scan imports it without a
   restart.

Compose mounts the inbox read-only, so Docbank cannot change the original files.
Each nested mount needs its own watch. See
[watched inboxes](../configuration.md#watched-inboxes). Compose passes
`DOCBANK_API_KEY` as a root-owned `0444` file at `/run/secrets/api-key`, which
Docbank accepts under its [secret file rule](../configuration.md#secret-files).

### Update configuration and secrets

The first `docker compose up --build` puts `deploy/compose/config.toml` into the
new data volume at `/data/config.toml`. Later edits to the file in
`deploy/compose` do not reach an existing volume. To change a running vault's
configuration, copy the file out, edit it, copy it back, and restart Docbank:

```bash
docker compose cp docbank:/data/config.toml live-config.toml
sed -i 's@https://docbank.localhost@https://docs.example.com@' live-config.toml
docker compose cp -a live-config.toml docbank:/data/config.toml
docker compose restart docbank
rm live-config.toml
```

Keep `-a` on the copy back. It gives the file to the container's user; without
it, Docbank may not be able to read its configuration.

After you edit `.env`, rerun the `docker compose up` command you used to start
Docbank and add `--force-recreate`. A plain `docker compose restart` keeps the
old environment values.

### Serve over HTTPS

The Compose file defines Caddy under the `proxy` profile and binds host port
`443` by default. If you use rootless Docker, set `DOCBANK_HTTPS_PORT=8443` in
`.env` first.

To start Caddy for local HTTPS access, run:

```bash
docker compose --profile proxy up -d
```

Then copy Caddy's local root certificate and trust it on your machine:

```bash
docker compose cp proxy:/data/caddy/pki/authorities/local/root.crt .
```

To reach Docbank from another computer over HTTPS:

1. Point a domain at the server and set that hostname in
   `deploy/compose/Caddyfile`.
2. Update `public_origin` in `/data/config.toml` to match, then restart Docbank.
3. Recreate the services with the proxy enabled:

   ```bash
   docker compose --profile proxy up -d --force-recreate
   ```

Caddy must be reachable on port `443` to get a public certificate.

With `DOCBANK_HTTPS_PORT=8443` set for rootless Docker, match `public_origin`
to your setup:

- **Local access.** Set `public_origin` in `/data/config.toml` to
  `https://docbank.localhost:8443`, restart Docbank, and run
  `docker compose --profile proxy up -d --force-recreate`.
- **Public domain.** Forward external port `443` to port `8443`, omit the port
  from `public_origin`, restart Docbank, and run
  `docker compose --profile proxy up -d --force-recreate`.

## Restart Docbank

Turning on Search by meaning, `docbank processing local`, and
`docbank daemon restart` restart Docbank without stopping the container, so they
don't need a Docker restart policy:

```bash
docker exec docbank docbank daemon restart
```

Run Docbank in the foreground with `docbank daemon run` and use the matching CLI version.
If a shell script starts Docbank, use `exec docbank daemon run` in the script.

## Check from a second container

A container on the same network can check liveness without a credential:

```bash
docker run --rm --network docbank-private \
  curlimages/curl:8.24.0@sha256:7e4453d5b75226300a567e6b7b865d8c0da503d1550bbf5cd57849d69c8d9d4c \
  --fail http://docbank:8485/health
```

To access the vault, supply the same key through an owner-controlled client
secret. This example lets curl read the header from standard input:

```bash
{ printf 'Authorization: Bearer '; sudo cat secrets/api-key; } | \
  docker run --rm -i --network docbank-private \
    curlimages/curl:8.24.0@sha256:7e4453d5b75226300a567e6b7b865d8c0da503d1550bbf5cd57849d69c8d9d4c \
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

Run `docbank daemon status --ready` for the same check. It prints `ready` and exits 0 when ready, `vault upgrading` and exits 5 during an upgrade, or `daemon not running` or `not ready` and exits 1 otherwise. The image's start period is 10 minutes. A longer upgrade can outlast it and cause the container to be marked unhealthy. Compose can override it for longer upgrades:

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

The image has no shell, so `docker exec docbank sh` fails. To look at the
vault's files, mount its volumes in a container that has one:

```bash
docker run --rm -it --user 1000:1000 --volumes-from docbank debian:trixie-slim
```

## Add optional programs

The image contains only Docbank. Features that run other programs, such as
[verified page images](../architecture/page-images.md#configure-the-optional-runtime),
need an image that has them. Copy the binary onto a Debian base of the same
release and install the packages there:

```dockerfile
FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates poppler-utils \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --uid 1000 --create-home docbank \
    && install -d -m 0700 -o 1000 -g 1000 /data /var/lib/docbank-locks
COPY --from=docbank:local /usr/local/bin/docbank /usr/local/bin/docbank
ENV DOCBANK_HOME=/data DOCBANK_LOCK_DIR=/var/lib/docbank-locks \
    DOCBANK_BIND_ADDR=0.0.0.0 DOCBANK_API_PORT=8485
USER 1000:1000
EXPOSE 8485
HEALTHCHECK --interval=10s --timeout=10s --start-period=10m --retries=3 CMD ["docbank", "daemon", "status", "--ready"]
ENTRYPOINT ["docbank"]
CMD ["daemon", "run"]
```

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
