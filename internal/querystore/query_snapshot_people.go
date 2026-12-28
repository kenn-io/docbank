package querystore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/query"
)

func (c QueryCompiler) collectRoleMatches(resolved query.ResolvedQuery) ([]photostore.CompiledRoleMatch, error) {
	var matches []photostore.CompiledRoleMatch
	addFilters := func(filters query.Filters) {
		for _, entry := range filters.People {
			matches = append(matches, photostore.CompiledRoleMatch{Person: entry.PersonID, Roles: entry.Roles})
		}
	}
	var walk func(*query.ResolvedExpression, string, bool) error
	walk = func(e *query.ResolvedExpression, field string, negative bool) error {
		if e == nil || e.Syntax == nil {
			return nil
		}
		if e.Syntax.Kind == query.ExpressionNot {
			return walk(e.Children[0], field, !negative)
		}
		if e.Syntax.Kind == query.ExpressionField {
			field = e.Syntax.Field
		}
		if e.Saved != nil {
			if !negative {
				addFilters(e.Saved.Query.Filters)
			}
			if err := walk(e.Saved.Expression, "", negative); err != nil {
				return err
			}
		}
		if e.Dependency != nil && !negative {
			if field == "mentions" {
				fragment, err := c.CompileExpressionLeaf(e, field)
				if err != nil {
					return err
				}
				matches = append(matches, photostore.CompiledRoleMatch{Mention: fragment})
			} else if field == "between" || query.IsRoleOperand(field) {
				roles := betweenPersonRoles
				var err error
				if field != "between" {
					roles, err = rolesForOperand(field, c.safePeople)
				}
				if err != nil {
					return err
				}
				matches = append(matches, photostore.CompiledRoleMatch{Person: e.Dependency.ID, Roles: roles})
			}
		}
		for _, child := range e.Children {
			if err := walk(child, field, negative); err != nil {
				return err
			}
		}
		return nil
	}
	if !c.PhotoDisplayMetadata {
		if err := walk(resolved.Expression, "", false); err != nil {
			return nil, err
		}
		addFilters(resolved.Query.Filters)
	}
	return matches, nil
}

