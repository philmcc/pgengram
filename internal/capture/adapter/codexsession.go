package adapter

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

const (
	// codexSessionTailBytes is how much of the end of a Codex session file is
	// searched. The entry looked for was written moments before the hook ran.
	codexSessionTailBytes = 512 * 1024
	// codexSessionRetryDelay is waited once when the entry is not there yet.
	codexSessionRetryDelay = 40 * time.Millisecond
)

// codexLeadingExitCode matches the first line of an apply_patch response.
var codexLeadingExitCode = regexp.MustCompile(`^Exit code: (\d{1,3})\r?\n`)

// exitStatusFromCodexText reads an "Exit code: N" first line, or returns nil.
func exitStatusFromCodexText(responseText string) *int {
	match := codexLeadingExitCode.FindStringSubmatch(responseText)
	if match == nil {
		return nil
	}
	exitStatus, err := strconv.Atoi(match[1])
	if err != nil {
		return nil
	}
	return &exitStatus
}

// exitStatusFromCodexSession finds the exit status of one shell call in
// Codex's own session file. Codex gives a hook the command's output but not
// whether it failed (seen in codex-cli 0.180); the session file, which the
// payload names, has it under the same call id. Only that number is taken.
// Any problem means "unknown", which is nil, never an error: this file's
// format is Codex's own and may change.
func exitStatusFromCodexSession(sessionFilePath, toolUseID string) *int {
	if toolUseID == "" || !filepath.IsAbs(sessionFilePath) || filepath.Ext(sessionFilePath) != ".jsonl" {
		return nil
	}
	if exitStatus := searchCodexSessionTail(sessionFilePath, toolUseID); exitStatus != nil {
		return exitStatus
	}
	time.Sleep(codexSessionRetryDelay)
	return searchCodexSessionTail(sessionFilePath, toolUseID)
}

func searchCodexSessionTail(sessionFilePath, toolUseID string) *int {
	fileInfo, err := os.Stat(sessionFilePath)
	if err != nil || !fileInfo.Mode().IsRegular() {
		return nil
	}
	sessionFile, err := os.Open(sessionFilePath)
	if err != nil {
		return nil
	}
	defer sessionFile.Close()
	tailOffset := max(fileInfo.Size()-codexSessionTailBytes, 0)
	tail, err := io.ReadAll(io.NewSectionReader(sessionFile, tailOffset, codexSessionTailBytes))
	if err != nil {
		return nil
	}
	lines := bytes.Split(tail, []byte("\n"))
	for index := len(lines) - 1; index >= 0; index-- {
		if !bytes.Contains(lines[index], []byte(toolUseID)) {
			continue
		}
		var entry struct {
			Payload struct {
				Item struct {
					Type     string `json:"type"`
					ID       string `json:"id"`
					ExitCode *int   `json:"exit_code"`
				} `json:"item"`
			} `json:"payload"`
		}
		if json.Unmarshal(lines[index], &entry) == nil && entry.Payload.Item.Type == "CommandExecution" &&
			entry.Payload.Item.ID == toolUseID && entry.Payload.Item.ExitCode != nil {
			return entry.Payload.Item.ExitCode
		}
	}
	return nil
}
