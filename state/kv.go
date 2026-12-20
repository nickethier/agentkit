package state

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nickethier/agentkit/journal"
)

// KindKVCommitted is the journal event kind of one KV commit.
const KindKVCommitted = "state.kv.committed.v1"

// kvCommitted is the payload of a KindKVCommitted event. Each Set value is
// the committed JSON text carried as a JSON string: the journal re-encodes
// payloads, HTML-escaping and compacting any JSON embedded as is, but a
// string decodes back to exactly the bytes it was given.
type kvCommitted struct {
	ID     string            `json:"id"`
	Set    map[string]string `json:"set,omitempty"`
	Delete []string          `json:"delete,omitempty"`
}

// NewKV returns a KV kept in stream of j: revision n is the stream's nth
// record, and a commit is one append at expected = base, so the journal's
// compare-and-set and identical-retry rules are the KV's. Any process may
// write the stream; Head reads past the cache every time.
func NewKV(j journal.Journal, stream string) (KV, error) {
	if !journal.ValidStream(stream) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidScope, stream)
	}
	return &journalKV{j: j, stream: stream, head: map[string]json.RawMessage{}}, nil
}

// journalKV caches the map at the last revision it has folded.
type journalKV struct {
	j      journal.Journal
	stream string

	mu   sync.Mutex
	rev  uint64
	head map[string]json.RawMessage
}

func (k *journalKV) Head(ctx context.Context) (uint64, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.refresh(ctx); err != nil {
		return 0, err
	}
	return k.rev, nil
}

func (k *journalKV) At(ctx context.Context, rev uint64) (map[string]json.RawMessage, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.refresh(ctx); err != nil {
		return nil, err
	}
	if rev > k.rev {
		return nil, fmt.Errorf("%w: %d > %d", ErrRevision, rev, k.rev)
	}
	switch rev {
	case k.rev:
		return cloneMap(k.head), nil
	case 0:
		// Range treats limit 0 as "all", so the empty map is not a fold.
		return map[string]json.RawMessage{}, nil
	}
	recs, err := k.j.Range(ctx, k.stream, 0, int(rev))
	if err != nil {
		return nil, err
	}
	m := map[string]json.RawMessage{}
	if err := fold(m, recs); err != nil {
		return nil, err
	}
	return m, nil
}

func (k *journalKV) Commit(ctx context.Context, base uint64, c Commit) (uint64, error) {
	payload, err := encodeCommit(c)
	if err != nil {
		return 0, err
	}
	ev := journal.Event{Kind: KindKVCommitted, At: time.Time{}, Payload: payload}
	if _, err := k.j.Append(ctx, k.stream, base, []journal.Event{ev}); err != nil {
		if errors.Is(err, journal.ErrConflict) {
			return 0, fmt.Errorf("%w: commit at revision %d", ErrConflict, base)
		}
		return 0, err
	}
	return base + 1, nil
}

// refresh folds records past the cached revision. Callers hold k.mu.
func (k *journalKV) refresh(ctx context.Context) error {
	recs, err := k.j.Range(ctx, k.stream, k.rev, 0)
	if err != nil {
		return err
	}
	if err := fold(k.head, recs); err != nil {
		return err
	}
	k.rev += uint64(len(recs))
	return nil
}

// fold applies commit records to m in order.
func fold(m map[string]json.RawMessage, recs []journal.Record) error {
	for _, r := range recs {
		if len(r.Events) != 1 || r.Events[0].Kind != KindKVCommitted {
			return fmt.Errorf("%w: %s record %d is not one %s event", ErrCorrupt, r.Stream, r.Seq, KindKVCommitted)
		}
		var p kvCommitted
		if err := json.Unmarshal(r.Events[0].Payload, &p); err != nil {
			return fmt.Errorf("%w: %s record %d: %v", ErrCorrupt, r.Stream, r.Seq, err)
		}
		for key, v := range p.Set {
			m[key] = json.RawMessage(v)
		}
		for _, key := range p.Delete {
			delete(m, key)
		}
	}
	return nil
}

// encodeCommit validates c and returns its canonical payload. Values keep
// their bytes. Delete is sorted and deduplicated, so its order is not part
// of the commit.
func encodeCommit(c Commit) (json.RawMessage, error) {
	p := kvCommitted{ID: c.ID}
	for key, v := range c.Set {
		// json.Valid accepts invalid UTF-8, which a JSON string cannot carry.
		if !json.Valid(v) || !utf8.Valid(v) {
			return nil, fmt.Errorf("%w: value of %q is not UTF-8 JSON", ErrInvalidCommit, key)
		}
		if p.Set == nil {
			p.Set = make(map[string]string, len(c.Set))
		}
		p.Set[key] = string(v)
	}
	p.Delete = slices.Compact(slices.Sorted(slices.Values(c.Delete)))
	for _, key := range p.Delete {
		if _, ok := c.Set[key]; ok {
			return nil, fmt.Errorf("%w: %q is both set and deleted", ErrInvalidCommit, key)
		}
	}
	// encoding/json sorts map keys, so equal commits encode to equal bytes.
	out, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCommit, err)
	}
	return out, nil
}

func cloneMap(m map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		out[k] = bytes.Clone(v)
	}
	return out
}
