//go:build ignore

// Seed the read-only recovery-point list. The TUI needs only manifests.
// Kit derives and validates each snapshot ID from its complete manifest.
package main

import (
	"fmt"
	"os"

	"go.kenn.io/kit/backup"
)

func main() {
	repo, err := backup.Open(os.Args[1])
	if err != nil {
		panic(err)
	}
	parent := ""
	for i, tag := range []string{"before-review", "reviewed"} {
		point := backup.Manifest{FormatVersion: 1, MinReaderVersion: 1, AppVersion: "synthetic",
			ParentID: parent, CreatedAt: fmt.Sprintf("2026-01-15T0%d:00:00Z", 8+i),
			Options:    backup.ManifestOptions{Tag: tag},
			Stats:      []byte(`{"nodes":108,"files":105,"directories":3}`),
			BytesAdded: []int64{45600, 38900}[i],
		}
		parent, err = repo.WriteManifest(&point)
		if err != nil {
			panic(err)
		}
	}
}
