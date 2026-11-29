CREATE TABLE {{schema}}.photo_file_technical (
    file_id TEXT COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.photo_files(file_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    camera_make BYTEA,
    camera_model BYTEA,
    lens_make BYTEA,
    lens_model BYTEA,
    location_label BYTEA,
    camera_make_folded BYTEA,
    camera_model_folded BYTEA,
    lens_make_folded BYTEA,
    lens_model_folded BYTEA
);

CREATE INDEX photo_file_technical_location_label ON {{schema}}.photo_file_technical(location_label);
CREATE INDEX photo_file_technical_camera_make_folded ON {{schema}}.photo_file_technical(camera_make_folded);
CREATE INDEX photo_file_technical_camera_model_folded ON {{schema}}.photo_file_technical(camera_model_folded);
CREATE INDEX photo_file_technical_lens_make_folded ON {{schema}}.photo_file_technical(lens_make_folded);
CREATE INDEX photo_file_technical_lens_model_folded ON {{schema}}.photo_file_technical(lens_model_folded);

INSERT INTO {{schema}}.photo_file_technical(file_id, camera_make, camera_model, lens_make, lens_model, location_label, camera_make_folded, camera_model_folded, lens_make_folded, lens_model_folded)
SELECT f.file_id, t.camera_make, t.camera_model, t.lens_make, t.lens_model, t.location_label, t.camera_make_folded, t.camera_model_folded, t.lens_make_folded, t.lens_model_folded
FROM {{schema}}.photo_files f JOIN {{schema}}.nodes n ON n.id=f.node_id
JOIN {{schema}}.content_versions v ON v.version_id=n.current_version_id
JOIN {{schema}}.source_metadata_heads h ON h.source_sha256=v.blob_hash
JOIN {{schema}}.photo_technical_metadata t ON t.generation_id=h.generation_id
WHERE f.role<>'sidecar';
