// Package vision describes sanitized photo previews through a compatible chat endpoint.
package vision

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/glmocr"
	"go.kenn.io/docbank/document/internal/providerutil"
	"go.kenn.io/docbank/internal/recordtime"
)

const AdapterContract = document.VisionAdapterContract
const ProviderID = "compatible-vision.describe-v1"

const detectionPrompt = `Find every visible face in this photograph. Return strictly valid JSON, no markdown or commentary: {"faces":[{"box":{"x":0.1,"y":0.2,"width":0.2,"height":0.3},"roll":0,"facing":1,"eyes_open":true,"smile":false}]}. Boxes use normalized coordinates in this oriented preview. Roll is clockwise radians in [-pi,pi], measured from upright in this preview. Facing is a score in [0,1], with 1 facing the camera. Use null when a measurement is unavailable. Do not identify people. Return {"faces":[]} when no faces are visible.`
const MaxRequestTimeout = 10 * time.Minute

// MaxResponseBytes bounds a provider reply, so a configured limit cannot exceed it.
const MaxResponseBytes = 1 << 20
const InputProfile = "grid-jpeg-512-metadata-stripped-v1"

// ErrInvalidTrustBoundary rejects a trust boundary without a network provider.
var ErrInvalidTrustBoundary = errors.New("vision trust boundary must be operator_network or hosted_provider")

// ErrUnknownTask rejects a descriptor ID without a vision task.
var ErrUnknownTask = errors.New("unknown vision descriptor")

var captionListMarker = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+`)
var captionStrong = regexp.MustCompile(`\*\*([^*]+)\*\*`)
var captionEmphasis = regexp.MustCompile(`\*([^*\s](?:[^*]*[^*\s])?)\*`)
var captionUnderscore = regexp.MustCompile(`(^|[^\pL\pN_])_([^_\s](?:[^_]*[^_\s])?)_($|[^\pL\pN_])`)
var captionMarkdown = []*regexp.Regexp{
	captionStrong, captionEmphasis,
	regexp.MustCompile(`(?m)^\s*#\s`), regexp.MustCompile(`\[[^\]]+\]\([^)]+\)`), regexp.MustCompile(`(?m)^\s*>\s`),
	regexp.MustCompile(`(?m)^\s*[-*]\s`), regexp.MustCompile(`(?m)^\s*\d+\.\s`), captionUnderscore,
}

const prompt = `Look at this photograph and describe what is visible. Output strictly valid JSON, no markdown or commentary:
{"caption":"...","tags":["..."],"visible_text":"...","rotation":null}
Rotation: clockwise correction in degrees, 0, 90, 180, or 270; use null when uncertain. Caption: 1 to 3 neutral English sentences, at most 300 characters, plain text. Tags: up to 10 free-text English tags, most salient first, describing subjects, scenes, settings, mood, weather, time of day. Visible text: make a best-effort transcription of legible text from this 512px preview, without interpreting it. Leave unclear text out rather than inventing it. Do not name specific people, invent place names, or include camera/lens metadata. Return empty strings and an empty tag array when nothing can be described.`
const provider = providerutil.Provider("vision")

type Profile struct {
	DescriptorID     string
	Origin           string
	Model            string
	TrustBoundary    document.RenditionTrustBoundary
	SecretBinding    string
	RequestTimeout   time.Duration
	MaxResponseBytes int64
}

type Provider struct {
	profile    Profile
	descriptor document.RenditionDescriptor
	http       *http.Client
	prompt     string
	tokens     int
	credential providerutil.Credential
}

// IsGLMOCR reports whether a scanned-page model uses plain text.
func IsGLMOCR(model string) bool {
	return strings.Contains(strings.ToLower(path.Base(model)), "glm-ocr")
}

// taskPrompt selects a task's prompt and completion budget. Detection output grows with each face.
func taskPrompt(id, model string) (string, int, error) {
	switch id {
	case document.PDFPagesProviderID:
		if IsGLMOCR(model) {
			return glmocr.LlamaPrompt, glmocr.LlamaMaxTokens, nil
		}
		return pdfPagesPrompt, 8192, nil
	case UnderstandingProviderID:
		return understandingPrompt, 8192, nil
	case ProviderID:
		return prompt, 2048, nil
	case document.FaceDetectionProviderID:
		return detectionPrompt, 4096, nil
	default:
		return "", 0, ErrUnknownTask
	}
}

