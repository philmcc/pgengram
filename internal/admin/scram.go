package admin

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
)

const scramIterationCount = 4096

// GenerateLoginPassword returns a random 256-bit password that is safe to
// embed in a URL without escaping.
func GenerateLoginPassword() (string, error) {
	randomBytes := make([]byte, 32)
	if _, err := rand.Read(randomBytes); err != nil {
		return "", fmt.Errorf("generate password: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(randomBytes), nil
}

// ScramSHA256Verifier derives the PostgreSQL SCRAM-SHA-256 verifier for an
// ASCII password so the clear text never reaches the server or its logs.
func ScramSHA256Verifier(password string, salt []byte) (string, error) {
	saltedPassword, err := pbkdf2.Key(sha256.New, password, salt, scramIterationCount, sha256.Size)
	if err != nil {
		return "", fmt.Errorf("derive salted password: %w", err)
	}
	clientKey := hmacSHA256(saltedPassword, "Client Key")
	storedKey := sha256.Sum256(clientKey)
	serverKey := hmacSHA256(saltedPassword, "Server Key")
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", scramIterationCount,
		base64.StdEncoding.EncodeToString(salt),
		base64.StdEncoding.EncodeToString(storedKey[:]),
		base64.StdEncoding.EncodeToString(serverKey)), nil
}

func hmacSHA256(key []byte, message string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(message))
	return mac.Sum(nil)
}

// PlainPasswordMarker precedes a generated password sent in clear text to a
// server that refuses a verifier. The issuing SQL functions accept only a
// verifier or this marked form.
const PlainPasswordMarker = "pgengram-plain:"

// ServerRequiresClearTextPassword reports whether a server error says that
// it will not take a password verifier and wants the password itself. Some
// managed services (Neon is one) intercept CREATE ROLE this way.
func ServerRequiresClearTextPassword(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "plaintext password") || strings.Contains(message, "plain text password") ||
		strings.Contains(message, "plain-text password")
}

// issueWithVerifierThenPlain calls issue with the verifier, so that the
// password never reaches the server. Only when the server refuses a verifier
// as such does it call issue again with the password in the marked plain
// form. sentInClearText reports that the second call was the one that worked.
func issueWithVerifierThenPlain(issue func(secret string) ([]byte, error), verifier, password string) (resultJSON []byte, sentInClearText bool, err error) {
	resultJSON, err = issue(verifier)
	if err == nil || !ServerRequiresClearTextPassword(err) {
		return resultJSON, false, err
	}
	resultJSON, err = issue(PlainPasswordMarker + password)
	return resultJSON, err == nil, err
}
