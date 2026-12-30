package corestore

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"

	"go.kenn.io/docbank/internal/canonical"
)

// NewUUIDv4 returns a canonical lowercase random UUID. Persistent identities
// are intentionally independent of SQLite allocators, content hashes, and clocks.
func NewUUIDv4() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generating UUIDv4: %w", err)
	}
	return FormatUUIDv4(raw), nil
}

func FormatUUIDv4(raw [16]byte) string {
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	var encoded [36]byte
	hex.Encode(encoded[0:8], raw[0:4])
	encoded[8] = '-'
	hex.Encode(encoded[9:13], raw[4:6])
	encoded[13] = '-'
	hex.Encode(encoded[14:18], raw[6:8])
	encoded[18] = '-'
	hex.Encode(encoded[19:23], raw[8:10])
	encoded[23] = '-'
	hex.Encode(encoded[24:36], raw[10:16])
	return string(encoded[:])
}

func ValidateUUIDv4(value string) error {
	return canonical.ValidateUUIDv4(value)
}

// ScreenshotID: Separate sequences keep background work from changing visible fixture IDs.
// Only the screenshot build can supply a generator. Tokens, keys and claims
// never use this path.
var ScreenshotID func(string) string

func NewDisplayUUID(kind string) (string, error) {
	if ScreenshotID != nil {
		return ScreenshotID(kind), nil
	}
	return NewUUIDv4()
}
