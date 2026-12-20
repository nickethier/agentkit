package state

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/nickethier/agentkit/journal"
)

// File is a Provider that keeps state under one directory:
//
//	dir/blobs/sha256/<2 hex>/<62 hex>   blob bytes
//	dir/scopes/<scope>/<64 hex>         empty marker: the blob is readable in scope
//	dir/tmp/                            blob staging
//	dir/kv/                             journal.OpenFile, one stream per scope
//
// Bytes are durable before a scope's marker, and the marker before Put or
// Grant returns. Unix only, like journal.OpenFile.
type File struct {
	dir string
	kv  *journal.File
	ops fileOps

	mu sync.Mutex
	// synced holds directories this handle has created or found and whose
	// entry it has made durable by syncing the parent.
	synced map[string]bool
	// durable holds blob and marker paths this handle has made durable.
	durable map[string]bool
}

// fileOps are the filesystem operations whose order makes File durable.
// Tests replace them to record that order.
type fileOps struct {
	mkdir      func(path string) error
	createTemp func(dir string) (*os.File, error)
	create     func(path string) (*os.File, error)
	rename     func(from, to string) error
	syncFile   func(f *os.File) error
	syncDir    func(path string) error
}

var osOps = fileOps{
	mkdir:      func(p string) error { return os.Mkdir(p, 0o750) },
	createTemp: func(d string) (*os.File, error) { return os.CreateTemp(d, "blob-*") },
	create:     func(p string) (*os.File, error) { return os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o600) },
	rename:     os.Rename,
	syncFile:   (*os.File).Sync,
	syncDir:    syncDir,
}

// OpenFile returns a File Provider over dir, creating dir if needed.
func OpenFile(dir string) (*File, error) {
	kv, err := journal.OpenFile(filepath.Join(dir, "kv"))
	if err != nil {
		return nil, fmt.Errorf("state: open file store: %w", err)
	}
	return &File{dir: dir, kv: kv, ops: osOps, synced: map[string]bool{}, durable: map[string]bool{}}, nil
}

// Close releases the KV journal. Blob operations hold no open files.
func (f *File) Close() error { return f.kv.Close() }

// KV returns scope's KV, kept in the stream named scope under dir/kv.
func (f *File) KV(_ context.Context, scope string) (KV, error) {
	return NewKV(f.kv, scope)
}

// Blobs returns scope's view of the blob store.
func (f *File) Blobs(_ context.Context, scope string) (Blobs, error) {
	if !ValidScope(scope) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidScope, scope)
	}
	return fileBlobs{f: f, scope: scope}, nil
}

// Grant makes the stored blob id readable in scope to.
func (f *File) Grant(_ context.Context, to, id string) error {
	if !ValidScope(to) {
		return fmt.Errorf("%w: %q", ErrInvalidScope, to)
	}
	if !ValidID(id) {
		return fmt.Errorf("%w: %q", ErrInvalidID, id)
	}
	if _, err := os.Stat(f.blobPath(id)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return fmt.Errorf("state: stat blob: %w", err)
	}
	// The bytes may come from a writer that died before syncing them.
	if err := f.ensureBlobDurable(id, -1); err != nil {
		return err
	}
	return f.mark(to, id)
}

type fileBlobs struct {
	f     *File
	scope string
}

func (b fileBlobs) Put(_ context.Context, data []byte) (Ref, error) {
	ref := RefOf(data)
	if err := b.f.storeBlob(ref, data); err != nil {
		return Ref{}, err
	}
	if err := b.f.mark(b.scope, ref.ID); err != nil {
		return Ref{}, err
	}
	return ref, nil
}

func (b fileBlobs) Get(_ context.Context, id string, off, n int64) ([]byte, error) {
	fd, size, err := b.open(id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = fd.Close() }()
	lo, hi, err := span(size, off, n)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, hi-lo)
	got, err := fd.ReadAt(buf, lo)
	if got < len(buf) {
		if err == nil || errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: %s is shorter than its size", ErrCorrupt, id)
		}
		return nil, fmt.Errorf("state: read blob: %w", err)
	}
	return buf, nil
}

func (b fileBlobs) Stat(_ context.Context, id string) (Ref, error) {
	fd, size, err := b.open(id)
	if err != nil {
		return Ref{}, err
	}
	_ = fd.Close()
	return Ref{ID: id, Size: size}, nil
}

// open checks that id is readable in the scope and opens its bytes.
func (b fileBlobs) open(id string) (*os.File, int64, error) {
	if !ValidID(id) {
		return nil, 0, fmt.Errorf("%w: %q", ErrInvalidID, id)
	}
	if _, err := os.Stat(b.f.markerPath(b.scope, id)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, 0, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return nil, 0, fmt.Errorf("state: stat marker: %w", err)
	}
	fd, err := os.Open(b.f.blobPath(id))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, 0, fmt.Errorf("%w: %s is readable but not stored", ErrCorrupt, id)
		}
		return nil, 0, fmt.Errorf("state: open blob: %w", err)
	}
	info, err := fd.Stat()
	if err != nil {
		_ = fd.Close()
		return nil, 0, fmt.Errorf("state: stat blob: %w", err)
	}
	return fd, info.Size(), nil
}

