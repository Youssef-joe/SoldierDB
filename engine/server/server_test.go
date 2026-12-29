package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/db"
	"github.com/Youssef-joe/SoldierDB/engine/sql"
)

// start runs a server on a free port and stops it at the end of the test.
func start(t *testing.T, opts Options) (*Server, string) {
	t.Helper()
	engine, err := sql.OpenWithOptions(filepath.Join(t.TempDir(), "s.db"), db.Options{NoSync: true, WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := New(engine, opts)
	done := make(chan error, 1)
	go func() { done <- s.Serve(l) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_ = s.Shutdown(ctx)
		if err := <-done; !errors.Is(err, ErrServerClosed) {
			t.Errorf("Serve: %v", err)
		}
		if err := engine.Close(); err != nil {
			t.Error(err)
		}
	})
	return s, l.Addr().String()
}

// client is a minimal PostgreSQL client.
type client struct {
	t   *testing.T
	net net.Conn
	in  *bufio.Reader
	id  uint32
	key uint32
}

func (c *client) startup(user string) {
	var w bytes.Buffer
	_ = binary.Write(&w, binary.BigEndian, uint32(protocolVersion))
	w.WriteString("user\x00" + user + "\x00database\x00x\x00\x00")
	c.raw(0, w.Bytes())
}

// raw sends a message, without a type byte if kind is 0.
func (c *client) raw(kind byte, body []byte) {
	var msg []byte
	if kind != 0 {
		msg = append(msg, kind)
	}
	msg = binary.BigEndian.AppendUint32(msg, uint32(len(body)+4))
	if _, err := c.net.Write(append(msg, body...)); err != nil {
		c.t.Logf("write: %v", err)
	}
}

func (c *client) read() (byte, *reader) {
	c.t.Helper()
	_ = c.net.SetReadDeadline(time.Now().Add(10 * time.Second))
	kind, err := c.in.ReadByte()
	if err != nil {
		return 0, &reader{err: err}
	}
	body, err := readBody(c.in, maxMessage)
	if err != nil {
		c.t.Fatal(err)
	}
	return kind, &reader{buf: body}
}

// until collects messages up to ReadyForQuery, or the end of the connection, as
// text: "T(id) D(1) C(SELECT 1) Z(I)".
func (c *client) until() string {
	c.t.Helper()
	var parts []string
	for {
		kind, r := c.read()
		var text string
		switch kind {
		case 0:
			return strings.Join(append(parts, "EOF"), " ")
		case 'E':
			fields := map[byte]string{}
			for k := r.byte(); k != 0; k = r.byte() {
				fields[k] = r.string()
			}
			text = fields['C']
			if p := fields['P']; p != "" {
				text += "@" + p
			}
		case 'T':
			var names []string
			for range r.int16() {
				names = append(names, r.string())
				r.bytes(6)
				names[len(names)-1] += fmt.Sprint(":", r.int32())
				r.bytes(8)
			}
			text = strings.Join(names, ",")
		case 'D':
			var values []string
			for range r.int16() {
				if n := r.int32(); n < 0 {
					values = append(values, "NULL")
				} else {
					values = append(values, string(r.bytes(int(n))))
				}
			}
			text = strings.Join(values, ",")
		case 'C':
			text = r.string()
		case 't':
			var list []string
			for range r.int16() {
				list = append(list, fmt.Sprint(r.int32()))
			}
			text = strings.Join(list, ",")
		case 'K':
			c.id, c.key = uint32(r.int32()), uint32(r.int32())
			continue
		case 'S':
			continue
		case 'R':
			text = fmt.Sprint(r.int32())
		case 'Z':
			return strings.Join(append(parts, "Z("+string(r.buf)+")"), " ")
		}
		parts = append(parts, string(kind)+"("+text+")")
	}
}

func dial(t *testing.T, addr string) *client {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	return &client{t: t, net: nc, in: bufio.NewReader(nc)}
}

func connect(t *testing.T, addr string) *client {
	t.Helper()
	c := dial(t, addr)
	c.startup("ann")
	if got := c.until(); got != "R(0) Z(I)" {
		t.Fatalf("login: %s", got)
	}
	return c
}

func (c *client) send(query string) { c.raw('Q', []byte(query+"\x00")) }

func (c *client) query(query, want string) {
	c.t.Helper()
	c.send(query)
	if got := c.until(); got != want {
		c.t.Errorf("%s\n got %s\nwant %s", query, got, want)
	}
}

func TestSimpleQueries(t *testing.T) {
	_, addr := start(t, Options{})
	c := connect(t, addr)
	c.query(`CREATE TABLE t (id INTEGER PRIMARY KEY, s TEXT, r REAL, b BOOLEAN, v VECTOR(2))`, "C(CREATE TABLE) Z(I)")
	c.query(`INSERT INTO t VALUES (1, 'x', 1.5, TRUE, VECTOR(1, 2)), (2, NULL, NULL, FALSE, NULL)`, "C(INSERT 0 2) Z(I)")
	c.query(`SELECT * FROM t; SELECT COUNT(*) AS n FROM t`,
		"T(id:20,s:25,r:701,b:16,v:25) D(1,x,1.5,t,[1,2]) D(2,NULL,NULL,f,NULL) C(SELECT 2) T(n:20) D(2) C(SELECT 1) Z(I)")
	c.query(``, "I() Z(I)")
	c.query(`SET client_encoding = 'UTF8'`, "C(SET) Z(I)")
	c.query(`SELECT 'ü' FROM`, "E(42601@16) Z(I)")
	c.query(`SELECT * FROM nope`, "E(42P01) Z(I)")
	c.query(`INSERT INTO t (id) VALUES (1)`, "E(23505) Z(I)")
	c.query(`SELECT 1 / 0`, "E(22012) Z(I)")

	// After an error a transaction accepts nothing but its end.
	c.query(`BEGIN; DELETE FROM t`, "C(BEGIN) C(DELETE 2) Z(T)")
	c.query(`SELECT nope FROM t`, "E(42703) Z(E)")
	c.query(`DELETE FROM t`, "E(25P02) Z(E)")
	c.query(`COMMIT`, "C(ROLLBACK) Z(I)")
	c.query(`SELECT COUNT(*) FROM t`, "T(COUNT(*):20) D(2) C(SELECT 1) Z(I)")
}

// TestSavepointNamesAreCaseInsensitive checks that ROLLBACK TO and RELEASE
// find a savepoint whatever the case of its name, as table and column names
// are matched.
func TestSavepointNamesAreCaseInsensitive(t *testing.T) {
	_, addr := start(t, Options{})
	c := connect(t, addr)
	c.query(`CREATE TABLE t (id INTEGER PRIMARY KEY)`, "C(CREATE TABLE) Z(I)")

	c.query(`BEGIN; SAVEPOINT Abc; INSERT INTO t VALUES (1)`, "C(BEGIN) C(SAVEPOINT) C(INSERT 0 1) Z(T)")
	c.query(`ROLLBACK TO abc`, "C(ROLLBACK) Z(T)")
	c.query(`SELECT COUNT(*) FROM t`, "T(COUNT(*):20) D(0) C(SELECT 1) Z(T)")

	c.query(`INSERT INTO t VALUES (2)`, "C(INSERT 0 1) Z(T)")
	c.query(`RELEASE ABC`, "C(RELEASE) Z(T)")
	c.query(`COMMIT`, "C(COMMIT) Z(I)")
	c.query(`SELECT id FROM t ORDER BY id`, "T(id:20) D(2) C(SELECT 1) Z(I)")
}

// TestSavepointsInFailedTransaction checks that ROLLBACK TO ends the failed
// state of a transaction and that savepoint tags are reported.
func TestSavepointsInFailedTransaction(t *testing.T) {
	_, addr := start(t, Options{})
	c := connect(t, addr)
	c.query(`CREATE TABLE t (id INTEGER PRIMARY KEY)`, "C(CREATE TABLE) Z(I)")
	c.query(`SAVEPOINT s`, "E(25P01) Z(I)")

	c.query(`BEGIN; SAVEPOINT s; INSERT INTO t VALUES (1)`, "C(BEGIN) C(SAVEPOINT) C(INSERT 0 1) Z(T)")
	c.query(`INSERT INTO t VALUES (1)`, "E(23505) Z(E)")
	// A failed transaction accepts only ROLLBACK, ROLLBACK TO, and COMMIT.
	c.query(`RELEASE s`, "E(25P02) Z(E)")
	c.query(`ROLLBACK TO SAVEPOINT s`, "C(ROLLBACK) Z(T)")
	c.query(`SELECT COUNT(*) FROM t`, "T(COUNT(*):20) D(0) C(SELECT 1) Z(T)")
	// The savepoint is still there after ROLLBACK TO.
	c.query(`INSERT INTO t VALUES (2)`, "C(INSERT 0 1) Z(T)")
	c.query(`ROLLBACK TO s`, "C(ROLLBACK) Z(T)")
	c.query(`SELECT COUNT(*) FROM t`, "T(COUNT(*):20) D(0) C(SELECT 1) Z(T)")
	c.query(`COMMIT`, "C(COMMIT) Z(I)")
	c.query(`SELECT COUNT(*) FROM t`, "T(COUNT(*):20) D(0) C(SELECT 1) Z(I)")

	c.query(`BEGIN; INSERT INTO t VALUES (3); SAVEPOINT s; INSERT INTO t VALUES (4); RELEASE s`,
		"C(BEGIN) C(INSERT 0 1) C(SAVEPOINT) C(INSERT 0 1) C(RELEASE) Z(T)")
	c.query(`COMMIT`, "C(COMMIT) Z(I)")
	c.query(`SELECT id FROM t ORDER BY id`, "T(id:20) D(3) D(4) C(SELECT 2) Z(I)")

	// The extended protocol takes the same path.
	c.query(`BEGIN; SAVEPOINT e; INSERT INTO t VALUES (5)`, "C(BEGIN) C(SAVEPOINT) C(INSERT 0 1) Z(T)")
	c.query(`INSERT INTO t VALUES (3)`, "E(23505) Z(E)")
	c.raw('P', message("", "ROLLBACK TO e", int16(0)))
	c.raw('D', message([]byte("S"), ""))
	c.raw('B', message("", "", int16(0), int16(0), int16(0)))
	c.raw('E', message("", int32(0)))
	c.raw('S', nil)
	if got, want := c.until(), "1() t() n() 2() C(ROLLBACK) Z(T)"; got != want {
		t.Errorf("ROLLBACK TO in the extended protocol\n got %s\nwant %s", got, want)
	}
	c.query(`SELECT id FROM t ORDER BY id`, "T(id:20) D(3) D(4) C(SELECT 2) Z(T)")
	c.query(`COMMIT`, "C(COMMIT) Z(I)")

	c.query(`BEGIN`, "C(BEGIN) Z(T)")
	c.query(`ROLLBACK TO nope`, "E(3B001) Z(E)")
	c.query(`ROLLBACK`, "C(ROLLBACK) Z(I)")
}

// message builds the body of a message from strings (sent with a zero byte),
// int16 and int32 values, and raw bytes.
func message(parts ...any) []byte {
	var w bytes.Buffer
	for _, p := range parts {
		switch p := p.(type) {
		case string:
			w.WriteString(p + "\x00")
		case []byte:
			w.Write(p)
		default:
			_ = binary.Write(&w, binary.BigEndian, p)
		}
	}
	return w.Bytes()
}

func TestExtendedProtocol(t *testing.T) {
	_, addr := start(t, Options{})
	c := connect(t, addr)
	c.query(`CREATE TABLE t (id INTEGER PRIMARY KEY, s TEXT)`, "C(CREATE TABLE) Z(I)")

	c.raw('P', message("ins", "INSERT INTO t VALUES ($1, $2)", int16(0)))
	c.raw('D', message([]byte("S"), "ins"))
	for i := range 5 {
		text := fmt.Sprintf("x'); DROP TABLE t; -- %d", i)
		// The number in binary format, the text as text.
		c.raw('B', message("", "ins", int16(2), int16(1), int16(0), int16(2), int32(8), int64(i), int32(len(text)), []byte(text), int16(0)))
		c.raw('E', message("", int32(0)))
	}
	c.raw('S', nil)
	want := "1() t(20,25) n()" + strings.Repeat(" 2() C(INSERT 0 1)", 5) + " Z(I)"
	if got := c.until(); got != want {
		t.Errorf(" got %s\nwant %s", got, want)
	}

	// Rows in parts.
	c.raw('P', message("", "SELECT id FROM t WHERE id < $1 ORDER BY id", int16(0)))
	c.raw('B', message("p", "", int16(0), int16(1), int32(1), []byte("3"), int16(0)))
	c.raw('D', message([]byte("P"), "p"))
	c.raw('E', message("p", int32(2)))
	c.raw('E', message("p", int32(2)))
	c.raw('S', nil)
	if got, want := c.until(), "1() 2() T(id:20) D(0) D(1) s() D(2) C(SELECT 1) Z(I)"; got != want {
		t.Errorf(" got %s\nwant %s", got, want)
	}

	// After an error everything up to Sync is skipped.
	c.raw('P', message("", "SELEC 1", int16(0)))
	c.raw('B', message("", "", int16(0), int16(0), int16(0)))
	c.raw('E', message("", int32(0)))
	c.raw('S', nil)
	if got, want := c.until(), "E(42601@1) Z(I)"; got != want {
		t.Errorf(" got %s\nwant %s", got, want)
	}
	c.query(`SELECT COUNT(*) AS n FROM t`, "T(n:20) D(5) C(SELECT 1) Z(I)")
	c.raw('B', []byte{1, 2})
	if got := c.until(); got != "E(08P01) EOF" {
		t.Errorf("malformed message: %s", got)
	}
}

func TestConflictsAreReported(t *testing.T) {
	_, addr := start(t, Options{})
	a, b := connect(t, addr), connect(t, addr)
	a.query(`CREATE TABLE t (id INTEGER PRIMARY KEY, n INTEGER); INSERT INTO t VALUES (1, 0)`, "C(CREATE TABLE) C(INSERT 0 1) Z(I)")
	a.query(`BEGIN; UPDATE t SET n = n + 1 WHERE id = 1`, "C(BEGIN) C(UPDATE 1) Z(T)")
	b.query(`UPDATE t SET n = n + 1 WHERE id = 1`, "C(UPDATE 1) Z(I)")
	a.query(`COMMIT`, "E(40001) Z(I)")
	a.query(`SELECT n FROM t`, "T(n:20) D(1) C(SELECT 1) Z(I)")
}

func TestCancel(t *testing.T) {
	_, addr := start(t, Options{})
	c := connect(t, addr)
	c.query(`CREATE TABLE t (id INTEGER PRIMARY KEY)`, "C(CREATE TABLE) Z(I)")
	var values []string
	for i := range 400 {
		values = append(values, fmt.Sprintf("(%d)", i))
	}
	c.query(`INSERT INTO t VALUES `+strings.Join(values, ","), "C(INSERT 0 400) Z(I)")
	c.send(`SELECT COUNT(*) FROM t a, t b, t c, t d`)
	time.Sleep(50 * time.Millisecond)
	dial(t, addr).raw(0, message(int32(codeCancel), c.id, c.key+1)) // wrong key
	select {
	case <-time.After(50 * time.Millisecond):
	}
	dial(t, addr).raw(0, message(int32(codeCancel), c.id, c.key))
	if got := c.until(); got != "E(57014) Z(I)" {
		t.Errorf("cancelled: %s", got)
	}
	c.query(`SELECT 1 AS x`, "T(x:20) D(1) C(SELECT 1) Z(I)")
}

func TestLimitsAndTimeouts(t *testing.T) {
	_, addr := start(t, Options{MaxConnections: 2, IdleTimeout: 300 * time.Millisecond, TxIdleTimeout: 100 * time.Millisecond, LoginTimeout: 200 * time.Millisecond})
	a := connect(t, addr)
	silent := dial(t, addr)
	third := dial(t, addr)
	third.startup("ann")
	if got := third.until(); got != "E(53300) EOF" {
		t.Errorf("third connection: %s", got)
	}
	a.query(`BEGIN`, "C(BEGIN) Z(T)")
	begin := time.Now()
	if got := a.until(); got != "E(57P05) EOF" || time.Since(begin) > 250*time.Millisecond {
		t.Errorf("idle in transaction: %s after %v", got, time.Since(begin))
	}
	if got := silent.until(); got != "E(57P05) EOF" {
		t.Errorf("no login: %s", got)
	}
	if got := connect(t, addr).until(); got != "E(57P05) EOF" {
		t.Errorf("idle: %s", got)
	}
}

func TestShutdownLetsTransactionsFinish(t *testing.T) {
	s, addr := start(t, Options{})
	idle, busy, stuck := connect(t, addr), connect(t, addr), connect(t, addr)
	busy.query(`CREATE TABLE t (id INTEGER PRIMARY KEY); BEGIN; INSERT INTO t VALUES (1)`, "C(CREATE TABLE) C(BEGIN) C(INSERT 0 1) Z(T)")
	stuck.query(`BEGIN; INSERT INTO t VALUES (2)`, "C(BEGIN) C(INSERT 0 1) Z(T)")
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Shutdown(ctx) }()
	if got := idle.until(); got != "E(57P01) EOF" {
		t.Errorf("idle connection: %s", got)
	}
	busy.query(`INSERT INTO t VALUES (3)`, "C(INSERT 0 1) Z(T)")
	busy.query(`COMMIT`, "C(COMMIT) Z(I)")
	if got := busy.until(); got != "E(57P01) EOF" {
		t.Errorf("after COMMIT: %s", got)
	}
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown with a stuck transaction: %v", err)
	}
	res, err := s.engine.Exec(`SELECT COUNT(*) FROM t`)
	if err != nil || res.Rows[0][0].Int != 2 {
		t.Errorf("rows after shutdown: %v %v", res, err)
	}
	if _, err := net.Dial("tcp", addr); err == nil {
		t.Error("the port is still open")
	}
}

