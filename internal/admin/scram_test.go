package admin

import (
	"errors"
	"strings"
	"testing"
)

func TestIssueTriesTheVerifierFirstAndSendsThePasswordOnlyWhenTheServerRefusesVerifiers(t *testing.T) {
	const verifier, password = "SCRAM-SHA-256$4096:c2FsdA==$a2V5:a2V5", "generated-password"
	refusal := errors.New(`ERROR: Received HTTP code 400 from control plane: {"error":"Neon only supports being given plaintext passwords"} (SQLSTATE XX000)`)

	t.Run("a server that takes verifiers never sees the password", func(t *testing.T) {
		var sent []string
		result, sentInClearText, err := issueWithVerifierThenPlain(func(secret string) ([]byte, error) {
			sent = append(sent, secret)
			return []byte(`{}`), nil
		}, verifier, password)
		if err != nil || sentInClearText || string(result) != `{}` || len(sent) != 1 || sent[0] != verifier {
			t.Fatalf("sent=%v clear=%v err=%v", sent, sentInClearText, err)
		}
	})
	t.Run("a server that refuses verifiers gets the marked plain form second", func(t *testing.T) {
		var sent []string
		_, sentInClearText, err := issueWithVerifierThenPlain(func(secret string) ([]byte, error) {
			sent = append(sent, secret)
			if strings.HasPrefix(secret, "SCRAM-SHA-256$") {
				return nil, refusal
			}
			return []byte(`{}`), nil
		}, verifier, password)
		if err != nil || !sentInClearText || len(sent) != 2 || sent[0] != verifier || sent[1] != PlainPasswordMarker+password {
			t.Fatalf("sent=%v clear=%v err=%v", sent, sentInClearText, err)
		}
	})
	t.Run("any other failure is not retried with the password", func(t *testing.T) {
		for _, failure := range []error{
			errors.New("ERROR: permission denied to create role (SQLSTATE 42501)"),
			errors.New("pgengram: device is unknown in this workspace or revoked"),
			errors.New("connection reset by peer"),
		} {
			attempts := 0
			_, sentInClearText, err := issueWithVerifierThenPlain(func(string) ([]byte, error) {
				attempts++
				return nil, failure
			}, verifier, password)
			if !errors.Is(err, failure) || sentInClearText || attempts != 1 {
				t.Fatalf("%v: attempts=%d clear=%v err=%v", failure, attempts, sentInClearText, err)
			}
		}
	})
	t.Run("a refusal of the plain form too is reported, not hidden", func(t *testing.T) {
		_, sentInClearText, err := issueWithVerifierThenPlain(func(string) ([]byte, error) { return nil, refusal }, verifier, password)
		if err == nil || sentInClearText {
			t.Fatalf("clear=%v err=%v", sentInClearText, err)
		}
	})
}
