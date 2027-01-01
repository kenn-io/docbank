ALTER TABLE {{schema}}.package_import_jobs ADD COLUMN failure_code TEXT COLLATE "C" NOT NULL DEFAULT '';
