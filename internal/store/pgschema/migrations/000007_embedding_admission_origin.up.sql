ALTER TABLE {{schema}}.embedding_input_generations
    ADD COLUMN admission_origin TEXT COLLATE "C" NOT NULL DEFAULT '';

CREATE TABLE {{schema}}.embedding_explicit_requests (
    generation_id TEXT COLLATE "C" NOT NULL,
    binding_id    TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (generation_id, binding_id)
);

ALTER TABLE {{schema}}.embedding_explicit_requests
    ADD FOREIGN KEY (generation_id) REFERENCES {{schema}}.embedding_input_generations(generation_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
