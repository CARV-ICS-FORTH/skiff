// Package store confines coordinator metadata to a private state-directory handle.
// Filesystem errors are returned, not converted into cleanup success.
package store

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

var (
	ErrClaimed     = errors.New("startup ownership is already claimed")
	ErrNotOwner    = errors.New("this store does not own startup")
	ErrUncertain   = errors.New("filesystem operation has an uncertain outcome")
	ErrNotReady    = errors.New("credentials are not coherently published")
	ErrUnavailable = errors.New("required filesystem evidence is unavailable")
	ErrNewerAlias  = errors.New("external kubeconfig belongs to another publication")
)
var generationRE = regexp.MustCompile(`^[0-9]+-[0-9a-f]{8}$`)

const limit = 1 << 20

type Store struct {
	mu         sync.Mutex
	root       *os.Root
	generation string
	acquired   bool
	released   bool
}

// Open permits the documented shared-state symlink, but anchors every operation
// at its canonical target. That target must be private and owned by this UID.
func Open(path, generation string) (*Store, error) {
	if !generationRE.MatchString(generation) {
		return nil, fmt.Errorf("invalid generation")
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return nil, fmt.Errorf("state path must be absolute, clean and non-root")
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return nil, err
	}
	info, err := root.Stat(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() || info.Mode().Perm()&0077 != 0 {
		root.Close()
		return nil, fmt.Errorf("state directory must be private and owned by this UID")
	}
	return &Store{root: root, generation: generation}, nil
}
func (s *Store) Close() error       { s.mu.Lock(); defer s.mu.Unlock(); return s.root.Close() }
func (s *Store) Generation() string { return s.generation }
func (s *Store) bootstrap() string  { return "bootstrap/" + s.generation }
func (s *Store) directory(path string) error {
	info, err := s.root.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("metadata directory is not a real directory: %s", path)
	}
	return nil
}
func (s *Store) read(path string) ([]byte, error) {
	info, err := s.root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("metadata is not a regular file: %s", path)
	}
	f, err := s.root.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) {
		return nil, fmt.Errorf("metadata changed during open")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if len(b) > limit {
		return nil, fmt.Errorf("metadata exceeds limit")
	}
	return b, nil
}

// firstRecord matches Bash read -r with the default space/tab IFS: a newline
// must terminate the first record; later lines are not part of that record.
func firstRecord(b []byte) ([]string, error) {
	line, _, ok := strings.Cut(string(b), "\n")
	if !ok {
		return nil, fmt.Errorf("unterminated record")
	}
	return strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' }), nil
}
func (s *Store) owns() error {
	if !s.acquired || s.released {
		return ErrNotOwner
	}
	return s.checkClaim()
}

func (s *Store) checkClaim() error {
	if err := s.directory("startup-owner"); err != nil {
		return fmt.Errorf("%w: %v", ErrNotOwner, err)
	}
	b, err := s.read("startup-owner/instance")
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNotOwner, err)
	}
	fields, err := firstRecord(b)
	if err != nil || len(fields) != 1 || fields[0] != s.generation {
		return ErrNotOwner
	}
	return nil
}

// Acquire leaves an interrupted directory/file in place. Ambiguous failures
// require recovery; no contender is allowed to remove another contender's claim.
func (s *Store) Acquire() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.acquired || s.released {
		return ErrClaimed
	}
	if err := s.root.Mkdir("startup-owner", 0700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return ErrClaimed
		}
		return fmt.Errorf("%w: %v", ErrUncertain, err)
	}
	f, err := s.root.OpenFile("startup-owner/instance", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUncertain, err)
	}
	_, writeErr := io.WriteString(f, s.generation+"\n")
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return fmt.Errorf("%w: %v", ErrUncertain, err)
	}
	s.acquired = true
	return nil
}
func (s *Store) InitializeGeneration() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.owns(); err != nil {
		return err
	}
	if err := s.root.Mkdir("bootstrap", 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := s.directory("bootstrap"); err != nil {
		return err
	}
	return s.root.Mkdir(s.bootstrap(), 0700)
}
func (s *Store) PublishAlias() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.owns(); err != nil {
		return err
	}
	if _, err := s.credentials(); err != nil {
		return err
	}
	target := s.bootstrap() + "/kubeconfig"
	// Symlink creation is atomic and never overwrites a newer alias. A checked
	// rename would leave a check/overwrite race; it is not used here.
	if err := s.root.Symlink(target, "kubeconfig"); err != nil {
		if link, e := s.root.Readlink("kubeconfig"); e == nil && link == target {
			return nil
		}
		if errors.Is(err, fs.ErrExist) {
			return ErrNewerAlias
		}
		return err
	}
	return nil
}
func (s *Store) RemoveGeneration() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.owns(); err != nil {
		return err
	}
	if err := s.directory("bootstrap"); err != nil {
		return err
	}
	if err := s.directory(s.bootstrap()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if link, err := s.root.Readlink("kubeconfig"); err == nil {
		if link == s.bootstrap()+"/kubeconfig" {
			if err := s.root.Remove("kubeconfig"); err != nil {
				return err
			}
		}
	} else if _, e := s.root.Lstat("kubeconfig"); e != nil && !errors.Is(e, fs.ErrNotExist) {
		return e
	}
	// The generation is validated and the deletion is relative to the anchored
	// root. Never derive a deletion target from an alias or an external command.
	return s.root.RemoveAll(s.bootstrap())
}
func (s *Store) Release() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.released {
		return nil
	}
	if err := s.owns(); err != nil {
		return err
	}
	// Drop the claim in one operation so an interrupted release leaves either
	// a readable owner or no owner. Never touch startup-owner after the rename.
	retired := ".startup-owner-released-" + rand.Text()
	if err := s.root.Rename("startup-owner", retired); err != nil {
		return fmt.Errorf("%w: %v", ErrUncertain, err)
	}
	s.released = true
	s.acquired = false
	s.root.Remove(retired + "/instance")
	s.root.Remove(retired + "/" + recoveryRecord)
	s.root.Remove(retired)
	return nil
}

