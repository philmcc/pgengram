// Package agentinstall wires pgengram into coding agents at user level by
// editing each agent's own settings files.
//
// For every supported agent it manages three parts: hooks (or, for OpenCode, a
// plugin file) that run `pgengram record` on every event and `pgengram brief`
// at session start; the registration of the stdio MCP server
// `pgengram mcp --stdio --auto --agent <kind>`; and a short marked block in the
// agent's global instruction file.
//
// Nothing is written while planning. PlanInstall and PlanUninstall return a
// Plan listing every file whose content would change, RenderPlan shows it to
// the owner, and Apply writes it: each existing file is first copied to a
// backup beside it, and Apply refuses when a file changed since it was
// planned. Everything pgengram adds is marked, so a second install changes
// nothing and uninstall removes exactly what install added.
//
// Example:
//
//	options := agentinstall.Options{HomeDirectory: home, ExecutablePath: "/usr/local/bin/pgengram"}
//	plan, err := agentinstall.PlanInstall("claude-code", options)
//	if err != nil { return err }
//	fmt.Print(agentinstall.RenderPlan(plan))
//	backupPaths, err := agentinstall.Apply(plan, options)
package agentinstall

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Purposes a FileChange can have.
const (
	PurposeHooks        = "hooks"
	PurposeMCPServer    = "mcp server"
	PurposeInstructions = "instructions"
	PurposePlugin       = "plugin"
)

// Options says where to install and which pgengram binary the agent should run.
type Options struct {
	// HomeDirectory is the user's home directory; every path is derived from
	// it. Tests pass a temporary directory.
	HomeDirectory string
	// ExecutablePath is the absolute path of the pgengram binary written into
	// hook commands and the MCP server registration.
	ExecutablePath string
	// Now supplies the time used in backup file names; time.Now when nil.
	Now func() time.Time
}

// FileChange is one file whose content a plan would change.
type FileChange struct {
	// Path is the absolute path of the file.
	Path string
	// Purpose is one of the Purpose constants.
	Purpose string
	// Exists reports whether the file existed when the plan was made.
	Exists bool
	// Before is the content when the plan was made; nil when it did not exist.
	Before []byte
	// After is the content to write. Nil means the file will be removed
	// (uninstalling a file that holds nothing but what pgengram added).
	After []byte
	// Description is one human sentence saying what changes.
	Description string
}

// Plan is everything an install or uninstall would do for one agent.
type Plan struct {
	// AgentKind is the agent the plan is for.
	AgentKind string
	// Changes lists only the files whose content would actually change.
	Changes []FileChange
	// ManualSteps are things the owner must do themselves.
	ManualSteps []string
	// Notes are things the owner should know but need not act on.
	Notes []string
}

// Status says which parts of pgengram are installed for one agent.
type Status struct {
	// AgentKind is the agent that was inspected.
	AgentKind string
	// HooksInstalled reports that pgengram hooks (or the OpenCode plugin) are present.
	HooksInstalled bool
	// MCPInstalled reports that the pgengram MCP server is registered.
	MCPInstalled bool
	// InstructionsInstalled reports that the instruction block is present, or
	// that this agent is meant to do without one.
	InstructionsInstalled bool
	// Problems lists what is wrong with the parts that are present, each with
	// the command that repairs it.
	Problems []string
}

// fileEdit is what one managed file's install or uninstall function decided.
type fileEdit struct {
	// after is the new content; ignored when unchanged or removeFile is set.
	after []byte
	// unchanged means the file already is as it should be.
	unchanged bool
	// removeFile means the file should be deleted.
	removeFile  bool
	description string
	notes       []string
}

// partStatus is what one managed file's inspect function found.
type partStatus struct {
	installed bool
	problems  []string
}

// managedFile is one file pgengram edits for an agent.
type managedFile struct {
	path      string
	purpose   string
	install   func(before []byte, exists bool) (fileEdit, error)
	uninstall func(before []byte, exists bool) (fileEdit, error)
	inspect   func(before []byte, exists bool) partStatus
}

// agentDefinition describes how pgengram is installed into one agent.
type agentDefinition struct {
	agentKind string
	// detectionDirectories are relative to the home directory; the agent is
	// detected when any of them exists.
	detectionDirectories []string
	managedFiles         func(options Options) []managedFile
	installManualSteps   []string
	installNotes         []string
}

// SupportedAgents returns the agent kinds this package can install into, sorted.
func SupportedAgents() []string {
	var agentKinds []string
	for _, definition := range agentDefinitions() {
		agentKinds = append(agentKinds, definition.agentKind)
	}
	sort.Strings(agentKinds)
	return agentKinds
}

