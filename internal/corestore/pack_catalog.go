package corestore

type Scanner interface{ Scan(dest ...any) error }
