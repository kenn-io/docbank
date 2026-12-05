ALTER TABLE {{schema}}.node_supersessions
    ALTER COLUMN note DROP DEFAULT;

ALTER TABLE {{schema}}.node_supersessions
    ALTER COLUMN note TYPE BYTEA USING convert_to(note, 'UTF8');

ALTER TABLE {{schema}}.node_supersessions
    ALTER COLUMN note SET DEFAULT ''::bytea;
