// Package fingerprint reduces shell commands and their error output to short
// stable identifiers, so pgengram can group repeated runs of the same command
// and repeated occurrences of the same failure even when line numbers,
// temporary paths, hashes, counts and quoted arguments differ between runs.
package fingerprint

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"

	"github.com/philmcc/pgengram/internal/capture"
)

// maximumErrorLineCharacters is the longest error line Error returns.
const maximumErrorLineCharacters = 300

// Placeholders that replace the volatile parts of a command or error line.
const (
	quotedStringPlaceholder  = `"S"`
	hexadecimalPlaceholder   = "H"
	temporaryPathPlaceholder = "TMP"
	numberPlaceholder        = "N"
)

// pathCharacters matches the characters of a path up to the next blank,
// quote, colon or bracket, so "/tmp/x/main.go:12:5:" keeps its position.
const pathCharacters = `[^\s:"'(),;]*`

var (
	leadingEnvironmentAssignmentsPattern = regexp.MustCompile(
		`^(?:[A-Za-z_][A-Za-z0-9_]*=(?:"(?:[^"\\]|\\.)*"|'[^']*'|\S*)\s+)+`)

	quotedStringPattern = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|'[^']*'`)

	// rootedTemporaryPathPattern matches paths under /tmp/, /private/tmp/ and
	// /var/folders/ that start a path (group 1 is what precedes the path).
	rootedTemporaryPathPattern = regexp.MustCompile(
		`(^|[\s=:"'(,;])(?:/private)?(?:/tmp|/var/folders)/` + pathCharacters)

	// macTemporaryDirectoryPattern matches any path with a /T/ element,
	// which is how macOS names per-user temporary directories.
	macTemporaryDirectoryPattern = regexp.MustCompile(`[^\s=:"'(),;]*/T/` + pathCharacters)

	hexadecimalRunPattern = regexp.MustCompile(`\b(?:0x)?[0-9a-fA-F]{7,}\b`)

	digitRunPattern = regexp.MustCompile(`[0-9]+`)

	// positionedDiagnosticPattern matches "file.ext:line:column: message".
	positionedDiagnosticPattern = regexp.MustCompile(`^\S+:[0-9]+:[0-9]+: `)
)

// errorLinePrefixes mark a line as error-like when the line, without its
// leading blanks, starts with one of them.
var errorLinePrefixes = []string{
	"--- FAIL", "FAIL", "panic:", "Error:", "error:", "ERROR", "fatal:", "Traceback",
	"npm ERR!", "npm error", "error[E",
}

// errorLineFragments mark a line as error-like when it contains one of them.
var errorLineFragments = []string{": error:", ": error ", " Error: ", "Exception"}

// pytestErrorLinePrefix starts the lines pytest uses to explain a failure.
// It is matched against the untrimmed line.
const pytestErrorLinePrefix = "E   "

// pythonTracebackPrefix starts a Python traceback block.
const pythonTracebackPrefix = "Traceback"

// Command returns the fingerprint of a shell command line: the first 16
// lower-case hexadecimal characters of the SHA-256 of its normalised form,
// or "" when the command is empty or only whitespace.
//
// Normalising drops leading environment assignments, replaces quoted strings
// with "S", temporary paths with TMP, hexadecimal runs of seven or more
// characters with H and remaining digit runs with N, and collapses
// whitespace. Commands that differ only in those parts share a fingerprint.
//
// Example:
//
//	fingerprint.Command("go test ./x -count=1") == fingerprint.Command("FOO=1 go test ./x -count=3") // true
//	fingerprint.Command("go test ./...") == fingerprint.Command("go vet ./...")                     // false
func Command(commandLine string) string {
	trimmedCommandLine := strings.TrimSpace(commandLine)
	if trimmedCommandLine == "" {
		return ""
	}
	withoutEnvironment := leadingEnvironmentAssignmentsPattern.ReplaceAllLiteralString(trimmedCommandLine, "")
	return hashNormalisedText(normalise(withoutEnvironment))
}

