package redact

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/philmcc/pgengram/internal/capture"
)

func readTestdataLines(t testing.TB, fileName string) []string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("testdata", fileName))
	if err != nil {
		t.Fatalf("reading testdata file %s: %v", fileName, err)
	}
	var lines []string
	for _, line := range strings.Split(string(content), "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		t.Fatalf("testdata file %s has no lines", fileName)
	}
	return lines
}

func TestNoSyntheticSecretValueSurvivesRedaction(t *testing.T) {
	secretLines := readTestdataLines(t, "secrets.txt")
	secretValues := readTestdataLines(t, "secret_values.txt")
	wholeCorpus := strings.Join(secretLines, "\n")
	for _, secretValue := range secretValues {
		if !strings.Contains(wholeCorpus, secretValue) {
			t.Errorf("secret value %q is listed but does not occur in secrets.txt", secretValue)
		}
	}
	for _, secretLine := range secretLines {
		redactedLine := Text(secretLine)
		if !strings.Contains(redactedLine, capture.RedactedPlaceholder) {
			t.Errorf("line was not redacted at all: %q", secretLine)
		}
		for _, secretValue := range secretValues {
			if strings.Contains(redactedLine, secretValue) {
				t.Errorf("secret value %q survived in %q", secretValue, redactedLine)
			}
		}
	}
	redactedCorpus := Text(wholeCorpus)
	for _, secretValue := range secretValues {
		if strings.Contains(redactedCorpus, secretValue) {
			t.Errorf("secret value %q survived when the corpus was redacted as one text", secretValue)
		}
	}
}

func TestHarmlessLinesComeBackUnchanged(t *testing.T) {
	harmlessLines := readTestdataLines(t, "harmless.txt")
	for _, harmlessLine := range harmlessLines {
		if redactedLine := Text(harmlessLine); redactedLine != harmlessLine {
			t.Errorf("harmless line changed:\n input: %q\noutput: %q", harmlessLine, redactedLine)
		}
	}
	wholeText := strings.Join(harmlessLines, "\n") + "\n"
	if redactedText := Text(wholeText); redactedText != wholeText {
		t.Errorf("harmless text changed when redacted as one multi-line text:\n%s", redactedText)
	}
}

