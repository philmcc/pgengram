// Package redact removes secrets from text before pgengram writes it to the
// local queue or the database, and shortens file paths so they do not reveal
// more of the machine's layout than needed.
//
// Redaction is deliberately biased towards removing too much: a harmless
// value that looks like a secret is replaced, a secret is never kept because
// it merely might be harmless.
package redact

import (
	"math"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/philmcc/pgengram/internal/capture"
)

// Limits for the generic high-entropy rule.
const (
	// minimumEntropyRunLength is the shortest unbroken run that is checked.
	minimumEntropyRunLength = 32
	// minimumSecretEntropyBitsPerCharacter is the Shannon entropy at or above
	// which a run is treated as a secret.
	minimumSecretEntropyBitsPerCharacter = 4.0
	// minimumWordLikeCharactersPerWord is the smallest average word length
	// (camelCase and digit boundaries split words) a run may have and still
	// be read as words (identifiers, file paths) instead of a secret.
	minimumWordLikeCharactersPerWord = 3.0
	// minimumWordLikeVowelRatio is the smallest share of vowels among the
	// letters of a run that is read as words. English is near 0.4, random
	// letters near 0.2.
	minimumWordLikeVowelRatio = 0.28
	// maximumWordLikeUnbrokenPieceLength is the longest piece that is a
	// single word, or has no lower-case letters, and is still read as a
	// word.
	maximumWordLikeUnbrokenPieceLength = 24
	// goChecksumPrefix precedes the base64 module hashes in go.sum, which
	// are public and not secrets.
	goChecksumPrefix = "h1:"
	// maximumWordLikeDigitRatio is the largest share of digits a run may
	// have and still be read as words.
	maximumWordLikeDigitRatio = 0.15
	// secretNameKeywords are the fragments that mark an assignment name as
	// holding a secret. APIKEY is covered by KEY and listed for clarity.
	secretNameKeywords = `(?:APIKEY|KEY|TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL)`
	// assignmentValue matches a double-quoted, single-quoted or bare value.
	assignmentValue = `("[^"\n]*"|'[^'\n]*'|[^\s"'=-][^\s"']*|-[^\s"'-][^\s"']*)`
)

// Patterns are compiled once; Text runs inside a hook with a 50 ms budget.
var (
	privateKeyBlockPattern = regexp.MustCompile(
		`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|\z)`)

	authorizationHeaderPattern = regexp.MustCompile(
		`(?i)((?:proxy-)?authorization["']?[ \t]*[:=][ \t]*["']?)([^\r\n"']+)`)

	bearerTokenPattern = regexp.MustCompile(`(?i)(\bbearer[ \t]+)([A-Za-z0-9._~+/=-]{8,})`)

	urlPasswordPattern = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://[^\s/:@]+:)([^\s@/]+)(@)`)

	awsSecretAccessKeyPattern = regexp.MustCompile(
		`(?i)(aws_secret_access_key["']?[ \t]*[:=]?[ \t]*["']?)([A-Za-z0-9/+=]{40})`)

	knownTokenPattern = regexp.MustCompile(`\b(?:` + strings.Join([]string{
		`(?:AKIA|ASIA)[A-Z0-9]{16}`,                                  // AWS access key id
		`gh[pousr]_[A-Za-z0-9]{20,}`,                                 // GitHub tokens
		`github_pat_[A-Za-z0-9_]{20,}`,                               // GitHub fine-grained token
		`xox[abprs]-[A-Za-z0-9-]{10,}`,                               // Slack tokens
		`sk-[A-Za-z0-9_-]{20,}`,                                      // OpenAI and Anthropic style keys
		`AIza[A-Za-z0-9_-]{35}`,                                      // Google API key
		`[srp]k_(?:live|test)_[A-Za-z0-9]{10,}`,                      // Stripe keys
		`eyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}`, // JWT
	}, "|") + `)`)

	// namedAssignmentPattern matches NAME=value, NAME: value, "name": "value",
	// NAME := value and --name=value where the name holds a secret keyword.
	// Groups: 1 opening quote of the name, 2 name, 3 separator, 4 value.
	namedAssignmentPattern = regexp.MustCompile(
		`(?i)(["']?)([A-Za-z0-9_.-]*` + secretNameKeywords + `[A-Za-z0-9_.-]*)(["']?[ \t]*(?::=|[:=])[ \t]*)` + assignmentValue)

	// flagWithSeparateValuePattern matches --password value.
	// Groups: 1 flag and following blanks, 2 value.
	flagWithSeparateValuePattern = regexp.MustCompile(
		`(?i)(--[A-Za-z0-9_-]*` + secretNameKeywords + `[A-Za-z0-9_-]*[ \t]+)("[^"\n]*"|'[^'\n]*'|[^\s"'-][^\s"']*)`)

	shellVariableReferencePattern = regexp.MustCompile(`^\$(?:[A-Za-z_][A-Za-z0-9_]*|\{[A-Za-z_][A-Za-z0-9_]*\}|\{\{.*|\(.*)$`)

	shortNumberPattern = regexp.MustCompile(`^[0-9]{1,5}$`)
)

