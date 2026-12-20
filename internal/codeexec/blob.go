package codeexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/nickethier/agentkit/state"
)

// The blob bindings live at fixed paths in the __blob namespace, which the
// state prelude captures and removes from the global object.
const (
	blobNamespace = "__blob"
	blobWritePath = blobNamespace + ".write"
	blobReadPath  = blobNamespace + ".read"
)

// Rejection codes of refused blob calls.
const (
	codeBlobNotFound     = "BLOB_NOT_FOUND"
	codeInvalidBlobID    = "INVALID_BLOB_ID"
	codeBlobTooLarge     = "BLOB_TOO_LARGE"
	codeBlobRangeInvalid = "BLOB_RANGE_INVALID"
	codeNotText          = "NOT_TEXT"
	codeNotJSON          = "NOT_JSON"
)

// Blob read modes, as journaled in a read's locator.
const (
	blobAsText  = "text"
	blobAsJSON  = "json"
	blobAsRange = "range"
)

// errBlobStore is what a script sees when the store fails a live call; the
// call can be retried.
var errBlobStore = errors.New("blob store unavailable")

// blobBindings returns the bindings behind blob.write and blob.read over
// blobs, or none without a store. A write is idempotent and keeps its data
// out of the journal; a read is read-only and journals a locator that
// resolve turns back into its value.
func blobBindings(blobs state.Blobs, l RuntimeLimits) []Binding {
	if blobs == nil {
		return nil
	}
	b := blobStore{blobs: blobs, limits: l}
	return []Binding{
		{Path: blobWritePath, Kind: kindBlobWrite, Target: kindBlobWrite, Effects: Effects{Idempotent: true}, OmitArgs: true, Call: b.write},
		{Path: blobReadPath, Kind: kindBlobRead, Target: kindBlobRead, Effects: Effects{ReadOnly: true}, Call: b.read, Resolve: b.resolve},
	}
}

// blobStore serves the blob bindings of one script run.
type blobStore struct {
	blobs  state.Blobs
	limits RuntimeLimits
}

// writeLimit caps the bytes one write stores.
func (b blobStore) writeLimit() int { return min(b.limits.State.BlobWriteBytes, b.limits.Value.Bytes) }

// readLimit caps the bytes one whole read or chunk returns.
func (b blobStore) readLimit() int64 {
	return int64(min(b.limits.State.BlobReadBytes, b.limits.MaxOpResultBytes))
}

// write stores {"text": s} as the UTF-8 of s, or {"json": v} as the
// canonical JSON of v, and returns its {id, size}.
func (b blobStore) write(ctx context.Context, args json.RawMessage) (Outcome, error) {
	v, err := decodeValue(ctx, string(args), b.limits.Value)
	if err != nil {
		return Outcome{}, &BindingError{Code: codeInvalidValue, Message: "blob data must be a string or a JSON value"}
	}
	m, _ := v.(map[string]any)
	var data string
	if text, ok := m["text"].(string); ok {
		data = text
	} else if j, ok := m["json"]; ok {
		var sb strings.Builder
		writeCanonical(&sb, j)
		data = sb.String()
	} else {
		return Outcome{}, &BindingError{Code: codeInvalidValue, Message: "blob data must be a string or a JSON value"}
	}
	if limit := b.writeLimit(); len(data) > limit {
		return Outcome{}, &BindingError{Code: codeBlobTooLarge, Message: fmt.Sprintf("blob data is %d bytes, over the %d-byte write limit", len(data), limit)}
	}
	ref, err := b.blobs.Put(ctx, []byte(data))
	if err != nil {
		return Outcome{}, errBlobStore
	}
	value, err := json.Marshal(ref)
	if err != nil {
		return Outcome{}, err
	}
	return Outcome{Value: value}, nil
}

// blobRead is a read request and the locator its outcome journals. A whole
// read has As "text" or "json" and zero Offset and Length; a range read has
// As "range".
type blobRead struct {
	ID     string `json:"id"`
	Offset int64  `json:"offset"`
	Length int64  `json:"length"`
	As     string `json:"as"`
}

// read serves blob.read: {"id", "as"} reads the whole blob, {"id",
// "offset", "length"} a range. The value is journaled as an external
// outcome located by the request.
func (b blobStore) read(ctx context.Context, args json.RawMessage) (Outcome, error) {
	req, err := b.parseRead(ctx, args)
	if err != nil {
		return Outcome{}, err
	}
	value, err := b.value(ctx, req)
	if err != nil {
		return Outcome{}, blobFailure(err)
	}
	locator, err := json.Marshal(req)
	if err != nil {
		return Outcome{}, err
	}
	return Outcome{Value: value, External: locator}, nil
}

// resolve recomputes the value of a read from its locator. Any failure,
// including a blob that is gone, is returned as is: the record is sound,
// so the caller reports it as a *StateError.
func (b blobStore) resolve(ctx context.Context, locator json.RawMessage) (json.RawMessage, error) {
	var req blobRead
	if err := json.Unmarshal(locator, &req); err != nil {
		return nil, fmt.Errorf("decode blob locator: %w", err)
	}
	return b.value(ctx, req)
}

