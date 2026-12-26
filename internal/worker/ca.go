// internal/worker/ca.go
package worker

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rvben/shinyhub/internal/secrets"
)

// nodeIDSANSuffix namespaces the DNS SAN that carries a worker's node id, so the
// id is recoverable from the presented client certificate alone.
const nodeIDSANSuffix = ".node.shinyhub.internal"

// ControlPlaneCommonName is the Subject CommonName the control plane's client
// and server certificates carry (see ControlClientCertificate / ServerCertificate).
// A worker agent listener pins inbound peers to this identity so one worker's own
// CA-signed certificate cannot be presented as a client to command another worker.
const ControlPlaneCommonName = "shinyhub-control-plane"

// IsControlPlaneClientCert reports whether cert is the control plane's client
// certificate rather than a worker's own cert. A worker leaf always carries a
// namespaced node DNS SAN (<nodeid>.node.shinyhub.internal); the control-plane
// client cert carries none. Requiring the control-plane CN AND the absence of a
// node SAN rejects a worker even if its assigned node id ever collided with the
// control-plane CN.
func IsControlPlaneClientCert(cert *x509.Certificate) bool {
	if cert == nil || cert.Subject.CommonName != ControlPlaneCommonName {
		return false
	}
	for _, name := range cert.DNSNames {
		if strings.HasSuffix(name, nodeIDSANSuffix) {
			return false
		}
	}
	return true
}

// CA is the control plane's internal certificate authority. It signs worker
// client certificates that bind a node id, and pins itself as the trust
// root both sides verify against. The keypair is generated on first OpenCA and
// persisted under dir.
type CA struct {
	cert       *x509.Certificate
	certPEM    []byte
	key        *ecdsa.PrivateKey
	pool       *x509.CertPool
	joinTokens []string
}

// generateCA creates a fresh self-signed ECDSA P-256 worker CA, returning the
// cert and key as PEM. (Extracted from OpenCA so both disk import and DB init
// share one generator.)
func generateCA() (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate worker CA key: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ShinyHub Worker CA"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("create worker CA certificate: %w", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal worker CA key: %w", err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}

// OpenCA loads a worker CA keypair from disk, generating and persisting it on
// first run. Production boot sources the CA from the database via LoadOrInitCA;
// OpenCA remains as the disk-based constructor used by tests (and disk-only setups).
func OpenCA(dir string, joinTokens []string) (*CA, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("ca dir: %w", err)
	}
	certPath := filepath.Join(dir, "ca-cert.pem")
	keyPath := filepath.Join(dir, "ca-key.pem")

	if certPEM, err := os.ReadFile(certPath); err == nil {
		keyPEM, kerr := os.ReadFile(keyPath)
		if kerr != nil {
			return nil, fmt.Errorf("ca key missing but cert present: %w", kerr)
		}
		return loadCA(certPEM, keyPEM, joinTokens)
	}

	certPEM, keyPEM, err := generateCA()
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		return nil, fmt.Errorf("write ca cert: %w", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return nil, fmt.Errorf("write ca key: %w", err)
	}
	return loadCA(certPEM, keyPEM, joinTokens)
}