// entropyRunCharacters marks the bytes that may form a high-entropy run:
// letters, digits and + / _ = -.
var entropyRunCharacters = buildCharacterTable("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/_=-")

// vowelCharacters marks the letters counted as vowels by isWordLikeRun.
var vowelCharacters = buildCharacterTable("aeiouyAEIOUY")

// knownTokenPrefixes are literals that every alternative of
// knownTokenPattern contains at its start.
var knownTokenPrefixes = []string{"AKIA", "ASIA", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_",
	"xox", "sk-", "AIza", "k_live_", "k_test_", "eyJ"}

func buildCharacterTable(characters string) [256]bool {
	var table [256]bool
	for characterIndex := 0; characterIndex < len(characters); characterIndex++ {
		table[characters[characterIndex]] = true
	}
	return table
}

// Text returns input with every recognised secret replaced by
// capture.RedactedPlaceholder and all other bytes unchanged.
//
// It recognises provider token formats (AWS, GitHub, Slack, OpenAI,
// Anthropic, Google, Stripe), JWTs, Authorization headers and Bearer tokens,
// PEM private key blocks, passwords inside URLs, assignments to names that
// contain KEY, TOKEN, SECRET, PASSWORD, PASSWD, CREDENTIAL or APIKEY, and
// any other run of 32 or more token characters with high Shannon entropy.
//
// Example:
//
//	redact.Text("export GITHUB_TOKEN=abc123def") // "export GITHUB_TOKEN=[redacted]"
func Text(input string) string {
	if input == "" {
		return input
	}
	text := input
	if strings.Contains(text, "-----BEGIN ") {
		text = privateKeyBlockPattern.ReplaceAllLiteralString(text, capture.RedactedPlaceholder)
	}
	if lineMentionsAuthorization(text) {
		text = replaceInMatchingLines(text, lineMentionsAuthorization, authorizationHeaderPattern, redactSecondGroup)
	}
	if lineMentionsBearer(text) {
		text = replaceInMatchingLines(text, lineMentionsBearer, bearerTokenPattern, redactBearerToken)
	}
	if lineMayHoldURLPassword(text) {
		text = replaceInMatchingLines(text, lineMayHoldURLPassword, urlPasswordPattern, redactURLPassword)
	}
	if lineMentionsAWSSecretAccessKey(text) {
		text = replaceInMatchingLines(text, lineMentionsAWSSecretAccessKey, awsSecretAccessKeyPattern, redactSecondGroup)
	}
	if lineMayHoldKnownToken(text) {
		text = replaceInMatchingLines(text, lineMayHoldKnownToken, knownTokenPattern, redactWholeMatch)
	}
	if containsSecretNameKeyword(text) {
		text = replaceInMatchingLines(text, containsSecretNameKeyword, namedAssignmentPattern, redactNamedAssignment)
		if strings.Contains(text, "--") {
			text = replaceInMatchingLines(text, lineMayHoldSecretFlag, flagWithSeparateValuePattern, redactFlagValue)
		}
	}
	return redactHighEntropyRuns(text)
}

