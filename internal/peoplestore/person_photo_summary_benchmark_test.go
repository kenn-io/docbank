package peoplestore_test

import (
	"database/sql"
	"fmt"

	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/storetest"
)

// BenchmarkPeopleRecentAtVaultScale compares a name page with recency ranking
// and card summaries, including people with hundreds of photos.
func BenchmarkPeopleRecentAtVaultScale(b *testing.B) {
	for _, scale := range []struct {
		name     string
		people   int
		contacts int
		photos   int
		// hidden sets a Hidden passcode and leaves it locked, with nothing hidden.
		hidden bool
	}{
		{name: "1000-people-100000-photos", people: 1000, photos: 100000},
		{name: "1000-people-100000-photos-hidden-locked", people: 1000, photos: 100000, hidden: true},
		{name: "3000-people-40000-photos", people: 3000, photos: 40000},
		// Nearly everyone is depicted, each in only two or three photos.
		{name: "50000-people-40000-photos", people: 50000, photos: 40000},
		{name: "5000-people", people: 5000},
		{name: "50000-people-mail-heavy", people: 50000, contacts: 10000},
		{name: "100000-people", people: 100000},
	} {
		b.Run(scale.name, func(b *testing.B) {
			benchmarkPeopleRecent(b, scale.people, scale.contacts, scale.photos, scale.hidden)
		})
	}
}

