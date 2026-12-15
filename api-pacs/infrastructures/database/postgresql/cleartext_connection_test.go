package postgresql

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"

	"api-pacs/infrastructures/database/postgresql/types"
	iamrepository "api-pacs/module/iam/infrastructure/repository"
)

const (
	placeholderDBPassword    = "placeholder-db-password"
	placeholderExternalUID   = "placeholder-external-uid"
	placeholderProvider      = "placeholder-provider"
	placeholderTenantID      = "placeholder-tenant"
	controlPlaneDatabaseName = "pacs_control"
	controlPlaneUser         = "pacs_app"
)

// TestRemoteControlPlaneConnectionDoesNotSendPasswordOrAccountQueryInCleartext
// drives PostgreSQLDBHandler.Connect, the dial used by the API process and the
// operator backfill commands, at a non-loopback address. The peer asks for a
// cleartext password the way a Postgres server with password authentication
// does, then the account-link repository runs its real query.
func TestRemoteControlPlaneConnectionDoesNotSendPasswordOrAccountQueryInCleartext(t *testing.T) {
	caCert, _ := newTestCA(t)
	caPath := writeCA(t, caCert)
	t.Setenv("PGSSLMODE", "verify-full")
	t.Setenv("PGSSLROOTCERT", caPath)
	t.Setenv("POSTGRES_SSLROOTCERT", caPath)

	server := startScriptedPostgres(t, nonLoopbackIP(t), nil)
	handler := &PostgreSQLDBHandler{}
	err := handler.Connect(remoteParams(server.addr))
	if err == nil {
		queryAccountLink(t, handler)
	}

	plaintext := server.plaintext()
	assertCleartextFree(t, plaintext)
	if !bytes.Contains(plaintext, sslRequest()) {
		t.Fatal("remote control-plane connection did not request TLS")
	}
	if err == nil {
		t.Fatal("remote control-plane connection completed against a server that did not present a verified certificate")
	}
}

// TestRemoteControlPlaneConnectionUsesCertificateVerifiedTLS is the path the
// deployment guide documents for a managed database: Connect succeeds only
// after the server certificate chains to the configured CA and names the
// address that was dialed, and the password and account-link query stay off
// the unencrypted bytes.
func TestRemoteControlPlaneConnectionUsesCertificateVerifiedTLS(t *testing.T) {
	ip := nonLoopbackIP(t)
	caCert, caKey := newTestCA(t)
	caPath := writeCA(t, caCert)
	t.Setenv("PGSSLMODE", "verify-full")
	t.Setenv("PGSSLROOTCERT", caPath)
	t.Setenv("POSTGRES_SSLROOTCERT", caPath)

	server := startScriptedPostgres(t, ip, &tls.Config{
		Certificates: []tls.Certificate{signServerCert(t, caCert, caKey, []net.IP{ip})},
		MinVersion:   tls.VersionTLS12,
	})
	handler := &PostgreSQLDBHandler{}
	if err := handler.Connect(remoteParams(server.addr)); err != nil {
		t.Fatalf("verified remote connection failed: %v", err)
	}
	queryAccountLink(t, handler)

	if !server.sawAccountQuery() || !server.sawExternalUID() {
		t.Fatal("account-link query did not run on the database session")
	}
	plaintext := server.plaintext()
	assertCleartextFree(t, plaintext)
	if !bytes.Contains(plaintext, sslRequest()) {
		t.Fatal("remote control-plane connection did not request TLS")
	}
}