func lineMentionsAuthorization(line string) bool { return containsFoldedASCII(line, "authorization") }

func lineMentionsBearer(line string) bool { return containsFoldedASCII(line, "bearer") }

func lineMayHoldURLPassword(line string) bool {
	return strings.Contains(line, "://") && strings.Contains(line, "@")
}

func lineMentionsAWSSecretAccessKey(line string) bool {
	return containsFoldedASCII(line, "aws_secret_access_key")
}

func lineMayHoldKnownToken(line string) bool {
	for _, tokenPrefix := range knownTokenPrefixes {
		if strings.Contains(line, tokenPrefix) {
			return true
		}
	}
	return false
}

func lineMayHoldSecretFlag(line string) bool {
	return strings.Contains(line, "--") && containsSecretNameKeyword(line)
}

// submatchReplacement returns the replacement for one match. line is the
// line the match was found in, match holds the byte offsets of the whole
// match and its groups within line, and groups holds the matched strings
// with the whole match at index 0. Returning groups[0] keeps the match.
type submatchReplacement func(line string, match []int, groups []string) string

func redactWholeMatch(_ string, _ []int, _ []string) string {
	return capture.RedactedPlaceholder
}

// redactSecondGroup keeps the first group (a header or key name with its
// separator) and redacts the value that follows it.
func redactSecondGroup(_ string, _ []int, groups []string) string {
	return groups[1] + capture.RedactedPlaceholder
}

// redactURLPassword keeps scheme, user and the @ sign of a URL.
func redactURLPassword(_ string, _ []int, groups []string) string {
	if isShellVariableReference(groups[2]) {
		return groups[0]
	}
	return groups[1] + capture.RedactedPlaceholder + groups[3]
}

// redactBearerToken keeps the word "Bearer" and redacts what follows when it
// looks like a token rather than an ordinary word.
func redactBearerToken(_ string, _ []int, groups []string) string {
	token := groups[2]
	if len(token) < 20 && !strings.ContainsAny(token, "0123456789") {
		return groups[0]
	}
	return groups[1] + capture.RedactedPlaceholder
}

// redactFlagValue redacts the value of a "--password value" pair.
func redactFlagValue(_ string, _ []int, groups []string) string {
	return groups[1] + redactAssignmentValue(groups[2])
}

// redactNamedAssignment returns the replacement for one match of
// namedAssignmentPattern: the match with its value redacted, or the match
// unchanged when it is prose or the value cannot be a secret.
func redactNamedAssignment(line string, match []int, groups []string) string {
	nameIsQuoted := groups[1] != ""
	separator := groups[3]
	value := groups[4]
	valueIsQuoted := value[0] == '"' || value[0] == '\''
	switch {
	case strings.Contains(separator, ":="):
		// Go short variable declaration: only a string literal is a value.
		if !valueIsQuoted {
			return groups[0]
		}
	case strings.Contains(separator, ":"):
		if !nameIsQuoted && !startsMappingEntry(line, match[0]) {
			return groups[0]
		}
	}
	return groups[1] + groups[2] + groups[3] + redactAssignmentValue(value)
}

