package mcp

import (
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeToolFamilies lists every write tool under the one option that registers it.
var writeToolFamilies = []struct {
	enable func(*ServerOptions)
	tools  []string
}{
	{func(o *ServerOptions) { o.AllowProcessing = true }, []string{"start_processing"}},
	{func(o *ServerOptions) { o.AllowPackageWrites = true }, []string{
		"preflight_load_file_package", "start_package_import", "resolve_package_custodian", "assign_package_custodian",
		"ensure_bates_namespace", "reserve_bates_range", "publish_bates_export", "publish_numbered_pdf", "export_bates_file",
		"export_load_file_package", "export_recipient_package", "prepare_native_pdf", "resolve_native_pdf", "render_native_pdf",
	}},
	{func(o *ServerOptions) { o.AllowPhotoEdits = true }, []string{
		"create_photo_asset", "attach_photo_file", "detach_photo_file", "exclude_photo_asset", "promote_photo_asset",
	}},
	{func(o *ServerOptions) { o.AllowExportWrites = true }, []string{
		"preview_export", "start_export", "cancel_export", "release_export", "download_export",
	}},
	{func(o *ServerOptions) { o.AllowReportWrites = true }, []string{
		"create_report", "revise_report", "download_report", "release_report",
	}},
	{func(o *ServerOptions) { o.AllowKataWrites = true }, []string{"cite_kata_evidence"}},
}

// destructiveWriteTools are the export, report, photo and Kata writes that
// overwrite or discard something. TestWriteToolsAreIndependentConstructionTimeOptIns
// owns the processing and package annotations.
var destructiveWriteTools = []string{
	"cancel_export", "release_export", "download_export", "download_report", "release_report",
}

func TestEveryWriteToolNeedsItsOwnOptIn(t *testing.T) {
	everyFamilyExcept := func(skip int) []int {
		var families []int
		for index := range writeToolFamilies {
			if index != skip {
				families = append(families, index)
			}
		}
		return families
	}
	want := catalogNames(toolCatalog(ServerOptions{}))
	var everything ServerOptions
	for _, family := range writeToolFamilies {
		family.enable(&everything)
		want = append(want, family.tools...)
	}
	require.ElementsMatch(t, want, catalogNames(toolCatalog(everything)), "list every write tool in writeToolFamilies")

	// No opt-in, each one alone, all but each one, and all of them.
	selections := [][]int{nil, everyFamilyExcept(-1)}
	for index := range writeToolFamilies {
		selections = append(selections, []int{index}, everyFamilyExcept(index))
	}
	var acquisitions atomic.Int32
	lease := unreachableLease(&acquisitions)
	for _, selected := range selections {
		var options ServerOptions
		for _, index := range selected {
			writeToolFamilies[index].enable(&options)
		}
		server := newServerWithOptionsAndDaemon(testImplementation(), options, lease)
		for _, transport := range []string{"stdio", "http"} {
			listed := decodeResult(t, exportExchange(t, server, transport, "tools/list", nil))
			names, tools := listedToolNames(t, listed), listedToolsByName(t, listed)
			for index, family := range writeToolFamilies {
				for _, name := range family.tools {
					if !slices.Contains(selected, index) {
						require.NotContains(t, names, name, "%+v", options)
						reply := exportExchange(t, server, transport, "tools/call",
							map[string]any{"name": name, "arguments": map[string]any{}})
						// A registered tool would refuse these arguments with the same code.
						require.Contains(t, decodeWireError(t, reply).Message, "unknown tool")
						continue
					}
					require.Contains(t, names, name, "%+v", options)
					annotations := objectField(t, tools[name], "annotations")
					assert.Equal(t, false, annotations["readOnlyHint"], name)
					if index > 1 {
						assert.Equal(t, false, annotations["idempotentHint"], name)
						assert.Equal(t, slices.Contains(destructiveWriteTools, name), annotations["destructiveHint"], name)
					}
				}
			}
		}
	}
	require.Zero(t, acquisitions.Load(), "listing tools and refusing a call must not reach the daemon")

	catalog := catalogMap(toolCatalog(ServerOptions{AllowPhotoEdits: true}))
	for _, name := range writeToolFamilies[2].tools {
		assertSchemaContract(t, catalog[name].InputSchema)
		assertSchemaContract(t, catalog[name].OutputSchema)
	}
}
