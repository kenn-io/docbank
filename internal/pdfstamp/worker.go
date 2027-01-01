package pdfstamp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"slices"
	"sync"

	"go.kenn.io/kit/consolewindow"
)

const maxWorkerRequestBytes = 1 << 20

var workerConfig struct {
	sync.RWMutex

	executable string
}

type workerRequest struct {
	Operation string      `json:"operation"`
	Labels    []PageLabel `json:"labels"`
	Pages     []int       `json:"pages"`
	Recipe    Recipe      `json:"recipe"`
	Sources   int         `json:"sources"`
}

// ConfigureWorker makes transforming operations use the named supervised
// helper process. An empty path keeps library callers on the synchronous API.
func ConfigureWorker(executable string) {
	workerConfig.Lock()
	workerConfig.executable = executable
	workerConfig.Unlock()
}

func configuredWorker() string {
	workerConfig.RLock()
	defer workerConfig.RUnlock()
	return workerConfig.executable
}

func StampSelectedSupervised(ctx context.Context, source io.ReadSeeker, labels []PageLabel, recipe Recipe, output io.Writer) (SelectedResult, error) {
	if configuredWorker() == "" {
		return StampSelected(ctx, source, labels, recipe, output)
	}
	data, err := readWorkerSource(source)
	if err != nil {
		return SelectedResult{}, err
	}
	pageCount, result, err := runWorker(ctx, workerRequest{Operation: "stamp_selected", Labels: labels, Recipe: recipe, Sources: 1}, bufferedSource(data))
	if err != nil {
		return SelectedResult{}, err
	}
	if err := writeSelectedOutput(output, result); err != nil {
		return SelectedResult{}, err
	}
	pageMap := make([]SourceOutputPage, len(labels))
	for index, label := range labels {
		pageMap[index] = SourceOutputPage{SourcePage: label.SourcePage, OutputPage: index + 1}
	}
	digest := sha256.Sum256(result)
	return SelectedResult{SHA256: hex.EncodeToString(digest[:]), Size: int64(len(result)), PageCount: pageCount, PageMap: pageMap}, nil
}

func SelectPagesSupervised(ctx context.Context, source io.ReadSeeker, pages []int, output io.Writer) (SelectedResult, error) {
	if configuredWorker() == "" {
		return SelectPages(ctx, source, pages, output)
	}
	data, err := readWorkerSource(source)
	if err != nil {
		return SelectedResult{}, err
	}
	pageCount, result, err := runWorker(ctx, workerRequest{Operation: "select", Pages: pages, Sources: 1}, bufferedSource(data))
	if err != nil {
		return SelectedResult{}, err
	}
	if err := writeSelectedOutput(output, result); err != nil {
		return SelectedResult{}, err
	}
	pageMap := make([]SourceOutputPage, len(pages))
	for index, page := range pages {
		pageMap[index] = SourceOutputPage{SourcePage: page, OutputPage: index + 1}
	}
	digest := sha256.Sum256(result)
	return SelectedResult{SHA256: hex.EncodeToString(digest[:]), Size: int64(len(result)), PageCount: pageCount, PageMap: pageMap}, nil
}

func CombineStampedSupervised(ctx context.Context, groups [][]byte, labels []PageLabel, output io.Writer) (Result, error) {
	if configuredWorker() == "" {
		return CombineStamped(ctx, groups, labels, output)
	}
	sources := make([]workerSource, len(groups))
	for i, group := range groups {
		sources[i] = bufferedSource(group)
	}
	pageCount, result, err := runWorker(ctx, workerRequest{Operation: "combine", Labels: labels, Sources: len(groups)}, sources...)
	if err != nil {
		return Result{}, err
	}
	if err := writeSelectedOutput(output, result); err != nil {
		return Result{}, err
	}
	digest := sha256.Sum256(result)
	return Result{SHA256: hex.EncodeToString(digest[:]), Size: int64(len(result)), PageCount: pageCount, Pages: slices.Clone(labels)}, nil
}

