CREATE INDEX embedding_generation_inputs_checksum ON {{schema}}.embedding_generation_inputs(rendered_checksum, input_order, generation_id);