func TestTextRedactsOnlyTheSecretPartOfEachPattern(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{"empty input stays empty", "", ""},
		{"aws access key id inside prose", "key AKIAFAKEFAKEFAKE0001 leaked", "key [redacted] leaked"},
		{"aws secret after its name without separator", `aws_secret_access_key "FAKEabcdefghijklmnopqrstuvwxyz0123456789"`, `aws_secret_access_key "[redacted]"`},
		{"github token", "using ghp_FAKEabcdefghijklmnopqrstuvwxyz012345 now", "using [redacted] now"},
		{"slack token", "xoxb-000000000000-FAKEfakeFAKEfake", "[redacted]"},
		{"anthropic style key", "sk-ant-api03-FAKEfakeFAKEfakeFAKEfake-0000", "[redacted]"},
		{"stripe test key", "sk_test_FAKEfakeFAKEfakeFAKE0000", "[redacted]"},
		{"authorization header keeps the header name", "Authorization: Basic ZmFrZTpmYWtl", "Authorization: [redacted]"},
		{"proxy authorization header keeps the header name", "Proxy-Authorization: Basic ZmFrZTpmYWtl", "Proxy-Authorization: [redacted]"},
		{"authorization header inside a quoted curl argument", `curl -H "Authorization: Bearer fake0001" https://example.com`, `curl -H "Authorization: [redacted]" https://example.com`},
		{"bearer token keeps the word bearer", "sent Bearer fakeToken0001 ok", "sent Bearer [redacted] ok"},
		{"bearer followed by an ordinary word is prose", "the bearer provided nothing", "the bearer provided nothing"},
		{"postgres url keeps scheme user and host", "postgres://engram_user:fakePass01@localhost:5432/engram", "postgres://engram_user:[redacted]@localhost:5432/engram"},
		{"https url keeps scheme user and host", "https://deploy:fakePass02@git.example.com/team/repo.git", "https://deploy:[redacted]@git.example.com/team/repo.git"},
		{"environment assignment", "DATABASE_PASSWORD=fakePass03", "DATABASE_PASSWORD=[redacted]"},
		{"exported assignment", "export GITHUB_TOKEN=fakeToken04", "export GITHUB_TOKEN=[redacted]"},
		{"yaml assignment", "  api_key: fakeKey05", "  api_key: [redacted]"},
		{"json assignment keeps quotes", `{"client_secret": "fakeSecret06"}`, `{"client_secret": "[redacted]"}`},
		{"single quoted assignment keeps quotes", "DB_PASSWD='fake pass 07'", "DB_PASSWD='[redacted]'"},
		{"lower case name", "passwd=fakePass08", "passwd=[redacted]"},
		{"credential name", "MY_CREDENTIAL=fakeCredential09", "MY_CREDENTIAL=[redacted]"},
		{"apikey name", "apikey=fakeApiKey10", "apikey=[redacted]"},
		{"long flag with separate value", "mysql --password fakePass11 -u root", "mysql --password [redacted] -u root"},
		{"long flag with equals value", "tool --token=fakeToken12 --verbose", "tool --token=[redacted] --verbose"},
		{"long flag followed by another flag has no value", "tool --password --verbose", "tool --password --verbose"},
		{"short p flag is too ambiguous to redact", "mysql -p fakePass13", "mysql -p fakePass13"},
		{"two assignments on one line", "API_KEY=fakeKey14 SECRET=fakeSecret15 run", "API_KEY=[redacted] SECRET=[redacted] run"},
		{"empty value", "PASSWORD=", "PASSWORD="},
		{"empty quoted value", `PASSWORD=""`, `PASSWORD=""`},
		{"true value", "USE_TOKEN=true", "USE_TOKEN=true"},
		{"false value", "use_secret: false", "use_secret: false"},
		{"short number value", "KEY_COUNT=12345", "KEY_COUNT=12345"},
		{"six digit number value is redacted", "PASSWORD=123456", "PASSWORD=[redacted]"},
		{"shell variable reference", "TOKEN=$TOKEN", "TOKEN=$TOKEN"},
		{"braced shell variable reference", `TOKEN="${TOKEN}"`, `TOKEN="${TOKEN}"`},
		{"equality comparison is not an assignment", `if password == "" {`, `if password == "" {`},
		{"go short variable declaration with a string literal", `password := "fakePass17"`, `password := "[redacted]"`},
		{"go short variable declaration with an expression", "token := loadToken(path)", "token := loadToken(path)"},
		{"url password that is a shell variable", "postgres://user:$PGPASSWORD@localhost/engram", "postgres://user:$PGPASSWORD@localhost/engram"},
		{"the word password in prose with a colon", "wrong password: try again", "wrong password: try again"},
		{"high entropy run", "blob q7Rz2LkXv9BnT4mWc8HsJ1pYd6FgA3uEoKiN5tZ0 end", "blob [redacted] end"},
		{"base64 secret containing slashes is not mistaken for a path", "blob q7Rz2LkXv9/BnT4mWc8HsJ1/pYd6FgA3uE+oKiN5tZ0 end", "blob [redacted] end"},
		{"low entropy long run", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{"run of thirty one characters is too short for the entropy rule", "q7Rz2LkXv9BnT4mWc8HsJ1pYd6FgA3u", "q7Rz2LkXv9BnT4mWc8HsJ1pYd6FgA3u"},
		{"non ascii text is preserved", "héllo wörld — PASSWORD=fakePass16 ✓", "héllo wörld — PASSWORD=[redacted] ✓"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if actual := Text(testCase.input); actual != testCase.expected {
				t.Errorf("Text(%q)\n   got: %q\nwanted: %q", testCase.input, actual, testCase.expected)
			}
		})
	}
}

func TestTextRedactsWholeMultiLinePrivateKeyBlock(t *testing.T) {
	privateKeyBlock := "-----BEGIN RSA PRIVATE KEY-----\n" +
		"FAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKE\n" +
		"notARealKeyNotARealKeyNotARealKeyNotARealKeyNotARealKeyNotARealK\n" +
		"c3ludGhldGljLXRlc3QtdmFsdWU=\n" +
		"-----END RSA PRIVATE KEY-----"
	input := "before the key\n" + privateKeyBlock + "\nafter the key\n"
	expected := "before the key\n[redacted]\nafter the key\n"
	if actual := Text(input); actual != expected {
		t.Errorf("got %q, wanted %q", actual, expected)
	}
}

