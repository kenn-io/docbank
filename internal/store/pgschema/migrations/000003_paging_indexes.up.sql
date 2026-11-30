CREATE INDEX provenance_ingest ON {{schema}}.provenance(ingest_id, node_id);
CREATE INDEX node_tags_tag_node ON {{schema}}.node_tags(tag_id, node_id);
CREATE INDEX nodes_trash_roots ON {{schema}}.nodes(trashed_at, id) WHERE trash_name IS NOT NULL;
