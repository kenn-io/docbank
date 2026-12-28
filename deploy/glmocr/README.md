# Local GLM-OCR deployment

This deployment runs the complete GLM-OCR document pipeline on an NVIDIA ARM64 (GB10) or amd64 host. An internal vLLM engine recognizes regions; the GLM-OCR SDK performs
PDF rendering, layout detection, ordered region OCR, and Markdown formatting.
Only the page-aware SDK endpoint is published, on loopback port `30004`.

## Pinned artifacts and licenses

| Artifact | Immutable reference | License |
| --- | --- | --- |
| GLM-OCR model | `zai-org/GLM-OCR@ca5d8b3e287e52589e37c28385d9655ee4372f9d` | MIT |
| GLM-OCR SDK | `zai-org/GLM-OCR@cef4d0ea120d1741f5cefe8985eee45f6c8eff1d` | Apache-2.0 |
| PP-DocLayoutV3 | `PaddlePaddle/PP-DocLayoutV3_safetensors@97d101e6db2642e162a1d05392d1b0231c91033e` | Apache-2.0 |
| vLLM image | `vllm/vllm-openai:v0.19.0-ubuntu2404@sha256:69234fc31ff1d5e1687b2f06bba39e0f8c58dd4755f0508dbe0595cd3692b851` | Apache-2.0 |

