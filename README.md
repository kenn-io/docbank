<p align="center">
  <img src="https://www.docbank.ai/favicon.svg" width="160" height="160" alt="Docbank logo">
</p>

<h1 align="center">docbank</h1>

<p align="center">
  <a href="https://go.dev"><img src="https://img.shields.io/badge/Go-1.27.5+-00ADD8?logo=go" alt="Go 1.27.5+"></a>
  <a href="https://github.com/kenn-io/docbank/blob/main/LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-blue.svg" alt="License: Apache 2.0"></a>
  <a href="https://docbank.ai"><img src="https://img.shields.io/badge/Docs-docbank.ai-blue" alt="Docs"></a>
  <a href="https://discord.gg/nEB7VaAnU9"><img src="https://img.shields.io/badge/Discord-Join-5865F2?logo=discord&amp;logoColor=white" alt="Discord"></a>
</p>

<p align="center">
  <a href="https://docbank.ai/docs/">Documentation</a> ·
  <a href="https://docbank.ai/docs/setup/">Setup Guide</a> ·
  <a href="https://docbank.ai/docs/usage/tui/">Interactive TUI</a>
</p>

**The agent-native system of record for your documents.**

Docbank is an open-source document vault for people, applications, and agents.
It runs on your own machine. It imports files, email, photos, and recordings,
makes their text searchable, and keeps every version you save. When you need to
hand records to someone else, it exports the versions you checked.

<p align="center">
  <img src="https://docbank.ai/assets/generated/web-vault-browser.png" alt="The Docbank web application browsing a synthetic vault.">
</p>

> **Alpha software.** Keep your own copies of anything irreplaceable, and
> verify a backup before you rely on it.

## What you can do

- **Import and organize records.** [Import](docs/usage/importing.md) files and
  folders without changing the originals, then arrange them in virtual folders
  and [tag](docs/usage/organizing.md) them.
- **Find a document.** [Search](docs/usage/searching.md) names and extracted
  text, or set up [search by meaning](docs/usage/search.md).
- **Extract a document's text and read it.** Turn a document version into
  Markdown or a transcript with
  [document processing](docs/usage/document-processing.md). The original stays
  unchanged.
