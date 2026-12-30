package storetest

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"testing"

	"go.kenn.io/docbank/internal/packagetest"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/sqlitetest"
)

// BackendScenario is one entry of the executable evidence inventory, not a production capability
// switch. Each scenario runs once on each selected backend. Backend-specific
// cases keep their own fixtures; a copied catalog never qualifies its producer.
type BackendScenario struct {
	Name     string
	SQLite   func(*testing.T)
	Postgres func(*testing.T)
}

// BackendSuite groups the scenarios of one operation.
type BackendSuite struct {
	Name      string
	Postgres  string
	Scope     string
	Scenarios []BackendScenario
}

// slowPostgresScenarios marks the PostgreSQL contract scenarios that take
// several seconds, most of them because their subtests run one at a time in
// a child process. The list only orders the run; a scenario missing from it
// still runs.
var slowPostgresScenarios = map[string]bool{
	"lexical-search/LexicalSearchIndexes":                                      true,
	"sealed-delivery/SealCollectionSnapshotStreamValidatesFamilyAcrossBatches": true,
	"exports/ExportPlanOptionalPagesRespectMetadataBounds":                     true,
	"photo-browse/PhotoFacetsCountSharedValuesOnce":                            true,
	"photo-edit/PhotoXMPInvalidation":                                          true,
	"retention/RetainedCleanupFixtures":                                        true,
	"people-curation/BrowserMergeRequiresHiddenUnlock":                         true,
	"enrollment/AuditEnrollmentCatalogs":                                       true,
	"metadata-export/MetadataRetainedCatalogs":                                 true,
	"photo-review/PhotoStackTimeRules":                                         true,
	"trash/PhotoTrashRestore":                                                  true,
	"physical-storage/PackCatalogContract":                                     true,
	"metadata-import/RetainedStringNativeWrites":                               true,
}

var reportBackendCoverage = flag.Bool("backend-coverage", false, "print the backend evidence inventory without opening databases")

// Main is the TestMain of every store area. Subtests names the
// subtests of a PostgreSQL scenario that should spread over child processes
// too, because they would otherwise run one at a time in one child.
func Main(m *testing.M, suites []BackendSuite, subtests map[string][]string, coverage ...func()) {
	flag.Parse()
	if *reportBackendCoverage {
		printBackendCoverage(suites)
		for _, more := range coverage {
			more()
		}
		return
	}
	sqlitetest.DisableSync.Store(true)
	// The backend contracts hold a large share of the store tests, so
	// they spread over the child processes like separate tests. A pattern
	// that matches no subtest makes go test report that the package ran no
	// tests, so each backend lists only what it runs. SQLite suites run fast
	// and go whole. Every PostgreSQL scenario waits on the server, and a
	// whole suite in one child took longer than the rest of the tests, so
	// its scenarios go one at a time.
	var sqliteSuites, postgresScenarios []string
	for _, suite := range suites {
		if slices.ContainsFunc(suite.Scenarios, func(s BackendScenario) bool { return s.SQLite != nil }) {
			sqliteSuites = append(sqliteSuites, suite.Name)
		}
		for _, scenario := range suite.Scenarios {
			if scenario.Postgres == nil {
				continue
			}
			name := suite.Name + "/" + scenario.Name
			if parts := subtests[name]; len(parts) > 0 {
				for _, part := range parts {
					postgresScenarios = append(postgresScenarios, name+"/"+part)
				}
				continue
			}
			postgresScenarios = append(postgresScenarios, name)
		}
	}
	// Unshuffled, children take scenarios in order, so the longest start first
	// and none runs alone at the end. -test.shuffle replaces this order.
	slices.SortStableFunc(postgresScenarios, func(a, b string) int {
		return compareBool(slowPostgresScenarios[b], slowPostgresScenarios[a])
	})
	var splits []packagetest.Split
	if len(sqliteSuites) > 0 {
		splits = append(splits, packagetest.Split{Test: "TestBackendContractsSQLite", Subtests: sqliteSuites})
	}
	if len(postgresScenarios) > 0 {
		splits = append(splits, packagetest.Split{Test: "TestBackendContractsPostgres", Subtests: postgresScenarios})
	}
	os.Exit(pgstoretest.Finish(packagetest.RunShards(m, splits...)))
}

// compareBool orders false before true.
func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	default:
		return 1
	}
}

// RunBackendContracts runs each scenario of the suites on one backend.
func RunBackendContracts(t *testing.T, suites []BackendSuite, postgres bool) {
	t.Helper()
	for _, suite := range suites {
		for _, scenario := range suite.Scenarios {
			run := scenario.SQLite
			if postgres {
				run = scenario.Postgres
			}
			if run != nil {
				t.Run(suite.Name+"/"+scenario.Name, run)
			}
		}
	}
}

func printBackendCoverage(suites []BackendSuite) {
	fmt.Println("SQLite remains the released backend. Shared cases below supplement its full suite.")
	fmt.Println("Counts identify scenarios, not completeness or performance guarantees. Unlisted operations remain unqualified.")
	fmt.Println("| Operation | PostgreSQL evidence | Shared scenarios | PostgreSQL-only scenarios | Boundary |")
	fmt.Println("| --- | --- | ---: | ---: | --- |")
	for _, suite := range suites {
		shared, pgOnly := 0, 0
		for _, scenario := range suite.Scenarios {
			if scenario.SQLite != nil && scenario.Postgres != nil {
				shared++
			} else if scenario.Postgres != nil {
				pgOnly++
			}
		}
		fmt.Printf("| %s | %s | %d | %d | %s |\n", suite.Name, suite.Postgres, shared, pgOnly, suite.Scope)
	}
}
