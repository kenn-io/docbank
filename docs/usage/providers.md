---
last_edited: 2026-12-28
title: Hosted vault providers
description: Connect Docbank to a service that hosts vaults for you, and see which vaults you can open.
---

# Hosted vault providers

A provider is a service that hosts Docbank vaults for you, such as a vault
service run by your organization. Docbank asks the provider's helper, a
program on your computer that the service supplies, which vaults you can
open. The helper speaks for your account on that service, so Docbank needs no
password or token of its own.

Usually the service's own setup command configures the connection for you.
This page explains what that setup saves and how to check it.

## See your connections and vaults

```sh
docbank provider list
docbank provider vaults work
```

`provider list` shows each connection's name and address. `provider vaults`
asks that provider's helper for the vaults you can open and prints each vault's
ID and name. Add `--json` to either command for scripts. The JSON from
`provider vaults` has these fields:

- `enabled`: whether the service offers vaults to you at all.
- `can_create`: whether you can create a vault there.
- `vaults`: each vault's `id` on the service, `name`, and Docbank `vault_uuid`.

If the helper reports that you are signed out, sign in to the service's own
application and run the command again.

## Check that you can open a vault

```sh
docbank provider access work "Studio documents"
docbank provider access work "Studio documents" --actions read,upload --json
```

`provider access` asks the provider's helper to open one vault, renews the
credential once, and ends the open. Name the vault by its ID or its exact
name from `provider vaults`. Use it to confirm that the provider lets this
computer use the vault. It opens no documents.

- `--actions` is what to ask for: `read` (the default), `upload`, or
  `read,upload`.
- When the provider needs your approval, the command prints the page where
  you decide and waits. `--wait` sets how long, 5 minutes by default.
  `--wait 0` does not wait: approve on the page, then run the command again.
- On success it prints the vault's address and when your approval ends. The
  JSON has `vault`, `actions`, `mount`, and `approval_expires_at`. The command
  never prints the credential.

## Open a hosted vault in the web application

