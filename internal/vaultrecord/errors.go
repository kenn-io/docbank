package vaultrecord

import (
	"errors"
)

// ErrInvalidName is returned for empty, ".", "..", or names containing '/' or NUL.
var ErrInvalidName = errors.New("invalid name")

// ErrInvalidTag is returned for an empty, non-UTF-8, or control-containing tag name.
var ErrInvalidTag = errors.New("invalid tag name")

// ErrAuditScopeLimit means permanent enrollment has reached the maximum
// number of scope terminals one evidence bundle can represent.
var ErrAuditScopeLimit = errors.New("audit scope limit reached")

// ErrInvalidPhotoAsset marks an invalid photo role, kind, pointer, or
// bounded graph.
var ErrInvalidPhotoAsset = errors.New("invalid photo asset")
