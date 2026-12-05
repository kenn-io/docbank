ALTER TABLE {{schema}}.node_supersessions
    ALTER COLUMN note TYPE BYTEA USING convert_to(note, 'UTF8');