The container build installs the SDK from its Git commit and uses artifact
hashes to pin every package that it adds to the immutable vLLM base, including
Transformers `5.15.1`, safetensors `0.8.0`, PyMuPDF `1.27.2.3`, and Gunicorn
`23.0.0`. PyMuPDF embeds MuPDF `1.27.2`; the image build fails if either runtime
version differs. This
avoids the heap out-of-bounds write in
[CVE-2026-3308](https://nvd.nist.gov/vuln/detail/CVE-2026-3308), which affects
MuPDF through `1.27.0`. The newer
Transformers build is required for PP-DocLayoutV3 and GLM-OCR architecture
support. The build imports the SDK, PyTorch, PyMuPDF, and Transformers before
publishing the image.

The image updates Ubuntu's CA package and pins pip `26.2.2` and certifi
`2026.10.19` for the eMudhra certificate-trust fixes. A checksum-pinned pip
wheel bootstraps the virtual environment without using the base image's old
ensurepip wheel or pip client. Model downloads use this rebuilt image too.

`safe_server.py` is the public service boundary. It accepts one bounded PDF or
image data URI, decodes it into a mode-`0600` file on the container's private
tmpfs, deletes it after parsing, and never logs request data. It reports backend
failures and empty recognition as errors instead of returning an empty success.
One synchronous API worker serializes requests and makes Gunicorn's 600-second
worker timeout an inference deadline. A restarted worker removes any staged file
left by a forced timeout before accepting another document.
At startup it verifies every file in both pinned model snapshots, the service
adapter, image recipe, pipeline configuration, added Python dependencies, SDK
source revision, and renderer versions. It refuses to start on a mismatch. The
immutable base-image digest is also part of the deployment identity. Internal
engine middleware verifies its own adapter, model snapshot, vLLM version,
process arguments, and relevant environment before health or inference can
succeed. Responses carry the same fingerprint that Docbank includes in its
policy identity. ARM64 and amd64 hosts report the same deployment fingerprint, which pins the multi-platform image index and settings but does not record the architecture or GPU that produced a result.
The adapters and deployment manifest are copied into the image
rather than mounted from the host, so the running code changes only when the
image is rebuilt.

## Install

Choose an owner-private model directory outside a source checkout, then copy
this deployment and build its patched download client before fetching models.
The containers run as `GLMOCR_USER`, the `uid:gid` that owns the model
directory:

```bash
umask 077
export GLMOCR_MODEL_ROOT=/var/lib/docbank-glmocr/models
export GLMOCR_USER="$(id -u):$(id -g)"
sudo install -d -m 0700 -o "$USER" -g "$USER" "$GLMOCR_MODEL_ROOT"
sudo install -d -m 0755 /opt/docbank-glmocr
sudo install -m 0644 Dockerfile compose.yaml config.yaml deployment.json \
  engine_identity.py requirements.lock safe_server.py /opt/docbank-glmocr/
GLMOCR_MODEL_ROOT=/var/lib/docbank-glmocr/models \
  sudo --preserve-env=GLMOCR_MODEL_ROOT,GLMOCR_USER \
  docker compose --project-directory /opt/docbank-glmocr build
```

Download only the two pinned public model repositories through the rebuilt
image:

```bash
docker run --rm --user "$GLMOCR_USER" -e HOME=/tmp \
  -v "$GLMOCR_MODEL_ROOT:/models" \
  --entrypoint hf \
  docbank-glmocr:ef1d6a22b4e8 \
  download zai-org/GLM-OCR \
  --revision ca5d8b3e287e52589e37c28385d9655ee4372f9d \
  --local-dir /models/glm-ocr

docker run --rm --user "$GLMOCR_USER" -e HOME=/tmp \
  -v "$GLMOCR_MODEL_ROOT:/models" \
  --entrypoint hf \
  docbank-glmocr:ef1d6a22b4e8 \
  download PaddlePaddle/PP-DocLayoutV3_safetensors \
  --revision 97d101e6db2642e162a1d05392d1b0231c91033e \
  --local-dir /models/pp-doclayout-v3

GLMOCR_MODEL_ROOT=/var/lib/docbank-glmocr/models \
  sudo --preserve-env=GLMOCR_MODEL_ROOT,GLMOCR_USER \
  docker compose --project-directory /opt/docbank-glmocr config --quiet
```

Install the lifecycle unit and its non-secret environment file:

```bash
printf 'GLMOCR_MODEL_ROOT=%s\nGLMOCR_USER=%s\n' "$GLMOCR_MODEL_ROOT" "$GLMOCR_USER" | \
  sudo tee /etc/docbank-glmocr.env >/dev/null
sudo chmod 0600 /etc/docbank-glmocr.env
sudo cp docbank-glmocr.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now docbank-glmocr.service
```

The service has no hosted-provider credentials. Both containers run as
`GLMOCR_USER` with a read-only root filesystem and no added privileges. The
model engine is visible only to the private Compose network. The document endpoint is bound to
`127.0.0.1:30004`; do not change it to a wildcard address without adding an
authenticated reverse proxy and a new privacy review.

Loopback is a network exposure boundary, not local-service authentication. This
deployment profile assumes a dedicated or single-user host where local users are
trusted. Do not use it on a host shared with mutually untrusted local accounts;
use an owner-restricted Unix socket or mutually authenticated transport for that
threat model.

The deployment fingerprint detects stale service versions and separates their
derived output. It is not cryptographic authentication of the local listener;
that guarantee depends on the single-user host assumption above.

## Verify

Health confirms that the page-aware pipeline is ready and reports the expected
deployment fingerprint:

```bash
curl --fail --silent http://127.0.0.1:30004/health
```

A real smoke test must submit a synthetic image or PDF as a data URI and check
that `model` is `glm-ocr` and `json_result` contains ordered page arrays. A
successful `/health` response alone does not prove that inference works. The
Docbank client also requires the same fingerprint on the OCR response before it
attributes output to this deployment.

Verify GPU execution while that smoke test is active:

```bash
nvidia-smi pmon -c 1
docker stats --no-stream docbank-glmocr-engine-1 docbank-glmocr-api-1
```

The vLLM engine checks for 12 percent of GPU memory at startup, uses a 2.5 GiB
KV cache, and accepts four concurrent sequences. The earlier GB10 profile used
about 12.6 GiB; memory use with this cache setting and amd64 inference remain
untested. The SDK uses four region workers and a single-page
layout batch. Triton and the layout model need executable private tmpfs caches
for JIT-compiled GPU kernels; the rest of each container filesystem is
read-only.

## GB10 measurements and synthetic benchmark

Measured with the repository's synthetic fixtures on an NVIDIA DGX Spark-class
GB10 system:

These measurements predate the PyMuPDF `1.27.2.3` renderer refresh. The model,
layout, and vLLM pins are unchanged, but the deployment fingerprint changed.
Treat these numbers as a baseline until the rebuilt image passes the same
benchmark.

| Process | Container RSS | NVIDIA reported memory |
| --- | ---: | ---: |
| vLLM engine | 4.36 GiB | 12,901 MiB |
| layout/API | 2.06 GiB | 1,279 MiB |

The downloaded GLM-OCR snapshot uses 2.5 GiB on disk; PP-DocLayoutV3 uses
128 MiB. Their primary safetensors SHA-256 values are
`a16eb0de98d199293371c560f95f83130d2a2c9612449df16839f08ff9498815`
and `5ea422c6cc5fe759a47e1357c35639b58173508e025a3131cbe4b6ac59e2b85e`.

The repository benchmark generator creates only synthetic data. The runner
counts a case as functional only when the model, deployment
fingerprint, and page count match; token and Markdown checks remain quality
observations.

A warm run processed nine pages across eight cases in 3.878 seconds (2.321
pages/second):

| Case | Result |
| --- | --- |
| ordinary text | 2/2 markers, ordered |
| multi-column | 4/4 markers in expected reading order |
| table | 2/2 markers; structured HTML table |
| formula | formula markup present; 1/2 literal markers |
| multilingual | 3/3 English, Spanish, French, and Chinese markers |
| poor scan | 2/2 markers |
| handwriting-style | 2/2 markers |
| two-page PDF | two page arrays and 2/2 markers |

Generate and run the same private, disposable benchmark outside the checkout:

```bash
python3 deploy/ocr-benchmark/generate_fixtures.py /tmp/docbank-ocr-fixtures
python3 deploy/ocr-benchmark/benchmark.py /tmp/docbank-ocr-fixtures
```

The formula case is the clearest known quality limitation: the service emitted
LaTeX-style markup but separated the synthetic `sqrt` lettering and distorted
part of the Euler expression. The fixture uses a script font to approximate
handwriting; it is not a representative handwritten corpus. No comparison to
Mistral quality has been made.

PaddleOCR-VL-1.5 was evaluated as the comparison candidate. Its Apache-2.0
model and complete two-stage pipeline are suitable in principle, and Paddle's
Blackwell guide provides an SM120 image. A benchmark was not practical in this
run because the official Baidu container registry timed out while resolving
the versioned SM120 image, before any model or document was sent. Do not infer
relative quality from the missing Paddle result.

## Upgrade and rollback

Treat the model, SDK, layout, pipeline configuration, dependency lock,
adapters, engine command, engine environment, and image recipe as one output
identity. Update the deployment manifest and Go policy together, build a newly
tagged image, run the synthetic benchmark, and only then change the systemd
deployment.

### Upgrade a deployment that runs as root

Earlier versions ran both containers as root and had no `GLMOCR_USER`. The
deployment fingerprint is the same, so Docbank keeps its existing OCR output.

1. Give the downloaded models to the account that will run the containers:

   ```bash
   sudo chown -R "$(id -u):$(id -g)" /var/lib/docbank-glmocr/models
   ```

2. Repeat the [install](#install) commands, except the two model downloads.
   Rebuild the image even though its tag is the same: files that an earlier
   install copied into it may be readable only by root.
3. Run `sudo systemctl restart docbank-glmocr.service`.

### Regenerate the deployment identity

`deployment.json` pins the SHA-256 of `safe_server.py`, `engine_identity.py`,
`Dockerfile`, `requirements.lock`, and `config.yaml`, and the Go package
`document/glmocr` pins the same digests plus the fingerprint of the whole
manifest. Changing any of those five files therefore needs three edits in one
change; `go test ./document/glmocr/` fails until they agree.

1. Recompute the digests of the changed files and write them into
   `deployment.json` (`adapter_sha256`, `engine_adapter_sha256`,
   `image_recipe_sha256`, `dependency_lock_sha256`, `pipeline_config_sha256`):

   ```bash
   sha256sum safe_server.py engine_identity.py Dockerfile requirements.lock config.yaml
   ```

2. Recompute the manifest fingerprint from the canonical JSON encoding
   (sorted keys, no whitespace) and update the matching `Default*SHA256`
   constants and `DefaultDeploymentFingerprint` in `document/glmocr/policy.go`:

   ```bash
   python3 -c 'import hashlib, json; print(hashlib.sha256(json.dumps(json.load(open("deployment.json")), sort_keys=True, separators=(",", ":")).encode()).hexdigest())'
   ```

3. Replace the image tag in `compose.yaml` with the first twelve characters of
   the new fingerprint so a rebuilt image is never confused with the previous
   deployment.

Rollback does not modify any other model or service:

```bash
sudo systemctl disable --now docbank-glmocr.service
sudo docker compose --project-directory /opt/docbank-glmocr \
  --env-file /etc/docbank-glmocr.env down
```

Restore the previous `/opt/docbank-glmocr` files and model directories, then
enable the unit again. Keep old immutable model directories until the new
deployment passes health and real OCR smoke tests. Removing this deployment is
limited to its two containers, image tag, unit, and owner-private model root;
never prune the shared Docker or model stores as part of rollback.