func TestRemoteControlPlaneConnectionRejectsUntrustedCertificate(t *testing.T) {
	ip := nonLoopbackIP(t)
	trustedCert, _ := newTestCA(t)
	otherCert, otherKey := newTestCA(t)
	caPath := writeCA(t, trustedCert)
	t.Setenv("PGSSLROOTCERT", caPath)
	t.Setenv("POSTGRES_SSLROOTCERT", caPath)

	server := startScriptedPostgres(t, ip, &tls.Config{
		Certificates: []tls.Certificate{signServerCert(t, otherCert, otherKey, []net.IP{ip})},
		MinVersion:   tls.VersionTLS12,
	})
	handler := &PostgreSQLDBHandler{}
	err := handler.Connect(remoteParams(server.addr))
	plaintext := server.plaintext()
	if err == nil {
		t.Fatal("remote control-plane connection accepted a certificate that does not chain to the configured CA")
	}
	if !bytes.Contains(plaintext, sslRequest()) {
		t.Fatal("remote control-plane connection did not request TLS")
	}
	assertCleartextFree(t, plaintext)
}

func TestRemoteControlPlaneConnectionRejectsCertificateForOtherAddress(t *testing.T) {
	ip := nonLoopbackIP(t)
	caCert, caKey := newTestCA(t)
	caPath := writeCA(t, caCert)
	t.Setenv("PGSSLROOTCERT", caPath)
	t.Setenv("POSTGRES_SSLROOTCERT", caPath)

	other := net.ParseIP("203.0.113.50")
	server := startScriptedPostgres(t, ip, &tls.Config{
		Certificates: []tls.Certificate{signServerCert(t, caCert, caKey, []net.IP{other})},
		MinVersion:   tls.VersionTLS12,
	})
	handler := &PostgreSQLDBHandler{}
	err := handler.Connect(remoteParams(server.addr))
	plaintext := server.plaintext()
	if err == nil {
		t.Fatal("remote control-plane connection accepted a certificate that does not name the dialed address")
	}
	if !bytes.Contains(plaintext, sslRequest()) {
		t.Fatal("remote control-plane connection did not request TLS")
	}
	assertCleartextFree(t, plaintext)
}

func TestLoopbackControlPlaneConnectionMayUseCleartext(t *testing.T) {
	t.Setenv("PGSSLMODE", "")
	t.Setenv("PGSSLROOTCERT", "")
	t.Setenv("POSTGRES_SSLROOTCERT", "")

	server := startScriptedPostgres(t, net.ParseIP("127.0.0.1"), nil)
	handler := &PostgreSQLDBHandler{}
	if err := handler.Connect(remoteParams(server.addr)); err != nil {
		t.Fatalf("loopback connection failed: %v", err)
	}
	queryAccountLink(t, handler)
	if !server.sawAccountQuery() || !server.sawExternalUID() {
		t.Fatal("account-link query did not run on the loopback session")
	}
}

