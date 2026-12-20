package codeexec

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/nickethier/agentkit/budget"
	"github.com/nickethier/agentkit/journal"
)

// recorder writes a script's code stream: one journal record per commit of
// the AgentMode state machine. Without a journal it writes nothing, so a
// non-durable run drives the same state machine.
type recorder struct {
	journal journal.Journal
	stream  string
	// execID prefixes operation IDs: "<execID>#<ordinal>".
	execID string
	clock  func() time.Time
	// head is the sequence number of the stream's last record.
	head uint64
}

// entry is one event of a record being built. o is the op the event is
// about, nil for script-level events. charge finishes o's admission when
// the record is applied.
type entry struct {
	kind    string
	o       *op
	payload any
	charge  budget.Charge
}

// durable reports whether records are journaled.
func (r *recorder) durable() bool { return r.journal != nil }

// operationID is the ID of the op with ordinal: the idempotency key a
// binding sees and the OperationID of its events.
func (r *recorder) operationID(ordinal int) string {
	return r.execID + "#" + strconv.Itoa(ordinal)
}

// history is what a code stream holds before a run: a stream closed by
// code.completed or code.cancelled yields how the run ended; any other
// stream yields its records to replay.
type history struct {
	records   []journal.Record
	completed *CodeCompleted
	cancelled *CodeCancelled
}

// open reads the code stream before a run. An empty stream is ready to
// record. A closed stream yields how the run ended, so the script is not run
// again. An unfinished stream yields its records, and later records are
// appended after them.
func (r *recorder) open(ctx context.Context) (history, error) {
	records, err := r.journal.Range(ctx, r.stream, 0, 0)
	if err != nil {
		return history{}, fmt.Errorf("codemode: read code stream: %w", err)
	}
	if len(records) == 0 {
		return history{}, nil
	}
	events := records[len(records)-1].Events
	switch last := events[len(events)-1]; last.Kind {
	case KindCodeCompleted:
		var c CodeCompleted
		if err := json.Unmarshal(last.Payload, &c); err != nil {
			return history{}, fmt.Errorf("codemode: decode %s: %w", last.Kind, err)
		}
		return history{completed: &c}, nil
	case KindCodeCancelled:
		var c CodeCancelled
		if err := json.Unmarshal(last.Payload, &c); err != nil {
			return history{}, fmt.Errorf("codemode: decode %s: %w", last.Kind, err)
		}
		return history{cancelled: &c}, nil
	}
	r.head = records[len(records)-1].Seq
	return history{records: records}, nil
}

// commit appends entries as one record, stamped with one clock reading,
// and returns the stamp. A record is stamped even without a journal, since
// the stamp also drives the AgentMode virtual clock. A failed append is
// retried once with the identical events, which the journal accepts if the
// first attempt was in fact written. It returns ctx's error when ctx ended,
// otherwise the journal error.
func (r *recorder) commit(ctx context.Context, entries []entry) (time.Time, error) {
	if len(entries) == 0 {
		return time.Time{}, nil
	}
	at := r.clock().UTC()
	if r.journal == nil {
		return at, nil
	}
	events := make([]journal.Event, len(entries))
	for i, e := range entries {
		payload, err := json.Marshal(e.payload)
		if err != nil {
			return at, fmt.Errorf("codemode: encode %s: %w", e.kind, err)
		}
		var opID string
		if e.o != nil {
			opID = r.operationID(e.o.summary.Ordinal)
		}
		events[i] = journal.Event{Kind: e.kind, OperationID: opID, At: at, Payload: payload}
	}
	_, err := r.journal.Append(ctx, r.stream, r.head, events)
	if err != nil && ctx.Err() == nil {
		_, err = r.journal.Append(ctx, r.stream, r.head, events)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return at, ctxErr
		}
		return at, fmt.Errorf("codemode: append code stream: %w", err)
	}
	r.head++
	return at, nil
}

// effectiveUnits is the units a reservation is charged when finished with
// c: a complete charge replaces it, an incomplete one keeps at least the
// reservation, and negative units fail closed to the reservation. It
// mirrors budget.Reservation.Finish, so the journaled charge is the charge
// the ledger applied.
func effectiveUnits(reservation int64, c budget.Charge) int64 {
	units := c.Units
	if units < 0 {
		units = reservation
	}
	if !c.Complete {
		units = max(units, reservation)
	}
	return units
}

// settledValue is the JSON value a settlement delivers to the script: a
// JSON delivery as is, tool text parsed when it is JSON, and any other text
// as a JSON string.
func settledValue(r settlement) (json.RawMessage, error) {
	tag, body := r.resolved[:1], r.resolved[1:]
	if tag == tagJSON || (tag == tagText && json.Valid([]byte(body))) {
		return json.RawMessage(body), nil
	}
	return json.Marshal(body)
}
