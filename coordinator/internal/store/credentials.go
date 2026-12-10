package store

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
)

var digestRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
var caLineRE = regexp.MustCompile(`^[[:space:]]*certificate-authority-data:`)

type Credentials struct {
	Generation                     string
	Kubeconfig, ServerCA, ClientCA []byte
}

func (s *Store) Credentials() (Credentials, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.credentials()
}
func (s *Store) credentials() (Credentials, error) {
	invalid := func() (Credentials, error) { return Credentials{}, ErrNotReady }
	for _, dir := range []string{"bootstrap", s.bootstrap(), s.bootstrap() + "/tls"} {
		if err := s.directory(dir); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return invalid()
			}
			return Credentials{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
	}
	paths := []string{"ready", "kubeconfig", "tls/server-ca.crt", "tls/client-ca.crt"}
	data := make([][]byte, len(paths))
	for i, path := range paths {
		b, err := s.read(s.bootstrap() + "/" + path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return invalid()
			}
			return Credentials{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		data[i] = b
	}
	fields, err := firstRecord(data[0])
	if err != nil || len(fields) != 4 || fields[0] != s.generation {
		return invalid()
	}
	for i := 1; i <= 3; i++ {
		sum := sha256.Sum256(data[i])
		if !digestRE.MatchString(fields[i]) || hex.EncodeToString(sum[:]) != fields[i] {
			return invalid()
		}
	}
	var encoded string
	count := 0
	for _, line := range strings.Split(string(data[1]), "\n") {
		if !caLineRE.MatchString(line) {
			continue
		}
		count++
		words := strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' || r == '\r' || r == '\v' || r == '\f' })
		if len(words) < 2 {
			return invalid()
		}
		encoded = words[1]
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if count != 1 || err != nil || !bytes.Equal(decoded, data[2]) {
		return invalid()
	}
	for _, raw := range data[2:] {
		block, _ := pem.Decode(raw)
		if block == nil || block.Type != "CERTIFICATE" {
			return invalid()
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return invalid()
		}
	}
	return Credentials{Generation: s.generation, Kubeconfig: data[1], ServerCA: data[2], ClientCA: data[3]}, nil
}