// scramClient is the client's side of SCRAM, written from the RFC and separately
// from the server's.
func scramClient(password, first, serverFirst string) string {
	var nonce, salt string
	var iterations int
	for _, f := range strings.Split(serverFirst, ",") {
		switch f[0] {
		case 'r':
			nonce = f[2:]
		case 's':
			salt = f[2:]
		case 'i':
			fmt.Sscan(f[2:], &iterations)
		}
	}
	saltBytes, _ := b64.DecodeString(salt)
	salted, _ := pbkdf2.Key(sha256.New, password, saltBytes, iterations, 32)
	sum := func(key []byte, s string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(s))
		return h.Sum(nil)
	}
	clientKey := sum(salted, "Client Key")
	stored := sha256.Sum256(clientKey)
	final := "c=biws,r=" + nonce
	proof := make([]byte, 32)
	subtle.XORBytes(proof, clientKey, sum(stored[:], first+","+serverFirst+","+final))
	return final + ",p=" + b64.EncodeToString(proof)
}

// TestSCRAMExample is the example exchange of RFC 7677.
func TestSCRAMExample(t *testing.T) {
	salt, _ := b64.DecodeString("W22ZaJ0SNY7soEsUEjb6gQ==")
	v, err := newVerifier("pencil", salt, 4096)
	if err != nil {
		t.Fatal(err)
	}
	s := &scram{verifier: v, known: true}
	answer, err := s.first("n,,n=user,r=rOprNGfwEbeRWgbNEkqO", "%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0")
	if err != nil || answer != "r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096" {
		t.Fatalf("%q %v", answer, err)
	}
	final := "c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,p=dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ="
	if answer, ok, err := s.final(final); err != nil || !ok || answer != "v=6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4=" {
		t.Errorf("%q %v %v", answer, ok, err)
	}
	if _, ok, _ := s.final(strings.Replace(final, "p=dH", "p=eH", 1)); ok {
		t.Error("a wrong proof was accepted")
	}
}