func TestMigrateCommandsRequireVerifiedTLSForRemoteDatabase(t *testing.T) {
	apiPacs := filepath.Join("..", "..", "..")
	envPath := filepath.Join(apiPacs, ".env")
	if _, err := os.Stat(envPath); os.IsNotExist(err) {
		if err := os.WriteFile(envPath, []byte("# placeholder so make can include .env\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Remove(envPath) })
	}

	caCert, _ := newTestCA(t)
	caPath := writeCA(t, caCert)
	for _, target := range []string{"migrate-up", "migrate-down", "migrate-version", "migrate-force"} {
		cmd := exec.Command("make", "-n", target)
		cmd.Dir = apiPacs
		cmd.Env = append(os.Environ(),
			"POSTGRES_DB_HOST=203.0.113.10",
			"POSTGRES_DB_PORT=5432",
			"POSTGRES_DB_DATABASE="+controlPlaneDatabaseName,
			"POSTGRES_DB_USERNAME="+controlPlaneUser,
			"POSTGRES_DB_PASSWORD="+placeholderDBPassword,
			"POSTGRES_SSLROOTCERT="+caPath,
			"PGSSLROOTCERT="+caPath,
			"STEPS=1",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		text := string(out)
		if strings.Contains(text, "sslmode=disable") {
			t.Fatalf("%s forces sslmode=disable for a remote database host", target)
		}
		if !strings.Contains(text, "sslmode=verify-full") {
			t.Fatalf("%s does not require sslmode=verify-full for a remote database host", target)
		}
	}
}

func remoteParams(addr string) types.ConnectionParams {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		panic(err)
	}
	return types.ConnectionParams{
		DBHost:     host,
		DBPort:     port,
		DBDatabase: controlPlaneDatabaseName,
		DBUsername: controlPlaneUser,
		DBPassword: placeholderDBPassword,
	}
}

func queryAccountLink(t *testing.T, handler *PostgreSQLDBHandler) {
	t.Helper()
	repo := &iamrepository.AccountLinkRepository{DB: handler.Conn}
	_, found, err := repo.FindActiveAccountLink(context.Background(), placeholderProvider, placeholderTenantID, placeholderExternalUID)
	if err != nil {
		t.Fatalf("account-link query failed: %v", err)
	}
	if found {
		t.Fatal("account-link query returned a row")
	}
}

func assertCleartextFree(t *testing.T, plaintext []byte) {
	t.Helper()
	if bytes.Contains(plaintext, []byte(placeholderDBPassword)) {
		t.Fatal("database password was readable on the unencrypted connection")
	}
	if bytes.Contains(plaintext, []byte("iam_account_links")) {
		t.Fatal("account-link query was readable on the unencrypted connection")
	}
	if bytes.Contains(plaintext, []byte(placeholderExternalUID)) {
		t.Fatal("account-link identifier was readable on the unencrypted connection")
	}
}

func nonLoopbackIP(t *testing.T) net.IP {
	t.Helper()
	conn, err := net.Dial("udp4", "192.0.2.1:1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ip := conn.LocalAddr().(*net.UDPAddr).IP.To4()
	if ip == nil || ip.IsLoopback() {
		t.Fatalf("expected a non-loopback IPv4 address, got %v", ip)
	}
	return ip
}

type scriptedPostgres struct {
	addr string

	mu              sync.Mutex
	raw             bytes.Buffer
	accountQuery    bool
	externalUIDSeen bool
}

func startScriptedPostgres(t *testing.T, ip net.IP, tlsConfig *tls.Config) *scriptedPostgres {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	server := &scriptedPostgres{addr: ln.Addr().String()}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go server.serve(conn, tlsConfig)
		}
	}()
	return server
}

func (s *scriptedPostgres) plaintext() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.raw.Bytes()...)
}

func (s *scriptedPostgres) sawAccountQuery() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accountQuery
}

func (s *scriptedPostgres) sawExternalUID() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.externalUIDSeen
}

func (s *scriptedPostgres) serve(conn net.Conn, tlsConfig *tls.Config) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	tap := &tapConn{Conn: conn, record: s.record}
	backend := pgproto3.NewBackend(tap, tap)
	msg, err := backend.ReceiveStartupMessage()
	if err != nil {
		return
	}
	switch msg.(type) {
	case *pgproto3.SSLRequest:
		if tlsConfig == nil {
			_, _ = tap.Write([]byte{'N'})
			return
		}
		if _, err := tap.Write([]byte{'S'}); err != nil {
			return
		}
		tlsConn := tls.Server(tap, tlsConfig)
		if err := tlsConn.Handshake(); err != nil {
			return
		}
		defer tlsConn.Close()
		s.session(tlsConn)
	case *pgproto3.StartupMessage:
		if tlsConfig != nil {
			return
		}
		s.afterStartup(backend, tap, msg.(*pgproto3.StartupMessage))
	}
}

func (s *scriptedPostgres) session(conn net.Conn) {
	backend := pgproto3.NewBackend(conn, conn)
	msg, err := backend.ReceiveStartupMessage()
	if err != nil {
		return
	}
	startup, ok := msg.(*pgproto3.StartupMessage)
	if !ok {
		return
	}
	s.afterStartup(backend, conn, startup)
}