// Detect returns, sorted, the supported agents whose configuration directory
// exists under options.HomeDirectory. It only reads.
func Detect(options Options) []string {
	detectedAgentKinds := []string{}
	for _, definition := range agentDefinitions() {
		for _, relativeDirectory := range definition.detectionDirectories {
			directoryInfo, err := os.Stat(filepath.Join(options.HomeDirectory, relativeDirectory))
			if err == nil && directoryInfo.IsDir() {
				detectedAgentKinds = append(detectedAgentKinds, definition.agentKind)
				break
			}
		}
	}
	sort.Strings(detectedAgentKinds)
	return detectedAgentKinds
}

// PlanInstall works out what installing pgengram into the agent would change.
// It only reads. The plan has no Changes when pgengram is already installed
// with the same executable path. It returns an error, and no plan, when a
// settings file cannot be edited safely; the error says what to add by hand.
func PlanInstall(agentKind string, options Options) (*Plan, error) {
	return buildPlan(agentKind, options, false)
}

// PlanUninstall works out what removing pgengram from the agent would change:
// exactly the entries, blocks and files install added. It only reads.
func PlanUninstall(agentKind string, options Options) (*Plan, error) {
	return buildPlan(agentKind, options, true)
}

func buildPlan(agentKind string, options Options, uninstalling bool) (*Plan, error) {
	definition, err := lookUpAgentDefinition(agentKind, options)
	if err != nil {
		return nil, err
	}
	plan := &Plan{AgentKind: agentKind}
	if !uninstalling {
		plan.ManualSteps = append(plan.ManualSteps, definition.installManualSteps...)
		plan.Notes = append(plan.Notes, definition.installNotes...)
	}
	for _, file := range definition.managedFiles(options) {
		before, exists, err := readFileIfExists(file.path)
		if err != nil {
			return nil, err
		}
		editFunction := file.install
		if uninstalling {
			editFunction = file.uninstall
		}
		edit, err := editFunction(before, exists)
		if err != nil {
			return nil, fmt.Errorf("pgengram cannot safely edit %s (%s for %s): %w", file.path, file.purpose, agentKind, err)
		}
		plan.Notes = append(plan.Notes, edit.notes...)
		change := FileChange{Path: file.path, Purpose: file.purpose, Exists: exists, Before: before, Description: edit.description}
		switch {
		case edit.unchanged:
			continue
		case edit.removeFile:
			if !exists {
				continue
			}
		default:
			if exists && bytes.Equal(before, edit.after) {
				continue
			}
			change.After = edit.after
			if change.After == nil {
				change.After = []byte{}
			}
		}
		plan.Changes = append(plan.Changes, change)
	}
	return plan, nil
}

// Inspect reports which of the three parts are installed for the agent and
// what is wrong with them: hooks that run a different executable than
// options.ExecutablePath, missing hook events, an out-of-date MCP registration
// or instruction block, or a settings file that cannot be read. It only reads.
func Inspect(agentKind string, options Options) (*Status, error) {
	definition, err := lookUpAgentDefinition(agentKind, options)
	if err != nil {
		return nil, err
	}
	status := &Status{AgentKind: agentKind, InstructionsInstalled: true}
	for _, file := range definition.managedFiles(options) {
		before, exists, err := readFileIfExists(file.path)
		if err != nil {
			return nil, err
		}
		part := file.inspect(before, exists)
		switch file.purpose {
		case PurposeHooks, PurposePlugin:
			status.HooksInstalled = part.installed
		case PurposeMCPServer:
			status.MCPInstalled = part.installed
		case PurposeInstructions:
			status.InstructionsInstalled = part.installed
		}
		for _, problem := range part.problems {
			status.Problems = append(status.Problems, fmt.Sprintf("%s (%s): %s", file.path, file.purpose, problem))
		}
	}
	return status, nil
}

func lookUpAgentDefinition(agentKind string, options Options) (*agentDefinition, error) {
	if options.HomeDirectory == "" || !filepath.IsAbs(options.HomeDirectory) {
		return nil, fmt.Errorf("agentinstall: the home directory must be an absolute path, got %q", options.HomeDirectory)
	}
	if !filepath.IsAbs(options.ExecutablePath) {
		return nil, fmt.Errorf("agentinstall: the pgengram executable path must be absolute, got %q", options.ExecutablePath)
	}
	if strings.ContainsAny(options.ExecutablePath, "\n\r\x00") {
		return nil, fmt.Errorf("agentinstall: the pgengram executable path must not contain line breaks, got %q", options.ExecutablePath)
	}
	for _, definition := range agentDefinitions() {
		if definition.agentKind == agentKind {
			return &definition, nil
		}
	}
	return nil, fmt.Errorf("agentinstall: unknown agent %q; supported agents are %s", agentKind, strings.Join(SupportedAgents(), ", "))
}

// readFileIfExists returns the file's content and whether it exists. A
// missing file or missing parent directory is not an error.
func readFileIfExists(path string) (content []byte, exists bool, err error) {
	content, err = os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("agentinstall: reading %s: %w", path, err)
	}
	if content == nil {
		content = []byte{}
	}
	return content, true, nil
}

func (options Options) currentTime() time.Time {
	if options.Now != nil {
		return options.Now()
	}
	return time.Now()
}
