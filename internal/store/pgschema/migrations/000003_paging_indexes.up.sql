CREATE INDEX provenance_ingest ON {{schema}}.provenance(ingest_id, node_id);
CREATE INDEX node_tags_tag_node ON {{schema}}.node_tags(tag_id, node_id);
DROP INDEX {{schema}}.node_tags_tag;
