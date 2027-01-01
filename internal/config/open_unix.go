//go:build !windows

package config

import (
	"os"

	"go.kenn.io/docbank/internal/home"
)

func openConfig(path string) (*os.File, error) {
	return home.OpenConfig(path)
}
