package vaultrecord

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/query"
)

const MaxPhotoAuthoredTextBytes = 16 << 10

// PhotoAuthoredFields is a bitmask of authored fields that hold a confirmed decision.
// The bit values are persisted in photo_files, backups, and audit records, so they never change.
type PhotoAuthoredFields uint8

const (
	PhotoConfirmedRating PhotoAuthoredFields = 1 << iota
	PhotoConfirmedFlag
	PhotoConfirmedLabel
	PhotoConfirmedCaption
	PhotoConfirmedCreator
	PhotoConfirmedCopyright
	PhotoConfirmedRotation
)

// PhotoConfirmedAll is the union of every supported confirmation bit.
const PhotoConfirmedAll = PhotoConfirmedRating | PhotoConfirmedFlag | PhotoConfirmedLabel |
	PhotoConfirmedCaption | PhotoConfirmedCreator | PhotoConfirmedCopyright | PhotoConfirmedRotation

// Valid reports whether all confirmation bits are supported.
func (f PhotoAuthoredFields) Valid() bool {
	return f & ^PhotoConfirmedAll == 0
}

// Names lists the confirmed fields in their stable display order.
func (f PhotoAuthoredFields) Names() string {
	var names []string
	for _, field := range PhotoAuthoredFieldList {
		if f&field.Bit != 0 {
			names = append(names, field.Name)
		}
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

type PhotoAuthored struct {
	FlagOwner string              `json:"flag_owner"`
	Confirmed PhotoAuthoredFields `json:"confirmed_fields,omitzero" maximum:"127" doc:"Confirmation mask. See PhotoFile.confirmed_fields for supported bits."`
	Rating    int                 `json:"rating" minimum:"0" maximum:"5"`
	Flag      string              `json:"flag" enum:",pick,reject"`
	Label     string              `json:"label" enum:",red,yellow,green,blue,purple"`
	Caption   string              `json:"caption" doc:"At most 16384 UTF-8 bytes."`
	Creator   string              `json:"creator" doc:"At most 16384 UTF-8 bytes."`
	Copyright string              `json:"copyright" doc:"At most 16384 UTF-8 bytes."`
	Rotation  int                 `json:"rotation" enum:"0,90,180,270" doc:"Clockwise degrees on EXIF-normalized pixels: 0, 90, 180, or 270."`
}

// ValidatePhotoAuthored checks stored authored values, including that every non-default value is
// confirmed.
func ValidatePhotoAuthored(v PhotoAuthored) error {
	if v.FlagOwner != "" && (v.FlagOwner != "return" || v.Confirmed&PhotoConfirmedFlag == 0) {
		return ErrInvalidPhotoAsset
	}
	if !v.Confirmed.Valid() {
		return fmt.Errorf("%w: invalid authored photo decision", ErrInvalidPhotoAsset)
	}
	for _, field := range PhotoAuthoredFieldList {
		if v.Confirmed&field.Bit == 0 && field.NonDefault(&v) {
			return fmt.Errorf("%w: invalid authored photo decision: unconfirmed %s", ErrInvalidPhotoAsset, field.Name)
		}
	}
	return ValidatePhotoAuthoredValues(v)
}

// ValidatePhotoAuthoredValues checks value ranges and text limits only. It ignores Confirmed, so
// parsers can use it before any decision exists.
func ValidatePhotoAuthoredValues(v PhotoAuthored) error {
	if v.Rating < 0 || v.Rating > 5 || !query.ValidPhotoFlag(v.Flag) || !query.ValidPhotoColorLabel(v.Label) || !slices.Contains([]int{0, 90, 180, 270}, v.Rotation) {
		return fmt.Errorf("%w: invalid authored photo decision", ErrInvalidPhotoAsset)
	}
	for _, field := range []struct{ name, text string }{{"caption", v.Caption}, {"creator", v.Creator}, {"copyright", v.Copyright}} {
		if len(field.text) > MaxPhotoAuthoredTextBytes {
			return fmt.Errorf("%w: %s exceeds %d UTF-8 bytes", ErrInvalidPhotoAsset, field.name, MaxPhotoAuthoredTextBytes)
		}
		if !utf8.ValidString(field.text) || slices.Contains([]byte(field.text), byte(0)) {
			return fmt.Errorf("%w: invalid authored photo text", ErrInvalidPhotoAsset)
		}
	}
	return nil
}

type PhotoAuthoredPatch struct {
	Rating    *int    `json:"rating,omitzero" minimum:"0" maximum:"5"`
	Flag      *string `json:"flag,omitzero" enum:",pick,reject"`
	Label     *string `json:"label,omitzero" enum:",red,yellow,green,blue,purple"`
	Caption   *string `json:"caption,omitzero" doc:"At most 16384 UTF-8 bytes."`
	Creator   *string `json:"creator,omitzero" doc:"At most 16384 UTF-8 bytes."`
	Copyright *string `json:"copyright,omitzero" doc:"At most 16384 UTF-8 bytes."`
	Rotation  *int    `json:"rotation,omitzero" enum:"0,90,180,270" doc:"Clockwise degrees on EXIF-normalized pixels: 0, 90, 180, or 270."`
}

type photoAuthoredField struct {
	Text       func(*PhotoAuthored) string
	Name       string
	Bit        PhotoAuthoredFields
	NonDefault func(*PhotoAuthored) bool
	Equal      func(*PhotoAuthored, *PhotoAuthored) bool
	SetPatch   func(*PhotoAuthoredPatch, *PhotoAuthored)
	apply      func(PhotoAuthoredPatch, *PhotoAuthored) bool
}

func (field photoAuthoredField) SameState(a, b *PhotoAuthored) bool {
	return field.Equal(a, b) && a.Confirmed&field.Bit == b.Confirmed&field.Bit
}

func authoredField[T comparable](name string, bit PhotoAuthoredFields, value func(*PhotoAuthored) *T, patch func(*PhotoAuthoredPatch) **T) photoAuthoredField {
	var zero T
	return photoAuthoredField{
		Name: name, Bit: bit,
		Text:       func(v *PhotoAuthored) string { return fmt.Sprint(*value(v)) },
		NonDefault: func(v *PhotoAuthored) bool { return *value(v) != zero },
		Equal:      func(a, b *PhotoAuthored) bool { return *value(a) == *value(b) },
		SetPatch:   func(p *PhotoAuthoredPatch, v *PhotoAuthored) { *patch(p) = value(v) },
		apply: func(p PhotoAuthoredPatch, v *PhotoAuthored) bool {
			if supplied := *patch(&p); supplied != nil {
				*value(v) = *supplied
				return true
			}
			return false
		},
	}
}

var PhotoAuthoredFieldList = [...]photoAuthoredField{
	authoredField("rating", PhotoConfirmedRating,
		func(v *PhotoAuthored) *int { return &v.Rating }, func(p *PhotoAuthoredPatch) **int { return &p.Rating }),
	authoredField("flag", PhotoConfirmedFlag,
		func(v *PhotoAuthored) *string { return &v.Flag }, func(p *PhotoAuthoredPatch) **string { return &p.Flag }),
	authoredField("label", PhotoConfirmedLabel,
		func(v *PhotoAuthored) *string { return &v.Label }, func(p *PhotoAuthoredPatch) **string { return &p.Label }),
	authoredField("caption", PhotoConfirmedCaption,
		func(v *PhotoAuthored) *string { return &v.Caption }, func(p *PhotoAuthoredPatch) **string { return &p.Caption }),
	authoredField("creator", PhotoConfirmedCreator,
		func(v *PhotoAuthored) *string { return &v.Creator }, func(p *PhotoAuthoredPatch) **string { return &p.Creator }),
	authoredField("copyright", PhotoConfirmedCopyright,
		func(v *PhotoAuthored) *string { return &v.Copyright }, func(p *PhotoAuthoredPatch) **string { return &p.Copyright }),
	authoredField("rotation", PhotoConfirmedRotation,
		func(v *PhotoAuthored) *int { return &v.Rotation }, func(p *PhotoAuthoredPatch) **int { return &p.Rotation }),
}

func (p PhotoAuthoredPatch) Apply(v PhotoAuthored) PhotoAuthored {
	if p.Flag != nil {
		v.FlagOwner = ""
	}
	for _, field := range PhotoAuthoredFieldList {
		if field.apply(p, &v) {
			v.Confirmed |= field.Bit
		}
	}
	return v
}

type PhotoAuthoredSnapshot struct {
	FileID   string        `json:"file_id"`
	NodeID   int64         `json:"node_id"`
	Revision int64         `json:"revision"`
	Values   PhotoAuthored `json:"values"`
}

type PhotoSidecarProvenance struct {
	NodeID    int64  `json:"node_id"`
	VersionID string `json:"version_id" doc:"The version that supplied the first imported value."`
	FileID    string `json:"file_id"`
}

// ValidateText checks the caption, creator, and copyright a patch supplies for XML-safe text.
func (p PhotoAuthoredPatch) ValidateText() error {
	for _, text := range []struct {
		name  string
		value *string
	}{{"caption", p.Caption}, {"creator", p.Creator}, {"copyright", p.Copyright}} {
		if text.value == nil {
			continue
		}
		if err := ValidatePhotoXMPText(text.name, *text.value); err != nil {
			return err
		}
	}
	return nil
}

// ValidatePhotoXMPText enforces the XML 1.0 character range for saved decisions.
func ValidatePhotoXMPText(field, text string) error {
	if !utf8.ValidString(text) {
		return fmt.Errorf("%w: %s contains invalid UTF-8", ErrInvalidPhotoAsset, field)
	}
	for _, ch := range text {
		if ch != 9 && ch != 10 && ch != 13 && (ch < 32 || ch == 0xfffe || ch == 0xffff) {
			return fmt.Errorf("%w: %s contains XML character U+%04X", ErrInvalidPhotoAsset, field, ch)
		}
	}
	return nil
}
