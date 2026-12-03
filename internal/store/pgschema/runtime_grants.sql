GRANT USAGE ON SCHEMA {{schema}} TO {{role}};
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA {{schema}} TO {{role}};
GRANT EXECUTE ON ALL ROUTINES IN SCHEMA {{schema}} TO {{role}};
-- Kit's pgvector store creates one chunk table and HNSW index per embedding
-- generation when a model is chosen, and drops it on reclaim. Its chunks
-- reference their vector set.
GRANT CREATE ON SCHEMA {{schema}} TO {{role}};
GRANT REFERENCES ON {{schema}}.vector_index_sets TO {{role}};

-- Setup and restore own the catalog identity and version stamp.
REVOKE INSERT, UPDATE, DELETE ON {{schema}}.vault_metadata FROM {{role}};
