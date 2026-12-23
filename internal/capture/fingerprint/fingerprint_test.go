package fingerprint

import (
	"regexp"
	"strings"
	"testing"

	"github.com/philmcc/pgengram/internal/capture"
)

var sixteenLowerCaseHexadecimalPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

func TestCommandReturnsSixteenLowerCaseHexadecimalCharacters(t *testing.T) {
	commandFingerprint := Command("go test ./...")
	if len(commandFingerprint) != capture.FingerprintHexadecimalCharacters || !sixteenLowerCaseHexadecimalPattern.MatchString(commandFingerprint) {
		t.Fatalf("fingerprint %q is not 16 lower case hexadecimal characters", commandFingerprint)
	}
}

func TestCommandReturnsEmptyFingerprintForEmptyOrWhitespaceCommand(t *testing.T) {
	for _, commandLine := range []string{"", " ", "\t\n  "} {
		if commandFingerprint := Command(commandLine); commandFingerprint != "" {
			t.Errorf("Command(%q) = %q, wanted empty", commandLine, commandFingerprint)
		}
	}
}

func TestCommandGroupsCommandsThatDifferOnlyInVolatileParts(t *testing.T) {
	testCases := []struct {
		name          string
		firstCommand  string
		secondCommand string
	}{
		{"different count number", "go test ./internal/x -run TestA -count=1", "go test ./internal/x -run TestA -count=3"},
		{"different double quoted argument", `pytest tests/test_a.py -k "one"`, `pytest tests/test_a.py -k "two"`},
		{"different single quoted argument", `psql -c 'select 1'`, `psql -c 'select count(*) from engram.session_event'`},
		{"double quoted string with escaped quote", `echo "say \"hello\" twice"`, `echo "plain"`},
		{"surrounding and repeated whitespace", "  go   test\t./...  ", "go test ./..."},
		{"different commit hashes", "git show 9fceb02d0ae598e95dc970b74767f19372d61af8", "git show 4b825dc"},
		{"different temporary paths under tmp", "cat /tmp/build-123/output.log", "cat /tmp/other/result.txt"},
		{"different temporary paths under private tmp", "cat /private/tmp/claude-501/a.txt", "cat /private/tmp/x/y/z.log"},
		{"different macos var folders paths", "ls /var/folders/ab/cdef123/T/go-build99", "ls /var/folders/zz/qqq/T/TestX1/001"},
		{"macos temporary directory outside var folders", "ls /Users/dev/Library/Caches/T/session-1/file", "ls /Volumes/data/T/other"},
		{"temporary path after an equals sign", "tool --out=/tmp/a/b.json", "tool --out=/tmp/c.json"},
		{"leading environment assignment is dropped", "FOO=bar go test ./...", "go test ./..."},
		{"several leading environment assignments are dropped", `CGO_ENABLED=0 NAME="two words" go build ./cmd/x`, "go build ./cmd/x"},
		{"different port numbers", "curl http://localhost:8080/health", "curl http://localhost:9090/health"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			firstFingerprint, secondFingerprint := Command(testCase.firstCommand), Command(testCase.secondCommand)
			if firstFingerprint == "" || firstFingerprint != secondFingerprint {
				t.Errorf("Command(%q) = %q but Command(%q) = %q; wanted the same non-empty fingerprint",
					testCase.firstCommand, firstFingerprint, testCase.secondCommand, secondFingerprint)
			}
		})
	}
}

func TestCommandSeparatesCommandsThatDoDifferentThings(t *testing.T) {
	testCases := []struct {
		name          string
		firstCommand  string
		secondCommand string
	}{
		{"different go subcommand", "go test ./...", "go vet ./..."},
		{"different package path", "go test ./internal/x", "go test ./internal/y"},
		{"different test name", "go test ./internal/x -run TestA", "go test ./internal/x -run TestB"},
		{"different program", "npm test", "pnpm test"},
		{"environment assignment is not the whole command", "FOO=bar", "go test ./..."},
		{"temporary path against ordinary path", "cat /tmp/a.txt", "cat /etc/hosts"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			firstFingerprint, secondFingerprint := Command(testCase.firstCommand), Command(testCase.secondCommand)
			if firstFingerprint == secondFingerprint {
				t.Errorf("Command(%q) and Command(%q) share fingerprint %q; wanted different fingerprints",
					testCase.firstCommand, testCase.secondCommand, firstFingerprint)
			}
		})
	}
}

const goTestFailureOutput = `=== RUN   TestParseConfiguration
    configuration_test.go:42: got 3 entries, wanted 4
--- FAIL: TestParseConfiguration (0.00s)
FAIL
FAIL	github.com/example/project/internal/configuration	0.214s
FAIL
`