func (c *client) login(user, password string) string {
	c.t.Helper()
	c.startup(user)
	if kind, r := c.read(); kind != 'R' || r.int32() != 10 {
		c.t.Fatalf("no SCRAM offer")
	}
	first := "n=,r=abcdefgh"
	c.raw('p', message(scramName, int32(len(first)+3), []byte("n,,"+first)))
	kind, r := c.read()
	if kind != 'R' || r.int32() != 11 {
		c.t.Fatalf("no server-first-message")
	}
	c.raw('p', []byte(scramClient(password, first, string(r.buf))))
	return c.until()
}

func certificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"},
		NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"localhost"}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestPasswordsAndTLS(t *testing.T) {
	hash, err := HashPassword("s3cret")
	if err != nil {
		t.Fatal(err)
	}
	users, err := ReadUsers(strings.NewReader("# accounts\n\nann:" + hash + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadUsers(strings.NewReader("ann:s3cret")); err == nil {
		t.Error("a plain password in the user file was accepted")
	}
	_, addr := start(t, Options{Users: users, TLS: &tls.Config{Certificates: []tls.Certificate{certificate(t)}, MinVersion: tls.VersionTLS12}})

	plain := dial(t, addr)
	plain.startup("ann")
	if got := plain.until(); got != "E(28000) EOF" {
		t.Errorf("without TLS: %s", got)
	}
	secure := func() *client {
		c := dial(t, addr)
		c.raw(0, message(int32(codeTLS)))
		answer := make([]byte, 1)
		if _, err := c.net.Read(answer); err != nil || answer[0] != 'S' {
			t.Fatalf("TLS request: %q %v", answer, err)
		}
		c.net = tls.Client(c.net, &tls.Config{InsecureSkipVerify: true}) // a test certificate
		c.in = bufio.NewReader(c.net)
		return c
	}
	if got := secure().login("ann", "s3cret"); got != "R(12) R(0) Z(I)" {
		t.Errorf("right password: %s", got)
	}
	for _, c := range [][2]string{{"ann", "wrong"}, {"bob", "s3cret"}, {"ann", ""}} {
		if got := secure().login(c[0], c[1]); got != "E(28P01) EOF" {
			t.Errorf("%v: %s", c, got)
		}
	}
	// An unknown user gets the same salt every time, like a real one.
	salt := func() string {
		c := secure()
		c.startup("bob")
		c.read()
		c.raw('p', message(scramName, int32(8), []byte("n,,n=,r=x")[:8]))
		c.raw('p', nil)
		_, r := c.read()
		_, after, _ := strings.Cut(string(r.buf), ",s=")
		return after
	}
	if a, b := salt(), salt(); a != b {
		t.Errorf("salts %q and %q", a, b)
	}
}

func TestManyClients(t *testing.T) {
	_, addr := start(t, Options{})
	connect(t, addr).query(`CREATE TABLE t (id INTEGER PRIMARY KEY, n INTEGER); INSERT INTO t VALUES (0, 0)`, "C(CREATE TABLE) C(INSERT 0 1) Z(I)")
	var wg sync.WaitGroup
	for w := range 8 {
		c := connect(t, addr)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 20 {
				for {
					c.send(fmt.Sprintf(`BEGIN; UPDATE t SET n = n + 1 WHERE id = 0; INSERT INTO t VALUES (%d, 0); COMMIT`, 1+w*100+i))
					got := c.until()
					if strings.Contains(got, "C(COMMIT)") {
						break
					}
					if !strings.Contains(got, "E(40001)") {
						t.Errorf("%s", got)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	connect(t, addr).query(`SELECT COUNT(*) AS c, SUM(n) AS s FROM t`, "T(c:20,s:20) D(161,160) C(SELECT 1) Z(I)")
}

func TestPsql(t *testing.T) {
	psql, err := exec.LookPath("psql")
	if err != nil {
		t.Skip("psql is not installed")
	}
	hash, err := HashPassword("pw")
	if err != nil {
		t.Fatal(err)
	}
	users, err := ReadUsers(strings.NewReader("ann:" + hash))
	if err != nil {
		t.Fatal(err)
	}
	_, addr := start(t, Options{Users: users})
	host, port, _ := net.SplitHostPort(addr)
	run := func(password string, args ...string) (string, error) {
		cmd := exec.Command(psql, append([]string{"-X", "-h", host, "-p", port, "-U", "ann", "-d", "x", "-At"}, args...)...)
		cmd.Env = append(cmd.Environ(), "PGPASSWORD="+password)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := run("pw", "-c", "CREATE TABLE t (id INTEGER PRIMARY KEY, s TEXT)", "-c", "INSERT INTO t VALUES (1, 'one'), (2, NULL)", "-c", "SELECT * FROM t ORDER BY id")
	if err != nil || out != "CREATE TABLE\nINSERT 0 2\n1|one\n2|\n" {
		t.Errorf("%q %v", out, err)
	}
	if out, err := run("no", "-c", "SELECT 1"); err == nil || !strings.Contains(out, "password authentication failed") {
		t.Errorf("wrong password: %q %v", out, err)
	}
}

// FuzzMessages sends arbitrary bytes, before and after the login.
func FuzzMessages(f *testing.F) {
	engine, err := sql.OpenWithOptions(filepath.Join(f.TempDir(), "f.db"), db.Options{NoSync: true})
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { engine.Close() })
	f.Add(false, message(int32(20), int32(protocolVersion), "user", "a", ""))
	f.Add(true, []byte("Q\x00\x00\x00\x0dSELECT 1\x00"))
	f.Add(true, append([]byte("P\x00\x00\x00\x12"), message("", "SELECT $1", int16(0))...))
	f.Add(true, append([]byte("B\x00\x00\x00\x13"), message("", "", int16(1), int16(1), int16(1), int32(1), []byte("x"), int16(0))...))
	f.Fuzz(func(t *testing.T, login bool, data []byte) {
		s := New(engine, Options{LoginTimeout: time.Second, IdleTimeout: time.Second})
		ours, theirs := net.Pipe()
		c := &conn{server: s, net: theirs, id: 1}
		done := make(chan struct{})
		go func() { defer close(done); c.serve() }()
		go func() {
			buf := make([]byte, 4096)
			for {
				if _, err := ours.Read(buf); err != nil {
					return
				}
			}
		}()
		if login {
			data = append(append([]byte{0, 0, 0, 16}, message(int32(protocolVersion), "user", "a", "")...), data...)
		}
		_ = ours.SetWriteDeadline(time.Now().Add(time.Second))
		_, _ = ours.Write(data)
		ours.Close()
		<-done
	})
}
