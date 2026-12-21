# syntax=docker/dockerfile:1
FROM node:26.15.0-trixie-slim@sha256:d1bc497dd8ceb2b022365a924f667bca16d1cfe64079911ede70f426a8346818 AS frontend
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

FROM debian:trixie-slim@sha256:a29215f6a35e51e22adffa17f89e9d2ef06214e64a2bad10d765c46aea49f11f
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 1000 docbank \
    && useradd --uid 1000 --gid 1000 --create-home docbank \
    && mkdir -p /data /var/lib/docbank-locks \
    && chown 1000:1000 /data /var/lib/docbank-locks \
    && chmod 0700 /data /var/lib/docbank-locks
COPY --from=build /out/docbank /usr/local/bin/docbank
ENV DOCBANK_HOME=/data \
    DOCBANK_LOCK_DIR=/var/lib/docbank-locks \
    DOCBANK_BIND_ADDR=0.0.0.0 \
    DOCBANK_API_PORT=8485
USER 1000:1000
EXPOSE 8485
HEALTHCHECK --interval=10s --timeout=10s --start-period=10m --retries=3 CMD ["docbank", "daemon", "status", "--ready"]
ENTRYPOINT ["docbank"]
CMD ["daemon", "run"]