func (s *scriptedPostgres) afterStartup(backend *pgproto3.Backend, conn net.Conn, startup *pgproto3.StartupMessage) {
	if startup.Parameters["user"] != controlPlaneUser || startup.Parameters["database"] != controlPlaneDatabaseName {
		return
	}
	if !writeMsgs(conn, &pgproto3.AuthenticationCleartextPassword{}) {
		return
	}
	msg, err := backend.Receive()
	if err != nil {
		return
	}
	password, ok := msg.(*pgproto3.PasswordMessage)
	if !ok || password.Password != placeholderDBPassword {
		return
	}
	if !writeMsgs(conn,
		&pgproto3.AuthenticationOk{},
		&pgproto3.ReadyForQuery{TxStatus: 'I'},
	) {
		return
	}

	var prepare string
	sawParse := false
	for {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		switch m := msg.(type) {
		case *pgproto3.Query:
			if !writeMsgs(conn,
				&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")},
				&pgproto3.ReadyForQuery{TxStatus: 'I'},
			) {
				return
			}
		case *pgproto3.Parse:
			prepare = m.Query
			sawParse = true
			if strings.Contains(m.Query, "iam_account_links") {
				s.mu.Lock()
				s.accountQuery = true
				s.mu.Unlock()
			}
		case *pgproto3.Bind:
			for _, param := range m.Parameters {
				if bytes.Contains(param, []byte(placeholderExternalUID)) {
					s.mu.Lock()
					s.externalUIDSeen = true
					s.mu.Unlock()
				}
			}
		case *pgproto3.Sync:
			if sawParse {
				sawParse = false
				if !writeMsgs(conn, describeResult(prepare)...) {
					return
				}
				continue
			}
			if !writeMsgs(conn,
				&pgproto3.BindComplete{},
				&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")},
				&pgproto3.ReadyForQuery{TxStatus: 'I'},
			) {
				return
			}
		case *pgproto3.Terminate:
			return
		}
	}
}

func (s *scriptedPostgres) record(p []byte) {
	s.mu.Lock()
	s.raw.Write(p)
	s.mu.Unlock()
}

func describeResult(query string) []encoded {
	count := 0
	for i := 1; i < 16; i++ {
		if strings.Contains(query, "$"+itoa(i)) {
			count = i
		}
	}
	oids := make([]uint32, count)
	for i := range oids {
		oids[i] = 25 // pgtype.TextOID in jackc/pgx/v5 v5.9.2
	}
	names := []string{"provider", "external_uid", "tenant_id", "pacs_user_id", "email_at_link", "linked_by"}
	fields := make([]pgproto3.FieldDescription, len(names))
	for i, name := range names {
		fields[i] = pgproto3.FieldDescription{
			Name:         []byte(name),
			DataTypeOID:  25,
			DataTypeSize: -1,
			TypeModifier: -1,
			Format:       pgproto3.TextFormat,
		}
	}
	return []encoded{
		&pgproto3.ParseComplete{},
		&pgproto3.ParameterDescription{ParameterOIDs: oids},
		&pgproto3.RowDescription{Fields: fields},
		&pgproto3.ReadyForQuery{TxStatus: 'I'},
	}
}

type encoded interface {
	Encode([]byte) ([]byte, error)
}

func writeMsgs(conn net.Conn, msgs ...encoded) bool {
	var buf []byte
	for _, msg := range msgs {
		var err error
		buf, err = msg.Encode(buf)
		if err != nil {
			return false
		}
	}
	_, err := conn.Write(buf)
	return err == nil
}

func sslRequest() []byte {
	var buf [8]byte
	binary.BigEndian.PutUint32(buf[0:4], 8)
	binary.BigEndian.PutUint32(buf[4:8], 80877103) // pgproto3 sslRequestNumber, jackc/pgx/v5 v5.9.2
	return buf[:]
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [4]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

type tapConn struct {
	net.Conn
	record func([]byte)
}

func (c *tapConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.record != nil {
		c.record(append([]byte(nil), p[:n]...))
	}
	return n, err
}

func newTestCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "placeholder-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func writeCA(t *testing.T, cert *x509.Certificate) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func signServerCert(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, ips []net.IP) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "placeholder-db"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return pair
}