const goTestFailureOutputSecondRun = `=== RUN   TestParseConfiguration
    configuration_test.go:57: got 9 entries, wanted 4
--- FAIL: TestParseConfiguration (1.37s)
FAIL
FAIL	github.com/example/project/internal/configuration	2.901s
FAIL
`

const goCompileErrorOutput = `# github.com/example/project/internal/store
internal/store/queue.go:88:14: undefined: batchSize
internal/store/queue.go:91:3: too many arguments in call to flush
FAIL	github.com/example/project/internal/store [build failed]
`

const goCompileErrorOutputSecondRun = `# github.com/example/project/internal/store
internal/store/queue.go:104:9: undefined: batchSize
FAIL	github.com/example/project/internal/store [build failed]
`

const pytestFailureOutput = `============================= test session starts ==============================
collected 3 items

tests/test_totals.py ..F                                                 [100%]

=================================== FAILURES ===================================
________________________________ test_last_day _________________________________

    def test_last_day():
>       assert compute_total(31) == 310
E       assert 300 == 310
E        +  where 300 = compute_total(31)

tests/test_totals.py:12: AssertionError
=========================== short test summary info ============================
FAILED tests/test_totals.py::test_last_day - assert 300 == 310
`

const pythonTracebackOutput = `starting import
Traceback (most recent call last):
  File "/tmp/run-8841/script.py", line 14, in <module>
    main()
  File "/tmp/run-8841/script.py", line 9, in main
    return load(path)
KeyError: 'missing_column'
cleanup finished
`

const pythonTracebackOutputSecondRun = `starting import
Traceback (most recent call last):
  File "/tmp/run-1207/script.py", line 22, in <module>
    main()
  File "/tmp/run-1207/script.py", line 17, in main
    return load(path)
KeyError: 'other_column'
`

const npmFailureOutput = `> example-app@1.4.2 build
> tsc --project tsconfig.json

npm ERR! code ELIFECYCLE
npm ERR! errno 2
npm ERR! example-app@1.4.2 build: tsc --project tsconfig.json
npm ERR! Exit status 2
`

const cargoFailureOutput = `   Compiling example-crate v0.3.1 (/Users/dev/example-crate)
error[E0308]: mismatched types
  --> src/main.rs:17:24
   |
17 |     let total: u32 = "seven";
   |                ---   ^^^^^^^ expected u32, found &str
error: could not compile example-crate (bin "example-crate") due to 1 previous error
`

const makeFailureOutput = `cc -o build/tool main.o util.o
ld: symbol(s) not found for architecture arm64
make: *** [build/tool] Error 1
`

func TestErrorPicksTheFirstErrorLikeLine(t *testing.T) {
	testCases := []struct {
		name              string
		output            string
		expectedErrorLine string
	}{
		{"go test failure", goTestFailureOutput, "--- FAIL: TestParseConfiguration (0.00s)"},
		{"go compile error", goCompileErrorOutput, "internal/store/queue.go:88:14: undefined: batchSize"},
		{"pytest assertion", pytestFailureOutput, "E       assert 300 == 310"},
		{"python traceback uses the exception line", pythonTracebackOutput, "KeyError: 'missing_column'"},
		{"npm failure", npmFailureOutput, "npm ERR! code ELIFECYCLE"},
		{"cargo failure", cargoFailureOutput, "error[E0308]: mismatched types"},
		{"make failure falls back to the last non-empty line", makeFailureOutput, "make: *** [build/tool] Error 1"},
		{"line starting with Error", "running\nError: connection refused\nmore", "Error: connection refused"},
		{"line starting with lower case error", "running\nerror: unknown flag --frobnicate\n", "error: unknown flag --frobnicate"},
		{"line starting with upper case ERROR", "INFO ok\nERROR database is locked\n", "ERROR database is locked"},
		{"line starting with fatal", "fatal: not a git repository (or any of the parent directories): .git\n", "fatal: not a git repository (or any of the parent directories): .git"},
		{"line starting with panic", "goroutine 1 [running]:\npanic: runtime error: index out of range [5] with length 3\n", "panic: runtime error: index out of range [5] with length 3"},
		{"compiler style error in the middle of a line", "building\nmain.c:10:5: error: expected ';' after expression\n1 error generated.\n", "main.c:10:5: error: expected ';' after expression"},
		{"typescript style error", "checking\nsrc/app.ts(14,7): error TS2322: Type 'string' is not assignable to type 'number'.\n", "src/app.ts(14,7): error TS2322: Type 'string' is not assignable to type 'number'."},
		{"node style error in the middle of a line", "starting\nUncaught Error: boom happened\n", "Uncaught Error: boom happened"},
		{"java exception", "starting\njava.lang.IllegalStateException: queue closed\n\tat Example.main(Example.java:7)\n", "java.lang.IllegalStateException: queue closed"},
		{"earlier error-like line wins over later one", "error: first problem\npanic: second problem\n", "error: first problem"},
		{"compiler warning is not an error", "main.c:3:9: warning: unused variable 'count'\nmain.c:10:5: error: expected ';'\n", "main.c:10:5: error: expected ';'"},
		{"nothing error-like uses the last non-empty line", "step one\nstep two\n\n   \n", "step two"},
		{"traceback without an exception line keeps the traceback line", "Traceback (most recent call last):\n  File \"a.py\", line 1, in <module>\n", "Traceback (most recent call last):"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			errorFingerprint, errorLine := Error(testCase.output)
			if errorLine != testCase.expectedErrorLine {
				t.Errorf("error line\n   got: %q\nwanted: %q", errorLine, testCase.expectedErrorLine)
			}
			if !sixteenLowerCaseHexadecimalPattern.MatchString(errorFingerprint) {
				t.Errorf("fingerprint %q is not 16 lower case hexadecimal characters", errorFingerprint)
			}
		})
	}
}