// Descriptor pins the selected task as well as its model and input policy.
func Descriptor(id, model string, trust document.RenditionTrustBoundary) (document.RenditionDescriptor, error) {
	text, _, err := taskPrompt(id, model)
	if err != nil {
		return document.RenditionDescriptor{}, err
	}
	return descriptorForPrompt(id, model, trust, text)
}

// PreviousPDFDescriptor identifies profiles written when all PDF readers used JSON.
func PreviousPDFDescriptor(model string, trust document.RenditionTrustBoundary) (document.RenditionDescriptor, error) {
	return descriptorForPrompt(document.PDFPagesProviderID, model, trust, pdfPagesPrompt)
}

func descriptorForPrompt(id, model string, trust document.RenditionTrustBoundary, text string) (document.RenditionDescriptor, error) {
	if trust != document.RenditionTrustOperatorNetwork && trust != document.RenditionTrustHostedProvider {
		return document.RenditionDescriptor{}, ErrInvalidTrustBoundary
	}
	if model == "" || len(model) > 255 || model != strings.TrimSpace(model) || strings.ContainsAny(model, "\r\n\x00") {
		return document.RenditionDescriptor{}, errors.New("vision model is invalid")
	}
	contract, inputProfile := AdapterContract, InputProfile
	formats := []document.RenditionFormatCapability{{MediaFamily: "image", MediaType: "image/jpeg", InputKind: document.RenditionInputDerivedUpload}}
	if id == UnderstandingProviderID {
		contract, inputProfile, formats = UnderstandingAdapterContract, "original-image-max16mib-labeled-units-v5", nil
		for _, mediaType := range []string{"image/jpeg", "image/png", "image/webp"} {
			formats = append(formats, document.RenditionFormatCapability{MediaFamily: "image", MediaType: mediaType, InputKind: document.RenditionInputOriginalFile})
		}
	}
	if id == document.PDFPagesProviderID {
		contract, inputProfile = document.PDFPagesAdapterContract, "pdf-pages-jpeg-1600-scanned-v2"
		if text == glmocr.LlamaPrompt {
			inputProfile = "pdf-pages-jpeg-1600-min120dpi-max2048-scanned-v1"
		}
		formats = []document.RenditionFormatCapability{{MediaFamily: "pdf", MediaType: "application/pdf", InputKind: document.RenditionInputOriginalFile}}
	}
	fingerprint := providerutil.SHA256Hex([]byte(contract + "\x00" + model + "\x00" + inputProfile + "\x00" + text))
	return document.NewRenditionDescriptor(document.RenditionDescriptor{ID: id, ContractVersion: document.RenditionProviderContractVersion, PolicyFingerprint: fingerprint, TrustBoundary: trust, SupportedFormats: formats, ReturnsStructured: true, ArtifactRoles: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured}})
}

// DisclosureFingerprint binds consent to the exact destination and deployment.
func DisclosureFingerprint(descriptor document.RenditionDescriptor, endpoint, deployment string) string {
	return providerutil.SHA256Hex([]byte(strings.Join([]string{AdapterContract, descriptor.ID, descriptor.Fingerprint, endpoint, deployment}, "\x00")))
}

// ValidateOrigin accepts a provider root origin under the selected trust boundary.
func ValidateOrigin(origin string, trust document.RenditionTrustBoundary) (string, error) {
	return provider.ValidateOrigin(origin, trust)
}

func New(profile Profile, secrets providerutil.SecretResolver, client *http.Client) (*Provider, error) {
	descriptor, err := Descriptor(profile.DescriptorID, profile.Model, profile.TrustBoundary)
	if err != nil {
		return nil, err
	}
	origin, err := ValidateOrigin(profile.Origin, profile.TrustBoundary)
	if err != nil {
		return nil, err
	}
	profile.Origin = origin
	if profile.RequestTimeout <= 0 || profile.RequestTimeout > MaxRequestTimeout || profile.MaxResponseBytes <= 0 || profile.MaxResponseBytes > MaxResponseBytes {
		return nil, errors.New("vision request bounds are invalid")
	}
	credential := providerutil.BearerCredential(profile.SecretBinding, secrets)
	if err := credential.Validate(provider); err != nil {
		return nil, err
	}
	if client == nil {
		return nil, errors.New("vision HTTP client is required")
	}
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	text, tokens, _ := taskPrompt(profile.DescriptorID, profile.Model)
	return &Provider{prompt: text, tokens: tokens, profile: profile, descriptor: descriptor, http: &copyClient, credential: credential}, nil
}

