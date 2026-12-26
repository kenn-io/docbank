# Render documents to PDF

`document/renderpdf` converts byte-verified office sources to bounded PDFs
through an operator-pinned LibreOffice installation. It owns conversion
provenance and grants no upload authority.

See [renderer setup](../document-understanding.md#set-up-the-renderer) for
Linux and AppArmor requirements, installation, executable pinning, runtime
discovery, and a complete policy example. The
[conversion guide](../document-understanding.md#convert-a-source) describes
format restrictions and the XML token limit, including embedded image data.

## Conversion stages

The converter reads the source once, checks its declared size and SHA-256, and
detects its real format. Eight profiles normalize Writer sources to FODT,
presentations to FODP, and spreadsheets to FODS. DOCX keeps its OOXML warm-up;
the other profiles use a trusted flat ODF warm-up for their family.

LibreOffice imports the original inside a Linux private-root sandbox and writes
a bounded FODT, FODP, or FODS file. The converter scans those exact bytes with
`encoding/xml`. Web and email links on text and shapes pass when they
require a click. Local template paths, including shares written as `\\server\` or `file:////server/`, and hostless `file:` URLs such as `file:///templates/letter.ott` need no approval.
Other template addresses need approval, including ones that fail to parse.
Other supported hyperlinks and linked images, sheets, and sections
return `ErrOfficeExternalReference` after the full scan.
A caller can use
`Policy.WithOfficeExternalReferences` to approve those references for one
source SHA-256. The digest and approval change the policy fingerprint in
the receipt. Both stages retain their original sandbox restrictions.

The scan rejects XML Base, scripts, event handlers, DDE, database sources,
formulas that use `WEBSERVICE` or contain a `file:`, `http:`, `https:`, or `ftp:` address,
charts, and active objects such as OLE,
plugins, applets, and nested documents. Internal fragment links and embedded
raster images remain valid. The scanner accepts empty Basic library metadata,
presentation layout placeholders, and local spreadsheet filter and sort ranges.

Only admitted flat ODF reaches the second private-root LibreOffice process.
That process writes the PDF. The converter verifies each stage attestation, binds
source, normalized, and PDF identities in the receipt, bounds the bytes, counts
pages with `formatdetect.CountPDFPages`, and publishes no result after a
failure.

## Isolation

`document/internal/providerutil/sandbox` owns two separate Linux policies.
Trafilatura uses strict exec mode with its baseline narrow Landlock paths and
complete socket deny list. Render stages use private-root-v1.

Private-root-v1 discovers the declared runtime during operator setup. The
parent creates a unique temporary root and removes it after the launcher
exits. Inside its mount namespace, the launcher mounts tmpfs at that root,
copies each regular runtime file once to its declared guest path, and checks
the copied bytes against the manifest. Special files and runtime identity
mismatches fail before the renderer starts. The old root is detached with
`pivot_root` before the renderer can create an AF_UNIX socket. LibreOffice
mode permits AF_UNIX as a fixed launcher policy. All other socket families
are denied.

The root contains only generated configuration, declared runtime files, a
bounded `/work` tmpfs, private `/tmp`, and proc and device entries.
Runtime data mounts are noexec. ELF executables and shared objects, including
mode-0644 `libmergedlo.so`, keep executable mappings. The private
profile disables macros and active content and prevents link updates.

The launcher verifies the sealed executable and bounds runtime entries and
bytes. Before caller bytes enter `/work`, each stage converts a fixed,
digest-pinned trusted fixture with the exact stage arguments. A trusted
fixture conversion may retry exit 81 once in the same profile. The launcher
then removes every non-profile warm-up artifact, restores and verifies the
exact fixed security settings, writes the caller input, and runs that conversion
once. Caller failures publish no bytes. Non-Linux callers need an injected
audited runner.

## Receipt and source

`Receipt` binds detected format, source extension, original size and
SHA-256, normalized flat ODF size and SHA-256, PDF size and SHA-256, page count,
policy fingerprint, converter version, runtime identity, and runner identity.
`Result.PDF` and `Result.Receipt` return copies.
`Result.Source` returns a fresh `application/pdf` source over
the exact counted bytes.

The receipt records provenance. It grants no upload permission. A later caller
must perform its own capability, consent, and upload authorization checks.

The Mistral adapter is one such caller. When its `PolicyConfig.RenderPDF` is
configured, an authorization for any of the eight profiles uses the manifest's
PDF request authority, then `renderpdf.Convert` produces one counted PDF before
provider egress. Mistral checks the generated PDF against its own byte and page
limits, keeps that PDF for retries, and returns the original family and source
hash alongside the generated PDF hash. The render policy fingerprint becomes
part of the Mistral policy identity. Native office capability-probe observations
remain separate and do not authorize this route. The processor keeps the
original page units. Rendered Word keeps complete page evidence. Presentations
and spreadsheets use generic degraded provenance because PDF pages do not
identify their original units.
