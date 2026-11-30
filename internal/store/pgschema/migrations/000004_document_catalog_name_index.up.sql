CREATE INDEX nodes_live_oversized_file_names ON {{schema}}.nodes(parent_id)
    WHERE trashed_at IS NULL AND kind='file' AND length(name)>255;