// storeBlob makes data durable at its blob path. Existing bytes are
// synced instead of rewritten, since their writer may have died first.
func (f *File) storeBlob(ref Ref, data []byte) error {
	final := f.blobPath(ref.ID)
	if _, err := os.Stat(final); err == nil {
		return f.ensureBlobDurable(ref.ID, ref.Size)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("state: stat blob: %w", err)
	}
	tmpDir := filepath.Join(f.dir, "tmp")
	if err := f.ensureDir(tmpDir); err != nil {
		return err
	}
	tmp, err := f.ops.createTemp(tmpDir)
	if err != nil {
		return fmt.Errorf("state: create blob: %w", err)
	}
	_, werr := tmp.Write(data)
	if werr == nil {
		werr = f.ops.syncFile(tmp)
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("state: write blob: %w", werr)
	}
	if err := f.ensureDir(filepath.Dir(final)); err != nil {
		return err
	}
	if err := f.ops.rename(tmp.Name(), final); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("state: store blob: %w", err)
	}
	if err := f.ops.syncDir(filepath.Dir(final)); err != nil {
		return err
	}
	f.setDurable(final)
	return nil
}

// ensureBlobDurable syncs existing blob bytes and their directory entry,
// once per handle. size >= 0 is checked against the stored size.
func (f *File) ensureBlobDurable(id string, size int64) error {
	final := f.blobPath(id)
	if f.isDurable(final) {
		return nil
	}
	fd, err := os.Open(final)
	if err != nil {
		return fmt.Errorf("state: open blob: %w", err)
	}
	info, err := fd.Stat()
	if err == nil && size >= 0 && info.Size() != size {
		err = fmt.Errorf("%w: %s has size %d, want %d", ErrCorrupt, id, info.Size(), size)
	}
	if err == nil {
		err = f.ops.syncFile(fd)
	}
	if cerr := fd.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("state: sync blob: %w", err)
	}
	if err := f.ensureDir(filepath.Dir(final)); err != nil {
		return err
	}
	if err := f.ops.syncDir(filepath.Dir(final)); err != nil {
		return err
	}
	f.setDurable(final)
	return nil
}

// mark records that id is readable in scope, durably.
func (f *File) mark(scope, id string) error {
	path := f.markerPath(scope, id)
	if f.isDurable(path) {
		return nil
	}
	if err := f.ensureDir(filepath.Dir(path)); err != nil {
		return err
	}
	fd, err := f.ops.create(path)
	if err != nil {
		return fmt.Errorf("state: create marker: %w", err)
	}
	if err := fd.Close(); err != nil {
		return fmt.Errorf("state: create marker: %w", err)
	}
	if err := f.ops.syncDir(filepath.Dir(path)); err != nil {
		return err
	}
	f.setDurable(path)
	return nil
}

// ensureDir creates dir and its missing ancestors below f.dir, and makes
// each one's entry durable by syncing its parent, once per handle. An
// existing directory may come from a writer that died before syncing it.
func (f *File) ensureDir(dir string) error {
	rel, err := filepath.Rel(f.dir, dir)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("state: directory %q is outside the store", dir)
	}
	parent := f.dir
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		cur := filepath.Join(parent, seg)
		f.mu.Lock()
		done := f.synced[cur]
		f.mu.Unlock()
		if !done {
			if err := f.ops.mkdir(cur); err != nil && !errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("state: create directory: %w", err)
			}
			if err := f.ops.syncDir(parent); err != nil {
				return err
			}
			f.mu.Lock()
			f.synced[cur] = true
			f.mu.Unlock()
		}
		parent = cur
	}
	return nil
}

func (f *File) isDurable(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.durable[path]
}

func (f *File) setDurable(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.durable[path] = true
}

func (f *File) blobPath(id string) string {
	h := strings.TrimPrefix(id, "sha256:")
	return filepath.Join(f.dir, "blobs", "sha256", h[:2], h[2:])
}

func (f *File) markerPath(scope, id string) string {
	return filepath.Join(f.dir, "scopes", scopeDirName(scope), strings.TrimPrefix(id, "sha256:"))
}

// scopeDirName maps a scope to one directory name: the path-escaped scope,
// or, past 200 bytes, its first 120 escaped bytes (never splitting an
// escape), "~" and the hex SHA-256 of the scope.
func scopeDirName(scope string) string {
	escaped := url.PathEscape(scope)
	if len(escaped) <= 200 {
		return escaped
	}
	cut := 120
	if i := strings.LastIndexByte(escaped[:cut], '%'); i >= cut-2 {
		cut = i
	}
	sum := sha256.Sum256([]byte(scope))
	return escaped[:cut] + "~" + hex.EncodeToString(sum[:])
}

// syncDir makes the entries in dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("state: open directory: %w", err)
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return fmt.Errorf("state: sync directory: %w", err)
	}
	if err := d.Close(); err != nil {
		return fmt.Errorf("state: close directory: %w", err)
	}
	return nil
}

// Dir returns the directory the store keeps its state in.
func (f *File) Dir() string { return f.dir }
