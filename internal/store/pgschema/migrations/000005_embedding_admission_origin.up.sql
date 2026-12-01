ALTER TABLE {{schema}}.embedding_input_generations
    ADD COLUMN admission_origin TEXT COLLATE "C" NOT NULL DEFAULT '';
