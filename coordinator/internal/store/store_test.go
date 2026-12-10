package store

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"coordinator/internal/lifecycle"
)

const generation = "7001-1234abcd"

func openStore(t *testing.T, path, gen string) *Store {
	t.Helper()
	// t.TempDir's leaf mode is not a contract; model skiff_private_dirs.
	if e := os.Chmod(path, 0700); e != nil {
		t.Fatal(e)
	}
	s, e := Open(path, gen)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func setup(t *testing.T) (string, *Store) {
	t.Helper()
	path := t.TempDir()
	s := openStore(t, path, generation)
	if e := s.Acquire(); e != nil {
		t.Fatal(e)
	}
	if e := s.InitializeGeneration(); e != nil {
		t.Fatal(e)
	}
	return path, s
}
func ca(t *testing.T, serial int64) []byte {
	t.Helper()
	pub, key, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "store-test"}, NotBefore: time.Unix(0, 0), NotAfter: time.Unix(4102444800, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, e := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if e != nil {
		t.Fatal(e)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
func write(t *testing.T, path string, b []byte) {
	t.Helper()
	if e := os.WriteFile(path, b, 0600); e != nil {
		t.Fatal(e)
	}
}
func publish(t *testing.T, root string) (string, [][]byte) {
	t.Helper()
	dir := filepath.Join(root, "bootstrap", generation)
	if e := os.MkdirAll(filepath.Join(dir, "tls"), 0700); e != nil {
		t.Fatal(e)
	}
	server, client := ca(t, 1), ca(t, 2)
	config := []byte("certificate-authority-data: " + base64.StdEncoding.EncodeToString(server) + "\n")
	raws := [][]byte{config, server, client}
	paths := []string{"kubeconfig", "tls/server-ca.crt", "tls/client-ca.crt"}
	hashes := []string{generation}
	for i, path := range paths {
		write(t, filepath.Join(dir, path), raws[i])
		sum := sha256.Sum256(raws[i])
		hashes = append(hashes, hex.EncodeToString(sum[:]))
	}
	write(t, filepath.Join(dir, "ready"), []byte(strings.Join(hashes, " ")+"\n"))
	return dir, raws
}
func shell(t *testing.T, body string, args ...string) string {
	t.Helper()
	helper, e := filepath.Abs("../../../scripts/skiff-bootstrap.sh")
	if e != nil {
		t.Fatal(e)
	}
	argv := append([]string{"-euo", "pipefail", "-c", `source "$1"; shift; ` + body, "_", helper}, args...)
	out, e := exec.Command("bash", argv...).CombinedOutput()
	if e != nil {
		t.Fatalf("Bash protocol check: %v: %s", e, out)
	}
	return string(out)
}
func TestBashPublicationAndBothConsumers(t *testing.T) {
	path, s := setup(t)
	dir, raws := publish(t, path)
	// The final marker is produced by the actual Bash publisher, not a Go clone.
	if e := os.Remove(filepath.Join(dir, "ready")); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Credentials(); !errors.Is(e, ErrNotReady) {
		t.Fatal(e)
	}
	shell(t, `SKIFF_JOB_INSTANCE=$2; skiff_bootstrap_publish "$1"; skiff_bootstrap_ready "$1"`, dir, generation)
	snap, e := s.Credentials()
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Equal(snap.Kubeconfig, raws[0]) || !bytes.Equal(snap.ClientCA, raws[2]) || bytes.Equal(snap.ClientCA, snap.ServerCA) {
		t.Fatal("CA identity lost")
	}
	// Cross-check mutation, missing newline and stale publication semantics with
	// the actual shell reader. Both must reject each one, not just each other.
	marker, e := os.ReadFile(filepath.Join(dir, "ready"))
	if e != nil {
		t.Fatal(e)
	}
	cases := map[string]func(){
		"unterminated": func() { write(t, filepath.Join(dir, "ready"), bytes.TrimSuffix(marker, []byte("\n"))) },
		"extra field": func() {
			write(t, filepath.Join(dir, "ready"), []byte(strings.TrimSuffix(string(marker), "\n")+" extra\n"))
		},
		"stale generation": func() {
			write(t, filepath.Join(dir, "ready"), bytes.ReplaceAll(marker, []byte(generation), []byte("7002-ffffffff")))
		},
		"client mutation": func() { write(t, filepath.Join(dir, "tls/client-ca.crt"), ca(t, 3)) },
		"config mutation": func() { write(t, filepath.Join(dir, "kubeconfig"), []byte("certificate-authority-data: invalid\n")) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			write(t, filepath.Join(dir, "ready"), marker)
			write(t, filepath.Join(dir, "kubeconfig"), raws[0])
			write(t, filepath.Join(dir, "tls/client-ca.crt"), raws[2])
			mutate()
			if _, e := s.Credentials(); e == nil {
				t.Fatal("Go accepted malformed publication")
			}
			shell(t, `SKIFF_JOB_INSTANCE=$2; if skiff_bootstrap_ready "$1"; then exit 9; fi`, dir, generation)
		})
	}
}
func TestContendersAndStaleOwnership(t *testing.T) {
	path := t.TempDir()
	a := openStore(t, path, generation)
	b := openStore(t, path, "7002-ffffffff")
	gate := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, s := range []*Store{a, b} {
		wg.Add(1)
		go func() { defer wg.Done(); <-gate; results <- s.Acquire() }()
	}
	close(gate)
	wg.Wait()
	close(results)
	winners, losers := 0, 0
	for e := range results {
		if e == nil {
			winners++
		} else if errors.Is(e, ErrClaimed) {
			losers++
		} else {
			t.Fatal(e)
		}
	}
	if winners != 1 || losers != 1 {
		t.Fatal(winners, losers)
	}
	loser := b
	if a.acquired == false {
		loser = a
	}
	if e := loser.Release(); !errors.Is(e, ErrNotOwner) {
		t.Fatal("loser released claim", e)
	}
	stale := openStore(t, path, "7003-ffffffff")
	if e := stale.Acquire(); !errors.Is(e, ErrClaimed) {
		t.Fatal(e)
	}
}
func TestSameGenerationDoesNotConferReleaseCapability(t *testing.T) {
	path, s := setup(t)
	other := openStore(t, path, generation)
	if e := other.Release(); !errors.Is(e, ErrNotOwner) {
		t.Fatal(e)
	}
	if e := s.Release(); e != nil {
		t.Fatal(e)
	}
	next := openStore(t, path, "7002-ffffffff")
	if e := next.Acquire(); e != nil {
		t.Fatal(e)
	}
	if e := s.Release(); e != nil {
		t.Fatal(e)
	} // repeat must not touch the next owner's claim
	b, e := os.ReadFile(filepath.Join(path, "startup-owner/instance"))
	if e != nil || string(b) != "7002-ffffffff\n" {
		t.Fatal("repeat release damaged newer owner")
	}
}
func TestInterruptedClaimIsNotReclaimed(t *testing.T) {
	path := t.TempDir()
	if e := os.Mkdir(filepath.Join(path, "startup-owner"), 0700); e != nil {
		t.Fatal(e)
	}
	s := openStore(t, path, generation)
	if e := s.Acquire(); !errors.Is(e, ErrClaimed) {
		t.Fatal(e)
	}
	if _, e := os.Stat(filepath.Join(path, "startup-owner")); e != nil {
		t.Fatal("stale claim removed", e)
	}
}
func TestAliasAndGenerationCleanupIsolation(t *testing.T) {
	path, s := setup(t)
	publish(t, path)
	if e := s.PublishAlias(); e != nil {
		t.Fatal(e)
	}
	if e := s.PublishAlias(); e != nil {
		t.Fatal(e)
	}
	write(t, filepath.Join(path, "sentinel"), []byte("keep"))
	write(t, filepath.Join(path, "overlay-key"), []byte("keep until ownership-aware integration"))
	if e := os.Remove(filepath.Join(path, "kubeconfig")); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink("bootstrap/7002-ffffffff/kubeconfig", filepath.Join(path, "kubeconfig")); e != nil {
		t.Fatal(e)
	}
	if e := s.PublishAlias(); !errors.Is(e, ErrNewerAlias) {
		t.Fatal(e)
	}
	if e := s.RemoveGeneration(); e != nil {
		t.Fatal(e)
	}
	if e := s.RemoveGeneration(); e != nil {
		t.Fatal(e)
	}
	link, e := os.Readlink(filepath.Join(path, "kubeconfig"))
	if e != nil || link != "bootstrap/7002-ffffffff/kubeconfig" {
		t.Fatal("newer alias changed")
	}
	for _, name := range []string{"sentinel", "overlay-key"} {
		if _, e := os.Stat(filepath.Join(path, name)); e != nil {
			t.Fatal(e)
		}
	}
	if _, e := os.Stat(filepath.Join(path, "bootstrap", generation)); !os.IsNotExist(e) {
		t.Fatal("generation not removed", e)
	}
}
func TestAcknowledgementsReadActualBashOutput(t *testing.T) {
	path, s := setup(t)
	dir := filepath.Join(path, "bootstrap", generation)
	if ok, e := s.Acknowledged(2, "node-b", false); ok || !errors.Is(e, ErrUnavailable) {
		t.Fatal("missing evidence accepted", ok, e)
	}
	shell(t, `SKIFF_JOB_INSTANCE=$2; skiff_cleanup_publish "$1" 2 node-b; skiff_cleanup_confirmed "$1" 2 node-b`, dir, generation)
	if ok, e := s.Acknowledged(2, "node-b", false); !ok || e != nil {
		t.Fatal(ok, e)
	}
	for _, record := range []string{generation + " 2 node-c\n", "7002-ffffffff 2 node-b\n", generation + " 2 node-b", generation + " 2 node-b extra\n"} {
		write(t, filepath.Join(dir, "cleanup/2"), []byte(record))
		if ok, _ := s.Acknowledged(2, "node-b", false); ok {
			t.Fatal("invalid acknowledgement accepted")
		}
		shell(t, `SKIFF_JOB_INSTANCE=$2; if skiff_cleanup_confirmed "$1" 2 node-b; then exit 9; fi`, dir, generation)
	}
}

func TestRecoveryResumesAfterVerifiedReceiptsAreRemoved(t *testing.T) {
	path, owner := setup(t)
	guard, err := owner.ProtectRun()
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	if err := owner.RecordCleanupRecovery([]lifecycle.CleanupTarget{{Bubble: 1, Node: "controller"}}); err != nil {
		t.Fatal(err)
	}
	shell(t, `SKIFF_JOB_INSTANCE=$2; skiff_cleanup_publish "$1" 1 controller`, filepath.Join(path, "bootstrap", generation), generation)
	recovery := openStore(t, path, generation)
	if err := recovery.RecoverCleanup(); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal("recovery should wait for the supervisor to exit", err)
	}
	if err := guard.Close(); err != nil {
		t.Fatal(err)
	}

	// Prevent publishing the cleanup result after the receipts are removed.
	results := filepath.Join(path, "job-results")
	write(t, results, []byte("blocked"))
	if err := recovery.RecoverCleanup(); err == nil {
		t.Fatal("recovery should fail while the result directory is blocked")
	}
	if _, err := os.Lstat(filepath.Join(path, "bootstrap", generation)); !os.IsNotExist(err) {
		t.Fatal("recovery did not remove the verified receipts before failing", err)
	}
	claim := filepath.Join(path, "startup-owner")
	if _, err := os.Stat(filepath.Join(claim, "instance")); err != nil {
		t.Fatal("interrupted recovery lost the claim", err)
	}
	if err := os.Remove(results); err != nil {
		t.Fatal(err)
	}
	if err := openStore(t, path, generation).RecoverCleanup(); err != nil {
		t.Fatal("retry should use the previously verified receipts", err)
	}
	if _, err := os.Lstat(claim); !os.IsNotExist(err) {
		t.Fatal("recovery should have released the claim", err)
	}
}

func TestAnchoringAndSymlinksRefuseUnsafeMutation(t *testing.T) {
	outside := t.TempDir()
	write(t, filepath.Join(outside, "sentinel"), []byte("keep"))
	path, s := setup(t)
	if e := s.AtomicRecord("../../sentinel", []byte("bad")); e == nil {
		t.Fatal("traversal accepted")
	}
	if e := os.RemoveAll(filepath.Join(path, "bootstrap", generation)); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(outside, filepath.Join(path, "bootstrap", generation)); e != nil {
		t.Fatal(e)
	}
	if e := s.RemoveGeneration(); e == nil {
		t.Fatal("generation symlink followed")
	}
	b, e := os.ReadFile(filepath.Join(outside, "sentinel"))
	if e != nil || string(b) != "keep" {
		t.Fatal("outside modified")
	}
	if _, e := Open("/", generation); e == nil {
		t.Fatal("root accepted")
	}
	if _, e := Open(path, "../bad"); e == nil {
		t.Fatal("invalid generation accepted")
	}
	public := t.TempDir()
	if e := os.Chmod(public, 0755); e != nil {
		t.Fatal(e)
	}
	if _, e := Open(public, generation); e == nil {
		t.Fatal("public state accepted")
	}
}
func TestAtomicRecordAndSharedStateSymlink(t *testing.T) {
	target := t.TempDir()
	base := t.TempDir()
	link := filepath.Join(base, "shared")
	if e := os.Symlink(target, link); e != nil {
		t.Fatal(e)
	}
	s := openStore(t, link, generation)
	if e := s.Acquire(); e != nil {
		t.Fatal(e)
	}
	if e := s.InitializeGeneration(); e != nil {
		t.Fatal(e)
	}
	if e := s.AtomicRecord("status", []byte("first\n")); e != nil {
		t.Fatal(e)
	}
	if e := s.AtomicRecord("status", []byte("second\n")); e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(filepath.Join(target, "bootstrap", generation, "status"))
	if e != nil || string(b) != "second\n" {
		t.Fatal(e)
	}
}

func TestGlobalArtifactsRespectGenerationAndNewerAlias(t *testing.T) {
	root, s := setup(t)
	write(t, filepath.Join(root, "keep"), []byte("unrelated"))
	if e := s.PrepareLegacy(); e != nil {
		t.Fatal(e)
	}
	write(t, filepath.Join(root, "overlay-secret"), []byte("owned"))
	if e := os.Symlink("bootstrap/newer/kubeconfig", filepath.Join(root, "kubeconfig")); e != nil {
		t.Fatal(e)
	}
	if e := s.RemoveLegacy(); !errors.Is(e, ErrNewerAlias) {
		t.Fatal("newer publication was not preserved", e)
	}
	if b, e := os.ReadFile(filepath.Join(root, "overlay-secret")); e != nil || string(b) != "owned" {
		t.Fatal("newer state lost its shared secret", e)
	}
	os.Remove(filepath.Join(root, "kubeconfig"))
	if e := s.RemoveLegacy(); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(filepath.Join(root, "overlay-secret")); !os.IsNotExist(e) {
		t.Fatal("owned transient survived", e)
	}
	if b, e := os.ReadFile(filepath.Join(root, "keep")); e != nil || string(b) != "unrelated" {
		t.Fatal("unrelated state changed", e)
	}
}
func TestGlobalOwnershipMarkerRejectsSymlink(t *testing.T) {
	root, s := setup(t)
	outside := filepath.Join(t.TempDir(), "sentinel")
	write(t, outside, []byte("keep"))
	if e := os.Symlink(outside, filepath.Join(root, ".startup-global-owner")); e != nil {
		t.Fatal(e)
	}
	if e := s.PrepareLegacy(); e == nil {
		t.Fatal("followed global owner symlink")
	}
	if b, e := os.ReadFile(outside); e != nil || string(b) != "keep" {
		t.Fatal("external data changed", e)
	}
}
