// Package state holds the scoped state codemode scripts carry across
// executions: a small key/value map (KV) that changes by atomic commits, and
// immutable content-addressed bytes (Blobs). A scope names a session; the
// host chooses it. Every implementation must pass statetest.Run.
package state

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"

	"github.com/nickethier/agentkit/journal"
)

// KV is one scope's key/value state as a sequence of atomic commits.
// Revision 0 is the empty map; each commit adds one revision.
type KV interface {
	// Head returns the current revision.
	Head(ctx context.Context) (uint64, error)
	// At returns the map at revision rev. A revision past the head is
	// ErrRevision. Each call returns a fresh copy.
	At(ctx context.Context, rev uint64) (map[string]json.RawMessage, error)
	// Commit applies c only if the head is base and returns base+1. A retry
	// of an identical commit at base succeeds; anything else is ErrConflict.
	// The commit is durable before Commit returns.
	Commit(ctx context.Context, base uint64, c Commit) (uint64, error)
}

// Commit is one atomic change to a KV. A key may not be both set and
// deleted. Deleting an absent key is allowed.
type Commit struct {
	// ID names the writer, e.g. a code execution ID. It is part of the
	// commit's identity for identical-retry checks.
	ID string
	// Set maps keys to UTF-8 JSON values. Values are stored and returned
	// by At byte for byte, with no compaction or escaping, so callers pass
	// canonical JSON so that a retry of the same change is identical.
	Set map[string]json.RawMessage
	// Delete lists keys to remove.
	Delete []string
}

// Ref names stored bytes.
type Ref struct {
	// ID is "sha256:" + 64 lowercase hex characters of the bytes.
	ID   string `json:"id"`
	Size int64  `json:"size"`
}

// Blobs is one scope's view of a content-addressed store. Get and Stat see
// only blobs put in this scope or granted to it; any other ID is
// ErrNotFound, so an ID alone grants nothing.
type Blobs interface {
	// Put stores data, records it in this scope, and returns once both are
	// durable. Putting stored bytes again returns the same Ref.
	Put(ctx context.Context, data []byte) (Ref, error)
	// Get returns bytes [off, off+n), cut at the blob's size. n must be
	// positive and off must not exceed the size (ErrRange); off equal to the
	// size returns no bytes.
	Get(ctx context.Context, id string, off, n int64) ([]byte, error)
	// Stat returns the blob's Ref.
	Stat(ctx context.Context, id string) (Ref, error)
}

// Provider opens scopes. One Provider serves a whole execution tree.
type Provider interface {
	KV(ctx context.Context, scope string) (KV, error)
	Blobs(ctx context.Context, scope string) (Blobs, error)
	// Grant makes the stored blob id readable in scope to. The caller is
	// trusted host code that has already checked the granting scope can
	// read it. Granting an ID with no stored bytes is ErrNotFound. Grant is
	// idempotent and durable before it returns.
	Grant(ctx context.Context, to, id string) error
}

var (
	// ErrNotFound reports a blob the scope cannot read, or no stored bytes.
	ErrNotFound = errors.New("state: not found")
	// ErrRange reports an invalid blob range.
	ErrRange = errors.New("state: invalid range")
	// ErrInvalidID reports a blob ID that is not "sha256:" + 64 lowercase hex.
	ErrInvalidID = errors.New("state: invalid blob id")
	// ErrInvalidScope reports a scope that fails ValidScope.
	ErrInvalidScope = errors.New("state: invalid scope")
	// ErrInvalidCommit reports a commit with a value that is not UTF-8 JSON
	// or a key both set and deleted.
	ErrInvalidCommit = errors.New("state: invalid commit")
	// ErrRevision reports a revision past the head.
	ErrRevision = errors.New("state: revision past head")
	// ErrConflict reports a commit that lost the compare-and-set.
	ErrConflict = errors.New("state: conflict")
	// ErrCorrupt reports stored data that is missing or cannot be decoded.
	ErrCorrupt = errors.New("state: corrupt")
)

var idPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ValidScope reports whether scope is a legal scope name: the journal
// stream character set, so every store can map it to keys or files.
func ValidScope(scope string) bool { return journal.ValidStream(scope) }

// ValidID reports whether id has the form of a blob ID.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// RefOf returns the Ref of data.
func RefOf(data []byte) Ref {
	sum := sha256.Sum256(data)
	return Ref{ID: "sha256:" + hex.EncodeToString(sum[:]), Size: int64(len(data))}
}
