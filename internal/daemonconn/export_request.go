package daemonconn

import (
	"errors"
	"fmt"

	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/canonical"
)

// ExportPreviewRequest is the request file an export preview reads.
type ExportPreviewRequest struct {
	PhotoRender       *bundle.PhotoRenderProfile   `json:"photo_render,omitzero"`
	Photos            *bundle.PhotoExportSelection `json:"photos,omitzero"`
	SourceOperationID string                       `json:"source_operation_id"`
	PlanOperationID   string                       `json:"plan_operation_id"`
	Members           []bundle.Member              `json:"members"`
}

// ValidateExportID requires the named request field to be a canonical UUIDv4.
func ValidateExportID(field, value string) error {
	if !IsCanonicalUUIDv4(value) {
		return fmt.Errorf("%s must be a canonical UUIDv4", field)
	}
	return nil
}

// ValidateExportRequest checks an export preview request before it is sent.
func ValidateExportRequest(request ExportPreviewRequest) error {
	if err := ValidateExportID("source_operation_id", request.SourceOperationID); err != nil {
		return err
	}
	if err := ValidateExportID("plan_operation_id", request.PlanOperationID); err != nil {
		return err
	}
	if request.PhotoRender != nil {
		if len(request.Members) > bundle.MaxPhotoExportMembers {
			return fmt.Errorf("photo exports allow at most %d photos", bundle.MaxPhotoExportMembers)
		}
		if err := request.PhotoRender.Validate(); err != nil {
			return err
		}
	}
	if request.Photos != nil {
		if len(request.Members) != 0 || request.PhotoRender == nil {
			return errors.New("photos requires photo_render and excludes members")
		}
		return request.Photos.Validate()
	}
	if len(request.Members) == 0 || len(request.Members) > bundle.ChunkMembers {
		return errors.New("members must contain 1 to 1,000 document versions")
	}
	seen := make(map[struct {
		node    int64
		version string
	}]bool, len(request.Members))
	var total int64
	for i, member := range request.Members {
		field := fmt.Sprintf("members[%d]", i)
		if member.NodeID < 1 {
			return fmt.Errorf("%s.node_id must be positive", field)
		}
		if err := ValidateExportID(field+".version_id", member.VersionID); err != nil {
			return err
		}
		if !canonical.IsSHA256Hex(member.SHA256) {
			return fmt.Errorf(
				"%s.sha256 must be 64 lowercase hexadecimal characters", field)
		}
		if member.Size < 0 {
			return fmt.Errorf("%s.size must be nonnegative", field)
		}
		if member.Revision < 0 {
			return fmt.Errorf("%s.revision must be nonnegative", field)
		}
		if member.Size > bundle.MaxRoleBytes-total {
			return fmt.Errorf(
				"%s.size exceeds the 50 GiB combined original bytes limit", field)
		}
		total += member.Size
		key := struct {
			node    int64
			version string
		}{member.NodeID, member.VersionID}
		if seen[key] {
			return fmt.Errorf("%s duplicates a node/version pair", field)
		}
		seen[key] = true
	}
	return nil
}