// replaceInMatchingLines applies pattern only to the lines of text for which
// lineMayMatch is true, which keeps the regular expression engine away from
// the bulk of the text. No pattern used with it can match across a line
// break. It returns text itself when nothing was replaced.
func replaceInMatchingLines(text string, lineMayMatch func(line string) bool, pattern *regexp.Regexp, replacement submatchReplacement) string {
	var builder strings.Builder
	copiedUpTo := 0
	changed := false
	groups := make([]string, 0, 8)
	for lineStart := 0; lineStart < len(text); {
		lineEnd := strings.IndexByte(text[lineStart:], '\n')
		if lineEnd < 0 {
			lineEnd = len(text)
		} else {
			lineEnd += lineStart
		}
		line := text[lineStart:lineEnd]
		if lineMayMatch(line) {
			for _, match := range pattern.FindAllStringSubmatchIndex(line, -1) {
				groups = groups[:0]
				for groupIndex := 0; groupIndex+1 < len(match); groupIndex += 2 {
					if match[groupIndex] < 0 {
						groups = append(groups, "")
						continue
					}
					groups = append(groups, line[match[groupIndex]:match[groupIndex+1]])
				}
				replaced := replacement(line, match, groups)
				if replaced == groups[0] {
					continue
				}
				if !changed {
					builder.Grow(len(text))
					changed = true
				}
				builder.WriteString(text[copiedUpTo : lineStart+match[0]])
				builder.WriteString(replaced)
				copiedUpTo = lineStart + match[1]
			}
		}
		lineStart = lineEnd + 1
	}
	if !changed {
		return text
	}
	builder.WriteString(text[copiedUpTo:])
	return builder.String()
}

// containsFoldedASCII reports whether text contains lowerCaseNeedle,
// ignoring ASCII case, without allocating a lower-cased copy.
func containsFoldedASCII(text, lowerCaseNeedle string) bool {
	firstLowerCase := lowerCaseNeedle[0]
	for start := 0; start+len(lowerCaseNeedle) <= len(text); start++ {
		if text[start]|0x20 != firstLowerCase {
			continue
		}
		if strings.EqualFold(text[start:start+len(lowerCaseNeedle)], lowerCaseNeedle) {
			return true
		}
	}
	return false
}

// containsSecretNameKeyword reports whether text contains KEY, TOKEN,
// SECRET, PASSWORD, PASSWD or CREDENTIAL in any letter case.
func containsSecretNameKeyword(text string) bool {
	for position := 0; position+3 <= len(text); position++ {
		keyword := ""
		switch text[position] | 0x20 {
		case 'k':
			keyword = "key"
		case 't':
			keyword = "token"
		case 's':
			keyword = "secret"
		case 'p':
			keyword = "passw"
		case 'c':
			keyword = "credential"
		default:
			continue
		}
		if position+len(keyword) <= len(text) && strings.EqualFold(text[position:position+len(keyword)], keyword) {
			return true
		}
	}
	return false
}

// startsMappingEntry reports whether the name at nameStart begins the line,
// a list item or a flow-mapping entry, which is where "name: value" is an
// assignment rather than a sentence such as "wrong password: try again".
func startsMappingEntry(line string, nameStart int) bool {
	position := nameStart - 1
	for position >= 0 && (line[position] == ' ' || line[position] == '\t') {
		position--
	}
	if position < 0 {
		return true
	}
	switch line[position] {
	case '{', ',', '-':
		return true
	}
	return false
}

// redactAssignmentValue returns the replacement for an assignment value,
// keeping surrounding quotes and leaving values that cannot be secrets.
func redactAssignmentValue(value string) string {
	quote := ""
	innerValue := value
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		quote = value[:1]
		innerValue = value[1 : len(value)-1]
	}
	if isHarmlessAssignmentValue(innerValue) {
		return value
	}
	return quote + capture.RedactedPlaceholder + quote
}

// isHarmlessAssignmentValue reports whether value is empty, a boolean, a
// number shorter than six digits, a shell variable reference, punctuation
// only, or already redacted.
func isHarmlessAssignmentValue(value string) bool {
	if value == "" || value == capture.RedactedPlaceholder {
		return true
	}
	if strings.EqualFold(value, "true") || strings.EqualFold(value, "false") {
		return true
	}
	if shortNumberPattern.MatchString(value) || isShellVariableReference(value) {
		return true
	}
	for characterIndex := 0; characterIndex < len(value); characterIndex++ {
		if characterClass(value[characterIndex]) != classOther || value[characterIndex] >= 0x80 {
			return false
		}
	}
	return true
}

// isShellVariableReference reports whether value is $NAME, ${NAME}, a
// $(command) substitution or a ${{ template }} expression.
func isShellVariableReference(value string) bool {
	return strings.HasPrefix(value, "$") && shellVariableReferencePattern.MatchString(value)
}

