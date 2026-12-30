package storetest

import (
	"testing"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
)

func SeedFaceAssertionSlots(t *testing.T, s *store.Store, version string, count int) {
	t.Helper()
	MustExec(t, s.DB, `WITH RECURSIVE slots(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM slots WHERE i<$1) INSERT INTO persons(person_id,display_name,display_name_folded,origin,state,revision,created_at,updated_at) SELECT '00000000-0000-4000-9000-' || substr('000000000000' || CAST(i AS TEXT),length(CAST(i AS TEXT))+1,12),'Synthetic person','synthetic person','operator','curated',1,$2,$3 FROM slots`, count, corestore.NowRFC3339(), corestore.NowRFC3339())
	MustExec(t, s.DB, `INSERT INTO person_document_assertions(assertion_id,content_version_id,person_id,role,action,note,recorded_at,revision) SELECT person_id,$1,person_id,'depicted','assert','',$2,1 FROM persons WHERE person_id LIKE '00000000-0000-4000-9000-%'`, version, corestore.NowRFC3339())
}