func (s *Store) Acknowledged(bubble int, node string, entrypoint bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if bubble < 1 || node == "" || strings.ContainsAny(node, " \t\r\n\x00") {
		return false, fmt.Errorf("invalid acknowledgement identity")
	}
	if err := s.directory("bootstrap"); err != nil {
		return false, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if err := s.directory(s.bootstrap()); err != nil {
		return false, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	base := s.bootstrap()
	if entrypoint {
		base += "/entrypoint"
		if err := s.directory(base); err != nil {
			return false, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
	}
	if err := s.directory(base + "/cleanup"); err != nil {
		return false, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	b, err := s.read(base + "/cleanup/" + strconv.Itoa(bubble))
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	fields, err := firstRecord(b)
	if err != nil {
		return false, nil
	}
	return len(fields) == 3 && fields[0] == s.generation && fields[1] == strconv.Itoa(bubble) && fields[2] == node, nil
}

// AtomicRecord is for generation-owned metadata (not release or lease policy).
// The caller supplies a relative path inside this generation, never a root path.
func (s *Store) AtomicRecord(name string, b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.owns(); err != nil {
		return err
	}
	if name == "" || name == "." || filepath.Clean(name) != name || strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("record name must be a single path component")
	}
	return s.atomicRecord(s.bootstrap(), name, b)
}

func (s *Store) atomicRecord(dir, name string, b []byte) error {
	if len(b) > limit {
		return fmt.Errorf("record too large")
	}
	if err := s.directory(dir); err != nil {
		return err
	}
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s/.record-%x", dir, token)
	f, err := s.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer s.root.Remove(tmp)
	_, werr := f.Write(b)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		return err
	}
	return s.root.Rename(tmp, dir+"/"+name)
}

// PrepareLegacy attributes root-level bootstrap artifacts before shell preparation.
// Only the exclusive startup owner may replace these old transient artifacts.
func (s *Store) PrepareLegacy() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.owns(); e != nil {
		return e
	}
	f, e := s.root.OpenFile(".startup-global-owner", os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if e != nil {
		return e
	}
	_, w := io.WriteString(f, s.generation+"\n")
	e = errors.Join(w, f.Close())
	if e != nil {
		return e
	}
	for _, p := range []string{"kubeconfig", "tls", ".certs", "overlay-secret", "overlay-key"} {
		if e = s.root.RemoveAll(p); e != nil {
			return e
		}
	}
	return nil
}
func (s *Store) RemoveLegacy() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.owns(); e != nil {
		return e
	}
	b, e := s.read(".startup-global-owner")
	if errors.Is(e, fs.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	if string(b) != s.generation+"\n" {
		return ErrNotOwner
	}
	if link, e := s.root.Readlink("kubeconfig"); e == nil && link != s.bootstrap()+"/kubeconfig" {
		return ErrNewerAlias
	}
	for _, p := range []string{"overlay-secret", "overlay-key", ".startup-global-owner"} {
		if e := s.root.Remove(p); e != nil && !errors.Is(e, fs.ErrNotExist) {
			return e
		}
	}
	return nil
}

// MetadataRoot returns an independent handle to the same anchored private state
// inode for launcher records and observability. Closing it does not close Store.
func (s *Store) MetadataRoot() (*os.Root, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.root.OpenRoot(".")
}