func loadCA(certPEM, keyPEM []byte, joinTokens []string) (*CA, error) {
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil {
		return nil, fmt.Errorf("decode ca cert pem")
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse ca cert: %w", err)
	}
	kb, _ := pem.Decode(keyPEM)
	if kb == nil {
		return nil, fmt.Errorf("decode ca key pem")
	}
	key, err := x509.ParseECPrivateKey(kb.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse ca key: %w", err)
	}
	if !cert.IsCA || !cert.BasicConstraintsValid {
		return nil, fmt.Errorf("ca cert is not a valid CA")
	}
	if cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, fmt.Errorf("ca cert lacks cert-sign key usage")
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return nil, fmt.Errorf("ca cert public key does not match private key")
	}
	if err := cert.CheckSignatureFrom(cert); err != nil {
		return nil, fmt.Errorf("ca cert self-signature invalid: %w", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &CA{cert: cert, certPEM: certPEM, key: key, pool: pool, joinTokens: joinTokens}, nil
}

// CertPEM returns the PEM-encoded CA certificate (the bundle workers pin).
func (c *CA) CertPEM() []byte { return c.certPEM }

// Pool returns a verifier pool trusting this CA.
func (c *CA) Pool() *x509.CertPool { return c.pool }

// VerifyJoinToken reports whether token matches a configured join token, using a
// constant-time comparison to avoid leaking token length/contents via timing.
func (c *CA) VerifyJoinToken(token string) bool {
	for _, t := range c.joinTokens {
		if subtle.ConstantTimeCompare([]byte(t), []byte(token)) == 1 {
			return true
		}
	}
	return false
}

// ParseWorkerCSR decodes a worker's PEM certificate request and checks that its
// sender holds the key it is for. Workers use P-256 keys. Any other key is
// refused before its signature is checked, because the sender has not shown a
// token yet and the check can cost as much as the key is large.
func ParseWorkerCSR(csrPEM []byte) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode(csrPEM)
	if block == nil {
		return nil, fmt.Errorf("decode csr pem")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse csr: %w", err)
	}
	if key, ok := csr.PublicKey.(*ecdsa.PublicKey); !ok || key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("csr key is %s, not ECDSA P-256", csr.PublicKeyAlgorithm)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("csr signature: %w", err)
	}
	return csr, nil
}

