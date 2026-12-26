package vaultrecord

// PhotoXMPPacket is the supported content of one sidecar version, with the
// raw rotation evidence needed to compose it with the original's orientation.
type PhotoXMPPacket struct {
	PhotoAuthored `json:"values"`

	Present     PhotoAuthoredFields `json:"present"`
	Ignored     PhotoAuthoredFields `json:"ignored,omitzero"`
	Rotation    *int                `json:"rotation,omitzero"`
	Keywords    []string            `json:"keywords"`
	Orientation int                 `json:"orientation"`
	// LegacyReject marks a sidecar that spells reject as rating -1, which is no unsupported rating.
	LegacyReject bool `json:"legacy_reject,omitzero"`
}

// PhotoXMPSnapshot pairs a packet with its per-property catalog ancestors.
type PhotoXMPSnapshot struct {
	Digest            string         `json:"digest"`
	VersionID         string         `json:"version_id"`
	SourceOrientation int            `json:"source_orientation"`
	Packet            PhotoXMPPacket `json:"packet"`
	Catalog           PhotoAuthored  `json:"catalog"`
	Keywords          []string       `json:"keywords"`
}

// PhotoXMPSource is the latest packet read from one outside source file.
type PhotoXMPSource struct {
	PhotoXMPSnapshot

	Path string `json:"path"`
}

// PhotoXMPSync retains semantic histories, without duplicating packet bytes.
type PhotoXMPSync struct {
	Sidecar         PhotoSidecarProvenance `json:"sidecar"`
	Settled         PhotoXMPSnapshot       `json:"settled"`
	Outside         []PhotoXMPSource       `json:"outside,omitzero"`
	WrittenVersion  string                 `json:"written_version,omitzero"`
	ImportReceiptID string                 `json:"import_receipt_id,omitzero"`
}

// PhotoXMPKeywords returns the sorted, distinct, non-nil keyword set.
func PhotoXMPKeywords(names []string) []string {
	r := UniqueSorted(names)
	if r == nil {
		return []string{}
	}
	return r
}

func PhotoXMPOverlay(catalog, packet PhotoAuthored, mask PhotoAuthoredFields) PhotoAuthored {
	patch := PhotoAuthoredPatch{}
	for _, field := range PhotoAuthoredFieldList {
		if mask&field.Bit != 0 {
			field.SetPatch(&patch, &packet)
		}
	}
	return patch.Apply(catalog)
}
