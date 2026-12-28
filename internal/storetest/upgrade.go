package storetest

import (
	"go.kenn.io/docbank/internal/corestore"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/docbank/sqlite/modernc"
)

func V090UpgradeDrivers() []struct {
	Name   string
	Driver docsqlite.Driver
} {
	drivers := []docsqlite.Driver{corestore.DefaultSQLiteDriver(), modernc.Driver{}}
	seen := make(map[string]bool)
	result := make([]struct {
		Name   string
		Driver docsqlite.Driver
	}, 0, len(drivers))
	for _, driver := range drivers {
		if seen[driver.Name()] {
			continue
		}
		seen[driver.Name()] = true
		result = append(result, struct {
			Name   string
			Driver docsqlite.Driver
		}{Name: driver.Name(), Driver: driver})
	}
	return result
}