func TestTextRedactsOpenSSHAndUnterminatedPrivateKeyBlocks(t *testing.T) {
	openSSHInput := "-----BEGIN OPENSSH PRIVATE KEY-----\nFAKEFAKEFAKE\nFAKEFAKE\n-----END OPENSSH PRIVATE KEY-----\n"
	if actual := Text(openSSHInput); actual != "[redacted]\n" {
		t.Errorf("openssh block: got %q", actual)
	}
	truncatedInput := "cat id_fake\n-----BEGIN PRIVATE KEY-----\nFAKEFAKEFAKE\nFAKEtruncated"
	if actual := Text(truncatedInput); actual != "cat id_fake\n[redacted]" {
		t.Errorf("truncated block: got %q", actual)
	}
}

func TestTextIsIdempotent(t *testing.T) {
	for _, secretLine := range readTestdataLines(t, "secrets.txt") {
		redactedOnce := Text(secretLine)
		if redactedTwice := Text(redactedOnce); redactedTwice != redactedOnce {
			t.Errorf("second pass changed the text:\n once: %q\ntwice: %q", redactedOnce, redactedTwice)
		}
	}
}

func TestPathShortensPathsRelativeToRepositoryAndHome(t *testing.T) {
	testCases := []struct {
		name           string
		path           string
		repositoryRoot string
		homeDirectory  string
		expected       string
	}{
		{"file inside repository becomes relative", "/home/dev/work/app/internal/x/file.go", "/home/dev/work/app", "/home/dev", "internal/x/file.go"},
		{"repository root with trailing slash", "/home/dev/work/app/main.go", "/home/dev/work/app/", "/home/dev", "main.go"},
		{"repository root itself", "/home/dev/work/app", "/home/dev/work/app", "/home/dev", "."},
		{"sibling directory sharing a name prefix is not inside", "/home/dev/work/app-two/main.go", "/home/dev/work/app", "/home/dev", "~/…/main.go"},
		{"deep file under home outside repository", "/home/dev/notes/private/diary.txt", "/home/dev/work/app", "/home/dev", "~/…/diary.txt"},
		{"direct child of home", "/home/dev/.zshrc", "/home/dev/work/app", "/home/dev", "~/.zshrc"},
		{"home directory itself", "/home/dev", "", "/home/dev", "~"},
		{"empty repository root falls through to home", "/home/dev/work/app/main.go", "", "/home/dev", "~/…/main.go"},
		{"path outside both is unchanged", "/etc/hosts", "/home/dev/work/app", "/home/dev", "/etc/hosts"},
		{"relative path is unchanged", "internal/x/file.go", "/home/dev/work/app", "/home/dev", "internal/x/file.go"},
		{"empty path is unchanged", "", "/home/dev/work/app", "/home/dev", ""},
		{"all arguments empty", "", "", "", ""},
		{"empty roots leave absolute path unchanged", "/etc/hosts", "", "", "/etc/hosts"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			actual := Path(testCase.path, testCase.repositoryRoot, testCase.homeDirectory)
			if actual != testCase.expected {
				t.Errorf("Path(%q, %q, %q) = %q, wanted %q", testCase.path, testCase.repositoryRoot, testCase.homeDirectory, actual, testCase.expected)
			}
		})
	}
}

func buildTenKilobyteBenchmarkText(benchmark *testing.B) string {
	lines := append(readTestdataLines(benchmark, "harmless.txt"), readTestdataLines(benchmark, "secrets.txt")...)
	var builder strings.Builder
	for lineIndex := 0; builder.Len() < 10*1024; lineIndex++ {
		builder.WriteString(lines[lineIndex%len(lines)])
		builder.WriteByte('\n')
	}
	return builder.String()[:10*1024]
}

func BenchmarkTextOnTenKilobytes(benchmark *testing.B) {
	benchmarkText := buildTenKilobyteBenchmarkText(benchmark)
	benchmark.SetBytes(int64(len(benchmarkText)))
	benchmark.ResetTimer()
	for iteration := 0; iteration < benchmark.N; iteration++ {
		Text(benchmarkText)
	}
}
