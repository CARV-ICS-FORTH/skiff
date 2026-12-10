package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"

	"coordinator/internal/lifecycle"
)

const recoveryRecord = "cleanup-recovery"

type cleanupRecovery struct {
	Generation string                    `json:"generation"`
	Pending    []lifecycle.CleanupTarget `json:"pending"`
}

// ProtectRun holds recovery off until all supervisor writes are finished.
// Supervisors share the lock and still contend for the startup claim normally.
func (s *Store) ProtectRun() (*os.File, error) {
	return s.lockRecovery(syscall.LOCK_SH)
}

func (s *Store) lockRecovery(mode int) (*os.File, error) {
	f, err := s.root.OpenFile(".cleanup-recovery.lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, fmt.Errorf("open cleanup recovery lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock cleanup recovery: %w", err)
	}
	return f, nil
}

func (s *Store) RecordCleanupRecovery(pending []lifecycle.CleanupTarget) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.owns(); err != nil {
		return err
	}
	return s.writeRecovery(cleanupRecovery{Generation: s.generation, Pending: pending})
}

func (s *Store) writeRecovery(record cleanupRecovery) error {
	b, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return s.atomicRecord("startup-owner", recoveryRecord, b)
}

// RecoverCleanup adopts a terminal claim only after every outstanding host
// receipt matches that generation, bubble, and node.
func (s *Store) RecoverCleanup() error {
	lock, err := s.lockRecovery(syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := s.checkClaim(); err != nil {
		return err
	}
	b, err := s.read("startup-owner/" + recoveryRecord)
	if err != nil {
		return fmt.Errorf("read retained cleanup record: %w", err)
	}
	var record cleanupRecovery
	if err := json.Unmarshal(b, &record); err != nil {
		return fmt.Errorf("decode retained cleanup record: %w", err)
	}
	if record.Generation != s.generation || record.Pending == nil {
		return fmt.Errorf("invalid retained cleanup record for %s", s.generation)
	}
	for _, target := range record.Pending {
		ok, err := s.Acknowledged(target.Bubble, target.Node, false)
		if err != nil || !ok {
			return fmt.Errorf("missing or invalid host cleanup receipt for %s (bubble %d)", target.Node, target.Bubble)
		}
	}
	if len(record.Pending) != 0 {
		// Persist the proof before deleting the receipts so an interrupted
		// recovery can resume with the same claim.
		record.Pending = record.Pending[:0]
		if err := s.writeRecovery(record); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.acquired = true
	s.mu.Unlock()
	if err := s.RemoveLegacy(); err != nil {
		return err
	}
	if err := s.RemoveGeneration(); err != nil {
		return err
	}
	if err := s.root.Mkdir("job-results", 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	job, _, _ := strings.Cut(s.generation, "-")
	if err := s.atomicRecord("job-results", job+".cleanup", []byte("confirmed "+s.generation+"\n")); err != nil {
		return err
	}
	return s.Release()
}