func (p *Provider) Descriptor() document.RenditionDescriptor {
	return providerutil.CloneDescriptor(p.descriptor)
}

type part struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}
type imageURL struct {
	URL string `json:"url"`
}
type message struct {
	Role    string `json:"role"`
	Content []part `json:"content"`
}
type request struct {
	Model               string    `json:"model"`
	Messages            []message `json:"messages"`
	MaxCompletionTokens int       `json:"max_completion_tokens"`
}
type response struct {
	Choices []struct {
		Message struct {
			Content *string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

func (p *Provider) describe(ctx context.Context, data []byte, mediaType, text string, tokens int, expiresAt string) ([]byte, error) {
	body, err := json.Marshal(request{Model: p.profile.Model, Messages: []message{{Role: "user", Content: []part{{Type: "text", Text: text}, {Type: "image_url", ImageURL: &imageURL{URL: "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)}}}}}, MaxCompletionTokens: tokens})
	if err != nil {
		return nil, err
	}
	var operation *providerutil.Operation
	if expiresAt == "" {
		operation = providerutil.NewResumedOperation(ctx, provider, p.profile.RequestTimeout)
	} else {
		operation, err = providerutil.NewOperation(ctx, provider, expiresAt, p.profile.RequestTimeout)
		if err != nil {
			return nil, err
		}
	}
	defer operation.Cancel()
	executor := providerutil.Executor{Provider: provider, HTTP: p.http, Origin: p.profile.Origin,
		RequestTimeout: p.profile.RequestTimeout, MaxResponseBytes: p.profile.MaxResponseBytes, Credential: p.credential}
	var usage providerutil.Usage
	res, err := executor.Do(operation, &usage, providerutil.Request{Stage: providerutil.StageResult,
		Method: http.MethodPost, Path: "/v1/chat/completions", ContentType: providerutil.JSONMediaType, Body: body,
		// A transport retry would resend the photo after the operation's last check.
		NoReplay: true})
	if err != nil {
		return nil, err
	}
	if !res.Success() {
		var refusal struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		var cause error
		if res.Status == http.StatusBadRequest && json.Unmarshal(res.Body, &refusal) == nil && refusal.Error.Code == "content_filter" {
			cause = errPageUnreadable
		}
		return nil, provider.StatusError(providerutil.StageResult, res.Status, res.RetryAfter, cause)
	}
	raw := res.Body
	var decoded response
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, provider.Classified(document.RenditionErrorTransient, "invalid vision response", err)
	}
	if len(decoded.Choices) == 1 && decoded.Choices[0].FinishReason == "content_filter" {
		return nil, provider.Classified(document.RenditionErrorPolicyRejected, "vision response was filtered", errPageUnreadable)
	}
	if len(decoded.Choices) != 1 || decoded.Choices[0].FinishReason == "length" {
		var cause error
		if len(decoded.Choices) == 1 {
			cause = errPageCutOff
		}
		return nil, provider.Classified(document.RenditionErrorTransient, "vision response is incomplete", cause)
	}
	content := decoded.Choices[0].Message.Content
	if content == nil {
		return nil, provider.Classified(document.RenditionErrorTransient, "vision response has no content", errPageUnreadable)
	}
	return []byte(*content), nil
}

// Parse cleans a reply field by field. A caption, tag, or visible text that is
// invalid or of the wrong type is dropped alone, and over-long visible text is
// clipped, so one bad field never discards the rest. Text around the first JSON
// object is ignored. The object must contain at least one description field.
func Parse(raw []byte) (document.PhotoDescription, error) {
	decoder := firstObjectDecoder(raw)
	if decoder == nil {
		return document.PhotoDescription{}, errors.New("vision response has no JSON object")
	}
	var fields struct {
		Rotation    jsontext.Value `json:"rotation"`
		Caption     jsontext.Value `json:"caption"`
		Tags        jsontext.Value `json:"tags"`
		VisibleText jsontext.Value `json:"visible_text"`
	}
	if err := json.UnmarshalDecode(decoder, &fields); err != nil {
		return document.PhotoDescription{}, err
	}
	if len(fields.Caption)+len(fields.Tags)+len(fields.VisibleText)+len(fields.Rotation) == 0 {
		return document.PhotoDescription{}, errors.New("vision response has no description field")
	}
	out := document.PhotoDescription{Tags: []string{}}
	var angle int
	if len(fields.Rotation) > 0 && string(fields.Rotation) != "null" && json.Unmarshal(fields.Rotation, &angle) == nil && slices.Contains([]int{0, 90, 180, 270}, angle) {
		out.Rotation = new(angle)
	}
	var caption string
	if json.Unmarshal(fields.Caption, &caption) == nil {
		caption = captionListMarker.ReplaceAllString(caption, "")
		caption = captionStrong.ReplaceAllString(caption, "$1")
		caption = captionEmphasis.ReplaceAllString(caption, "$1")
		caption = captionUnderscore.ReplaceAllString(caption, "$1$2$3")
		out.Caption = strings.Join(strings.Fields(caption), " ")
		if utf8.RuneCountInString(out.Caption) > 300 || strings.ContainsAny(out.Caption, "`\x00") || slices.ContainsFunc(captionMarkdown, func(pattern *regexp.Regexp) bool { return pattern.MatchString(caption) }) {
			out.Caption = ""
		}
	}
	var text string
	if json.Unmarshal(fields.VisibleText, &text) == nil {
		out.VisibleText = strings.TrimSpace(strings.ReplaceAll(text, "\x00", ""))
		if len(out.VisibleText) > document.MaxPhotoTextBytes {
			out.VisibleText = out.VisibleText[:document.MaxPhotoTextBytes]
			for !utf8.ValidString(out.VisibleText) {
				out.VisibleText = out.VisibleText[:len(out.VisibleText)-1]
			}
		}
	}
	var tags []jsontext.Value
	if json.Unmarshal(fields.Tags, &tags) != nil {
		tags = nil
	}
	// Strip disallowed characters only; the store owns NFC identity and deduplication.
	for _, rawTag := range tags {
		var raw string
		if json.Unmarshal(rawTag, &raw) != nil {
			continue
		}
		tag := strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.S, r) && r != '+' || r >= 0x180b && r <= 0x180d || r >= 0xfe00 && r <= 0xfe0f || r >= 0xe0100 && r <= 0xe01ef {
				return -1
			}
			return r
		}, raw)
		tag = strings.Join(strings.Fields(tag), " ")
		tag = strings.TrimFunc(tag, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && r != '+' && r != '#'
		})
		// The store keeps the NFC form, which can be longer than what the provider sent.
		if len(norm.NFC.String(tag)) <= document.MaxPhotoTagBytes && strings.ContainsFunc(tag, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
			out.Tags = append(out.Tags, tag)
		}
	}
	out.Tags = out.Tags[:min(10, len(out.Tags))]
	return out, nil
}

func firstObjectDecoder(raw []byte) *jsontext.Decoder {
	start := bytes.IndexByte(raw, '{')
	if start < 0 {
		return nil
	}
	return jsontext.NewDecoder(bytes.NewReader(raw[start:]))
}

func (p *Provider) Render(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization) (document.RenditionResult, error) {
	if p.descriptor.ID == document.PDFPagesProviderID {
		return p.renderPDFPages(ctx, upload, authorization)
	}
	if p.descriptor.ID == UnderstandingProviderID {
		return p.renderUnderstanding(ctx, upload, authorization)
	}
	started := recordtime.Now().UTC()
	meta := upload.Metadata()
	if meta.InputKind != document.RenditionInputDerivedUpload || meta.ByteLength > 4<<20 {
		return document.RenditionResult{}, provider.Classified(document.RenditionErrorPolicyRejected, "vision requires a bounded preview upload", nil)
	}
	data, err := providerutil.ReadAuthorizedUpload(ctx, upload, meta, string(provider))
	if err != nil {
		return document.RenditionResult{}, err
	}
	raw, err := p.describe(ctx, data, "image/jpeg", p.prompt, p.tokens, authorization.ExpiresAt)
	if err != nil {
		return document.RenditionResult{}, err
	}
	var value any
	if p.descriptor.ID == document.FaceDetectionProviderID {
		value, err = ParseFaces(raw)
	} else {
		value, err = Parse(raw)
	}
	if err != nil {
		return document.RenditionResult{}, provider.Classified(document.RenditionErrorTransient, "invalid vision result", err)
	}
	payload, err := json.Marshal(value)
	if err != nil {
		return document.RenditionResult{}, err
	}
	checksum := providerutil.SHA256Hex(payload)
	receipt, err := providerutil.NewReceipt(provider, providerutil.Receipt{Descriptor: p.descriptor, Authorization: authorization, SourceSHA256: authorization.SourceSHA256, UploadSHA256: meta.SHA256, OperationID: "describe-" + authorization.RenditionRequestFingerprint, StartedAt: started, CompletedAt: recordtime.Now().UTC(), Usage: document.RenditionUsage{Requests: 1, InputBytes: meta.ByteLength, OutputBytes: int64(len(raw)), Units: 1}})
	if err != nil {
		return document.RenditionResult{}, err
	}
	evidence := providerutil.DegradedEvidence("image", "", "photo description is a proposal without source coordinates")
	evidence.Artifacts = []document.SourceEvidenceArtifactV1{{ProviderID: "description", Pointer: "description.json", Role: document.EvidenceArtifactStructured, SHA256: checksum}}
	return document.RenditionResult{Evidence: evidence, Artifacts: []document.RenditionArtifact{{Role: document.EvidenceArtifactStructured, MediaType: "application/json", Payload: payload, SHA256: checksum}}, Receipt: receipt}, nil
}

// Probe exercises the same image request with synthetic bytes, without accessing a vault.
func (p *Provider) Probe(ctx context.Context) error {
	probeImage := image.NewRGBA(image.Rect(0, 0, 64, 32))
	for y := range 32 {
		for x := range 64 {
			pixel := color.RGBA{R: 255, A: 255}
			if x >= 32 {
				pixel = color.RGBA{B: 255, A: 255}
			}
			probeImage.SetRGBA(x, y, pixel)
		}
	}
	var jpegData bytes.Buffer
	if err := jpeg.Encode(&jpegData, probeImage, nil); err != nil {
		return fmt.Errorf("encode probe JPEG: %w", err)
	}
	response, err := p.describe(ctx, jpegData.Bytes(), "image/jpeg", document.VisionProbePrompt, 2048, "")
	if err != nil {
		// Synthetic probes can retry safely and retain the provider's delay.
		if classified, ok := errors.AsType[*document.RenditionProviderError](err); ok && classified.Code() == document.RenditionErrorAmbiguousSubmission {
			if cause, ok := errors.AsType[*document.RenditionProviderError](classified.Unwrap()); ok {
				return cause
			}
		}
		return err
	}
	answer := strings.TrimRight(strings.ToLower(strings.TrimSpace(string(response))), ".!?")
	colors := strings.Split(answer, ",")
	if len(colors) != 2 || strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(colors[0]), "left:")) != "red" || strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(colors[1]), "right:")) != "blue" {
		return provider.Malformed("vision probe did not identify the synthetic image", nil)
	}
	return nil
}

// ParseFaces requires a complete reply with a faces array, clips boxes to the
// frame, and drops faces that remain invalid. A nonempty array must contain at
// least one valid face. Only an explicit empty array completes a scan with no faces.
func ParseFaces(raw []byte) (document.FaceDetection, error) {
	var fields struct {
		Faces []jsontext.Value `json:"faces"`
	}
	raw = bytes.Trim(raw, " \t\r\n")
	if bytes.HasPrefix(raw, []byte("```")) && bytes.HasSuffix(raw, []byte("```")) && len(raw) >= 6 {
		raw = bytes.TrimPrefix(raw[3:len(raw)-3], []byte("json"))
		raw = bytes.Trim(raw, " \t\r\n")
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return document.FaceDetection{}, err
	}
	if fields.Faces == nil {
		return document.FaceDetection{}, errors.New("vision response requires a faces array")
	}
	if len(fields.Faces) > document.MaxPhotoRecordsPerVersion {
		return document.FaceDetection{}, errors.New("too many detected faces")
	}
	out := document.FaceDetection{Faces: []document.FaceObservation{}}
	for _, rawFace := range fields.Faces {
		var observation document.FaceObservation
		if json.Unmarshal(rawFace, &observation) != nil {
			continue
		}
		box := &observation.Box
		box.Width = min(box.Width+min(box.X, 0), 1-max(box.X, 0))
		box.Height = min(box.Height+min(box.Y, 0), 1-max(box.Y, 0))
		box.X, box.Y = max(box.X, 0), max(box.Y, 0)
		if observation.Validate() != nil {
			continue
		}
		out.Faces = append(out.Faces, observation)
	}
	if len(fields.Faces) > 0 && len(out.Faces) == 0 {
		return document.FaceDetection{}, errors.New("invalid detected faces")
	}
	return out, nil
}
