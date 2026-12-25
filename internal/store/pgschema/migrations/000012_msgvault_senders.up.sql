CREATE TABLE {{schema}}.msgvault_senders (
    content_version_id TEXT COLLATE "C" NOT NULL REFERENCES {{schema}}.content_versions(version_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    archive_id TEXT COLLATE "C" NOT NULL,
    message_ref TEXT COLLATE "C" NOT NULL,
    sent_at TEXT COLLATE "C" NOT NULL,
    sender_kind TEXT COLLATE "C" NOT NULL,
    sender_value TEXT COLLATE "C" NOT NULL,
    revision BIGINT NOT NULL,
    PRIMARY KEY (content_version_id, archive_id, message_ref)
);
CREATE INDEX msgvault_senders_address ON {{schema}}.msgvault_senders(sender_kind, sender_value);