// parseRead validates a read's arguments, except the range bounds that
// depend on the blob's size.
func (b blobStore) parseRead(ctx context.Context, args json.RawMessage) (blobRead, error) {
	v, err := decodeValue(ctx, string(args), b.limits.Value)
	if err != nil {
		return blobRead{}, &BindingError{Code: codeInvalidValue, Message: "blob read arguments must be JSON"}
	}
	m, _ := v.(map[string]any)
	id, ok := m["id"].(string)
	if !ok || !state.ValidID(id) {
		return blobRead{}, &BindingError{Code: codeInvalidBlobID, Message: `blob id must be "sha256:" followed by 64 lowercase hex digits`}
	}
	_, hasOffset := m["offset"]
	_, hasLength := m["length"]
	if !hasOffset && !hasLength {
		as, ok := m["as"].(string)
		if _, given := m["as"]; !given {
			as, ok = blobAsText, true
		}
		if !ok || (as != blobAsText && as != blobAsJSON) {
			return blobRead{}, errors.New(`as must be "text" or "json"`)
		}
		return blobRead{ID: id, As: as}, nil
	}
	offset, okOffset := wholeNumber(m["offset"])
	length, okLength := wholeNumber(m["length"])
	if !okOffset || !okLength || offset < 0 || length < 1 || length > b.readLimit() {
		return blobRead{}, &BindingError{Code: codeBlobRangeInvalid, Message: fmt.Sprintf("a range needs an integer offset of at least 0 and an integer length from 1 to %d", b.readLimit())}
	}
	return blobRead{ID: id, Offset: offset, Length: length, As: blobAsRange}, nil
}

// wholeNumber returns v as an integer when it is a JSON number with no
// fractional part within the int64 range.
func wholeNumber(v any) (int64, bool) {
	f, ok := v.(float64)
	if !ok || f != math.Trunc(f) || math.Abs(f) > 1<<53 {
		return 0, false
	}
	return int64(f), true
}

// value is the JSON value a read delivers, a pure function of the request
// and the blob's bytes, so replay can recompute it.
func (b blobStore) value(ctx context.Context, req blobRead) (json.RawMessage, error) {
	ref, err := b.blobs.Stat(ctx, req.ID)
	if err != nil {
		return nil, err
	}
	if req.As == blobAsRange {
		return b.rangeValue(ctx, req, ref.Size)
	}
	if limit := b.readLimit(); ref.Size > limit {
		return nil, &BindingError{Code: codeBlobTooLarge, Message: fmt.Sprintf("blob is %d bytes, over the %d-byte read limit; read it in ranges", ref.Size, limit)}
	}
	var data []byte
	if ref.Size > 0 {
		if data, err = b.blobs.Get(ctx, req.ID, 0, ref.Size); err != nil {
			return nil, err
		}
	}
	if !utf8.Valid(data) {
		return nil, &BindingError{Code: codeNotText, Message: "blob is not UTF-8 text"}
	}
	if req.As == blobAsJSON {
		canonical, err := CanonicalJSON(ctx, data, b.limits.Value)
		if err != nil {
			return nil, &BindingError{Code: codeNotJSON, Message: "blob is not a supported JSON value"}
		}
		return canonical, nil
	}
	var sb strings.Builder
	writeCanonicalString(&sb, string(data))
	return json.RawMessage(sb.String()), nil
}

// rangeValue reads [Offset, Offset+Length) of a blob of size bytes as text,
// ending at the last character boundary that fits.
func (b blobStore) rangeValue(ctx context.Context, req blobRead, size int64) (json.RawMessage, error) {
	if req.Offset > size {
		return nil, &BindingError{Code: codeBlobRangeInvalid, Message: fmt.Sprintf("offset %d is past the blob's %d bytes", req.Offset, size)}
	}
	var span []byte
	if req.Offset < size {
		// One byte past the range tells whether its end splits a character.
		got, err := b.blobs.Get(ctx, req.ID, req.Offset, req.Length+1)
		if err != nil {
			return nil, err
		}
		if len(got) == 0 {
			return nil, fmt.Errorf("%w: %s returned no bytes at offset %d of %d", state.ErrCorrupt, req.ID, req.Offset, size)
		}
		if !utf8.RuneStart(got[0]) {
			return nil, &BindingError{Code: codeBlobRangeInvalid, Message: fmt.Sprintf("offset %d is inside a character", req.Offset)}
		}
		end := len(got)
		if int64(end) > req.Length {
			end = int(req.Length)
			for end > 0 && !utf8.RuneStart(got[end]) {
				end--
			}
			if end == 0 {
				return nil, &BindingError{Code: codeBlobRangeInvalid, Message: fmt.Sprintf("the character at offset %d is longer than length %d", req.Offset, req.Length)}
			}
		}
		span = got[:end]
	}
	if !utf8.Valid(span) {
		return nil, &BindingError{Code: codeNotText, Message: "blob range is not UTF-8 text"}
	}
	next := req.Offset + int64(len(span))
	var sb strings.Builder
	sb.WriteString(`{"data":`)
	writeCanonicalString(&sb, string(span))
	fmt.Fprintf(&sb, `,"offset":%d,"nextOffset":%d,"size":%d,"eof":%t}`, req.Offset, next, size, next == size)
	return json.RawMessage(sb.String()), nil
}

// blobFailure maps a live read failure to what the script sees.
func blobFailure(err error) error {
	var be *BindingError
	switch {
	case errors.As(err, &be):
		return be
	case errors.Is(err, state.ErrNotFound):
		return &BindingError{Code: codeBlobNotFound, Message: "no readable blob with this id"}
	case errors.Is(err, state.ErrInvalidID):
		return &BindingError{Code: codeInvalidBlobID, Message: `blob id must be "sha256:" followed by 64 lowercase hex digits`}
	case errors.Is(err, state.ErrRange):
		return &BindingError{Code: codeBlobRangeInvalid, Message: "invalid blob range"}
	}
	return errBlobStore
}
