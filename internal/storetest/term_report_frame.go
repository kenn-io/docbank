package storetest

import (
	"go.kenn.io/docbank/report"
)

func TermFrameRequest() report.Request {
	return report.Request{Version: 1, AllDocuments: true, Timezone: "UTC", CoverageMode: "available_only",
		Terms: []report.Term{
			{Number: 1, Expression: "alpha", Syntax: "simple", Dates: report.DateRange{Start: "2024-01-01", End: "2026-12-31"}},
			{Number: 2, Expression: "beta", Syntax: "simple", Dates: report.DateRange{Start: "2024-01-01", End: "2026-12-31"}},
		}}
}
