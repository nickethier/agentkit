package journal_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickethier/agentkit/journal"
	"github.com/nickethier/agentkit/journal/journaltest"
)

func TestFileConformance(t *testing.T) {
	journaltest.Run(t, func(t *testing.T) journal.Journal { return openFile(t, t.TempDir()) })
}

func TestFileTornTailDropped(t *testing.T) {
	dir := t.TempDir()
	j := openFile(t, dir)
	for i := range uint64(3) {
		appendLabel(t, j, "s", i, fmt.Sprint(i))
	}
	closeFile(t, j)
	path := streamPath(dir, "s")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, info.Size()-5); err != nil {
		t.Fatal(err)
	}

	j = openFile(t, dir)
	if got := labels(t, j, "s"); !equalStrings(got, []string{"0", "1"}) {
		t.Fatalf("labels after torn tail = %v, want [0 1]", got)
	}
	if rec := appendLabel(t, j, "s", 2, "2b"); rec.Seq != 3 {
		t.Fatalf("append after torn tail = seq %d, want 3", rec.Seq)
	}
	closeFile(t, j)

	j = openFile(t, dir)
	if got := labels(t, j, "s"); !equalStrings(got, []string{"0", "1", "2b"}) {
		t.Fatalf("labels after reopen = %v, want [0 1 2b]", got)
	}
}

func TestFileCorruptMiddle(t *testing.T) {
	dir := t.TempDir()
	j := openFile(t, dir)
	for i := range uint64(3) {
		appendLabel(t, j, "s", i, fmt.Sprint(i))
	}
	closeFile(t, j)
	path := streamPath(dir, "s")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Byte 8 starts record 1's payload; flip one byte inside it.
	data[8+10] ^= 0xff
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	j = openFile(t, dir)
	if _, err := j.Range(t.Context(), "s", 0, 0); !errors.Is(err, journal.ErrCorrupt) {
		t.Fatalf("Range err = %v, want ErrCorrupt", err)
	}
	if _, err := j.Append(t.Context(), "s", 3, labelEvents("3")); !errors.Is(err, journal.ErrCorrupt) {
		t.Fatalf("Append err = %v, want ErrCorrupt", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(data) {
		t.Fatalf("file size = %d after corrupt access, want unchanged %d", len(after), len(data))
	}
}

func TestFileSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	j := openFile(t, dir)
	appendLabel(t, j, "exec:root/code#1", 0, "a")
	appendLabel(t, j, "exec:root/code#1", 1, "b")
	appendLabel(t, j, "other", 0, "x")
	closeFile(t, j)

	j = openFile(t, dir)
	if got := labels(t, j, "exec:root/code#1"); !equalStrings(got, []string{"a", "b"}) {
		t.Fatalf("labels = %v, want [a b]", got)
	}
	if got := labels(t, j, "other"); !equalStrings(got, []string{"x"}) {
		t.Fatalf("labels(other) = %v, want [x]", got)
	}
	if rec := appendLabel(t, j, "exec:root/code#1", 0, "a"); rec.Seq != 1 {
		t.Fatalf("identical retry after reopen = seq %d, want 1", rec.Seq)
	}
	if _, err := j.Append(t.Context(), "exec:root/code#1", 1, labelEvents("c")); !errors.Is(err, journal.ErrConflict) {
		t.Fatalf("stale append after reopen err = %v, want ErrConflict", err)
	}
	appendLabel(t, j, "exec:root/code#1", 2, "c")
	if got := labels(t, j, "exec:root/code#1"); !equalStrings(got, []string{"a", "b", "c"}) {
		t.Fatalf("labels = %v, want [a b c]", got)
	}
}

func TestFileClosedRejectsCalls(t *testing.T) {
	j, err := journal.OpenFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	appendLabel(t, j, "s", 0, "a")
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := j.Append(t.Context(), "s", 1, labelEvents("b")); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Append after Close err = %v, want os.ErrClosed", err)
	}
	if _, err := j.Range(t.Context(), "s", 0, 0); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Range after Close err = %v, want os.ErrClosed", err)
	}
}

