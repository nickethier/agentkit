package journal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// File is a durable Journal that keeps one append-only log file per stream in
// a directory. Each record is one frame: a 4-byte big-endian payload length,
// a 4-byte big-endian CRC-32C of the payload, and the payload, which is the
// record's canonical Encode bytes. Every call holds an exclusive flock on the
// stream file, so handles in separate processes share a directory safely; the
// lock protects file integrity, not ownership of the stream.
type File struct {
	dir  string
	sync syncOps

	mu      sync.Mutex
	closed  bool
	streams map[string]*fileStream
}

// syncOps holds the durability and recovery-read operations a File
// performs. Tests replace them to count calls and inject failures.
type syncOps struct {
	file func(*os.File) error
	dir  func(string) error
	// scanRead reads the suffix the recovery scan inspects after a torn
	// frame.
	scanRead func(r io.ReaderAt, p []byte, off int64) (int, error)
}

// fileStream caches one stream file's descriptor and the frame offsets this
// handle has validated. The cache is refreshed from end under the flock
// whenever the file has grown, so appends from other handles are seen.
type fileStream struct {
	mu      sync.Mutex
	path    string
	sync    *syncOps
	fd      *os.File
	closed  bool
	offsets []int64 // offsets[i] is where the frame for Seq i+1 starts
	end     int64   // offset just past the last validated frame
	stream  string
	// dirSynced records that this handle has synced the journal directory
	// since opening the stream, so the file's directory entry is durable
	// whichever handle created it.
	dirSynced bool
}

const frameHeaderSize = 8

var (
	castagnoli = crc32.MakeTable(crc32.Castagnoli)
	// errTornFrame marks an incomplete or checksum-failing final frame,
	// which a crashed writer can leave behind.
	errTornFrame = errors.New("journal: torn frame")
)

// OpenFile returns a journal storing streams under dir, creating dir if it
// does not exist. Stream files are opened lazily on first use.
func OpenFile(dir string) (*File, error) {
	if err := platformSupported(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("journal: open file journal: %w", err)
	}
	return &File{
		dir:     dir,
		sync:    syncOps{file: (*os.File).Sync, dir: syncDir, scanRead: io.ReaderAt.ReadAt},
		streams: make(map[string]*fileStream),
	}, nil
}

// Close releases every open stream file. Later calls on f return an error
// wrapping os.ErrClosed.
func (f *File) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return fmt.Errorf("journal: file journal: %w", os.ErrClosed)
	}
	f.closed = true
	var errs []error
	for _, s := range f.streams {
		s.mu.Lock()
		s.closed = true
		if s.fd != nil {
			errs = append(errs, s.fd.Close())
			s.fd = nil
		}
		s.mu.Unlock()
	}
	return errors.Join(errs...)
}

