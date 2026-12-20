package codeexec

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"unicode"
	"unicode/utf8"

	"github.com/nickethier/agentkit/state"
)

// StateLimits bounds a script's use of its state stores. Zero fields take
// the defaults; positive values may only tighten them.
type StateLimits struct {
	// KVKeyBytes caps a key, in bytes of UTF-8.
	KVKeyBytes int
	// KVValueBytes caps one value, in bytes of canonical JSON.
	KVValueBytes int
	// KVTotalBytes caps the canonical JSON of all values in the scope
	// together.
	KVTotalBytes int
	// KVKeys caps the keys in the scope.
	KVKeys int
	// BlobWriteBytes caps one blob write; BlobReadBytes one blob read.
	BlobWriteBytes, BlobReadBytes int
}

// DefaultStateLimits are the state limits zero StateLimits fields take.
var DefaultStateLimits = StateLimits{
	KVKeyBytes:     1024,
	KVValueBytes:   256 << 10,
	KVTotalBytes:   1 << 20,
	KVKeys:         10000,
	BlobWriteBytes: 4 << 20,
	BlobReadBytes:  1 << 20,
}

func normalizeStateLimits(l StateLimits) (StateLimits, error) {
	d := DefaultStateLimits
	fields := []*int{&l.KVKeyBytes, &l.KVValueBytes, &l.KVTotalBytes, &l.KVKeys, &l.BlobWriteBytes, &l.BlobReadBytes}
	defaults := []int{d.KVKeyBytes, d.KVValueBytes, d.KVTotalBytes, d.KVKeys, d.BlobWriteBytes, d.BlobReadBytes}
	for i, p := range fields {
		if *p < 0 || *p > defaults[i] {
			return StateLimits{}, errors.New("codemode: invalid state limits")
		}
		if *p == 0 {
			*p = defaults[i]
		}
	}
	return l, nil
}

// Rejection codes of refused store() calls.
const (
	codeInvalidKey      = "INVALID_KEY"
	codeKVLimitExceeded = "KV_LIMIT_EXCEEDED"
)

// errKVConflict fails a script whose writes lost the commit race.
var errKVConflict = errors.New("KV_CONFLICT: state changed during the script; its store() writes were discarded")

// stateSource is the state prelude; see state.js.
//
//go:embed state.js
var stateSource string

// statePrelude returns the source that installs the state globals the
// script's stores enable. store's transport codec is bounded by the value
// limits alone: the kv value limit applies to canonical JSON, which the
// host measures, not to the transport encoding.
func (s *scriptState) statePrelude() (string, error) {
	limits, err := json.Marshal(s.limits.Value)
	if err != nil {
		return "", fmt.Errorf("encode value limits: %w", err)
	}
	enabled, err := json.Marshal(struct {
		KV   bool `json:"kv"`
		Blob bool `json:"blob"`
	}{s.kv != nil, s.blobs})
	if err != nil {
		return "", fmt.Errorf("encode state stores: %w", err)
	}
	return "(" + stateSource + ")(" + transportSource + "," + string(limits) + "," + string(enabled) + ");", nil
}

// kvState is a script's view of its KV: the map at its base revision and
// the changes its store() calls buffered on top. Store and load are not
// ops; the changes reach the KV in one commit when the script succeeds.
type kvState struct {
	kv   state.KV
	base uint64
	// commitID is the ID of the script's commit; see kvCommitID.
	commitID string
	limits   StateLimits
	value    ValueLimits
	// snapshot is the map at base; set and deleted are the buffered
	// changes. A key is never in both.
	snapshot map[string]json.RawMessage
	set      map[string]json.RawMessage
	deleted  map[string]bool
	// total and keys measure the map as the script sees it.
	total, keys int
}

