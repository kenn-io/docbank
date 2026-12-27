# syntax=docker/dockerfile:1
FROM node:26.13.0-trixie-slim@sha256:e4db4c914bf8ad241bd24804fc25d272d89bad97e68cdc8a1414862790a02c39 AS frontend
ENV PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src/frontend
COPY frontend/package.json frontend/package-lock.json ./
COPY frontend/scripts/patch-embedpdf.mjs frontend/scripts/embedpdf-page-hooks.mjs ./scripts/
RUN npm ci
COPY frontend/ ./
COPY document/format_metadata.json /src/document/format_metadata.json
COPY internal/pdfproduction/fonts/NotoSansJP.ttf /src/internal/pdfproduction/fonts/NotoSansJP.ttf
RUN npm run build

# Keep the Go version aligned with go.mod: source-metadata qualification
# includes the exact toolchain version.
FROM golang:1.27.5-trixie@sha256:523e75d7317f946a01ec5c2be132f9b54a7440a23c82cc1c05410652921e8001 AS build
ENV GOPROXY=https://proxy.golang.org|direct
# The sqlite-vec binding compiles against the system's sqlite3.h.
RUN apt-get update && apt-get install -y --no-install-recommends libsqlite3-dev \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=frontend /src/frontend/dist/ ./internal/web/dist/
ARG VERSION=dev
ARG COMMIT=unknown
RUN CGO_ENABLED=1 go build -trimpath -tags fts5 \
    -ldflags="-X go.kenn.io/docbank/internal/version.Version=${VERSION} -X go.kenn.io/docbank/internal/version.Commit=${COMMIT}" \
    -o /out/docbank ./cmd/docbank
# The final image has no shell to create these. The empty mime.types hides the
# base image's copy: Go would add its entries to file type detection, and text
# files such as .rb and .geojson would import as types that search skips.
RUN mkdir -p /rootfs/etc /rootfs/home/docbank /rootfs/data /rootfs/var/lib/docbank-locks \
    && printf '%s\n' 'root:x:0:0:root:/root:/sbin/nologin' 'nobody:x:65534:65534:nobody:/nonexistent:/sbin/nologin' 'docbank:x:1000:1000:docbank:/home/docbank:/sbin/nologin' > /rootfs/etc/passwd \
    && printf '%s\n' 'root:x:0:' 'nogroup:x:65534:' 'docbank:x:1000:' > /rootfs/etc/group \
    && : > /rootfs/etc/mime.types \
    && chown 1000:1000 /rootfs/home/docbank /rootfs/data /rootfs/var/lib/docbank-locks \
    && chmod 0700 /rootfs/home/docbank /rootfs/data /rootfs/var/lib/docbank-locks

# Keep this Debian release aligned with the build stage, whose glibc the binary
# links to. Docbank itself needs only the smaller "base" image. The built-in
# search model server it downloads also needs libstdc++ and libgcc, which "cc" has.
FROM gcr.io/distroless/cc-debian13:nonroot@sha256:147226966a55b5d45e282d5c504872f2b0abcc2ef2a3a7eba44f8e175f872bdd AS runtime
COPY --from=build /rootfs/ /
COPY --from=build /out/docbank /usr/local/bin/docbank
ENV DOCBANK_HOME=/data \
    DOCBANK_LOCK_DIR=/var/lib/docbank-locks \
    DOCBANK_BIND_ADDR=0.0.0.0 \
    DOCBANK_API_PORT=8485
# The base image starts in a folder that only its own user can open, so relative
# paths in "docker exec" would fail.
WORKDIR /
USER 1000:1000
EXPOSE 8485
HEALTHCHECK --interval=10s --timeout=10s --start-period=10m --retries=3 CMD ["docbank", "daemon", "status", "--ready"]
ENTRYPOINT ["docbank"]
CMD ["daemon", "run"]

# The Compose example builds this target. Docker copies the image's /data into
# a new data volume, which gives the vault its first config.toml.
FROM runtime AS compose
COPY --chown=1000:1000 --chmod=0600 deploy/compose/config.toml /data/config.toml

FROM runtime