// InspectSupervised runs the stamper's source checks without stamping and
// returns the page count. Callers use it before reserving Bates numbers, so a
// source the stamper would refuse never consumes a range. The caller must
// validate that size is between 1 and MaxOutputBytes before calling.
func InspectSupervised(ctx context.Context, source io.Reader, size int64) (int, error) {
	if configuredWorker() == "" {
		data := make([]byte, size)
		if _, err := io.ReadFull(source, data); err != nil {
			return 0, stampFailure("read worker source", err)
		}
		return Inspect(ctx, bytes.NewReader(data))
	}
	pageCount, _, err := runWorker(ctx, workerRequest{Operation: "inspect", Sources: 1}, workerSource{source, size})
	return pageCount, err
}

type workerSource struct {
	reader io.Reader
	size   int64
}

func bufferedSource(data []byte) workerSource {
	return workerSource{bytes.NewReader(data), int64(len(data))}
}

func readWorkerSource(source io.ReadSeeker) ([]byte, error) {
	if source == nil {
		return nil, stampFailure("read worker source", errors.New("nil source"))
	}
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return nil, stampFailure("read worker source", err)
	}
	data, err := io.ReadAll(io.LimitReader(source, MaxOutputBytes+1))
	if err != nil || int64(len(data)) > MaxOutputBytes {
		return nil, stampFailure("read worker source", errors.Join(err, ErrStampEngineFailure))
	}
	return data, nil
}

type workerInput struct{ io.Reader }

func (input workerInput) WriteTo(dst io.Writer) (int64, error) {
	// The default 32 KiB writes slow down Windows pipes. Hide both copy
	// fast paths so neither the multi-reader nor the pipe picks the buffer.
	return io.CopyBuffer(struct{ io.Writer }{dst}, struct{ io.Reader }{input.Reader}, make([]byte, 1<<20))
}

// runWorker returns the page count the worker verified and the PDF bytes it wrote.
func runWorker(ctx context.Context, request workerRequest, sources ...workerSource) (int, []byte, error) {
	executable := configuredWorker()
	encoded, err := json.Marshal(request)
	if err != nil {
		return 0, nil, stampFailure("encode worker request", err)
	}
	if len(encoded) > maxWorkerRequestBytes {
		return 0, nil, stampFailure("encode worker request",
			fmt.Errorf("request is %d bytes; the limit is %d", len(encoded), maxWorkerRequestBytes))
	}
	if request.Sources != len(sources) {
		return 0, nil, stampFailure("encode worker request",
			fmt.Errorf("request declares %d sources but %d were supplied", request.Sources, len(sources)))
	}
	input := []io.Reader{bytes.NewReader(binary.BigEndian.AppendUint64(nil, uint64(len(encoded)))), bytes.NewReader(encoded)}
	var total int64
	for _, source := range sources {
		if source.size < 1 || source.size > MaxOutputBytes-total {
			return 0, nil, stampFailure("encode worker source",
				fmt.Errorf("sources must be non-empty and total at most %d bytes", MaxOutputBytes))
		}
		total += source.size
		header := binary.BigEndian.AppendUint64(nil, uint64(source.size))
		input = append(input, bytes.NewReader(header), io.LimitReader(source.reader, source.size))
	}
	command := exec.CommandContext(ctx, executable, "internal-pdfstamp-worker") //nolint:gosec // executable is the running Docbank binary.
	consolewindow.Hide(command)
	command.Stdin = workerInput{io.MultiReader(input...)}
	var stdout, stderr bytes.Buffer
	command.Stdout = &limitedStampWriter{Writer: &stdout, Remaining: MaxOutputBytes + 8}
	command.Stderr = &limitedStampWriter{Writer: &stderr, Remaining: 64 << 10}
	if err := command.Run(); err != nil {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		var refusal SourceRefusalError
		if request.Operation == "inspect" && json.Unmarshal(stdout.Bytes(), &refusal) == nil {
			return 0, nil, stampFailure("inspect source", &refusal)
		}
		return 0, nil, stampFailure("supervised PDF worker", fmt.Errorf("%w: %s", err, stderr.String()))
	}
	var pageCount uint64
	if err := binary.Read(&stdout, binary.BigEndian, &pageCount); err != nil || pageCount == 0 ||
		pageCount > math.MaxInt32 || (stdout.Len() == 0) != (request.Operation == "inspect") {
		return 0, nil, stampFailure("supervised PDF worker", errors.New("worker returned no verified PDF"))
	}
	return int(pageCount), stdout.Bytes(), nil
}

