package blob

import (
	"crypto/md5" //nolint:gosec // MD5 is interoperability metadata.
	"crypto/sha256"
	"encoding/hex"
	"hash"
)

// ContentDigest computes the requested digests while bytes are read.
type ContentDigest struct {
	sha256 hash.Hash
	md5    hash.Hash
}

func NewContentDigest() *ContentDigest {
	return &ContentDigest{sha256: sha256.New(), md5: md5.New()} //nolint:gosec // MD5 is interoperability metadata.
}

func NewSHA256Digest() *ContentDigest {
	return &ContentDigest{sha256: sha256.New()}
}

func NewMD5Digest() *ContentDigest {
	return &ContentDigest{md5: md5.New()} //nolint:gosec // MD5 is interoperability metadata.
}

func (d *ContentDigest) Write(p []byte) (int, error) {
	if d.sha256 != nil {
		_, _ = d.sha256.Write(p)
	}
	if d.md5 != nil {
		_, _ = d.md5.Write(p)
	}
	return len(p), nil
}

func (d *ContentDigest) SHA256() string { return hex.EncodeToString(d.sha256.Sum(nil)) }
func (d *ContentDigest) MD5() string    { return hex.EncodeToString(d.md5.Sum(nil)) }

func md5Bytes(p []byte) string {
	sum := md5.Sum(p) //nolint:gosec // MD5 is interoperability metadata.
	return hex.EncodeToString(sum[:])
}
