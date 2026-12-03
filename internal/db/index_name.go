package db

import (
	"crypto/sha256"
	"encoding/hex"
	"unicode/utf8"
)

// IndexKind is the prefix of an index name the Engine generates.
type IndexKind string

// The generated index kinds.
const (
	PlainIndex  IndexKind = "idx"
	UniqueIndex IndexKind = "uq"
	SearchIndex IndexKind = "sidx"
)

// indexHashLen is the length of the hash that ends a shortened name.
const indexHashLen = 8

// IdentifierLimit is the longest identifier a database keeps. MySQL counts
// characters, PostgreSQL bytes. A zero Max is unbounded.
type IdentifierLimit struct {
	Max        int
	Characters bool
}

func (l IdentifierLimit) length(s string) int {
	if l.Characters {
		return utf8.RuneCountInString(s)
	}
	return len(s)
}

// clip cuts s to at most n units without splitting a character.
func (l IdentifierLimit) clip(s string, n int) string {
	for l.length(s) > n {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return s
}

// identifierLimited is a dialect whose identifiers have a maximum length.
type identifierLimited interface {
	IdentifierLimit() IdentifierLimit
}

// LimitOf returns the identifier limit of d; zero when d declares none.
func LimitOf(d SchemaDialect) IdentifierLimit {
	if limited, ok := d.(identifierLimited); ok {
		return limited.IdentifierLimit()
	}
	return IdentifierLimit{}
}

// GeneratedIndex is a single-column index the Engine names itself:
// <kind>_<table>_<field>.
type GeneratedIndex struct {
	Kind  IndexKind
	Table string
	Field string
}

func (g GeneratedIndex) full() string {
	return string(g.Kind) + "_" + g.Table + "_" + g.Field
}

// Name returns the index name within limit. A name that fits is returned
// unchanged, so existing indexes keep their names; a longer one is its
// readable start and a short hash of the whole name, which stays unique and
// is the same on every plan.
func (g GeneratedIndex) Name(limit IdentifierLimit) string {
	full := g.full()
	if limit.Max <= 0 || limit.length(full) <= limit.Max {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	return limit.clip(full, limit.Max-indexHashLen-1) + "_" + hex.EncodeToString(sum[:])[:indexHashLen]
}

// Matches reports whether live names this index: its bounded name, or the
// full name cut at the limit, which PostgreSQL stored for an over-long name
// before names were bounded.
func (g GeneratedIndex) Matches(live string, limit IdentifierLimit) bool {
	if live == g.Name(limit) {
		return true
	}
	full := g.full()
	return limit.Max > 0 && limit.length(full) > limit.Max && live == limit.clip(full, limit.Max)
}

// Find returns the first of names that names this index.
func (g GeneratedIndex) Find(names []string, limit IdentifierLimit) (string, bool) {
	for _, name := range names {
		if g.Matches(name, limit) {
			return name, true
		}
	}
	return "", false
}