func TestFileTwoHandlesSameDir(t *testing.T) {
	dir := t.TempDir()
	a := openFile(t, dir)
	b := openFile(t, dir)

	appendLabel(t, a, "s", 0, "a1")
	appendLabel(t, b, "s", 1, "b1")
	if _, err := a.Append(t.Context(), "s", 1, labelEvents("a2")); !errors.Is(err, journal.ErrConflict) {
		t.Fatalf("stale append on a err = %v, want ErrConflict", err)
	}
	if rec := appendLabel(t, a, "s", 1, "b1"); rec.Seq != 2 {
		t.Fatalf("identical retry on a of b's record = seq %d, want 2", rec.Seq)
	}
	appendLabel(t, a, "s", 2, "a2")
	if got := labels(t, b, "s"); !equalStrings(got, []string{"a1", "b1", "a2"}) {
		t.Fatalf("labels via b = %v, want [a1 b1 a2]", got)
	}

	// Writers on both handles race to extend one stream; each retries on
	// conflict from the head it reads. CAS must place every record once.
	const writers, perWriter = 8, 5
	handles := []journal.Journal{a, b}
	var wg sync.WaitGroup
	errs := make([]error, writers)
	for w := range writers {
		j := handles[w%2]
		wg.Go(func() {
			for n := range perWriter {
				events := labelEvents(fmt.Sprintf("w%d-%d", w, n))
				for {
					recs, err := j.Range(t.Context(), "s", 0, 0)
					if err != nil {
						errs[w] = err
						return
					}
					_, err = j.Append(t.Context(), "s", uint64(len(recs)), events)
					if err == nil {
						break
					}
					if !errors.Is(err, journal.ErrConflict) {
						errs[w] = err
						return
					}
				}
			}
		})
	}
	wg.Wait()
	for w, err := range errs {
		if err != nil {
			t.Fatalf("writer %d: %v", w, err)
		}
	}
	for _, j := range handles {
		got := labels(t, j, "s")
		if len(got) != 3+writers*perWriter {
			t.Fatalf("records = %d, want %d", len(got), 3+writers*perWriter)
		}
		seen := map[string]bool{}
		for _, l := range got {
			if seen[l] {
				t.Fatalf("label %q appended twice", l)
			}
			seen[l] = true
		}
	}
}

func openFile(t *testing.T, dir string) *journal.File {
	t.Helper()
	j, err := journal.OpenFile(dir)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	return j
}

