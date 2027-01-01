package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// BenchmarkHashFile shows that hashing a draft allocates a constant amount
// regardless of file size: compare B/op across the sizes with -benchmem.
func BenchmarkHashFile(b *testing.B) {
	for _, size := range []int{1 << 20, 64 << 20} {
		b.Run(strconv.Itoa(size>>20)+"MiB", func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "draft")
			if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := hashFile(path); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