// SignWorkerCSR signs a worker CSR, binding nodeID into the certificate (CN plus
// a DNS SAN) so the node id is recoverable from the presented cert. The cert is
// valid for ttl and renewed on heartbeat.
func (c *CA) SignWorkerCSR(nodeID string, csrPEM []byte, ttl time.Duration) ([]byte, error) {
	csr, err := ParseWorkerCSR(csrPEM)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("serial: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: nodeID},
		DNSNames:     []string{nodeID + nodeIDSANSuffix},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(ttl),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, csr.PublicKey, c.key)
	if err != nil {
		return nil, fmt.Errorf("sign cert: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

// NodeIDFromCert recovers the node id bound into a worker certificate, preferring
// the namespaced DNS SAN and falling back to the CN.
func NodeIDFromCert(cert *x509.Certificate) string {
	for _, name := range cert.DNSNames {
		if len(name) > len(nodeIDSANSuffix) && name[len(name)-len(nodeIDSANSuffix):] == nodeIDSANSuffix {
			return name[:len(name)-len(nodeIDSANSuffix)]
		}
	}
	return cert.Subject.CommonName
}

// Fingerprint returns the hex SHA-256 of a certificate's DER, used to record the
// trusted client cert on the worker row.
func Fingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

// ControlClientCertificate issues a short-lived ECDSA client certificate that
// the control plane presents to worker agents over mTLS. The cert is signed by
// this CA, carries only the ClientAuth EKU, and verifies against CA.Pool().
func (c *CA) ControlClientCertificate() (tls.Certificate, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("generate control client key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("serial: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: ControlPlaneCommonName},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &priv.PublicKey, c.key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("sign control client cert: %w", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("parse control client cert: %w", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf:        leaf,
	}, nil
}

// ServerCertificate signs a fresh server keypair off the CA for the control
// plane's worker-facing listener. When no hosts are given it defaults to
// loopback (127.0.0.1, ::1, localhost). IP-literal hosts become IP SANs and
// the rest become DNS SANs. The returned certificate carries the leaf and the
// CA certificate so clients pinning the CA can build a full chain.
func (c *CA) ServerCertificate(hosts ...string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("generate server key: %w", err)
	}
	if len(hosts) == 0 {
		hosts = []string{"127.0.0.1", "::1", "localhost"}
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("serial: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: ControlPlaneCommonName},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().AddDate(1, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &key.PublicKey, c.key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("sign server cert: %w", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der, c.cert.Raw},
		PrivateKey:  key,
	}, nil
}

// ListenerTLSConfig builds the TLS config for the control plane's worker-facing
// listener. The server cert is minted off the CA for the given hosts and served
// through GetCertificate, which re-mints it past its half-life so a control
// plane running beyond the cert's lifetime keeps serving without a restart.
// Client certs are requested but not required (register runs before a worker
// has a cert) and verified against the CA when presented.
func (c *CA) ListenerTLSConfig(hosts ...string) (*tls.Config, error) {
	rc, err := newRotatingCert(func() (tls.Certificate, error) {
		return c.ServerCertificate(hosts...)
	})
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: rc.getCertificate,
		ClientAuth:     tls.VerifyClientCertIfGiven,
		ClientCAs:      c.pool,
	}, nil
}

// workerCAKeyInfo domain-separates the CA key derivation from app env secrets.
const workerCAKeyInfo = "shinyhub-worker-ca-v1"

// CAKeyEncKey derives the key-encryption key that protects the worker CA private
// key at rest, from the auth secret. Exposed so auth.secret-rotation tooling can
// re-encrypt the stored CA key without duplicating the domain-separation string.
func CAKeyEncKey(authSecret string) []byte {
	return secrets.DeriveKeyWithInfo(authSecret, workerCAKeyInfo)
}

// CAStore is the minimal store the worker CA bootstrap needs. *db.Store
// satisfies it. found (not an ErrNotFound sentinel) signals an empty row.
type CAStore interface {
	GetWorkerCA() (certPEM, keyEnc []byte, found bool, err error)
	PutWorkerCAIfAbsent(certPEM, keyEnc []byte) (inserted bool, err error)
}

// LoadOrInitCA loads/initializes the shared worker CA (see loadOrInitCA) and
// mirrors the public CA certificate to caDir/ca-cert.pem so worker bootstrap
// (`shinyhub worker --ca-file <ca_dir>/ca-cert.pem`) and operator tooling can
// read it. The private key is never written to disk; it stays encrypted in the
// database only.
func LoadOrInitCA(store CAStore, caDir, authSecret string, joinTokens []string) (*CA, error) {
	ca, err := loadOrInitCA(store, caDir, authSecret, joinTokens)
	if err != nil {
		return nil, err
	}
	if werr := writeCACertToDisk(caDir, ca.CertPEM()); werr != nil {
		slog.Warn("worker CA: could not mirror cert to disk", "dir", caDir, "err", werr)
	}
	return ca, nil
}

// writeCACertToDisk writes the public CA certificate (only) to caDir/ca-cert.pem.
func writeCACertToDisk(dir string, certPEM []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("ca dir: %w", err)
	}
	// Public certificate (not the key); 0o644 so a worker process running as a
	// different user can read it for --ca-file bootstrap.
	return os.WriteFile(filepath.Join(dir, "ca-cert.pem"), certPEM, 0o644)
}

// loadOrInitCA loads the shared worker CA from the store, importing an existing
// on-disk CA from caDir or generating a fresh one on first boot, and converging
// all instances on a single CA via race-safe insert. The private key is
// encrypted at rest with a domain-separated key derived from authSecret. A
// decrypt failure (auth.secret changed) or a disk CA that differs from the DB CA
// is a loud fatal error - never a silent regeneration that would orphan workers.
func loadOrInitCA(store CAStore, caDir, authSecret string, joinTokens []string) (*CA, error) {
	keyEncKey := secrets.DeriveKeyWithInfo(authSecret, workerCAKeyInfo)

	certPEM, keyEnc, found, err := store.GetWorkerCA()
	if err != nil {
		return nil, fmt.Errorf("load worker ca: %w", err)
	}
	if found {
		return decodeAndGuard(certPEM, keyEnc, keyEncKey, caDir, joinTokens)
	}

	// Init: import an existing disk CA if present, else generate fresh.
	var newCert, newKey []byte
	dc, dk, present, derr := readDiskCA(caDir)
	if derr != nil {
		return nil, fmt.Errorf("worker CA: %w", derr)
	}
	if present {
		// Validate the disk CA before persisting it as authoritative - a malformed
		// disk CA must not be committed to the DB (it would strand every instance).
		if _, verr := loadCA(dc, dk, joinTokens); verr != nil {
			return nil, fmt.Errorf("invalid disk CA in %s: %w", caDir, verr)
		}
		newCert, newKey = dc, dk
	} else {
		var gerr error
		newCert, newKey, gerr = generateCA()
		if gerr != nil {
			return nil, gerr
		}
	}
	enc, err := secrets.Encrypt(keyEncKey, newKey)
	if err != nil {
		return nil, fmt.Errorf("encrypt ca key: %w", err)
	}
	inserted, err := store.PutWorkerCAIfAbsent(newCert, enc)
	if err != nil {
		return nil, fmt.Errorf("store worker ca: %w", err)
	}
	if !inserted {
		// Lost the race: another instance stored a CA first. Adopt it, but if we
		// were importing a disk CA and it differs, fail loudly.
		certPEM, keyEnc, found, err = store.GetWorkerCA()
		if err != nil {
			return nil, fmt.Errorf("worker ca race reread: %w", err)
		}
		if !found {
			return nil, fmt.Errorf("worker ca race reread returned no row")
		}
		return decodeAndGuard(certPEM, keyEnc, keyEncKey, caDir, joinTokens)
	}
	return loadCA(newCert, newKey, joinTokens)
}

// decodeAndGuard decrypts the stored key, applies the disk-vs-DB mismatch guard,
// and loads the CA.
func decodeAndGuard(certPEM, keyEnc, keyEncKey []byte, caDir string, joinTokens []string) (*CA, error) {
	keyPEM, err := secrets.Decrypt(keyEncKey, keyEnc)
	if err != nil {
		return nil, fmt.Errorf("worker CA decrypt failed (auth.secret changed?): %w", err)
	}
	if diskCert, ok := readDiskCACert(caDir); ok && !bytes.Equal(diskCert, certPEM) {
		return nil, fmt.Errorf("local disk CA differs from the authoritative DB CA; " +
			"to migrate to HA boot the original CA-owning node first, or to adopt the disk CA " +
			"stop all instances, delete the cp_worker_ca row, and start the CA-owning node first")
	}
	return loadCA(certPEM, keyPEM, joinTokens)
}

// readDiskCA reads ca-cert.pem + ca-key.pem from dir. present=true with both
// files; present=false,err=nil when NEITHER exists (fresh install -> generate);
// err!=nil for any other combination: exactly one file present (partial state),
// or a file exists but is unreadable (permission denied, is-a-dir, IO error).
// A non-NotExist read error is always fatal - we must never treat an unreadable
// existing CA file as absent and silently generate a fresh CA.
func readDiskCA(dir string) (certPEM, keyPEM []byte, present bool, err error) {
	c, cerr := os.ReadFile(filepath.Join(dir, "ca-cert.pem"))
	k, kerr := os.ReadFile(filepath.Join(dir, "ca-key.pem"))
	certAbsent := cerr != nil && os.IsNotExist(cerr)
	keyAbsent := kerr != nil && os.IsNotExist(kerr)
	// A read error that is NOT "file does not exist" (permission, IO, is-a-dir)
	// must be fatal - we must never treat an unreadable existing CA file as
	// "absent" and silently generate a fresh CA.
	if cerr != nil && !certAbsent {
		return nil, nil, false, fmt.Errorf("read disk CA cert in %s: %w", dir, cerr)
	}
	if kerr != nil && !keyAbsent {
		return nil, nil, false, fmt.Errorf("read disk CA key in %s: %w", dir, kerr)
	}
	switch {
	case certAbsent && keyAbsent:
		return nil, nil, false, nil // genuinely neither present -> generate fresh
	case certAbsent || keyAbsent:
		return nil, nil, false, fmt.Errorf("partial disk CA in %s (cert present: %v, key present: %v)", dir, !certAbsent, !keyAbsent)
	default:
		return c, k, true, nil // both present and readable
	}
}

// readDiskCACert reads just the disk ca-cert.pem; ok false if absent.
func readDiskCACert(dir string) (certPEM []byte, ok bool) {
	c, err := os.ReadFile(filepath.Join(dir, "ca-cert.pem"))
	if err != nil {
		return nil, false
	}
	return c, true
}
