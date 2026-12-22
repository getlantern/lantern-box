package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"time"
)

// certLifetime bounds the self-signed certificate: a test server runs for
// one batch, but a cert file may be reused across a run's batches.
const certLifetime = 30 * 24 * time.Hour

// selfSigned is a PEM ECDSA P-256 certificate for name, and its key.
func selfSigned(name string) (certPEM, keyPEM []byte, err error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(certLifetime),
		DNSNames:     []string{name},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		return nil, nil, err
	}
	kder, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder}), nil
}

// serverCert loads the server's certificate and key from certPath and
// keyPath. When neither exists it makes a self-signed one for name and
// writes both, so the coordinator can copy the certificate to the client
// to pin. One without the other is an error.
func serverCert(certPath, keyPath, name string) (certPEM, keyPEM []byte, err error) {
	if certPath == "" || keyPath == "" {
		return nil, nil, errors.New("the server needs --cert and --cert-key")
	}
	certPEM, cerr := os.ReadFile(certPath)
	keyPEM, kerr := os.ReadFile(keyPath)
	switch {
	case cerr == nil && kerr == nil:
		if err := checkCert(certPEM, name); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", certPath, err)
		}
		return certPEM, keyPEM, nil
	case errors.Is(cerr, fs.ErrNotExist) && errors.Is(kerr, fs.ErrNotExist):
	case cerr != nil && !errors.Is(cerr, fs.ErrNotExist):
		return nil, nil, cerr
	case kerr != nil && !errors.Is(kerr, fs.ErrNotExist):
		return nil, nil, kerr
	default:
		return nil, nil, fmt.Errorf("only one of %s and %s exists", certPath, keyPath)
	}
	certPEM, keyPEM, err = selfSigned(name)
	if err != nil {
		return nil, nil, err
	}
	if err := writePair(certPath, certPEM, keyPath, keyPEM); err != nil {
		return nil, nil, err
	}
	return certPEM, keyPEM, nil
}

// writePair writes a new certificate and key, both or neither: each goes
// to a temporary file beside its target and is linked into place, and on a
// failure whatever this call created is removed, so a retry doesn't find
// half a pair. A link never replaces a file, so of several servers starting
// on the same paths the first to link the key writes the pair, and the
// others fail and leave it alone. The key's 0600 mode protects it on unix
// only: on Windows it takes the directory's ACL, and the harness server
// runs on the Linux test VPSes.
func writePair(certPath string, certPEM []byte, keyPath string, keyPEM []byte) error {
	keyTmp, err := writeTemp(keyPath, keyPEM, 0o600)
	if keyTmp != "" {
		defer os.Remove(keyTmp)
	}
	if err != nil {
		return err
	}
	certTmp, err := writeTemp(certPath, certPEM, 0o644)
	if certTmp != "" {
		defer os.Remove(certTmp)
	}
	if err != nil {
		return err
	}
	if err := os.Link(keyTmp, keyPath); err != nil {
		return err
	}
	if err := os.Link(certTmp, certPath); err != nil {
		if sameFile(certPath, keyPath) {
			err = fmt.Errorf("--cert %s and --cert-key %s are the same file", certPath, keyPath)
		}
		os.Remove(keyPath)
		return err
	}
	return nil
}

// sameFile reports whether two paths name one file, however spelled.
func sameFile(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

// writeTemp writes data to a new temporary file in path's directory, with
// perm, and returns its name, which is set once the file exists.
func writeTemp(path string, data []byte, perm os.FileMode) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(perm)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return name, err
}

// checkCert reports whether certPEM is a certificate for name, valid now.
// It is the server's check on a pair it reuses, to catch one left by
// another job or gone stale. The client wouldn't catch either: its pin is
// the key alone (pinSHA256).
func checkCert(certPEM []byte, name string) error {
	cert, err := parseCert(certPEM)
	if err != nil {
		return err
	}
	if now := time.Now(); now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return fmt.Errorf("certificate is valid from %s to %s, not now: delete it and its key, and the server makes a new one, which the client must then pin",
			cert.NotBefore.Format(time.RFC3339), cert.NotAfter.Format(time.RFC3339))
	}
	return cert.VerifyHostname(name)
}

// parseCert reads the one certificate certPEM must hold. A file with no
// certificate, or more than one, or anything else, is refused, so which
// key the client pins is never in doubt; an empty one fails here, before
// any traffic.
func parseCert(certPEM []byte) (*x509.Certificate, error) {
	begin := bytes.Index(certPEM, []byte("-----BEGIN CERTIFICATE-----"))
	block, rest := pem.Decode(certPEM)
	switch {
	case block == nil || block.Type != "CERTIFICATE":
		return nil, errors.New("no PEM certificate to pin")
	case begin < 0 || len(bytes.TrimSpace(certPEM[:begin])) > 0 || (begin > 0 && certPEM[begin-1] != '\n'):
		// The marker must begin a line with only blank lines before it,
		// as the server's TLS loader requires of the same file.
		return nil, errors.New("something before the certificate to pin, perhaps a damaged one")
	case len(bytes.TrimSpace(rest)) > 0 || bytes.Count(certPEM, []byte("-----BEGIN")) != 1:
		return nil, errors.New("more than the one certificate to pin")
	}
	return x509.ParseCertificate(block.Bytes)
}

// pinSHA256 is the SHA-256 of the certificate's public key, as sing-box's
// certificate_public_key_sha256 computes it for the server's leaf. With it
// set, sing-box skips Go's chain verification and accepts exactly the
// server whose leaf has that key: no root pool, so the pinned
// certificate's version, CA flag and chain don't matter. It checks neither
// the name nor the dates, so the pin alone decides.
func pinSHA256(certPEM []byte) ([]byte, error) {
	cert, err := parseCert(certPEM)
	if err != nil {
		return nil, err
	}
	spki, err := x509.MarshalPKIXPublicKey(cert.PublicKey)
	if err != nil {
		return nil, err
	}
	h := sha256.Sum256(spki)
	return h[:], nil
}