func benchmarkPeopleRecent(b *testing.B, people, contacts, photos int, hidden bool) {
	b.Helper()
	const evidencePeople, photosPerPerson = 100, 250
	const heavyPeople, heavyPhotos = 8, 300
	s := storetest.New(b)
	ctx := b.Context()
	photoCount := heavyPhotos
	if photos > 0 {
		photoCount = photos
	}
	var nodes []corestore.Node
	require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		for index := range photoCount {
			node, _, err := s.CreateFileTx(ctx, tx, s.RootID(), fmt.Sprintf("photo-%05d.jpg", index), fmt.Sprintf("%064x", index+1), 128, "image/jpeg")
			if err != nil {
				return err
			}
			if _, err := s.InsertPhotoAssetTx(ctx, tx, node.ID, photostore.PhotoRoleImage, photostore.PhotoKindPhoto); err != nil {
				return err
			}
			nodes = append(nodes, node)
		}
		return nil
	}))
	// Email contacts are senders of message versions, not photos.
	require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		for index := range 200 {
			if _, _, err := s.CreateFileTx(ctx, tx, s.RootID(), fmt.Sprintf("message-%03d.eml", index), fmt.Sprintf("%064x", photoCount+index+1), 128, "message/rfc822"); err != nil {
				return err
			}
		}
		return nil
	}))
	ids := make([]string, people)
	require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		insert, err := tx.PrepareContext(ctx, `INSERT INTO persons(person_id,display_name,display_name_folded,origin,state,created_at,updated_at) VALUES(?,?,?,'operator','curated',?,?)`)
		if err != nil {
			return err
		}
		defer func() { require.NoError(b, insert.Close()) }()
		for index := range people {
			ids[index] = uuid.NewString()
			name := fmt.Sprintf("Person %05d", index)
			if _, err := insert.ExecContext(ctx, ids[index], name, strings.ToLower(name), corestore.NowRFC3339(), corestore.NowRFC3339()); err != nil {
				return err
			}
		}
		// Email contacts have hundreds of sender assertions but no depicted
		// evidence. Reuse synthetic message versions to bound fixture setup and disk use.
		_, err = tx.ExecContext(ctx, `INSERT INTO person_document_assertions(assertion_id,content_version_id,person_id,role,action,note,recorded_at)
 SELECT lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)),2) || '-' || substr('89ab',abs(random() % 4)+1,1) || substr(hex(randomblob(2)),2) || '-' || hex(randomblob(6))),cv.version_id,persons.person_id,'sender','assert','','2001-01-01T00:00:00.000000000Z'
 FROM (SELECT person_id FROM persons ORDER BY display_name_folded LIMIT ? OFFSET ?) persons
 CROSS JOIN (SELECT version_id FROM content_versions WHERE mime_type='message/rfc822' LIMIT 200) cv`, contacts, evidencePeople)
		return err
	}))
	// Tens of thousands of depicted assertions make the recent-first walk's
	// linear cost visible. Insert them in bulk with strictly increasing times.
	require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		face, err := tx.PrepareContext(ctx, `INSERT INTO photo_faces(face_id,content_version_id,x,y,width,height,revision,assertion_id,created_at) VALUES(?,?,.1,.1,.2,.2,1,?,?)`)
		if err != nil {
			return err
		}
		defer func() { require.NoError(b, face.Close()) }()
		assertion, err := tx.PrepareContext(ctx, `INSERT INTO person_document_assertions(assertion_id,content_version_id,person_id,role,action,note,recorded_at) VALUES(?,?,?,'depicted','assert','',?)`)
		if err != nil {
			return err
		}
		defer func() { require.NoError(b, assertion.Close()) }()
		start, count := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), 0
		if photos > 0 {
			for index, node := range nodes {
				for k := range 3 {
					at := start.Add(time.Duration(index*3+k) * time.Microsecond).Format(corestore.TimestampLayout)
					if _, err := assertion.ExecContext(ctx, uuid.NewString(), node.CurrentVersionID, ids[(index*7+k*1009)%people], at); err != nil {
						return err
					}
				}
			}
			return nil
		}
		for index := range evidencePeople {
			evidence := nodes[:photosPerPerson]
			if index < heavyPeople {
				evidence = nodes
			}
			for _, node := range evidence {
				at, assertionID := start.Add(time.Duration(count)*time.Microsecond).Format(corestore.TimestampLayout), uuid.NewString()
				count++
				if _, err := assertion.ExecContext(ctx, assertionID, node.CurrentVersionID, ids[index], at); err != nil {
					return err
				}
				if _, err := face.ExecContext(ctx, uuid.NewString(), node.CurrentVersionID, assertionID, at); err != nil {
					return err
				}
			}
		}
		return nil
	}))
	if hidden {
		require.NoError(b, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	}
	// The tail case continues from a real page of every ranked group.
	ranked, _, err := s.PeopleByDisplayName(ctx, "", "", "", evidencePeople, true, peoplestore.PeopleSearchOptions{RecentFirst: true})
	require.NoError(b, err)
	require.Len(b, ranked, evidencePeople)
	for _, row := range ranked {
		require.NotEmpty(b, row.RecentRank)
	}
	last := ranked[len(ranked)-1]
	for _, test := range []struct {
		name         string
		query        string
		recentFirst  bool
		photoSummary bool
		limit        int
		rows         int // expected rows; zero means limit
		none         bool
		tail         bool
		unranked     bool
	}{
		{name: "page-24-name"},
		{name: "page-24-recent", recentFirst: true},
		{name: "page-24-name-summary", photoSummary: true},
		{name: "page-24-recent-cursor", recentFirst: true},
		{name: "page-24-recent-summary", recentFirst: true, photoSummary: true},
		{name: "page-100-recent-prefix", query: "person 0000", recentFirst: true, limit: 100, rows: 10},
		{name: "page-100-recent-prefix-broad", query: "p", recentFirst: true, limit: 100},
		{name: "page-100-recent-prefix-none", query: "nobody named this", recentFirst: true, limit: 100, none: true},
		{name: "page-24-recent-unranked-tail", recentFirst: true, tail: true, unranked: true},
	} {
		if photos > 0 && test.unranked {
			continue
		}
		if test.limit == 0 {
			test.limit = 24
		}
		if test.rows == 0 && !test.none {
			test.rows = test.limit
		}
		options := peoplestore.PeopleSearchOptions{RecentFirst: test.recentFirst, PhotoSummary: test.photoSummary, GridRecipe: "grid"}
		var afterName, afterID string
		if test.name == "page-24-recent-cursor" {
			row := ranked[23]
			afterName, afterID, options.AfterRecent = row.DisplayNameFolded, row.PersonID, row.RecentRank
		}
		if test.tail {
			afterName, afterID, options.AfterRecent = last.DisplayNameFolded, last.PersonID, last.RecentRank
		}
		b.Run(test.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				rows, _, err := s.PeopleByDisplayName(ctx, test.query, afterName, afterID, test.limit, true, options)
				if err != nil || len(rows) != test.rows {
					b.Fatalf("rows=%d want=%d err=%v", len(rows), test.rows, err)
				}
				if len(rows) > 0 && test.recentFirst && (rows[0].RecentRank == "") != test.unranked {
					b.Fatalf("recent rank %q, unranked=%v", rows[0].RecentRank, test.unranked)
				}
				if test.photoSummary && (rows[0].PhotoSummary == nil || rows[0].PhotoSummary.LibraryCount == 0 || (photos == 0 && rows[0].PhotoSummary.Face == nil)) {
					b.Fatal("missing card summary")
				}
			}
		})
	}
}