// redactHighEntropyRuns replaces every run of at least
// minimumEntropyRunLength token characters that has high entropy and does
// not read as words, a path, a hexadecimal hash or a go.sum checksum.
func redactHighEntropyRuns(text string) string {
	var builder strings.Builder
	copiedUpTo := 0
	changed := false
	for position := 0; position < len(text); {
		if !entropyRunCharacters[text[position]] {
			position++
			continue
		}
		runStart := position
		for position < len(text) && entropyRunCharacters[text[position]] {
			position++
		}
		if position-runStart < minimumEntropyRunLength {
			continue
		}
		run := text[runStart:position]
		if strings.HasSuffix(text[:runStart], goChecksumPrefix) || isWordLikeRun(run) ||
			shannonEntropyBitsPerCharacter(run) < minimumSecretEntropyBitsPerCharacter {
			continue
		}
		if !changed {
			builder.Grow(len(text))
			changed = true
		}
		builder.WriteString(text[copiedUpTo:runStart])
		builder.WriteString(capture.RedactedPlaceholder)
		copiedUpTo = position
	}
	if !changed {
		return text
	}
	builder.WriteString(text[copiedUpTo:])
	return builder.String()
}

// Character classes used to tell words from random text.
const (
	classOther = iota
	classLowerCase
	classUpperCase
	classDigit
)

func characterClass(character byte) int {
	switch {
	case character >= 'a' && character <= 'z':
		return classLowerCase
	case character >= 'A' && character <= 'Z':
		return classUpperCase
	case character >= '0' && character <= '9':
		return classDigit
	}
	return classOther
}

func isHexadecimalCharacter(character byte) bool {
	return (character >= '0' && character <= '9') || (character >= 'a' && character <= 'f') || (character >= 'A' && character <= 'F')
}

// isWordLikeRun reports whether run reads as identifiers, path segments or
// hexadecimal hashes rather than random characters. The run is split at
// / _ = - + into pieces. Pieces that are entirely hexadecimal (git and
// sha256 hashes, UUID groups) are ignored. The remaining pieces are split
// into words at camelCase and digit boundaries, and the run is word-like
// only when all of these hold:
//
//   - words average at least minimumWordLikeCharactersPerWord characters;
//   - digits are at most maximumWordLikeDigitRatio of the characters;
//   - vowels are at least minimumWordLikeVowelRatio of the letters;
//   - in mixed-case text nearly every upper-case letter starts a
//     Capitalised word, which random text does only half the time;
//   - no piece that is a single word or has no lower-case letters is
//     longer than maximumWordLikeUnbrokenPieceLength (snake_case and
//     CONSTANT_NAMES have separators, random letters and base32 do not).
func isWordLikeRun(run string) bool {
	countedCharacters, words, digits, letters, vowels := 0, 0, 0, 0, 0
	upperCaseLetters, lowerCaseLetters, strayUpperCaseLetters := 0, 0, 0
	for pieceStart := 0; pieceStart < len(run); {
		if characterClass(run[pieceStart]) == classOther {
			pieceStart++
			continue
		}
		pieceEnd := pieceStart
		isHexadecimal := true
		for pieceEnd < len(run) && characterClass(run[pieceEnd]) != classOther {
			isHexadecimal = isHexadecimal && isHexadecimalCharacter(run[pieceEnd])
			pieceEnd++
		}
		if !isHexadecimal {
			previousClass := classOther
			lowerCaseLettersBeforePiece, wordsBeforePiece := lowerCaseLetters, words
			for characterIndex := pieceStart; characterIndex < pieceEnd; characterIndex++ {
				currentClass := characterClass(run[characterIndex])
				switch currentClass {
				case classDigit:
					digits++
				case classLowerCase:
					lowerCaseLetters++
				case classUpperCase:
					upperCaseLetters++
					if characterIndex+1 == pieceEnd || characterClass(run[characterIndex+1]) != classLowerCase {
						strayUpperCaseLetters++
					}
				}
				if currentClass != classDigit {
					letters++
					if vowelCharacters[run[characterIndex]] {
						vowels++
					}
				}
				// A lower-case letter after an upper-case one continues
				// a Capitalised word; every other class change starts one.
				if currentClass != previousClass && !(previousClass == classUpperCase && currentClass == classLowerCase) {
					words++
				}
				previousClass = currentClass
			}
			pieceLength := pieceEnd - pieceStart
			pieceHasNoLowerCase := lowerCaseLetters == lowerCaseLettersBeforePiece
			pieceIsOneWord := words == wordsBeforePiece+1
			if pieceLength > maximumWordLikeUnbrokenPieceLength && (pieceHasNoLowerCase || pieceIsOneWord) {
				return false
			}
			countedCharacters += pieceEnd - pieceStart
		}
		pieceStart = pieceEnd
	}
	if countedCharacters == 0 {
		return true
	}
	if lowerCaseLetters > 0 && strayUpperCaseLetters*5 > upperCaseLetters+10 {
		return false
	}
	return float64(countedCharacters) >= minimumWordLikeCharactersPerWord*float64(words) &&
		float64(digits) <= maximumWordLikeDigitRatio*float64(countedCharacters) &&
		float64(vowels) >= minimumWordLikeVowelRatio*float64(letters)
}