// Append implements Journal.
func (f *File) Append(ctx context.Context, stream string, expected uint64, events []Event) (Record, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	data, err := Encode(Record{Stream: stream, Seq: expected + 1, Events: events})
	if err != nil {
		return Record{}, err
	}
	s, err := f.stream(stream)
	if err != nil {
		return Record{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.open(f.dir, true); err != nil {
		return Record{}, err
	}
	err = s.locked(func() error {
		head := uint64(len(s.offsets))
		switch {
		case head == expected:
			return s.write(f.dir, data)
		case head > expected:
			stored, _, err := readFrame(s.fd, s.offsets[expected], s.end)
			if err != nil {
				return storedFrameError(err)
			}
			if bytes.Equal(stored, data) {
				// The stored frame may come from a writer that failed or
				// died before making it durable; finish that before
				// acknowledging it.
				if err := s.sync.file(s.fd); err != nil {
					return fmt.Errorf("journal: sync stream file: %w", err)
				}
				return s.syncDirOnce(f.dir)
			}
		}
		return fmt.Errorf("%w: stream %q head %d, expected %d", ErrConflict, stream, head, expected)
	})
	if err != nil {
		return Record{}, err
	}
	return decode(data)
}

// Range implements Journal.
func (f *File) Range(ctx context.Context, stream string, after uint64, limit int) ([]Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ValidStream(stream) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidStream, stream)
	}
	s, err := f.stream(stream)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.open(f.dir, false); errors.Is(err, fs.ErrNotExist) {
		return []Record{}, nil
	} else if err != nil {
		return nil, err
	}
	out := []Record{}
	err = s.locked(func() error {
		for i := after; i < uint64(len(s.offsets)); i++ {
			if limit > 0 && len(out) == limit {
				break
			}
			payload, _, err := readFrame(s.fd, s.offsets[i], s.end)
			if err != nil {
				return storedFrameError(err)
			}
			r, err := decode(payload)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// stream returns the cache entry for a valid stream name.
func (f *File) stream(name string) (*fileStream, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, fmt.Errorf("journal: file journal: %w", os.ErrClosed)
	}
	s, ok := f.streams[name]
	if !ok {
		s = &fileStream{path: filepath.Join(f.dir, streamFileName(name)), stream: name, sync: &f.sync}
		f.streams[name] = s
	}
	return s, nil
}

// open ensures s has a descriptor, creating the file when create is set. A
// missing file without create returns an error wrapping fs.ErrNotExist.
// Callers hold s.mu.
func (s *fileStream) open(dir string, create bool) error {
	if s.closed {
		return fmt.Errorf("journal: file journal: %w", os.ErrClosed)
	}
	if s.fd != nil {
		return nil
	}
	fd, err := os.OpenFile(s.path, os.O_RDWR|os.O_APPEND, 0)
	if errors.Is(err, fs.ErrNotExist) && create {
		fd, err = os.OpenFile(s.path, os.O_RDWR|os.O_APPEND|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			// Another handle created it between the two opens.
			fd, err = os.OpenFile(s.path, os.O_RDWR|os.O_APPEND, 0)
		}
	}
	if err != nil {
		return fmt.Errorf("journal: open stream file: %w", err)
	}
	s.fd = fd
	return nil
}

// locked runs fn while holding the stream file's exclusive flock, after
// bringing the frame cache up to date with the file. Callers hold s.mu.
func (s *fileStream) locked(fn func() error) (err error) {
	if err := lockExclusive(s.fd); err != nil {
		return fmt.Errorf("journal: lock stream file: %w", err)
	}
	defer func() {
		if uerr := unlock(s.fd); uerr != nil && err == nil {
			err = fmt.Errorf("journal: unlock stream file: %w", uerr)
		}
	}()
	if err := s.refresh(); err != nil {
		return err
	}
	return fn()
}

// refresh validates frames written since the last scan. A torn final frame
// is truncated away; a bad frame with data after it is ErrCorrupt. Callers
// hold the flock.
func (s *fileStream) refresh() error {
	info, err := s.fd.Stat()
	if err != nil {
		return fmt.Errorf("journal: stat stream file: %w", err)
	}
	size := info.Size()
	if size < s.end {
		// The file shrank beneath validated frames; trust nothing cached.
		s.offsets, s.end = nil, 0
	}
	for s.end < size {
		payload, next, err := readFrame(s.fd, s.end, size)
		if errors.Is(err, errTornFrame) {
			off, ok, err := findValidFrame(s.sync.scanRead, s.fd, s.end+1, size)
			if err != nil {
				// An incomplete scan cannot rule out acknowledged frames
				// after the damage, so the file stays untouched.
				return fmt.Errorf("journal: scan after damaged frame at offset %d: %w", s.end, err)
			}
			if ok {
				return fmt.Errorf("%w: %s frame at offset %d is damaged but a valid frame follows at offset %d", ErrCorrupt, s.path, s.end, off)
			}
			if err := s.fd.Truncate(s.end); err != nil {
				return fmt.Errorf("journal: truncate torn frame: %w", err)
			}
			if err := s.sync.file(s.fd); err != nil {
				return fmt.Errorf("journal: sync stream file: %w", err)
			}
			return nil
		}
		if err != nil {
			return err
		}
		r, err := decode(payload)
		if err != nil {
			return err
		}
		if r.Stream != s.stream {
			return fmt.Errorf("%w: %s frame at offset %d belongs to stream %q", ErrCorrupt, s.path, s.end, r.Stream)
		}
		if want := uint64(len(s.offsets)) + 1; r.Seq != want {
			return fmt.Errorf("%w: %s frame at offset %d has seq %d, want %d", ErrCorrupt, s.path, s.end, r.Seq, want)
		}
		s.offsets = append(s.offsets, s.end)
		s.end = next
	}
	return nil
}

// write appends data as one frame and makes it durable. Callers hold the
// flock with the cache refreshed, so the frame lands at s.end.
func (s *fileStream) write(dir string, data []byte) error {
	frame := make([]byte, frameHeaderSize+len(data))
	binary.BigEndian.PutUint32(frame[0:4], uint32(len(data)))
	binary.BigEndian.PutUint32(frame[4:8], crc32.Checksum(data, castagnoli))
	copy(frame[frameHeaderSize:], data)
	if _, err := s.fd.Write(frame); err != nil {
		return fmt.Errorf("journal: write stream file: %w", err)
	}
	if err := s.sync.file(s.fd); err != nil {
		return fmt.Errorf("journal: sync stream file: %w", err)
	}
	s.offsets = append(s.offsets, s.end)
	s.end += int64(len(frame))
	return s.syncDirOnce(dir)
}

// syncDirOnce syncs the journal directory the first time this handle
// acknowledges a record on the stream. The file's directory entry may have
// been created by a handle that died before syncing it, so no handle assumes
// an existing entry is durable.
func (s *fileStream) syncDirOnce(dir string) error {
	if s.dirSynced {
		return nil
	}
	if err := s.sync.dir(dir); err != nil {
		return err
	}
	s.dirSynced = true
	return nil
}

// findValidFrame reports the first offset in [from, size) at which a complete,
// non-empty, checksum-valid frame starts. A damaged frame followed by a valid
// one is corruption of acknowledged data, not a torn tail. A read error is
// returned rather than treated as "no frame", because unread data may hold
// one.
func findValidFrame(read func(io.ReaderAt, []byte, int64) (int, error), r io.ReaderAt, from, size int64) (int64, bool, error) {
	if from >= size {
		return 0, false, nil
	}
	buf := make([]byte, size-from)
	if _, err := read(r, buf, from); err != nil {
		return 0, false, err
	}
	for i := 0; i+frameHeaderSize < len(buf); i++ {
		n := int64(binary.BigEndian.Uint32(buf[i : i+4]))
		end := int64(i) + frameHeaderSize + n
		if n == 0 || end > int64(len(buf)) {
			continue
		}
		if crc32.Checksum(buf[i+frameHeaderSize:end], castagnoli) == binary.BigEndian.Uint32(buf[i+4:i+8]) {
			return from + int64(i), true, nil
		}
	}
	return 0, false, nil
}

const (
	// maxStreamFileName bounds stream file names well under the common
	// 255-byte filename limit.
	maxStreamFileName = 200
	// hashedNamePrefix is how much of the escaped stream name a hashed file
	// name keeps, for readability.
	hashedNamePrefix = 120
)

// streamFileName maps a stream name to its file name: the path-escaped name
// plus ".log" when that fits in maxStreamFileName bytes, otherwise a readable
// prefix of the escaped name, "~", and the hex SHA-256 of the stream name.
// Records carry their full stream name, so refresh detects any collision.
func streamFileName(stream string) string {
	escaped := url.PathEscape(stream)
	if len(escaped)+len(".log") <= maxStreamFileName {
		return escaped + ".log"
	}
	prefix := escaped[:hashedNamePrefix]
	// Do not split a %XX escape.
	if i := strings.LastIndexByte(prefix, '%'); i >= len(prefix)-2 {
		prefix = prefix[:i]
	}
	sum := sha256.Sum256([]byte(stream))
	return prefix + "~" + hex.EncodeToString(sum[:]) + ".log"
}

// readFrame reads the frame starting at off in a file of the given size and
// returns its payload and the offset after it. A frame that is incomplete,
// or fails its checksum and ends exactly at size, is errTornFrame; a
// checksum failure with data after it is ErrCorrupt.
func readFrame(r io.ReaderAt, off, size int64) ([]byte, int64, error) {
	if size-off < frameHeaderSize {
		return nil, 0, errTornFrame
	}
	var header [frameHeaderSize]byte
	if _, err := r.ReadAt(header[:], off); err != nil {
		return nil, 0, fmt.Errorf("journal: read frame header: %w", err)
	}
	n := int64(binary.BigEndian.Uint32(header[0:4]))
	next := off + frameHeaderSize + n
	if next > size {
		return nil, 0, errTornFrame
	}
	payload := make([]byte, n)
	if _, err := r.ReadAt(payload, off+frameHeaderSize); err != nil {
		return nil, 0, fmt.Errorf("journal: read frame payload: %w", err)
	}
	if crc32.Checksum(payload, castagnoli) != binary.BigEndian.Uint32(header[4:8]) {
		if next == size {
			return nil, 0, errTornFrame
		}
		return nil, 0, fmt.Errorf("%w: frame at offset %d fails checksum", ErrCorrupt, off)
	}
	return payload, next, nil
}

// storedFrameError maps a failure to re-read an already validated frame:
// any torn or checksum failure there means the file changed underneath.
func storedFrameError(err error) error {
	if errors.Is(err, errTornFrame) {
		return fmt.Errorf("%w: validated frame no longer reads back", ErrCorrupt)
	}
	return err
}

// syncDir makes directory entries in dir durable, so a newly created stream
// file survives a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("journal: open journal directory: %w", err)
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return fmt.Errorf("journal: sync journal directory: %w", err)
	}
	if err := d.Close(); err != nil {
		return fmt.Errorf("journal: close journal directory: %w", err)
	}
	return nil
}