func closeFile(t *testing.T, j *journal.File) {
	t.Helper()
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func streamPath(dir, stream string) string {
	return filepath.Join(dir, url.PathEscape(stream)+".log")
}

func labelEvents(label string) []journal.Event {
	payload, _ := json.Marshal(map[string]string{"label": label})
	return []journal.Event{{Kind: "test.event.v1", At: time.Date(2026, 10, 14, 9, 0, 0, 0, time.UTC), Payload: payload}}
}

func appendLabel(t *testing.T, j journal.Journal, stream string, expected uint64, label string) journal.Record {
	t.Helper()
	rec, err := j.Append(t.Context(), stream, expected, labelEvents(label))
	if err != nil {
		t.Fatalf("Append(%q, %d, %q): %v", stream, expected, label, err)
	}
	return rec
}

// labels returns the label of each record in stream, checking that sequence
// numbers are contiguous from 1.
func labels(t *testing.T, j journal.Journal, stream string) []string {
	t.Helper()
	recs, err := j.Range(t.Context(), stream, 0, 0)
	if err != nil {
		t.Fatalf("Range(%q): %v", stream, err)
	}
	out := make([]string, len(recs))
	for i, rec := range recs {
		if rec.Seq != uint64(i+1) {
			t.Fatalf("record %d has seq %d", i, rec.Seq)
		}
		var p struct{ Label string }
		if err := json.Unmarshal(rec.Events[0].Payload, &p); err != nil {
			t.Fatalf("payload: %v", err)
		}
		out[i] = p.Label
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestFileCorruptMiddleLength(t *testing.T) {
	dir := t.TempDir()
	j := openFile(t, dir)
	for i := range uint64(3) {
		appendLabel(t, j, "s", i, fmt.Sprint(i))
	}
	closeFile(t, j)
	path := streamPath(dir, "s")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Flipping the high byte of record 1's length declares an end beyond
	// EOF, while records 2 and 3 remain intact after it.
	data[0] ^= 0x40
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	j = openFile(t, dir)
	if _, err := j.Range(t.Context(), "s", 0, 0); !errors.Is(err, journal.ErrCorrupt) {
		t.Fatalf("Range err = %v, want ErrCorrupt", err)
	}
	if _, err := j.Append(t.Context(), "s", 0, labelEvents("0")); !errors.Is(err, journal.ErrCorrupt) {
		t.Fatalf("Append err = %v, want ErrCorrupt", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(data) {
		t.Fatalf("file size = %d after corrupt access, want unchanged %d", len(after), len(data))
	}
}

func TestFileRetryAfterSyncFailureSyncs(t *testing.T) {
	dir := t.TempDir()
	j := openFile(t, dir)
	errSync := errors.New("injected sync failure")
	var fileSyncs int
	journal.SetSyncHooks(j, func(f *os.File) error {
		fileSyncs++
		if fileSyncs == 1 {
			return errSync
		}
		return f.Sync()
	}, nil)
	if _, err := j.Append(t.Context(), "s", 0, labelEvents("a")); !errors.Is(err, errSync) {
		t.Fatalf("first Append err = %v, want injected sync failure", err)
	}
	if rec := appendLabel(t, j, "s", 0, "a"); rec.Seq != 1 {
		t.Fatalf("identical retry = seq %d, want 1", rec.Seq)
	}
	if fileSyncs != 2 {
		t.Fatalf("file syncs = %d, want the identical retry to sync again (2)", fileSyncs)
	}
}

func TestFileRetryAfterWriterDiesBeforeSync(t *testing.T) {
	dir := t.TempDir()
	// The first writer's frame reaches the file but its Sync never happens,
	// as when the process is killed between Write and Sync.
	dead := openFile(t, dir)
	errKilled := errors.New("killed before sync")
	journal.SetSyncHooks(dead, func(*os.File) error { return errKilled }, nil)
	if _, err := dead.Append(t.Context(), "s", 0, labelEvents("a")); !errors.Is(err, errKilled) {
		t.Fatalf("dying Append err = %v, want %v", err, errKilled)
	}

	j := openFile(t, dir)
	var fileSyncs, dirSyncs int
	journal.SetSyncHooks(j,
		func(f *os.File) error { fileSyncs++; return f.Sync() },
		func(string) error { dirSyncs++; return nil })
	if rec := appendLabel(t, j, "s", 0, "a"); rec.Seq != 1 {
		t.Fatalf("identical retry = seq %d, want 1", rec.Seq)
	}
	if fileSyncs != 1 || dirSyncs != 1 {
		t.Fatalf("retry syncs: file %d, dir %d; want 1 and 1 before acknowledging", fileSyncs, dirSyncs)
	}
}

func TestFileEveryHandleSyncsDirectory(t *testing.T) {
	dir := t.TempDir()
	// The creator dies after creating and writing the stream file but
	// before its directory sync completes.
	creator := openFile(t, dir)
	errKilled := errors.New("killed before directory sync")
	journal.SetSyncHooks(creator, nil, func(string) error { return errKilled })
	if _, err := creator.Append(t.Context(), "s", 0, labelEvents("a")); !errors.Is(err, errKilled) {
		t.Fatalf("creator Append err = %v, want %v", err, errKilled)
	}

	// Two fresh handles each acknowledge on the existing file; each must
	// sync the directory once before its first acknowledgement.
	for _, label := range []string{"b", "c"} {
		j := openFile(t, dir)
		var dirSyncs int
		journal.SetSyncHooks(j, nil, func(d string) error { dirSyncs++; return nil })
		recs, err := j.Range(t.Context(), "s", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		appendLabel(t, j, "s", uint64(len(recs)), label)
		if dirSyncs != 1 {
			t.Fatalf("handle appending %q: directory syncs = %d, want 1", label, dirSyncs)
		}
		appendLabel(t, j, "s", uint64(len(recs))+1, label+"2")
		if dirSyncs != 1 {
			t.Fatalf("handle appending %q: directory syncs = %d after second append, want 1", label, dirSyncs)
		}
	}
	if got := labels(t, openFile(t, dir), "s"); !equalStrings(got, []string{"a", "b", "b2", "c", "c2"}) {
		t.Fatalf("labels = %v, want [a b b2 c c2]", got)
	}
}

func TestFileLongStreamName(t *testing.T) {
	dir := t.TempDir()
	stream := "a" + strings.Repeat("/b", 127)
	if len(stream) != 255 || !journal.ValidStream(stream) {
		t.Fatalf("test stream must be a valid 255-character name")
	}
	other := "a" + strings.Repeat("/b", 126) + "/c"
	j := openFile(t, dir)
	appendLabel(t, j, stream, 0, "x")
	appendLabel(t, j, stream, 1, "y")
	appendLabel(t, j, other, 0, "z")
	closeFile(t, j)

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if len(e.Name()) > 200 {
			t.Fatalf("stream file name %q has %d bytes, want at most 200", e.Name(), len(e.Name()))
		}
	}
	j = openFile(t, dir)
	if got := labels(t, j, stream); !equalStrings(got, []string{"x", "y"}) {
		t.Fatalf("labels = %v, want [x y]", got)
	}
	if got := labels(t, j, other); !equalStrings(got, []string{"z"}) {
		t.Fatalf("labels(other) = %v, want [z]", got)
	}
}

func TestFileRejectsRecordsOfAnotherStream(t *testing.T) {
	dir := t.TempDir()
	j := openFile(t, dir)
	appendLabel(t, j, "a", 0, "x")
	closeFile(t, j)
	if err := os.Rename(streamPath(dir, "a"), streamPath(dir, "b")); err != nil {
		t.Fatal(err)
	}
	j = openFile(t, dir)
	if _, err := j.Range(t.Context(), "b", 0, 0); !errors.Is(err, journal.ErrCorrupt) {
		t.Fatalf("Range err = %v, want ErrCorrupt", err)
	}
}

func TestFileRecoveryScanReadErrorKeepsFile(t *testing.T) {
	dir := t.TempDir()
	j := openFile(t, dir)
	for i := range uint64(3) {
		appendLabel(t, j, "s", i, fmt.Sprint(i))
	}
	closeFile(t, j)
	path := streamPath(dir, "s")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Record 1's length now declares an end beyond EOF, so recovery scans
	// the rest of the file for intact frames.
	data[0] ^= 0x40
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	// The scan's read delivers everything except the final byte, so records
	// 2 arrives intact before the disk reports EIO.
	errIO := errors.New("injected EIO")
	j = openFile(t, dir)
	journal.SetRecoveryRead(j, func(r io.ReaderAt, p []byte, off int64) (int, error) {
		n, err := r.ReadAt(p, off)
		if err != nil {
			return n, err
		}
		return n - 1, errIO
	})
	if _, err := j.Range(t.Context(), "s", 0, 0); !errors.Is(err, errIO) {
		t.Fatalf("Range err = %v, want injected EIO", err)
	}
	if _, err := j.Append(t.Context(), "s", 0, labelEvents("0")); !errors.Is(err, errIO) {
		t.Fatalf("Append err = %v, want injected EIO", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(data) {
		t.Fatalf("file size = %d after failed recovery scan, want unchanged %d", len(after), len(data))
	}
	closeFile(t, j)

	j = openFile(t, dir)
	if _, err := j.Range(t.Context(), "s", 0, 0); !errors.Is(err, journal.ErrCorrupt) {
		t.Fatalf("Range with healthy reads err = %v, want ErrCorrupt", err)
	}
}