// shannonEntropyBitsPerCharacter returns the Shannon entropy of the byte
// distribution of text, in bits per character.
func shannonEntropyBitsPerCharacter(text string) float64 {
	if text == "" {
		return 0
	}
	var occurrences [256]int
	for characterIndex := 0; characterIndex < len(text); characterIndex++ {
		occurrences[text[characterIndex]]++
	}
	entropy := 0.0
	total := float64(len(text))
	for _, occurrenceCount := range occurrences {
		if occurrenceCount == 0 {
			continue
		}
		probability := float64(occurrenceCount) / total
		entropy -= probability * math.Log2(probability)
	}
	return entropy
}

// Path shortens an absolute file path for storage. A path inside
// repositoryRoot is returned relative to it with forward slashes. Otherwise
// a path inside homeDirectory is returned as "~/…/<base name>", or
// "~/<base name>" for a direct child, so the directories in between are not
// recorded. Any other path, and every relative or empty path, is returned
// unchanged. An empty repositoryRoot or homeDirectory never matches.
//
// Example:
//
//	redact.Path("/home/dev/app/cmd/main.go", "/home/dev/app", "/home/dev") // "cmd/main.go"
//	redact.Path("/home/dev/notes/private/diary.txt", "", "/home/dev")      // "~/…/diary.txt"
func Path(path, repositoryRoot, homeDirectory string) string {
	if path == "" || !filepath.IsAbs(path) {
		return path
	}
	cleanedPath := filepath.Clean(path)
	if relativePath, isInside := relativePathInside(cleanedPath, repositoryRoot); isInside {
		return filepath.ToSlash(relativePath)
	}
	if relativePath, isInside := relativePathInside(cleanedPath, homeDirectory); isInside {
		if relativePath == "." {
			return "~"
		}
		baseName := filepath.Base(cleanedPath)
		if !strings.ContainsRune(relativePath, filepath.Separator) {
			return "~/" + baseName
		}
		return "~/…/" + baseName
	}
	return path
}

// relativePathInside returns cleanedPath relative to directory when
// cleanedPath is directory itself or lies beneath it.
func relativePathInside(cleanedPath, directory string) (relativePath string, isInside bool) {
	if directory == "" || !filepath.IsAbs(directory) {
		return "", false
	}
	cleanedDirectory := filepath.Clean(directory)
	if cleanedPath == cleanedDirectory {
		return ".", true
	}
	directoryPrefix := cleanedDirectory
	if !strings.HasSuffix(directoryPrefix, string(filepath.Separator)) {
		directoryPrefix += string(filepath.Separator)
	}
	if !strings.HasPrefix(cleanedPath, directoryPrefix) {
		return "", false
	}
	return cleanedPath[len(directoryPrefix):], true
}