func TestErrorReturnsEmptyResultsForEmptyOrWhitespaceOutput(t *testing.T) {
	for _, output := range []string{"", "\n", "  \n\t\n"} {
		errorFingerprint, errorLine := Error(output)
		if errorFingerprint != "" || errorLine != "" {
			t.Errorf("Error(%q) = %q, %q; wanted two empty strings", output, errorFingerprint, errorLine)
		}
	}
}

func TestErrorGroupsTheSameFailureAcrossRuns(t *testing.T) {
	testCases := []struct {
		name         string
		firstOutput  string
		secondOutput string
	}{
		{"go test failure with different durations", goTestFailureOutput, goTestFailureOutputSecondRun},
		{"go compile error on different line numbers", goCompileErrorOutput, goCompileErrorOutputSecondRun},
		{"python traceback with different quoted detail and temporary paths", pythonTracebackOutput, pythonTracebackOutputSecondRun},
		{"error in different temporary directories", "Error: cannot open /tmp/job-17/input.csv\n", "Error: cannot open /var/folders/qx/abc123/T/job-99/input.csv\n"},
		{"error naming different commit hashes", "fatal: bad object 9fceb02d0ae598e95dc970b74767f19372d61af8\n", "fatal: bad object 4b825dc642cb6eb9a060e54bf8d69288fbee4904\n"},
		{"panic with different addresses", "panic: invalid memory address at 0xc000123456\n", "panic: invalid memory address at 0xc000abcdef\n"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			firstFingerprint, _ := Error(testCase.firstOutput)
			secondFingerprint, _ := Error(testCase.secondOutput)
			if firstFingerprint == "" || firstFingerprint != secondFingerprint {
				t.Errorf("fingerprints %q and %q differ; wanted the same non-empty fingerprint", firstFingerprint, secondFingerprint)
			}
		})
	}
}

func TestErrorSeparatesDifferentFailures(t *testing.T) {
	outputs := map[string]string{
		"go test failure":  goTestFailureOutput,
		"go compile error": goCompileErrorOutput,
		"pytest":           pytestFailureOutput,
		"python traceback": pythonTracebackOutput,
		"npm":              npmFailureOutput,
		"cargo":            cargoFailureOutput,
		"make":             makeFailureOutput,
		"other go test":    strings.ReplaceAll(goTestFailureOutput, "TestParseConfiguration", "TestWriteConfiguration"),
	}
	outputNameByFingerprint := map[string]string{}
	for outputName, output := range outputs {
		errorFingerprint, _ := Error(output)
		if otherOutputName, alreadySeen := outputNameByFingerprint[errorFingerprint]; alreadySeen {
			t.Errorf("%q and %q share fingerprint %q", outputName, otherOutputName, errorFingerprint)
		}
		outputNameByFingerprint[errorFingerprint] = outputName
	}
}

func TestErrorTrimsTheErrorLineToThreeHundredCharacters(t *testing.T) {
	longLine := "Error: " + strings.Repeat("é", 500)
	_, errorLine := Error(longLine + "\n")
	if characterCount := len([]rune(errorLine)); characterCount != 300 {
		t.Fatalf("error line has %d characters, wanted 300", characterCount)
	}
	if !strings.HasPrefix(longLine, errorLine) {
		t.Fatalf("error line is not a prefix of the original line")
	}
}