When `providers.toml` has at least one configured provider, `docbank web` shows
a vault switcher under the Docbank header in the sidebar. Without configured
providers, Docbank hides the switcher and leaves the web application unchanged.
You can also [launch the web app directly onto a provider or vault](web.md#open-a-hosted-vault).

Opening the switcher asks each configured provider's helper for your vaults on
demand. Docbank runs no provider helpers at startup. Each provider section
includes a refresh button to reload its vault list. Selecting a hosted vault
navigates to `/vaults/<provider>/<vault ID>`, under `base_path` when
configured. Choosing **This computer** returns to your local vault. The vault
switcher shows each provider's `label` (or `name`) as the heading of its
vaults, with its host, such as `vaults.example.org`, below it. The host also
appears beside the folder path and under the open vault's name. When a
provider's `origin` is on this computer (`127.0.0.1`, `[::1]`, or `localhost`),
the switcher shows no host, and the `label` (or `name`) appears beside the
folder path and under the open vault's name instead.

If the provider requires approval for this computer, Docbank shows an approval
screen with an **Open approval page** link and a **Check approval** button.
Docbank validates the approval link against the provider's configured
`browser_origin` before displaying it. Approve on the provider's page, then
return to the Docbank tab or choose **Check approval**. Returning to the
Docbank tab checks approval automatically.

Inside a hosted vault, you can:

- Browse folders and breadcrumbs, and sort rows by name, type, modified time,
  or size.
- Search with plain words across document names and extracted text. If a search
  finds no matches while files on the host are still awaiting text extraction,
  the empty state shows how many files are pending.
- Preview original files in the inspector or reader for plain text, Markdown,
  PNG, JPEG, WebP, and PDF. The local daemon verifies each file's SHA-256
  digest before the browser displays it.
- Run **Verify** in the inspector to check stored content integrity.
- Open immutable version history and download any verified version.
- Upload files or folders with **Add → Upload files** or **Add → Upload
  folder**. Folder uploads preserve nested folder paths beneath the open
  directory.

Opening a hosted vault requests read access first. The first upload to a
read-only hosted vault asks the provider to replace that open with one covering
both reading and uploading. If the provider asks for approval again, the upload
drawer pauses and keeps your queued files in place. Choose **Open approval
page** and then **Check approval** to resume once approved, or choose **Cancel
upload request** to drop the pending upload open and continue reading.

While a hosted vault is open, Docbank hides local-only features: Photos, tags,
saved queries, frozen queries, Bates numbering, PDF redaction, trash, imports,
processing, and audit history.

Folder and search views list at most 1,000 items. Hosted downloads stage up to
2 GiB total outside the local vault, so the browser cannot download individual
files larger than 2 GiB. At most 4 hosted downloads run at once.

Hosted vaults in the web application work only from a local `docbank web`
browser session on loopback. Browser sessions signed in with an API key on a
server or container cannot open hosted vaults, and the daemon refuses those
requests with `hosted_browser_disabled`. See [Use a hosted vault](#use-a-hosted-vault)
for the complete list of daemon refusal codes.

## Read a hosted vault from the command line

Not in the latest release yet

```sh
docbank search invoice --provider work --vault "Studio documents"
docbank document get /inbox/invoice.pdf ./invoice.pdf --provider work --vault "Studio documents"
```

Add `--provider <name>` and `--vault <name-or-id>` to read a hosted vault
instead of the vault on this computer. Six commands accept them:
`docbank document list`, `docbank document tree`, `docbank document stat`,
`docbank document cat`, `docbank document get`, and `docbank search`.
Commands that change a vault, such as `docbank document add`, still use only
the vault on this computer.

- `--provider` is a name from `docbank provider list`.
- `--vault` is the vault's exact name or its ID from
  `docbank provider vaults <name>`. You can leave `--vault` out when the
  provider hosts one vault; when it hosts several, the error lists them.
  Passing `--vault` without `--provider` is a usage error.
- A path or `id:N` belongs to the vault it came from, so pass the same
  `--provider` and `--vault` to later commands.
- When the provider needs your approval, the command fails and its hint gives
  the page where you approve. Approve there, then run the command again. With
  `--json`, the hint is in `error.hint`.

A hosted search looks at names and text. It refuses `--tag`, `--mode`,
`--profile`, `--binding`, `--source-version`, `--explain`, `--rerank`,
`--similar-to`, `--version`, and `--as-of`, which need the vault on this
computer. Other filters work. A hosted search that finds nothing is not added
to this computer's private miss log.

## Use a hosted vault

The running Docbank daemon serves a hosted vault on its own API at
`/hosted/<provider>/<vault ID>/api/v1/...`. `<provider>` is the connection name
from `provider list`, and `<vault ID>` is the vault's `id` from
`provider vaults <provider>`. Everything after `/api/v1/` is the same
request Docbank's own API takes, for example
`GET /hosted/work/22222222-2222-4222-8222-222222222222/api/v1/path?path=/inbox`,
`GET /hosted/work/22222222-2222-4222-8222-222222222222/api/v1/search?q=zebra`,
or the digest-checked upload
`POST /hosted/work/22222222-2222-4222-8222-222222222222/api/v1/uploads`.

The example below uses `DOCBANK_URL`, the daemon's address such as
`http://127.0.0.1:7486`, and `DOCBANK_API_KEY` from the
[agent connection setup](../agents/integration.md#give-an-independent-client-a-stable-endpoint).

```sh
curl --fail-with-body --get \
  -H "X-Api-Key: $DOCBANK_API_KEY" \
  --data-urlencode 'path=/inbox' \
  "$DOCBANK_URL/hosted/work/22222222-2222-4222-8222-222222222222/api/v1/path"
```

Sign in to the daemon with the daemon's API key, as for the rest of the daemon's
API, using the `X-Api-Key` header or the same key as a bearer token. The caller
never sees or sends the hosted vault's credential. Local `docbank web` browser
sessions on loopback use `/hosted/<provider>/<vault ID>/api/v1/...` only for
read and content-verify requests. Other endpoints under `/hosted` answer
`web_session_read_only`. Verified downloads and previews use
`/api/daemon/web-download`, and uploads use the browser upload WebSocket
channel. Browser sessions signed in with an API key on a server or container
cannot use hosted vaults and receive `hosted_browser_disabled`.

On the first request for a vault, the daemon asks the provider's helper to open
it for `read`. The first upload, `POST .../api/v1/uploads`, replaces that open
with one for `read` and `upload`, which then serves reads and uploads alike.
The provider can ask you to approve each open, so you approve reading once and,
if you upload, reading and adding once more. When the provider approves less
than the open asked for, the daemon serves what it approved and refuses the
rest with `action_not_granted` until that open ends.

The daemon keeps the credential in memory only and replaces it through the
helper before it expires. When the daemon stops, it ends every open so those
credentials stop working. Before sending any document request, the daemon checks
that the address the provider named serves the vault it asked for.

The hosting service serves only some of Docbank's API in a hosted vault:
browsing, search, reading documents and versions, and uploads. A request for
anything else gets the service's own "not found" answer.

Agents on this computer can also use a hosted vault through Docbank's
[MCP tools](mcp.md#tool-catalog) `list_hosted_vaults`, `search_hosted_vault`,
`list_hosted_folder`, and `read_hosted_document`, over stdio or a direct
loopback HTTP listener. They use this computer's approval like any other caller
of the daemon.

Refusals from the daemon are JSON problem documents with `status`, `code`, and
`detail`, and carry the `Docbank-Hosted-Refusal: 1` header. The daemon strips
that header from upstream vault answers, which otherwise pass through unchanged.

| `code` | HTTP status | Meaning |
| --- | --- | --- |
| `approval_required` | 403 | The provider needs your approval. The answer also has `approval_url`, the page where you decide. Open it, approve, and send the request again. |
| `sign_in_required` | 403 | Sign in to the provider's own application, then send the request again. |
| `access_ended` | 403 | This computer's approval for the vault ended. Docbank forgets the open so the next request asks the provider again. |
| `access_denied` | 403 | The provider does not let this computer use the vault. |
| `action_not_granted` | 403 | The provider approved this computer for the vault, but not to read it or not to add documents, whichever the request needs. |
| `hosted_browser_disabled` | 403 | Hosted vaults in the web application require a local `docbank web` session on loopback, not an API-key browser sign-in. |
| `provider_unknown`, `vault_unknown` | 404 | No connection has that name, or the provider lists no vault with that ID. |
| `provider_reconfigured` | 409 | The saved connection for that provider changed in `providers.toml`. Refresh the vault list and select the vault again. |
| `hosted_download_too_large` | 413 | The file exceeds the 2 GiB hosted download staging limit. |
| `vault_unreachable` | 502 | The daemon could not reach the vault's address. |
| `vault_mismatch` | 502 | The address the provider named does not serve this vault. |
| `vault_redirect` | 502 | The vault answered with a redirect, which Docbank does not follow. |
| `vault_response_invalid` | 502 | The hosted vault returned an unexpected, oversized, or unreadable response. |
| `content_verification_failed` | 502 | The downloaded bytes did not match the declared SHA-256 digest or size. |
| `provider_config_invalid` | 503 | Docbank could not read `providers.toml` or found invalid syntax. Fix the file and try again. |
| `provider_unavailable`, `open_replaced` | 503 | Temporary problem. Send the request again. |
| `credential_refused` | 503 | The hosting service refused Docbank's credential. Docbank renews the credential and sends a read once more before it answers this, so the service refused the renewed credential too, or the request had a body, such as an upload, which Docbank does not send twice. Send the request again. |
| `hosted_download_busy` | 503 | Four hosted downloads are already running. Wait a moment and try again. |
| `hosted_staging_full` | 503 | Active hosted downloads fill the 2 GiB staging budget. Wait for them to finish and try again. |

## Add or replace a connection

The `provider configure` command reads one JSON document from stdin. The
service's setup command normally sends it.

```json
{
  "version": 1,
  "name": "work",
  "origin": "https://vaults.example.org",
  "mount_prefix": "/documents",
  "browser_origin": "https://vaults.example.org",
  "helper": ["/usr/local/bin/example-helper", "--connection", "work"]
}
```

- `name` is how you refer to the connection: 1 to 63 lowercase letters,
  digits, hyphens, or underscores.
- `origin` and `browser_origin` are HTTPS origins: a scheme and host, with no
  path. `mount_prefix` is the absolute path where the service serves vaults.
- `helper` is the helper's absolute path followed by its arguments. Docbank
  runs it directly, without a shell.
- `certificate` (optional) is PEM text with one or more certificates, for a
  service whose certificate this computer does not trust, such as one that runs
  on this computer or on a private network. Write line breaks in JSON as `\n`.
  The text may hold only certificates; Docbank refuses a document that also
  holds a private key.
- `label` (optional) is what the web application calls the service, such as
  `Studio documents`. Without it, the web application uses `name`. Commands
  always use `name`. The text is at most 1024 bytes, without control characters
  or leading or trailing spaces. `docbank provider list --json` includes
  `label` for a connection that has one.

When `certificate` is set, Docbank accepts only that certificate (or one signed
by it) from the connection's `origin`, instead of the certificates the operating
system trusts. The certificate must still name the address in `origin` and must
not be expired. If another program answers at that address with a different
certificate, Docbank sends it nothing: no credential and no document. The
request fails with `vault_unreachable`. Other connections are not affected. The
field applies only to `origin`; your browser opens the approval page at
`browser_origin` and decides for itself whether to trust that page's
certificate. `docbank provider list --json` includes `certificate` for a
connection that has one. Older Docbank releases refuse a `providers.toml` that
has a `certificate` or `label`, and no provider connection works in them until
those fields are removed.

Docbank asks the helper for your vaults before it saves anything. When the
helper refuses or fails, the saved connections stay as they were. If another
setup replaces this installation's ID while the helper answers, Docbank saves
nothing and asks you to run the setup again. Configuring a name again replaces
that connection and keeps the others.

## Remove a connection

Not in the latest release yet

```sh
docbank provider remove work
```

`provider remove` deletes the saved connection, so Docbank stops listing and
opening that provider's vaults. Other connections and this installation's ID
stay. The service keeps the vaults, their documents, and this computer's
approval; to end the approval, revoke it at the service.

The command prints `Removed provider work`. An unknown name is a usage error
(exit code 2) that lists the saved names.

## Where connections are saved

Docbank saves connections in `providers.toml` in a `docbank` folder in your
user configuration directory, outside every vault. Set `DOCBANK_CONFIG_HOME`
to an absolute path to use a different folder. The file also holds this
installation's ID, which Docbank sends to every provider so the service can
tell your computers apart. Reconfiguring keeps the ID.

## Write a helper

A helper reads one JSON request on stdin and writes one JSON result on stdout.
The helper contract defines four operations. `provider vaults` and
`provider configure` call `discover`; `provider access` calls all four.

| `operation` | Purpose | Extra request fields |
| --- | --- | --- |
| `discover` | List the vaults the signed-in person can open. | None. |
| `open` | Return a short-lived credential for one vault. | `vault_id`, `vault_uuid`, `actions`. |
| `renew` | Replace an open vault's credential before it expires. | `vault_id`, `vault_uuid`, `actions`, `open_request_id`, `generation`. |
| `release` | End an open so its credentials stop working. | `vault_id`, `vault_uuid`, `actions`, `open_request_id`. |

Helpers written in Go can use `go.kenn.io/docbank/docbank/provider`:

- `DecodeRequest` reads and checks the request on stdin.
- `WriteResponse` checks the result against the request and writes it to stdout.
- `ValidateApprovalURL` checks an approval page address against the
  connection's `browser_origin`.
- `NewDiscoverRequest`, `NewOpenRequest`, `NewRenewRequest`,
  `NewReleaseRequest`, `DecodeResponse`, and `Exchange` build requests and run
  or check exchanges in helper tests.

### Try the example helper

The Docbank repository includes an example helper for a pretend hosting
service. It keeps the service's state in one local JSON file and serves no
documents. Use it to try the provider commands or to compare your helper's
answers. Run these from a checkout of the repository:

```sh
go build -o example-helper ./docbank/provider/exampleservice/helper
./example-helper --state "$PWD/service.json" --vault "Studio documents" init
```

Connect Docbank to it. Both paths in `helper` must be absolute.

```sh
docbank provider configure <<EOF
{"version": 1, "name": "example",
 "origin": "https://vaults.example.org", "mount_prefix": "/documents",
 "browser_origin": "https://vaults.example.org",
 "helper": ["$PWD/example-helper", "--state", "$PWD/service.json"]}
EOF
docbank provider access example "Studio documents" --wait 0
```

The last command reports that the provider is waiting for your approval. The
example service has no web page, so decide from the command line, then check
again.

```sh
./example-helper --state "$PWD/service.json" approve
docbank provider access example "Studio documents"
```

`decline` refuses every waiting open instead. The example approves an
installation for one vault and the actions it asked for, for 90 days, and its
credentials last 15 minutes.

### Requests

Every request carries `version` set to `1`, `operation`, a fresh `request_id`
UUID, this computer's `installation_id` UUID, and the connection's `origin` and
`mount_prefix`.

A discovery request carries only those envelope fields:

```json
{
  "version": 1,
  "operation": "discover",
  "request_id": "44444444-4444-4444-8444-444444444444",
  "installation_id": "11111111-1111-4111-8111-111111111111",
  "origin": "https://vaults.example.org",
  "mount_prefix": "/documents"
}
```

An `open` request adds the vault identities and requested actions:

```json
{
  "version": 1,
  "operation": "open",
  "request_id": "44444444-4444-4444-8444-444444444444",
  "installation_id": "11111111-1111-4111-8111-111111111111",
  "origin": "https://vaults.example.org",
  "mount_prefix": "/documents",
  "vault_id": "22222222-2222-4222-8222-222222222222",
  "vault_uuid": "33333333-3333-4333-8333-333333333333",
  "actions": ["read", "upload"]
}
```

Rules for the vault and open fields:

- `open`, `renew`, and `release` carry `vault_id`, the service's UUID for the
  vault, and `vault_uuid`, the Docbank vault UUID.
- `actions` is a nonempty, sorted list without repeats. Valid values are
  `"read"` and `"upload"`.
- `renew` and `release` carry `open_request_id`, set to the `request_id` from
  the `open` request that started the open.
- `renew` carries `generation`, an integer of at least `1` naming the
  credential generation to replace.
- Omit fields an operation does not use. `discover` omits all five fields,
  `open` omits `open_request_id` and `generation`, and `release` omits
  `generation`.

### Results

Every result echoes `version`, `operation`, and `request_id`, and sets
`status`.

A ready `discover` result returns `discovery`:

```json
{
  "version": 1,
  "operation": "discover",
  "request_id": "44444444-4444-4444-8444-444444444444",
  "status": "ready",
  "discovery": {
    "enabled": true,
    "can_create": true,
    "vaults": [
      {
        "id": "22222222-2222-4222-8222-222222222222",
        "name": "Studio documents",
        "vault_uuid": "33333333-3333-4333-8333-333333333333"
      }
    ]
  }
}
```

A ready `open` or `renew` result returns `access`:

```json
{
  "version": 1,
  "operation": "open",
  "request_id": "44444444-4444-4444-8444-444444444444",
  "status": "ready",
  "access": {
    "actions": ["read", "upload"],
    "mount": "https://vaults.example.org/documents/22222222-2222-4222-8222-222222222222",
    "credential": "example-credential",
    "generation": 1,
    "expires_at": "2030-01-01T00:15:00Z",
    "approval_expires_at": "2030-03-01T00:00:00Z"
  }
}
```

Allowed `status` values depend on the operation. Statuses that allow `reason`
take an optional fixed code of at most 64 lowercase ASCII letters and
underscores, never free text.

| `status` | Operations | Payload | Meaning |
| --- | --- | --- | --- |
| `ready` | `discover`, `open`, `renew` | `discovery` for `discover`; `access` with `credential` for `open` and `renew`. No `reason`. | The request succeeded. |
| `approval_required` | `open` | `approval_url`. No `reason`. | The person has not approved this open yet. They approve in their browser on the service's page. Docbank sends the same `open` request again, with the same `request_id`, until the result changes. |
| `conflict` | `open`, `renew` | `access` without `credential`, optional `reason`. | The service already answered this request with a credential. The result repeats the access facts without `credential`. |
| `released` | `release` | Envelope only. No `reason`. | The open has ended and its credentials stop working. |
| `sign_in_required` | All | Optional `reason`. | The person must sign in to the service first. |
| `denied` | All | Optional `reason`. | The service refuses this request. |
| `unavailable` | All | Optional `reason`, for example `server_unavailable`. | The helper or service cannot answer now. |

### Checks and limits

Docbank enforces these rules on the process and its result:

- Exit 0 for any valid result, including a refusal or conflict. Exit 2 when the
  request is invalid, before contacting the service. Exit 1 for any other
  failure. Docbank discards stdout when the helper exits nonzero.
- Requests are at most 16 KiB and results at most 256 KiB. Docbank stops a
  helper after 60 seconds and discards its stderr.
- Results must be a single JSON object with no unknown fields, no repeated
  keys, matching `version`, `operation`, and `request_id`, and only the fields
  allowed for that status.
- In `discovery`, `vaults` must be a JSON array, each vault must carry both
  `id` and `vault_uuid`, vault `id` values must not repeat, and each `name`
  must be nonempty UTF-8 of at most 1024 bytes without leading or trailing
  whitespace, control characters, or bidi control characters.
- In `access`, `mount` must be an HTTPS address strictly under the connection's
  `origin` and `mount_prefix`, with a clean path and no user information,
  backslashes, query, or fragment. Percent-encode only the characters a URL
  path requires, such as a space as `%20`, with uppercase hex digits.
- In `access`, `actions` must be nonempty, sorted, duplicate-free, and limited
  to actions the request asked for.
- In `access`, `generation` counts credentials for an open starting at `1`, and
  a newer generation replaces every older one. A `renew` result must return a
  `generation` greater than the request's `generation`.
- In `access`, `expires_at` and `approval_expires_at` must be UTC timestamps
  with a zero offset, and `expires_at` must not be after `approval_expires_at`.
- In `access`, `credential` is required on `ready` and must be omitted on
  `conflict`. It is at most 4096 bytes of visible ASCII without spaces, from
  `!` through `~`.
- On `approval_required`, `approval_url` must be an HTTPS address of at most
  2048 bytes with no user information or fragment. It may include a query
  string. `ValidateApprovalURL` also requires it to be on the connection's
  `browser_origin`.

## Serve a vault

A hosting service serves each vault at the `mount` address its helper returns,
under the connection's `mount_prefix`.

- Docbank sends the credential only as `Authorization: Bearer <credential>`, on
  every request, and only to that mount address. It follows no redirects, and
  answers its caller with `vault_redirect` instead of passing one on.
- `GET <mount>/vault` must answer 200 with JSON holding `vault_id`, the
  service's ID for the vault, and `vault_uuid`, the Docbank vault UUID. Docbank
  refuses to use the mount when either differs from the vault it opened.
- `<mount>/api/v1/...` serves Docbank's API for that vault. A Go service can
  serve it with `HTTPService` from `go.kenn.io/docbank/docbank`. See
  [Serve the HTTP API from your own server](../embedding.md#serve-the-http-api-from-your-own-server).
- Answer 401 when the credential is missing, expired, or replaced. Docbank
  renews the credential and resends requests without a body (`GET`, `HEAD`, and
  the vault handshake) once automatically; requests with a body, such as
  uploads, return `credential_refused` so the caller can retry.
- Answer 403 with a problem document whose `code` is `access_ended` when the
  person's access to the vault has ended. Docbank forgets the open and asks the
  provider again on the next request.
- Docbank does not forward the caller's daemon API key, cookies, or `Origin` to
  the service, and removes any `Set-Cookie` the service sends.
