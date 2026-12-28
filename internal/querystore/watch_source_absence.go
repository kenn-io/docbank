package querystore

// Push-owned documents remain applicable even if an old watch cursor is marked.
const sourcePresentSQL = `NOT EXISTS (
 SELECT 1 FROM watch_sources ws JOIN watch_source_absences a
 ON a.watch_name=ws.watch_name AND a.source_ref=ws.source_ref
 WHERE ws.node_id=n.id
 AND NOT EXISTS (SELECT 1 FROM push_sources ps WHERE ps.node_id=n.id))`