- **Read archived email.** Open messages in the
  [web email reader](docs/usage/web.md#read-archived-email) and
  [follow their attachments](docs/usage/web.md#follow-email-attachments).
- **Browse photos.** Group matching camera files as one
  [photo](docs/usage/photos.md) and organize photos into albums.
- **Export what you reviewed.** Download exact document versions as
  [verified bundles](docs/usage/export-bundles.md), or export
  [search reports](docs/usage/search-exports.md) with the evidence behind their
  counts.
- **Keep earlier versions.** Every content edit adds a
  [version](docs/architecture/editing-and-versions.md) you can retrieve or
  revert to.
- **Keep a permanent record of changes.** Turn on
  [audited history](docs/usage/audited-history.md) for a directory to protect
  its versions and recorded changes. The first directory you protect also keeps
  a permanent snapshot of vault-wide metadata, and you cannot turn auditing off
  again.
- **Recover deleted documents.** Restore them from
  [trash](docs/usage/trash-and-gc.md) with their original IDs.
- **Back up the vault.** Create incremental
  [backups](docs/usage/backup.md), verify them, and restore into a separate
  directory.
- **Add storage.** Copy or move verified content to
  [filesystem or S3-compatible stores](docs/usage/storage.md).
- **Work from the interface you prefer.** Use the command line, a local
  [web app](docs/usage/web.md), a [terminal browser](docs/usage/tui.md), or an
  authenticated HTTP API. They all talk to the daemon, a local background
  process that owns the vault.
- **Automate filing and retrieval.** Connect an agent to the
  [MCP server](docs/usage/mcp.md) with `docbank mcp`, or build on the HTTP API
  with the [agent integration guide](docs/agents/integration.md).
- **Embed a vault in Go.** A Go application can skip the daemon and
  [own a separate vault](docs/embedding.md) in its own process.

Docbank does not synchronize a working folder across devices or create public
share links. The [capability guide](docs/capabilities.md) lists what it does
today, and the [roadmap](docs/roadmap.md) lists what is planned.

## Install

Linux or macOS:

```bash
curl -fsSL https://docbank.ai/install.sh | sh
```

Windows PowerShell:

```powershell
irm https://www.docbank.ai/install.ps1 | iex
```

Python ([PyPI](https://pypi.org/project/docbank/)), on Linux, macOS, or Windows:

```bash
uv tool install docbank   # or: pip install docbank
```

The install scripts pick the native Linux, macOS, or Windows archive for amd64 or
arm64. They refuse to install an archive whose digest does not match the
release's `SHA256SUMS`. You can also download the archives from
[GitHub Releases](https://github.com/kenn-io/docbank/releases) and verify them
yourself.

To build from source, install Go 1.27.5 or newer, CGO, a C compiler, Node 24.22.1 or newer, and npm. Linux builds also need the SQLite development header, such as `libsqlite3-dev`:

```bash
git clone https://github.com/kenn-io/docbank.git
cd docbank
make install
```

The [setup guide](docs/setup.md) lists the build requirements for each platform.
For a stock image configured through environment settings and mounted secrets,
see [Run in a container](docs/usage/containers.md).

Docbank works on its own, and even better with the Kenn app, which is free and
adds session history, persistent tasks, and background commit review to your
coding agents. [Join the private beta](https://kenn.io/#waitlist).

## Start a vault

The first data command creates the vault and starts its daemon:

```bash
docbank document add ~/Documents --dest /archive
docbank document tree /archive
docbank search "tax return"
docbank web
```

For empty search results, see the [search hints](docs/usage/searching.md#why-did-a-text-search-find-nothing).

Retrieve a file, list its versions, replace its content, and rename it. Docbank
verifies a file before handing it back. Replacing content adds a version and
leaves the earlier ones in place, and a rename keeps the document's ID:

```bash
docbank document get /archive/Documents/receipt.pdf ./receipt.pdf
docbank document versions list /archive/Documents/receipt.pdf
docbank document put revised-receipt.pdf /archive/Documents/receipt.pdf
docbank document move /archive/Documents/receipt.pdf /archive/Documents/receipt-2026.pdf
docbank vault verify
```

PDF text is indexed locally on import, with no setup. With no configured
profile, or a search-by-meaning profile that cannot read PDFs, such as the
built-in setup, the Text tab shows retained PDF page text. Other configured
profiles keep their own text and processing state. Office text and OCR use
[configured processing profiles](docs/usage/document-processing.md).

Create a backup, verify it, and restore it into a separate directory to check:

```bash
docbank backup init --repo ~/Backups/docbank
docbank backup create --repo ~/Backups/docbank --tag first-import
docbank backup verify --repo ~/Backups/docbank
docbank backup restore --repo ~/Backups/docbank --target ~/Restores/docbank-test
```

The [ten-minute quickstart](docs/quickstart.md) covers versions, tags, search,
trash, maintenance, and restore.

## Who owns the vault and its storage?

- **Standalone.** One daemon owns the vault. The CLI, browser, TUI, scripts,
  and external agents all go through its authenticated API on the local
  machine.
- **Embedded.** A Go application owns each vault in its own process. Every
  vault has its own root directory, and you choose CGO or pure-Go SQLite.
- **Secondary storage.** Docbank verifies content in configured filesystem and
  S3-compatible stores but does not encrypt it. Restrict those stores to their
  owner and encrypt them at the storage layer.
- **Backup.** Copying the local database and primary blob directory while the
  daemon is stopped gives a complete backup only if primary storage has a
  verified copy of every content file the vault keeps. `docbank backup create`
  also includes content held only in secondary stores. See the
  [backup guide](docs/usage/backup.md) for the full rules.

## Documentation

- [Documentation homepage](https://docbank.ai) and [visual tour](docs/tour.md)
- [Setup](docs/setup.md) and [quickstart](docs/quickstart.md)
- [Capabilities](docs/capabilities.md) and [vault lifecycle](docs/usage/lifecycle.md)
- [Web application](docs/usage/web.md) and [terminal browser](docs/usage/tui.md)
- [Multi-store storage](docs/usage/storage.md) and [backup & restore](docs/usage/backup.md)
- [Docbank for agents](docs/agents.md) and [integration guide](docs/agents/integration.md)
- [Embed in Go](docs/embedding.md) and [document processing packages](docs/document-understanding.md)
- [CLI reference](docs/cli-reference.md) and [architecture overview](docs/architecture/overview.md)
- [Usage reporting](docs/configuration.md#usage-reporting): anonymous, and off unless you agree

Docbank has a sibling, [msgvault](https://msgvault.io), which archives
communications. Msgvault preserves an immutable record of messages. Docbank
manages working documents that people and agents still organize, retrieve,
version, and use.

## Development

Start with the [development guide](docs/internal/development.md) for the
repository layout, package ownership, generated clients, and checks. Follow
[AGENTS.md](AGENTS.md) and the [documentation guide](docs/README.md) when
updating code or documentation.

## Contributing

We welcome bug reports and feature requests from everyone. To protect our users'
security, we accept pull requests only from trusted collaborators, so please do
not send unsolicited ones. See [CONTRIBUTING.md](CONTRIBUTING.md) for how to
report a problem, request a feature, or become a collaborator.

## License

Copyright 2026 Kenn Software LLC.

Docbank is licensed under the [Apache License, Version 2.0](LICENSE). See
[NOTICE](NOTICE) for attribution information.
