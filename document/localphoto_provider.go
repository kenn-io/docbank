package document

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
)

const (
	LocalPhotoModel    = "nomic-embed-multimodal-v1.5"
	LocalPhotoRevision = "7f27034fd90c3f5c2f9a37524321b72948cffb3ffee8c9dbe459e5c027f4704e"
)

// LocalPhotoProvider embeds photo previews and text with a local paired model.
type LocalPhotoProvider struct {
	descriptor EmbeddingDescriptor
	resolve    func(context.Context) (string, error)
}

func NewLocalPhotoProvider(descriptor EmbeddingDescriptor, resolve func(context.Context) (string, error)) (*LocalPhotoProvider, error) {
	d, err := NewEmbeddingDescriptor(descriptor)
	if err != nil {
		return nil, err
	}
	if d.Model != LocalPhotoModel || d.ModelRevision != LocalPhotoRevision || d.TrustBoundary != EmbeddingTrustLocalProcess || d.Dimension != 768 || d.Metric != VectorMetricCosine || d.Normalization != "unit_length" || d.ScalarEncoding != "float32" || d.DocumentFormatter != "jpeg/v1" || d.QueryFormatter != "nomic-query/v1" || d.ModelInput.EncodeQuery("test") != "search_query: test" || !d.SupportsTextQuery || !slices.Equal(d.InputKinds, []EmbeddingInputKind{EmbeddingInputImage}) || resolve == nil {
		return nil, errors.New("invalid local photo model contract")
	}
	return &LocalPhotoProvider{d, resolve}, nil
}

func (p *LocalPhotoProvider) Descriptor() EmbeddingDescriptor { return p.descriptor }

func (p *LocalPhotoProvider) Embed(ctx context.Context, inputs []EmbeddingInput, auth EmbeddingAuthorization) (EmbeddingResult, error) {
	if err := ValidateEmbeddingProviderRequest(p, inputs, auth); err != nil {
		return EmbeddingResult{}, err
	}
	origin, err := p.resolve(ctx)
	if err != nil {
		return EmbeddingResult{}, err
	}
	client, err := embedclient.New(embedclient.Options{Model: embedconfig.Model{Name: p.descriptor.Model + "@" + p.descriptor.ModelRevision, Dimensions: 768, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationL2}, Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: strings.TrimRight(origin, "/") + "/v1"}})
	if err != nil {
		return EmbeddingResult{}, fmt.Errorf("create local photo client: %w", err)
	}
	items := make([]embedclient.Input, len(inputs))
	for i, input := range inputs {
		if input.Role == EmbeddingRoleQuery {
			items[i] = embedclient.Input{Role: embedconfig.RoleQuery, Text: p.descriptor.ModelInput.EncodeQuery(input.Text)}
			continue
		}
		data, err := io.ReadAll(io.LimitReader(input.Source, auth.MaxInputBytes+1))
		if err != nil {
			return EmbeddingResult{}, err
		}
		if int64(len(data)) > auth.MaxInputBytes {
			return EmbeddingResult{}, errors.New("photo preview exceeds byte limit")
		}
		items[i] = embedclient.Input{Role: embedconfig.RoleDocument, MediaType: "image/jpeg", Data: data}
	}
	vectors, err := client.EmbedInputs(ctx, items)
	if err != nil {
		return EmbeddingResult{}, fmt.Errorf("embed local photos: %w", err)
	}
	result := EmbeddingResult{Vectors: make([]EmbeddingVector, len(inputs))}
	for i, vector := range vectors {
		result.Vectors[i] = EmbeddingVector{Key: inputs[i].Key, Values: vector}
	}
	return result, nil
}
