# docbank documentation

This directory holds the [zensical](https://zensical.org) documentation site
and maintained contributor guides.

## Where does each page belong?

| Source | Reader question | Published route |
| --- | --- | --- |
| `website/index.html` and `website/index.md` | What is Docbank, and is it useful to me? | `/` and `/index.md` |
| `website/guide/index.html` and `website/guide.md` | How does a document move through the system? | `/guide/` and `/guide.md` |
| `docs/*.md`, `usage/`, `agents/`, and `architecture/` | How do I use, integrate, or maintain it? | `/docs/` and its child routes |
| `docs/internal/` | How is the implementation organized, and why? | Never published |

Give each fact one owning guide or reference. Link to that section elsewhere.
The product page introduces the value; the guide explains the document model;
the docs index routes readers to tasks. These pages should not duplicate the
capability guide or roadmap.

Every rendered directory route has a Markdown companion. For example,
`/docs/setup/` has `/docs/setup.md`. The build copies documentation Markdown
exactly. For the hand-written website pages, update HTML and Markdown together
so they explain the same capabilities and limitations.

`zensical.toml` defines navigation and `stylesheets/` defines the docs theme.
`zensical-docs.sh` stages the explicit public file allowlist in a temporary tree.
Checks under `scripts/` validate sources and generated links, metadata, and
assets. Those scripts and configuration files are never published. Python tools
use the locked `uv` environment.

## How is the site assembled?

`scripts/docs/build.mjs` builds the three tiers into one `site/` directory.
It copies the explicit website inputs and installers, materializes the
screenshot set from the tip of the `docs-assets` branch, and invokes
`zensical-docs.sh` to render the documentation under `/docs/`. The website uses
static HTML, CSS, and small JavaScript modules; building it does not require the
product frontend or its npm dependencies.

The build stages its output before replacing the previous site. Verification
checks local links and anchors, canonical URLs, metadata, assets, and the
publishing boundary. Each substantive HTML page must have a Markdown peer;
documentation Markdown is copied byte-for-byte, and `llms.txt` indexes every
published Markdown page. A failed build leaves the previous output in place.

Fonts are vendored in `website/fonts/`: Inter for body text and JetBrains Mono
for headings, labels, and code. Zensical's remote font loading is disabled, and
the site verifier rejects Google Fonts references. Font licenses live in
`LICENSES/` at the repository root.

## How should I write or revise a page?

Write for the person trying to use or maintain Docbank. Start with the outcome,
name who does what and the reader's next action, use short sentences, and
explain unfamiliar terms where the reader first needs them. Organize around
reader questions: put purpose and current capabilities first, separate
limitations and future work, and use only the sections the topic needs. Give
each bullet one main idea; use numbered steps for sequences, paragraphs for
rationale, and tables or diagrams for comparisons or flows. Keep exact commands,
fields, limits, authorization checks, and failure behavior when simplifying
prose.

Keep the website, its Markdown companions, `README.md`, and documentation on
message. Published documentation describes its selected release; sources on
`main` describe the candidate release in present tense.

CI checks command examples in the README, installers, and public Markdown pages against the latest release, excluding the changelog. Put unreleased examples under a visible `Not in the latest release yet` paragraph, or a `# Not in the latest release yet` comment in installers, and remove the note when the release supports them. Use `<!-- release-commands: expected-failure -->` only for literal sample text that resembles a command, such as the sentinel phrases in [Configuration](configuration.md). On the two hand-written website pages, put the note directly above the example in both the Markdown and HTML copies.

Update the section that owns the fact. Use numbered steps for a sequence and
paragraphs for the reason behind a rule. Keep limitations apart from available
capabilities. Preserve design rationale, approvals, and active exceptions,
including the conditions for removing an exception. Mark superseded designs
as historical and keep them outside normal navigation.

## What happens to specs and plans?

Use Superpowers specs, plans, and review notes as local working documents in
ignored `.superpowers/specs/` and `.superpowers/plans/` at the repository root.
Before opening or updating a pull request:

1. Check the result against the implementation and the existing guides.
2. Fold lasting contracts, rationale, and active exceptions into the owning
   architecture or functional guide. Update an existing page where possible.
3. Put unfinished work in kata and remove the working documents from the
   proposed changes. Do not preserve execution checklists, review transcripts,
   or historical pass claims as documentation.

The commit hook rejects both the local working directory and the former
Superpowers directory beneath `docs/`. Git history preserves prior designs;
contributors should be able to understand the current system from its
maintained guides.

## How do I check a change locally?

Run commands from the repository root:

1. Install the locked documentation environment once:

   ```bash
   make docs-install
   ```

2. Preview the product page, guide, and documentation together:

   ```bash
   make docs-serve
   ```

   Open `http://127.0.0.1:8000`. The server rebuilds when website sources,
   docs sources, or the screenshot manifest change. A failed rebuild leaves the
   last successful `site/` available to inspect.

3. After the final source edit, run the strict build:

   ```bash
   make docs-build
   ```

   Fix every warning. Check the rendered pages, including narrow screens when
   website copy changes. Confirm that their Markdown companions give the same
   guidance and that internal files stay outside `site/`.

## Screenshots

Screenshot generation is a separate reviewed workflow. It never runs during a
documentation build or deployment.

### Does this page need a screenshot?

Every published image is captured from a real daemon by the Playwright harness
in `frontend/screenshots/`. One failing capture blocks the whole set from
publishing, and each image must be inspected again whenever the interface
under it changes. Add one only when the reader needs to see the interface to
act on the page.

Never generate a screenshot that no page embeds. "Embedded" means a page in
`docs/`, `website/`, or the root `README.md` shows the image. That rule covers
every capture a spec writes, including viewport variants, alternate themes,
and intermediate states. When a spec needs to check a state that no page
shows, write an assertion instead of a capture.

A screenshot earns its place when:

- the reader must find a control in a dense layout or on a narrow screen;
- the result is visual, such as a grid, map, comparison, or color assignment;
- the page is an entry point (README, product page, or tour) and the image
  shows what Docbank does.

Use text instead when:

- the step names a control by its label. **Export page CSV** in bold is enough.
- the content is text, such as headers, receipts, CLI output, JSON, or an
  error. Put it in a code block so it stays searchable and easy to update.
- the image would show a confirmation or simple form that repeats the
  paragraph above it.
- it differs from an image already on the page by one field, state, or
  viewport.
- the facts are a comparison of options or states. Use a table.

### What does a new published image need?

Before adding a name to `scripts/docs-assets.txt`, make sure the image has:

1. **An owning page.** Embed it in the page that owns the fact, in the
   same change that adds the capture and the manifest entry. Other pages may
   reuse it.
2. **A reader question.** The alt text says what the reader sees. The
   surrounding text answers the question without the image.
3. **A spec in the default run.** `make docs-screenshots` must produce it with
   the environment `frontend/screenshots/run.mjs` sets. Opt-in proof specs do
   not run in CI or the default run, so they stop working unnoticed; never
   feed the published set from one. Prefer adding a capture to an existing
   spec that already seeds the right vault.
4. **A small synthetic fixture.** Seed only the data the image shows. Wait for
   visible end states; a capture that depends on catching work mid-progress
   fails on fast machines.
5. **A runtime bound.** The complete default run takes about two minutes, and
   most captures take a few seconds. Keep a new spec under 20 seconds, and
   explain in the pull request when it needs more.

When the last page stops embedding an image, remove its manifest entry and
its capture call in the same change. Keep any assertion that still guards
behavior.

The screenshot that [pull requests changing the web app or TUI](../AGENTS.md#git-rules)
must include is separate. It shows reviewers the changed interface and never
enters the published set.

### Publish a new set

Kennel captures the published set on its managed worker. Accepting a reviewed
capture is the review gate: it publishes exactly the reviewed images as a new
orphan commit on the `docs-assets` branch.

1. Queue a capture of the revision to document:
   `kennel captures request --project docbank --revision <commit>`.
2. Review every image against the published version with
   `kennel captures compare <run>`.
3. Accept the reviewed attempt with
   `kennel captures accept <run> --attempt-id <attempt> --manifest-sha256 <checksum>`.
4. [Deploy](#how-do-i-deploy-documentation). Every documentation build fetches
   the current `docs-assets` tip from GitHub, so publishing needs no source
   change.

Each build checks the fetched tip before using it. The commit must be an orphan
whose tree holds exactly the PNG files in `scripts/docs-assets.txt`, each a
valid PNG of at most 10 MiB. While a manifest change and the published set
disagree, documentation builds fail, so accept a capture of the revision that
changes the manifest before deploying it.

To build against a set you have not published, commit it as an orphan commit on
a local `docs-assets` branch and run
`DOCBANK_DOCS_USE_LOCAL_ASSET_BRANCHES=1 make docs-build`. Without that
variable, builds ignore local branches.

Run `make docs-screenshots` to check capture changes locally; it writes the
complete set beneath `.superpowers/screenshots/`. Never capture a developer
vault or publish a partial set.

## How do I deploy documentation?

Link the Vercel project once from the repository root with `make docs-link`.
Edit the documentation, then deploy the files in your working directory:

```bash
make docs-deploy
```

Uncommitted edits are included. Do not add release-tag, commit-SHA, ancestry,
clean-worktree, or changed-path requirements to `make docs-deploy`.
Documentation patches can be deployed independently of software releases. Keep
published claims accurate for the version they describe. A maintainer must
authorize each deployment.

A software release's own changelog entry is added after the tag and GitHub
release exist, in a documentation-only follow-up pull request using the final
published notes and date (wording-only fixes may ship with it), and the site is
then deployed from `main`. That post-tag commit need not be inside the software
tag and does not require a patch release as long as it does not advertise
behavior absent from the released binary.

The command checks Vercel's upload report against the public file allowlist and
10 MiB limit used in CI. An extra file or failed dry run stops deployment before
upload. It then runs `vercel deploy --prod --yes`; Vercel builds the site and
publishes the successful deployment. Deployment does not generate
screenshots, build the product, run Docker, or install frontend dependencies.

Vercel's project settings redirect `docbank.ai` to `www.docbank.ai`. Keep domain
redirects there; a reverse redirect in `vercel.json` makes asset requests loop
between the two domains.

The protected `Deploy documentation` workflow deploys the branch or tag selected
when you run it. It has no automatic push, pull-request, tag, or release trigger.

CI checks local files selected by `.vercelignore` against the upload allowlist
and 10 MiB limit. This check runs on pull requests and `main` without Vercel
credentials or API calls. The production wrapper checks Vercel's actual dry-run
report before upload. Production deployment requires
the `VERCEL_TOKEN`, `VERCEL_ORG_ID`, and `VERCEL_PROJECT_ID` secrets on the
protected `production` environment.

## Documentation boundary

- User- and agent-facing pages explain shipped capabilities, exact contracts,
  and current limitations. They do not inventory future commands or endpoints.
- Public Architecture pages explain product behavior and durable boundaries.
  A future contract belongs there only when it materially explains design
  intent, and is always isolated under an explicit `!!! info "Planned"`
  admonition.
- `internal/` is the definitive developer description of how the system works
  and why. Update it in place with implementation changes; revise the matching
  public Architecture page when user-visible behavior or boundaries change.
- `roadmap.md` is the one high-level public view of product direction and
  status. It is not an execution ledger.
- Kata is the sole source of truth for actionable work, sequencing, ownership,
  blockers, and completion state. Do not copy that state into documentation.
