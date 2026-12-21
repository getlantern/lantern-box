package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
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
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return nil, nil, err
	}
	return certPEM, keyPEM, nil
}

// checkCert reports whether certPEM is a certificate for name, valid now,
// so a server never presents one the client's pin would refuse for the
// SNI it sends.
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

// parseCert reads the one certificate certPEM must hold, which the client
// pins. sing-box makes every certificate it is given a root, and the
// system's CAs the roots when it is given none, so the pin holds only for
// exactly one certificate that can't sign others: anything else, an empty
// file included, fails here, before any traffic. With one such root, Go's
// verifier accepts only that certificate itself, since a chain through it
// would need it to be a CA.
func parseCert(certPEM []byte) (*x509.Certificate, error) {
	block, rest := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("no PEM certificate to pin")
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return nil, errors.New("more than the one certificate to pin: a second would be trusted too")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	if cert.IsCA {
		return nil, errors.New("the certificate to pin is a CA, which would vouch for others")
	}
	return cert, nil
}

// pinPEM is the certificate to pin, re-encoded alone.
func pinPEM(certPEM []byte) ([]byte, error) {
	cert, err := parseCert(certPEM)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), nil
}
