package server

import (
	"bufio"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// SCRAM-SHA-256 (RFC 5802 and RFC 7677) proves to the server that the client
// knows the password without sending it, and proves to the client that the server
// knows its verifier. Neither a recorded connection nor a stolen user file
// contains anything that can be used to log in.

const (
	scramName       = "SCRAM-SHA-256"
	scramIterations = 10000
)

var b64 = base64.StdEncoding

// verifier is what the server stores instead of a password.
type verifier struct {
	iterations int
	salt       []byte
	storedKey  []byte // SHA-256 of the key that the client has to prove
	serverKey  []byte
}

func mac(key []byte, message string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(message))
	return h.Sum(nil)
}

func newVerifier(password string, salt []byte, iterations int) (*verifier, error) {
	salted, err := pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
	if err != nil {
		return nil, err
	}
	stored := sha256.Sum256(mac(salted, "Client Key"))
	return &verifier{iterations: iterations, salt: salt, storedKey: stored[:], serverKey: mac(salted, "Server Key")}, nil
}

// HashPassword returns the verifier for a password in the format that PostgreSQL
// uses in pg_authid, to be stored in a user file.
func HashPassword(password string) (string, error) {
	if password == "" {
		return "", errors.New("server: the password is empty")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	v, err := newVerifier(password, salt, scramIterations)
	if err != nil {
		return "", err
	}
	return v.String(), nil
}

func (v *verifier) String() string {
	return fmt.Sprintf("%s$%d:%s$%s:%s", scramName, v.iterations,
		b64.EncodeToString(v.salt), b64.EncodeToString(v.storedKey), b64.EncodeToString(v.serverKey))
}

func parseVerifier(s string) (*verifier, error) {
	bad := errors.New("server: malformed password verifier")
	parts := strings.Split(s, "$")
	if len(parts) != 3 || parts[0] != scramName {
		return nil, bad
	}
	count, salt, ok := strings.Cut(parts[1], ":")
	stored, server, ok2 := strings.Cut(parts[2], ":")
	if !ok || !ok2 {
		return nil, bad
	}
	v := &verifier{}
	var errs [4]error
	v.iterations, errs[0] = strconv.Atoi(count)
	v.salt, errs[1] = b64.DecodeString(salt)
	v.storedKey, errs[2] = b64.DecodeString(stored)
	v.serverKey, errs[3] = b64.DecodeString(server)
	if errors.Join(errs[:]...) != nil || v.iterations < 1 || len(v.storedKey) != sha256.Size || len(v.serverKey) != sha256.Size {
		return nil, bad
	}
	return v, nil
}

// Users maps user names to password verifiers.
type Users map[string]*verifier

// ReadUsers reads a user file: one "name:verifier" per line. Empty lines and lines
// that start with # are skipped.
func ReadUsers(r io.Reader) (Users, error) {
	users := make(Users)
	scanner := bufio.NewScanner(r)
	for n := 1; scanner.Scan(); n++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		name, secret, _ := strings.Cut(line, ":")
		v, err := parseVerifier(secret)
		if err != nil || name == "" {
			return nil, fmt.Errorf("server: line %d of the user file is not \"name:verifier\"", n)
		}
		users[name] = v
	}
	return users, scanner.Err()
}

// scram is the server's side of one authentication exchange.
type scram struct {
	verifier *verifier
	// known is false for a user that does not exist. The exchange then goes on
	// with a made-up verifier, so that it does not reveal which users exist.
	known bool

	firstBare   string
	serverFirst string
	gs2         string
	nonce       string
}

var errSCRAM = errors.New("malformed SCRAM message")

// attribute removes "x=" from the start of a SCRAM attribute.
func attribute(s string, name byte) (string, error) {
	if len(s) < 2 || s[0] != name || s[1] != '=' {
		return "", errSCRAM
	}
	return s[2:], nil
}

// first answers the client-first-message with salt, iterations and a nonce.
func (s *scram) first(message, serverNonce string) (string, error) {
	// gs2-header: "n,," or "y,,", optionally with an authorization identity.
	parts := strings.SplitN(message, ",", 3)
	if len(parts) != 3 || (parts[0] != "n" && parts[0] != "y") || parts[1] != "" {
		return "", errSCRAM
	}
	s.gs2 = parts[0] + ",,"
	s.firstBare = parts[2]
	// The user name here is ignored, like in PostgreSQL. The one in the startup
	// message counts.
	fields := strings.Split(s.firstBare, ",")
	if len(fields) < 2 {
		return "", errSCRAM
	}
	if _, err := attribute(fields[0], 'n'); err != nil {
		return "", err
	}
	clientNonce, err := attribute(fields[1], 'r')
	if err != nil || clientNonce == "" {
		return "", errSCRAM
	}
	s.nonce = clientNonce + serverNonce
	s.serverFirst = fmt.Sprintf("r=%s,s=%s,i=%d", s.nonce, b64.EncodeToString(s.verifier.salt), s.verifier.iterations)
	return s.serverFirst, nil
}

// final checks the client-final-message and returns the server's own proof. ok is
// false if the password is wrong.
func (s *scram) final(message string) (answer string, ok bool, err error) {
	i := strings.LastIndex(message, ",p=")
	if i < 0 {
		return "", false, errSCRAM
	}
	withoutProof := message[:i]
	proof, err := b64.DecodeString(message[i+3:])
	if err != nil || len(proof) != sha256.Size {
		return "", false, errSCRAM
	}
	fields := strings.Split(withoutProof, ",")
	if len(fields) < 2 {
		return "", false, errSCRAM
	}
	binding, err := attribute(fields[0], 'c')
	if err != nil {
		return "", false, err
	}
	nonce, err := attribute(fields[1], 'r')
	if err != nil {
		return "", false, err
	}
	if binding != b64.EncodeToString([]byte(s.gs2)) || nonce != s.nonce {
		return "", false, errSCRAM
	}

	authMessage := s.firstBare + "," + s.serverFirst + "," + withoutProof
	// The proof is the client key, masked with a signature that depends on both
	// nonces. Take off the mask and compare hashes.
	key := mac(s.verifier.storedKey, authMessage)
	subtle.XORBytes(key, key, proof)
	hash := sha256.Sum256(key)
	if subtle.ConstantTimeCompare(hash[:], s.verifier.storedKey) != 1 || !s.known {
		return "", false, nil
	}
	return "v=" + b64.EncodeToString(mac(s.verifier.serverKey, authMessage)), true, nil
}
