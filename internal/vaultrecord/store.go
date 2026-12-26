package vaultrecord

// CurrentStorageSchemaVersion identifies the canonical SQLite layout created
// by this binary. It is intentionally independent of metadata JSONL's logical
// format version: physical schema changes can rebuild through the same logical
// format without changing that portable contract.
const CurrentStorageSchemaVersion = 56

const supersessionStorageSchemaVersion = 49

const PhotoBurstStorageSchemaVersion = 41

const peopleStorageSchemaVersion = 15

const pushSourcesStorageSchemaVersion = 35
