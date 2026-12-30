package productionstore_test

import (
	"testing"

	"go.kenn.io/docbank/internal/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m, backendSuites, nil) }