// Error finds the first error-like line in command output and returns the
// fingerprint of its normalised form together with the line itself, trimmed
// of surrounding whitespace and cut to 300 characters. Empty or
// whitespace-only output returns "", "".
//
// A line is error-like when it starts with "--- FAIL", "FAIL", "panic:",
// "Error:", "error:", "ERROR", "fatal:", "Traceback", "E   " (pytest),
// "npm ERR!", "npm error" or "error[E" (rustc), when it contains ": error:",
// ": error ", " Error: " or "Exception", or when it is a compiler diagnostic
// of the form "file:line:column: message" that is not a warning or note. For
// a Python traceback the exception line that ends the block is used. When
// no line is error-like the last non-empty line is used.
//
// Normalising is the same as for Command without the environment step, so
// "foo.go:12:5: undefined: x" and "foo.go:40:9: undefined: x" share a
// fingerprint ("foo.go:N:N: undefined: x").
//
// Example:
//
//	errorFingerprint, errorLine := fingerprint.Error("ok\nmain.go:3:1: undefined: x\n")
//	// errorLine == "main.go:3:1: undefined: x", len(errorFingerprint) == 16
func Error(output string) (fingerprint string, errorLine string) {
	lines := strings.Split(output, "\n")
	selectedLine := ""
	for lineIndex, line := range lines {
		if !isErrorLikeLine(line) {
			continue
		}
		selectedLine = line
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), pythonTracebackPrefix) {
			if exceptionLine := pythonExceptionLine(lines[lineIndex+1:]); exceptionLine != "" {
				selectedLine = exceptionLine
			}
		}
		break
	}
	if selectedLine == "" {
		for lineIndex := len(lines) - 1; lineIndex >= 0; lineIndex-- {
			if strings.TrimSpace(lines[lineIndex]) != "" {
				selectedLine = lines[lineIndex]
				break
			}
		}
	}
	selectedLine = strings.TrimSpace(selectedLine)
	if selectedLine == "" {
		return "", ""
	}
	return hashNormalisedText(normalise(selectedLine)), truncateToCharacters(selectedLine, maximumErrorLineCharacters)
}

// isErrorLikeLine reports whether line matches one of the error markers.
func isErrorLikeLine(line string) bool {
	if strings.HasPrefix(line, pytestErrorLinePrefix) {
		return true
	}
	trimmedLine := strings.TrimLeft(line, " \t")
	if trimmedLine == "" {
		return false
	}
	for _, prefix := range errorLinePrefixes {
		if strings.HasPrefix(trimmedLine, prefix) {
			return true
		}
	}
	for _, fragment := range errorLineFragments {
		if strings.Contains(trimmedLine, fragment) {
			return true
		}
	}
	return positionedDiagnosticPattern.MatchString(trimmedLine) &&
		!strings.Contains(trimmedLine, "warning:") && !strings.Contains(trimmedLine, "note:")
}

// pythonExceptionLine returns the line that ends a traceback block: the
// first non-empty line after the "Traceback" line that is not indented.
// It returns "" when the block has no such line.
func pythonExceptionLine(linesAfterTraceback []string) string {
	for _, line := range linesAfterTraceback {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			continue
		}
		return line
	}
	return ""
}

// normalise replaces the volatile parts of text with placeholders and
// collapses every whitespace run to one space.
func normalise(text string) string {
	normalisedText := quotedStringPattern.ReplaceAllLiteralString(text, quotedStringPlaceholder)
	normalisedText = rootedTemporaryPathPattern.ReplaceAllString(normalisedText, "${1}"+temporaryPathPlaceholder)
	normalisedText = macTemporaryDirectoryPattern.ReplaceAllLiteralString(normalisedText, temporaryPathPlaceholder)
	normalisedText = hexadecimalRunPattern.ReplaceAllLiteralString(normalisedText, hexadecimalPlaceholder)
	normalisedText = digitRunPattern.ReplaceAllLiteralString(normalisedText, numberPlaceholder)
	return strings.Join(strings.Fields(normalisedText), " ")
}

// hashNormalisedText returns the leading hexadecimal characters of the
// SHA-256 of normalisedText.
func hashNormalisedText(normalisedText string) string {
	digest := sha256.Sum256([]byte(normalisedText))
	return hex.EncodeToString(digest[:])[:capture.FingerprintHexadecimalCharacters]
}

// truncateToCharacters cuts text to at most maximumCharacters characters
// without splitting a multi-byte character.
func truncateToCharacters(text string, maximumCharacters int) string {
	characterCount := 0
	for byteOffset := range text {
		if characterCount == maximumCharacters {
			return text[:byteOffset]
		}
		characterCount++
	}
	return text
}
