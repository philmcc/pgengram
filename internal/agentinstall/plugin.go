package agentinstall

import (
	_ "embed"
	"errors"
	"fmt"
	"strings"
)

// openCodePluginSourceTemplate is the OpenCode plugin. The placeholder
// openCodePluginExecutablePlaceholder is replaced with the pgengram path.
//
//go:embed opencode_plugin.ts
var openCodePluginSourceTemplate string

const (
	// openCodePluginMarkerPrefix starts line 1 of the plugin file and marks
	// the whole file as pgengram's.
	openCodePluginMarkerPrefix          = "// pgengram:managed"
	openCodePluginExecutablePlaceholder = `"__PGENGRAM_EXECUTABLE_PATH__"`
)

// renderOpenCodePluginSource returns the plugin source with the executable
// path filled in as a string literal.
func renderOpenCodePluginSource(executablePath string) string {
	return strings.ReplaceAll(openCodePluginSourceTemplate, openCodePluginExecutablePlaceholder, encodeJSONString(executablePath))
}

// openCodePluginFile returns the managed plugin file. The whole file is
// pgengram's: install writes it, uninstall deletes it, and a file at that
// path without the marker on line 1 is never touched.
func openCodePluginFile(path, executablePath string) managedFile {
	wantedSource := renderOpenCodePluginSource(executablePath)
	isOurs := func(content []byte) bool { return strings.HasPrefix(string(content), openCodePluginMarkerPrefix) }
	return managedFile{
		path:    path,
		purpose: PurposePlugin,
		install: func(before []byte, exists bool) (fileEdit, error) {
			if exists && !isOurs(before) {
				return fileEdit{}, errors.New("a file is already there and it was not written by pgengram (line 1 does not start with `" +
					openCodePluginMarkerPrefix + "`); move it away, then run the install again")
			}
			return fileEdit{after: []byte(wantedSource), description: "install the plugin that forwards OpenCode events to pgengram record and adds the pgengram briefing to new sessions"}, nil
		},
		uninstall: func(before []byte, exists bool) (fileEdit, error) {
			if !exists || !isOurs(before) {
				return fileEdit{unchanged: true}, nil
			}
			return fileEdit{removeFile: true, description: "remove the pgengram plugin file"}, nil
		},
		inspect: func(before []byte, exists bool) partStatus {
			if !exists {
				return partStatus{}
			}
			if !isOurs(before) {
				return partStatus{problems: []string{"a file is there but it was not written by pgengram; move it away, then run `pgengram install opencode`"}}
			}
			status := partStatus{installed: true}
			if string(before) != wantedSource {
				status.problems = append(status.problems, fmt.Sprintf(
					"the plugin differs from what this pgengram would write (expected executable %s; it may point at a different pgengram executable or come from an older version); run `pgengram install opencode` to repair it",
					executablePath))
			}
			return status
		},
	}
}