// RunWorker serves one framed transformation request on private process pipes.
// It writes the verified page count as a big-endian uint64, then the PDF. The
// inspect operation writes only the page count.
func RunWorker(ctx context.Context, input io.Reader, output io.Writer) error {
	var requestSize uint64
	if err := binary.Read(input, binary.BigEndian, &requestSize); err != nil {
		return stampFailure("decode worker request", err)
	}
	if requestSize == 0 || requestSize > maxWorkerRequestBytes {
		return stampFailure("decode worker request",
			fmt.Errorf("request size %d is outside 1..%d bytes", requestSize, maxWorkerRequestBytes))
	}
	requestBytes := make([]byte, requestSize)
	if _, err := io.ReadFull(input, requestBytes); err != nil {
		return stampFailure("decode worker request", err)
	}
	var request workerRequest
	if err := json.Unmarshal(requestBytes, &request, json.RejectUnknownMembers(true)); err != nil {
		return stampFailure("decode worker request", err)
	}
	if request.Sources < 1 || request.Sources > 100_000 {
		return stampFailure("decode worker request", fmt.Errorf("source count %d is outside 1..100000", request.Sources))
	}
	sources, err := readWorkerSources(input, request.Sources)
	if err != nil {
		return err
	}
	var staged bytes.Buffer
	var pageCount int
	switch request.Operation {
	case "stamp_selected":
		var result SelectedResult
		result, err = StampSelected(ctx, bytes.NewReader(sources[0]), request.Labels, request.Recipe, &staged)
		pageCount = result.PageCount
	case "select":
		var result SelectedResult
		result, err = SelectPages(ctx, bytes.NewReader(sources[0]), request.Pages, &staged)
		pageCount = result.PageCount
	case "combine":
		var result Result
		result, err = CombineStamped(ctx, sources, request.Labels, &staged)
		pageCount = result.PageCount
	case "inspect":
		pageCount, err = Inspect(ctx, bytes.NewReader(sources[0]))
		// On refusal, send only the feature and page back on the private pipe.
		if refusal, ok := errors.AsType[*SourceRefusalError](err); ok {
			if writeErr := json.MarshalWrite(output, refusal); writeErr != nil {
				return writeErr
			}
		}
	default:
		return stampFailure("decode worker request", fmt.Errorf("unknown operation %q", request.Operation))
	}
	if err != nil {
		return err
	}
	if err := binary.Write(output, binary.BigEndian, uint64(pageCount)); err != nil { //nolint:gosec // verified page counts are positive.
		return stampFailure("write worker result", err)
	}
	return writeSelectedOutput(output, staged.Bytes())
}

func readWorkerSources(input io.Reader, count int) ([][]byte, error) {
	sources := make([][]byte, count)
	var total int64
	for index := range sources {
		var size uint64
		if err := binary.Read(input, binary.BigEndian, &size); err != nil {
			return nil, stampFailure("decode worker source", err)
		}
		if size == 0 || size > uint64(MaxOutputBytes) {
			return nil, stampFailure("decode worker source", fmt.Errorf("source size %d is outside 1..%d bytes", size, MaxOutputBytes))
		}
		total += int64(size)
		if total > MaxOutputBytes {
			return nil, stampFailure("decode worker sources", fmt.Errorf("sources exceed %d bytes", MaxOutputBytes))
		}
		sources[index] = make([]byte, size)
		if _, err := io.ReadFull(input, sources[index]); err != nil {
			return nil, stampFailure("decode worker source", err)
		}
	}
	return sources, nil
}
