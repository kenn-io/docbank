package vision

import (
	"testing"

	"go.kenn.io/docbank/internal/pdfproduction"
)

func TestMain(m *testing.M) {
	pdfproduction.ShareCompiledCodeFromEnv()
	m.Run()
}