// kvCommitID returns the ID a script's commit carries. Only a commit with the
// same ID and changes is taken as a retry of one already applied, so the ID
// must differ between scripts. An AgentMode script uses its CodeExecutionID,
// which a resumed run shares, so its commit after a crash is an identical
// retry. A ToolMode script is never resumed and gets a random ID, so two
// calls from the same base with the same changes cannot both commit.
func kvCommitID(mode Mode, execID string) (string, error) {
	if mode == AgentMode {
		return execID, nil
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("codemode: commit ID: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// openKV reads kv at base for a script run whose commit carries commitID.
func openKV(ctx context.Context, kv state.KV, base uint64, commitID string, l RuntimeLimits) (*kvState, error) {
	m, err := kv.At(ctx, base)
	if err != nil {
		return nil, &StateError{Op: "load", Err: err}
	}
	k := &kvState{kv: kv, base: base, commitID: commitID, limits: l.State, value: l.Value, snapshot: m, set: map[string]json.RawMessage{}, deleted: map[string]bool{}, keys: len(m)}
	for _, v := range m {
		k.total += len(v)
	}
	return k, nil
}

// lookup returns the value key has as the script sees it.
func (k *kvState) lookup(key string) (json.RawMessage, bool) {
	if v, ok := k.set[key]; ok {
		return v, true
	}
	if k.deleted[key] {
		return nil, false
	}
	v, ok := k.snapshot[key]
	return v, ok
}

// load returns key's canonical JSON, or "" when it has no value.
func (k *kvState) load(key string) string {
	v, _ := k.lookup(key)
	return string(v)
}

// store buffers setting key to encoded, or deleting it, and returns "" or
// a JSON rejection {code, message}.
func (k *kvState) store(ctx context.Context, key, encoded string, remove bool) string {
	if msg := k.checkKey(key); msg != "" {
		return kvRejection(codeInvalidKey, msg)
	}
	old, exists := k.lookup(key)
	if remove {
		if !exists {
			return ""
		}
		delete(k.set, key)
		if _, ok := k.snapshot[key]; ok {
			k.deleted[key] = true
		}
		k.total -= len(old)
		k.keys--
		return ""
	}
	canonical, err := CanonicalJSON(ctx, json.RawMessage(encoded), k.value)
	if err != nil {
		return kvRejection(codeInvalidValue, "value is not a supported JSON value")
	}
	if len(canonical) > k.limits.KVValueBytes {
		return kvRejection(codeKVLimitExceeded, fmt.Sprintf("value is over the %d-byte limit", k.limits.KVValueBytes))
	}
	total, keys := k.total-len(old)+len(canonical), k.keys
	if !exists {
		keys++
	}
	if total > k.limits.KVTotalBytes {
		return kvRejection(codeKVLimitExceeded, fmt.Sprintf("all values together would be over the %d-byte limit", k.limits.KVTotalBytes))
	}
	if keys > k.limits.KVKeys {
		return kvRejection(codeKVLimitExceeded, fmt.Sprintf("the state would hold more than %d keys", k.limits.KVKeys))
	}
	k.set[key] = canonical
	delete(k.deleted, key)
	k.total, k.keys = total, keys
	return ""
}

// checkKey returns why key is not a legal key, or "".
func (k *kvState) checkKey(key string) string {
	switch {
	case key == "":
		return "key is empty"
	case len(key) > k.limits.KVKeyBytes:
		return fmt.Sprintf("key is over the %d-byte limit", k.limits.KVKeyBytes)
	case !utf8.ValidString(key):
		return "key is not valid UTF-8"
	}
	for _, r := range key {
		if unicode.IsControl(r) {
			return "key contains a control character"
		}
	}
	return ""
}

func kvRejection(code, message string) string {
	b, _ := json.Marshal(struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{code, message})
	return string(b)
}

// commitKV commits the script's buffered kv changes when res succeeded and
// changed something. A lost compare-and-set fails res with KV_CONFLICT; any
// other commit failure is a *StateError. It runs under ctx, not the script
// deadline: the script has already ended.
func (s *scriptState) commitKV(ctx context.Context, res *runResult) error {
	k := s.kv
	if k == nil || res.err != nil || len(k.set)+len(k.deleted) == 0 {
		return nil
	}
	c := state.Commit{ID: k.commitID, Delete: slices.Sorted(func(yield func(string) bool) {
		for key := range k.deleted {
			if !yield(key) {
				return
			}
		}
	})}
	if len(k.set) > 0 {
		c.Set = k.set
	}
	_, err := k.kv.Commit(ctx, k.base, c)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, state.ErrConflict):
		res.err = errKVConflict
		return nil
	}
	return &StateError{Op: "commit", Err: err}
}
