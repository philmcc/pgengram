package agentinstall

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// planOpenCodeConfiguration writes content as opencode.jsonc and returns the
// options and the file's path.
func writeOpenCodeConfiguration(t *testing.T, content string) (Options, string) {
	t.Helper()
	options := newTestOptions(t)
	path := filepath.Join(options.HomeDirectory, ".config/opencode/opencode.jsonc")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return options, path
}

func TestPlanInstall_OpenCodeKeepsCommentsAndTrailingCommasAndUninstallRestoresTheOriginalBytes(t *testing.T) {
	for name, original := range map[string]string{
		"trailing comma":              "{\n  \"$schema\": \"https://opencode.ai/config.json\",\n}\n",
		"trailing comma on one line":  "{\"theme\": \"dark\",}",
		"line comment after value":    "{\n  // my theme\n  \"theme\": \"dark\" // keep this\n}\n",
		"comment after comma":         "{\n  \"theme\": \"dark\", // keep // this\n}\n",
		"block comments":              "/* top */\n{\n\t\"theme\": /* odd */ \"dark\" /* two\n\tlines */,\n\t/* end */\n}\n// after\n",
		"comment marks in a string":   "{\n  \"url\": \"https://example.test/*x*/,}\", // real\n}\n",
		"windows line endings":        "{\r\n  \"theme\": \"dark\", // keep\r\n}\r\n",
		"other servers, commented":    "{\n  \"mcp\": {\n    \"servers\": {\n      // mine\n      \"other\": {\"type\": \"local\", \"command\": [\"npx\",]}, // yes\n    },\n  },\n  \"theme\": \"dark\"\n}\n",
		"legacy servers, commented":   "{\n  \"mcp\": {\n    \"other\": {\"type\": \"local\"} // mine\n  }\n}\n",
		"spaces at the end of a line": "{\n  \"theme\": \"dark\",   \n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			options, path := writeOpenCodeConfiguration(t, original)
			mustApply(t, mustPlanInstall(t, "opencode", options), options)
			installed := string(mustReadFile(t, path))
			if status, err := Inspect("opencode", options); err != nil || !status.MCPInstalled || len(status.Problems) != 0 {
				t.Fatalf("Inspect = %+v %v\n%s", status, err, installed)
			}
			for _, comment := range []string{"// my theme", "// keep this", "// keep // this", "/* odd */", "/* end */", "// after", "// mine", "// yes"} {
				if strings.Contains(original, comment) && !strings.Contains(installed, comment) {
					t.Errorf("lost the comment %q:\n%s", comment, installed)
				}
			}
			if again := mustPlanInstall(t, "opencode", options); len(again.Changes) != 0 {
				t.Errorf("a second install would change %d file(s)", len(again.Changes))
			}
			mustApply(t, mustPlanUninstall(t, "opencode", options), options)
			if restored := string(mustReadFile(t, path)); restored != original {
				t.Errorf("not restored:\n%q\n%q", restored, original)
			}
		})
	}
}

func TestPlanInstall_OpenCodeWithOnlyACommentKeepsTheFileOnUninstall(t *testing.T) {
	options, path := writeOpenCodeConfiguration(t, "{\n  // nothing yet\n}\n")
	mustApply(t, mustPlanInstall(t, "opencode", options), options)
	mustApply(t, mustPlanUninstall(t, "opencode", options), options)
	if restored := string(mustReadFile(t, path)); !strings.Contains(restored, "// nothing yet") {
		t.Errorf("the comment is gone: %q", restored)
	}
}

func TestPlanInstall_OpenCodeUpdatesItsEntryInACommentedFileWhenTheExecutableMoves(t *testing.T) {
	options, path := writeOpenCodeConfiguration(t, "{\n  // mine\n  \"theme\": \"dark\", // keep\n}\n")
	mustApply(t, mustPlanInstall(t, "opencode", options), options)
	options.ExecutablePath = "/elsewhere/pgengram"
	mustApply(t, mustPlanInstall(t, "opencode", options), options)
	updated := string(mustReadFile(t, path))
	if strings.Contains(updated, testExecutablePath) || strings.Count(updated, "/elsewhere/pgengram") != 1 ||
		!strings.Contains(updated, "// mine") || !strings.Contains(updated, "// keep") {
		t.Errorf("updated:\n%s", updated)
	}
}

func TestPlanInstall_OpenCodeStillRefusesBrokenSyntax(t *testing.T) {
	for _, broken := range []string{"{,}", "{\"a\": 1,,}", "{\"a\": 1 /* open\n}", "{\"a\" 1}", "{\"a\": 1} /", "{\"a\": \"x}"} {
		options, _ := writeOpenCodeConfiguration(t, broken)
		if plan, err := PlanInstall("opencode", options); err == nil {
			t.Errorf("%q was accepted: %v", broken, plan)
		}
	}
}

func FuzzCommentedJSONAddThenRemoveAMemberKeepsEverythingElse(f *testing.F) {
	for _, seed := range []string{"{}", "{\"a\": 1,}", "{ // c\n}", "{\"a\": [1,], /* x */ \"b\": {},\n}", "{\"a\": \"//\\\"\" // c\r\n}"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, content string) {
		file, err := parseCommentedJSON([]byte(content))
		if err != nil || file.document.root.member(mcpServerName) != nil {
			return
		}
		before := file.document.root.canonicalText()
		wanted, _ := parseCommentedJSON([]byte(content))
		wanted.document.root.setMember(mcpServerName, newJSONLiteral("true"))
		added, err := file.edited(wanted.document.root)
		if err != nil {
			return // refused, which is safe
		}
		again, err := parseCommentedJSON(added)
		if err != nil {
			t.Fatalf("%q became unreadable: %q", content, added)
		}
		wanted, _ = parseCommentedJSON(added)
		wanted.document.root.removeMember(mcpServerName)
		removed, err := again.edited(wanted.document.root)
		if err != nil {
			return
		}
		if last, err := parseCommentedJSON(removed); err != nil || last.document.root.canonicalText() != before {
			t.Fatalf("%q changed to %q", content, removed)
		}
	})
}
