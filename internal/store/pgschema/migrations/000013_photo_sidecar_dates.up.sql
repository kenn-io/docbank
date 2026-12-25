CREATE TABLE {{schema}}.photo_sidecar_dates (
    blob_sha256  TEXT COLLATE "C" PRIMARY KEY REFERENCES {{schema}}.blobs(hash) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    capture_time TEXT COLLATE "C" NOT NULL
);
