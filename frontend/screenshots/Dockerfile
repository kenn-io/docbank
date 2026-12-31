# Everything the screenshot runner needs, for hosts that have only Docker.
# npm and Playwright follow package.json. Build with frontend/ as the context.
FROM golang:1.27.5-bookworm
# myhostname resolves *.localhost to loopback, as browsers and systemd hosts do.
RUN apt-get update && apt-get install -y --no-install-recommends \
    libnss-myhostname \
    poppler-utils \
    tmux \
    util-linux \
    && rm -rf /var/lib/apt/lists/* \
    && sed -i 's/^hosts:.*/& myhostname/' /etc/nsswitch.conf
COPY --from=node:26.13.0-bookworm /usr/local/ /usr/local/
COPY package.json /tmp/package.json
RUN npm install -g "$(node -p 'require("/tmp/package.json").packageManager')"
ENV PLAYWRIGHT_BROWSERS_PATH=/ms-playwright
RUN npx -y "playwright@$(node -p 'require("/tmp/package.json").devDependencies["@playwright/test"]')" \
      install --with-deps chromium && chmod -R a+rX /ms-playwright

# Stable object ordering and content-derived identifiers for the Bates fixture,
# and sqlite3.h for the CGO sqlite-vec binding.
RUN apt-get update && apt-get install -y --no-install-recommends \
    libsqlite3-dev \
    qpdf \
    && rm -rf /var/lib/apt/lists/*

USER 1000:1000