func annotateMatchedRoles(ctx context.Context, q corestore.MetadataQuerier, compiled photostore.CompiledQuery, generation string, coverage photostore.CoverageSelection, rows []SnapshotRow) error {
	if len(rows) == 0 {
		return nil
	}
	idsSQL := `json_each(?) AS items`
	nodeID := "items.value"
	if compiled.Postgres {
		idsSQL = (corestore.MetadataJSONDialect{Postgres: true}).ArrayValues("?")
		nodeID = "CAST(items.value AS BIGINT)"
	}
	roots := make(map[int64][]int)
	if !compiled.Query.Filters.CollapseDuplicates {
		for i, row := range rows {
			roots[row.NodeID] = []int{i}
		}
	} else {
		ids := make([]int64, len(rows))
		for i, row := range rows {
			ids[i] = row.NodeID
		}
		allMembers := compiled
		allMembers.Query.Filters.CollapseDuplicates = false
		members, err := photostore.MatchedPopulation(allMembers, generation, nil)
		if err != nil {
			return err
		}
		rowIndex := make(map[int64]int, len(rows))
		for i, row := range rows {
			rowIndex[row.NodeID] = i
		}
		encoded, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		population := photostore.CompiledQueryFragment{SQL: `SELECT root.id,n.id
 FROM ` + idsSQL + ` JOIN nodes root ON root.id=` + nodeID + `
 JOIN content_versions rootcv ON rootcv.version_id=root.current_version_id
 JOIN content_versions cv ON cv.blob_hash=rootcv.blob_hash
 JOIN nodes n ON n.id=cv.node_id AND n.current_version_id=cv.version_id
 JOIN (` + members.SQL + `) matched ON matched.node_id=n.id AND matched.content_version_id=cv.version_id
 WHERE 1=1`, Args: append([]any{string(encoded)}, members.Args...), Relations: members.Relations}
		statement, args, err := photostore.BindQueryPopulationForBackend(population, coverage, generation, compiled.Postgres)
		if err != nil {
			return err
		}
		err = func() (err error) {
			found, err := q.QueryContext(ctx, photostore.BindCompiledRead(statement, compiled.Postgres), args...)
			if err != nil {
				return fmt.Errorf("loading matched role members: %w", err)
			}
			defer func() {
				if closeErr := found.Close(); err == nil {
					err = closeErr
				}
			}()
			for found.Next() {
				var root, member int64
				if err := found.Scan(&root, &member); err != nil {
					return err
				}
				roots[member] = append(roots[member], rowIndex[root])
			}
			return found.Err()
		}()
		if err != nil {
			return err
		}
	}

	ids := make([]int64, 0, len(roots))
	for id := range roots {
		ids = append(ids, id)
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	args := []any{string(encoded), document.PersonResolverFingerprint(), compiled.EventState.InputEpoch, compiled.EventState.ContractVersion, compiled.EventState.DeriverFingerprint}
	edges := CurrentDocumentPersonEdgesSQL("cv.version_id", compiled.SafePeople)
	documentRows := ` FROM ` + idsSQL + ` JOIN nodes n ON n.id=` + nodeID + ` JOIN content_versions cv ON cv.version_id=n.current_version_id `
	read := `SELECT n.id,person.value,json_extract(e.value,'$.role')` + documentRows +
		`JOIN json_each((SELECT json_group_array(json_object('person_id',edge.person_id,'role',edge.role)) FROM ` + edges + ` edge)) e
		 LEFT JOIN person_aliases pa ON pa.surviving_person_id=json_extract(e.value,'$.person_id')
		 JOIN json_each(json_array(json_extract(e.value,'$.person_id'),COALESCE(pa.retired_person_id,json_extract(e.value,'$.person_id')))) person`
	if compiled.Postgres {
		read = `SELECT n.id,person.id,e.role` + documentRows +
			`JOIN LATERAL ` + edges + ` e ON TRUE
			 LEFT JOIN person_aliases pa ON pa.surviving_person_id=e.person_id
			 CROSS JOIN LATERAL (VALUES (e.person_id),(COALESCE(pa.retired_person_id,e.person_id))) person(id)`
	}
	found, err := q.QueryContext(ctx, photostore.BindCompiledRead(read, compiled.Postgres), args...)
	if err != nil {
		return fmt.Errorf("loading matched roles: %w", err)
	}
	defer func() { _ = found.Close() }()
	for found.Next() {
		var node int64
		var person, role string
		if err := found.Scan(&node, &person, &role); err != nil {
			return err
		}
		for _, match := range compiled.RoleMatches {
			if match.Person != person || !slices.Contains(match.Roles, role) {
				continue
			}
			for _, i := range roots[node] {
				if !slices.Contains(rows[i].MatchedRoles, role) {
					rows[i].MatchedRoles = append(rows[i].MatchedRoles, role)
				}
			}
		}
	}
	if err := found.Err(); err != nil {
		return err
	}
	if err := found.Close(); err != nil {
		return err
	}
	for _, match := range compiled.RoleMatches {
		if match.Mention.SQL == "" {
			continue
		}
		partial := compiled
		partial.Predicate = match.Mention
		predicate, err := partial.BindGeneration(generation, nil)
		if err != nil {
			return err
		}
		selection := photostore.CompiledQueryFragment{SQL: `SELECT n.id` + documentRows + ` WHERE ` + predicate.SQL, Args: append([]any{string(encoded)}, predicate.Args...), Relations: predicate.Relations}
		statement, args, err := photostore.BindQueryPopulationForBackend(selection, coverage, generation, compiled.Postgres)
		if err != nil {
			return err
		}
		found, err := q.QueryContext(ctx, photostore.BindCompiledRead(statement, compiled.Postgres), args...)
		if err != nil {
			return err
		}
		defer func() { _ = found.Close() }()
		for found.Next() {
			var node int64
			if err := found.Scan(&node); err != nil {
				return err
			}
			for _, i := range roots[node] {
				if !slices.Contains(rows[i].MatchedRoles, "mentioned") {
					rows[i].MatchedRoles = append(rows[i].MatchedRoles, "mentioned")
				}
			}
		}
		if err := found.Err(); err != nil {
			return err
		}
		if err := found.Close(); err != nil {
			return err
		}
	}

	for i := range rows {
		slices.Sort(rows[i].MatchedRoles)
	}
	return nil
}

// materializePersonRoleFacet counts each current version once per visible person.
func materializePersonRoleFacet(ctx context.Context, q corestore.MetadataQuerier, compiled photostore.CompiledQuery, generation string, coverage photostore.CoverageSelection, memberLimit int64) (photostore.SnapshotFacet, error) {
	value := QueryWithoutSnapshotFacet(compiled.Query, "person_role")
	scoped, err := (QueryCompiler{}).Compile(ctx, value, QueryResolver{Q: q, Postgres: compiled.Postgres})
	if err != nil {
		return photostore.SnapshotFacet{}, err
	}
	population, err := photostore.MatchedPopulation(scoped, generation, nil)
	if err != nil {
		return photostore.SnapshotFacet{}, err
	}
	statement, args, err := photostore.BindQueryPopulationForBackend(population, coverage, generation, compiled.Postgres)
	if err != nil {
		return photostore.SnapshotFacet{}, err
	}
	args = append(args, document.PersonResolverFingerprint(), scoped.EventState.InputEpoch, scoped.EventState.ContractVersion, scoped.EventState.DeriverFingerprint, document.PersonResolverFingerprint(), scoped.EventState.InputEpoch, scoped.EventState.ContractVersion, scoped.EventState.DeriverFingerprint)
	edges := CurrentDocumentPersonEdgesSQL("m.content_version_id", true)
	join := `LEFT JOIN json_each((SELECT json_group_array(json_object('person_id',edge.person_id,'role',edge.role)) FROM ` + edges + ` edge)) e`
	person, role := `json_extract(e.value,'$.person_id')`, `json_extract(e.value,'$.role')`
	if compiled.Postgres {
		join = `LEFT JOIN LATERAL ` + edges + ` e ON TRUE`
		person, role = "e.person_id", "e.role"
	}
	statementSQL := `WITH matched_members AS (` + statement + `)
 SELECT m.node_id,COALESCE(p.person_id,''),COALESCE(p.display_name,''),COALESCE(` + role + `,''),EXISTS(SELECT 1 FROM ` + freshPeopleHeadSQL("m.content_version_id") + `)
 FROM matched_members m JOIN nodes n ON n.id=m.node_id ` + join + `
 LEFT JOIN persons p ON p.person_id=` + person + ` AND p.state<>'retired'
 ORDER BY m.node_id,p.person_id,` + role
	selectedValues, selectedRoles, err := selectedPersonFacetValues(ctx, q, compiled.Query.Filters.People)
	if err != nil {
		return photostore.SnapshotFacet{}, err
	}
	rows, err := q.QueryContext(ctx, photostore.BindCompiledRead(statementSQL, compiled.Postgres), args...)
	if err != nil {
		return photostore.SnapshotFacet{}, fmt.Errorf("materializing people facet: %w", err)
	}
	defer func() { _ = rows.Close() }()
	observation := newSnapshotFacetAccumulator()
	roles := map[string]map[string]bool{}
	for rows.Next() {
		var node, id, name, role string
		var current bool
		if err := rows.Scan(&node, &id, &name, &role, &current); err != nil {
			return photostore.SnapshotFacet{}, err
		}
		if !current {
			return unavailableSelectedPeopleFacet("people_evidence_incomplete", selectedValues), nil
		}
		observation.add("person_role", node, id, name, 1, memberLimit)
		if observation.limited {
			return unavailableSelectedPeopleFacet("member_budget_exceeded", selectedValues), nil
		}
		if id == "" {
			continue
		}
		if roles[id] == nil {
			roles[id] = map[string]bool{}
		}
		roles[id][role] = true
	}
	if err := rows.Err(); err != nil {
		return photostore.SnapshotFacet{}, err
	}
	if err := rows.Close(); err != nil {
		return photostore.SnapshotFacet{}, err
	}
	selected := map[string]bool{}
	selectedIDs := map[string][]string{}
	for _, value := range selectedValues {
		if roles[value.Key] == nil {
			roles[value.Key] = selectedRoles[value.Key]
		}
		selected[value.Key] = true
		selectedIDs[value.Key] = value.SelectedPersonIDs
		observation.labels[value.Key] = value.Label
	}
	out, other := FinalizeSnapshotFacetValues(observation.counts, observation.labels, selected, false)
	for i := range out {
		// Normalized people entries are sorted by person ID.
		out[i].SelectedPersonIDs = slices.Compact(selectedIDs[out[i].Key])
		for role := range roles[out[i].Key] {
			out[i].Roles = append(out[i].Roles, role)
		}
		slices.Sort(out[i].Roles)
	}
	return photostore.SnapshotFacet{Dimension: "person_role", Available: true, Total: &observation.total, Values: out, Missing: &observation.missing, Other: &other}, nil
}

// unavailableSelectedPeopleFacet reports why people evidence is unavailable and keeps the
// selected visible people's names so the sidebar can remove their filters.
func unavailableSelectedPeopleFacet(reason string, values []photostore.SnapshotFacetValue) photostore.SnapshotFacet {
	facet := unavailableSnapshotFacet("person_role", reason)
	facet.Values = values
	return facet
}

// selectedPersonFacetValues maps each selected person to its visible survivor, keyed by
// survivor ID with the display name and the selected IDs that resolve to it. The roles
// are the first entry's, minus blind copy.
func selectedPersonFacetValues(ctx context.Context, q corestore.MetadataQuerier, entries []query.PersonFilter) ([]photostore.SnapshotFacetValue, map[string]map[string]bool, error) {
	var values []photostore.SnapshotFacetValue
	roles := map[string]map[string]bool{}
	for _, entry := range entries {
		var id, name string
		err := q.QueryRowContext(ctx, `SELECT person_id,display_name FROM persons WHERE person_id=COALESCE((SELECT surviving_person_id FROM person_aliases WHERE retired_person_id=$1),$2) AND `+photostore.PersonVisibleSQL("persons.person_id", 3), entry.PersonID, entry.PersonID, 1, 1).Scan(&id, &name)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if roles[id] == nil {
			roles[id] = map[string]bool{}
			for _, role := range entry.Roles {
				if role != "blind_copy" {
					roles[id][role] = true
				}
			}
			values = append(values, photostore.SnapshotFacetValue{Key: id, Label: name, Selected: true})
		}
		last := &values[slices.IndexFunc(values, func(value photostore.SnapshotFacetValue) bool { return value.Key == id })]
		// Normalized people entries are sorted by person ID.
		last.SelectedPersonIDs = slices.Compact(append(last.SelectedPersonIDs, entry.PersonID))
	}
	return values, roles, nil
}
