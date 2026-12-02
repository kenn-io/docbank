CREATE TABLE {{schema}}.node_supersessions (
    successor_node_id BIGINT NOT NULL REFERENCES {{schema}}.nodes(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    predecessor_node_id BIGINT NOT NULL REFERENCES {{schema}}.nodes(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    note TEXT COLLATE "C" NOT NULL DEFAULT '',
    recorded_at TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (successor_node_id, predecessor_node_id)
);

CREATE TABLE {{schema}}.node_effective_windows (
    node_id BIGINT PRIMARY KEY REFERENCES {{schema}}.nodes(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    effective_from TEXT COLLATE "C",
    effective_to TEXT COLLATE "C"
);

CREATE INDEX node_supersessions_predecessor
    ON {{schema}}.node_supersessions(predecessor_node_id, successor_node_id);
