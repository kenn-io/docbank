package processing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/store"
)

// taggedRuntime reports which runtime received a job by the error it returns.
type taggedRuntime struct{ tag string }

func (runtime taggedRuntime) Prepare(context.Context, store.RenditionJobWork, time.Time) (RenditionExecution, error) {
	return RenditionExecution{}, errors.New("prepared:" + runtime.tag)
}

func (runtime taggedRuntime) ResumeProvider(context.Context, store.RenditionJobWork, document.RenditionExecutionSnapshotV1) (document.RenditionProvider, error) {
	return nil, errors.New("resumed:" + runtime.tag)
}

func TestRenditionRuntimeRegistryRoutesOneDescriptorByDisclosure(t *testing.T) {
	t.Parallel()
	provider := newWorkerProvider(t)
	descriptor := provider.Descriptor()
	workFor := func(disclosure string) store.RenditionJobWork {
		return store.RenditionJobWork{Profile: workerProcessingProfile(t, descriptor, func(profile *document.ProcessingProfileV1) {
			profile.Rendition.DisclosureFingerprint = disclosure
		})}
	}
	var snapshot document.RenditionExecutionSnapshotV1
	snapshot.Identity.Authorization.DescriptorFingerprint = descriptor.Fingerprint
	first, second, other := processingHash("endpoint-one"), processingHash("endpoint-two"), processingHash("endpoint-three")

	registry := NewRenditionRuntimeRegistry()
	require.NoError(t, registry.RegisterDisclosed(descriptor.Fingerprint, first, taggedRuntime{"one"}))
	require.NoError(t, registry.RegisterDisclosed(descriptor.Fingerprint, second, taggedRuntime{"two"}))
	require.ErrorContains(t, registry.RegisterDisclosed(descriptor.Fingerprint, first, taggedRuntime{"again"}), "already registered")
	for disclosure, tag := range map[string]string{first: "one", second: "two"} {
		_, err := registry.Prepare(t.Context(), workFor(disclosure), time.Now())
		require.EqualError(t, err, "prepared:"+tag)
		_, err = registry.ResumeProvider(t.Context(), workFor(disclosure), snapshot)
		require.EqualError(t, err, "resumed:"+tag)
	}
	_, err := registry.Prepare(t.Context(), workFor(other), time.Now())
	require.ErrorIs(t, err, ErrRenditionRuntimeUnavailable, "an endpoint nobody registered has no runtime")

	// A job saved for another descriptor never resumes on this one.
	snapshot.Identity.Authorization.DescriptorFingerprint = processingHash("another-descriptor")
	_, err = registry.ResumeProvider(t.Context(), workFor(first), snapshot)
	require.ErrorContains(t, err, "profile is invalid")

	// A direct registration serves every disclosure that has no runtime of its own.
	require.NoError(t, registry.Register(descriptor.Fingerprint, taggedRuntime{"direct"}))
	for disclosure, tag := range map[string]string{first: "one", other: "direct"} {
		_, err = registry.Prepare(t.Context(), workFor(disclosure), time.Now())
		require.EqualError(t, err, "prepared:"+tag)
	}
}
