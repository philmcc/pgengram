package agentinstall

import (
	"os"
	"path/filepath"
)

// The agent kinds, as passed to `--agent`.
const (
	agentKindAntigravity = "antigravity"
	agentKindClaudeCode  = "claude-code"
	agentKindCodex       = "codex"
	agentKindOpenCode    = "opencode"
	agentKindGrok        = "grok"
)

// antigravityHooksEntryName is the named entry pgengram owns in Antigravity's hooks.json.
const antigravityHooksEntryName = "pgengram"

var (
	// Claude Code hook events recorded (https://code.claude.com/docs/en/hooks).
	claudeCodeRecordedEventNames = []string{"SessionStart", "UserPromptSubmit", "PostToolUse", "PostToolUseFailure", "Stop", "PreCompact", "SubagentStart", "SubagentStop", "SessionEnd"}
	// Codex hook events recorded (https://learn.chatgpt.com/docs/hooks).
	codexRecordedEventNames = []string{"SessionStart", "UserPromptSubmit", "PostToolUse", "Stop", "PreCompact", "SubagentStart", "SubagentStop", "SessionEnd"}
	// Antigravity's hooks.json has no prompt event; PreInvocation, which runs
	// before each model call, names the prompt (https://antigravity.google/docs/hooks).
	antigravityRecordedEventNames = []string{"SessionStart", "PreInvocation", "PostToolUse", "Stop"}
)

func agentDefinitions() []agentDefinition {
	return []agentDefinition{
		{
			agentKind:            agentKindClaudeCode,
			detectionDirectories: []string{".claude"},
			managedFiles: func(options Options) []managedFile {
				return []managedFile{
					standardHooksFile(filepath.Join(options.HomeDirectory, ".claude", "settings.json"), agentKindClaudeCode,
						withNotices(buildHookEvents(options.ExecutablePath, agentKindClaudeCode, claudeCodeRecordedEventNames, true),
							options.ExecutablePath, agentKindClaudeCode, "Edit|Write|MultiEdit|NotebookEdit")),
					jsonMCPServerFile(filepath.Join(options.HomeDirectory, ".claude.json"), agentKindClaudeCode, []string{"mcpServers"}, newJSONObject(
						newJSONMember("type", newJSONString("stdio")),
						newJSONMember("command", newJSONString(options.ExecutablePath)),
						newJSONMember("args", newJSONStringArray(mcpServerArguments(agentKindClaudeCode)...)),
					)),
					instructionsFile(filepath.Join(options.HomeDirectory, ".claude", "CLAUDE.md"), agentKindClaudeCode),
				}
			},
			installNotes: []string{
				"Claude Code sessions that are already running pick up the MCP server after a restart.",
				"Tool events are recorded in the background (\"async\": true) so Claude Code never waits for them; prompts, turn ends, session start and end and the briefing run in the foreground with a short timeout, which keeps them in order.",
			},
		},
		{
			agentKind:            agentKindCodex,
			detectionDirectories: []string{".codex"},
			managedFiles: func(options Options) []managedFile {
				return []managedFile{
					standardHooksFile(filepath.Join(options.HomeDirectory, ".codex", "hooks.json"), agentKindCodex,
						withNotices(buildHookEvents(options.ExecutablePath, agentKindCodex, codexRecordedEventNames, false),
							options.ExecutablePath, agentKindCodex, "apply_patch|Edit|Write")),
					codexMCPServerFile(filepath.Join(options.HomeDirectory, ".codex", "config.toml"), options.ExecutablePath),
					instructionsFile(filepath.Join(options.HomeDirectory, ".codex", "AGENTS.md"), agentKindCodex),
				}
			},
			installManualSteps: []string{
				"Codex skips new or changed hooks until you trust them: start Codex, run /hooks, and review and approve the pgengram hooks. " +
					"Do this again after any pgengram update or reinstall that changes the hooks (Codex shows a startup warning when a review is needed).",
			},
			installNotes: []string{
				"If hooks are switched off in ~/.codex/config.toml ([features] hooks = false), switch them back on or nothing is recorded.",
			},
		},
		{
			agentKind:            agentKindAntigravity,
			detectionDirectories: []string{filepath.Join(".gemini", "config"), filepath.Join(".gemini", "antigravity"), filepath.Join(".gemini", "antigravity-cli")},
			managedFiles: func(options Options) []managedFile {
				return []managedFile{
					antigravityHooksFile(filepath.Join(options.HomeDirectory, ".gemini", "config", "hooks.json"),
						withNotices(buildHookEvents(options.ExecutablePath, agentKindAntigravity, antigravityRecordedEventNames, false),
							options.ExecutablePath, agentKindAntigravity, "write_file|edit_file|write_to_file|replace_file_content|multi_replace_file_content")),
					jsonMCPServerFile(filepath.Join(options.HomeDirectory, ".gemini", "config", "mcp_config.json"), agentKindAntigravity, []string{"mcpServers"}, newJSONObject(
						newJSONMember("command", newJSONString(options.ExecutablePath)),
						newJSONMember("args", newJSONStringArray(mcpServerArguments(agentKindAntigravity)...)),
					)),
					instructionsFile(filepath.Join(options.HomeDirectory, ".gemini", "AGENTS.md"), agentKindAntigravity),
				}
			},
			installNotes: []string{
				"Restart Antigravity (app and CLI) so it loads the hooks and the MCP server.",
			},
		},
		{
			agentKind:            agentKindOpenCode,
			detectionDirectories: []string{filepath.Join(".config", "opencode")},
			managedFiles: func(options Options) []managedFile {
				configurationDirectory := filepath.Join(options.HomeDirectory, ".config", "opencode")
				return []managedFile{
					openCodePluginFile(filepath.Join(configurationDirectory, "plugins", "pgengram.ts"), options.ExecutablePath),
					openCodeMCPServerFile(openCodeConfigurationFilePath(configurationDirectory), options.ExecutablePath),
					openCodeInstructionsFile(filepath.Join(configurationDirectory, "AGENTS.md"), filepath.Join(options.HomeDirectory, ".claude", "CLAUDE.md")),
				}
			},
			installNotes: []string{
				"OpenCode has no shell hooks, so pgengram installs a plugin file; restart OpenCode so it loads the plugin and the MCP server.",
				"The plugin adds the pgengram briefing to a session with its first prompt, through OpenCode's session instructions (OpenCode 2). On OpenCode 1 the briefing is skipped; events are still recorded.",
			},
		},
		{
			agentKind: agentKindGrok,
			// Not .cursor, which Cursor itself creates too.
			detectionDirectories: []string{".grok"},
			managedFiles: func(options Options) []managedFile {
				configurationDirectory := filepath.Join(options.HomeDirectory, ".cursor")
				return []managedFile{
					grokHooksFile(filepath.Join(configurationDirectory, "hooks.json"), grokHookEvents(options.ExecutablePath)),
					jsonMCPServerFile(filepath.Join(configurationDirectory, "mcp.json"), agentKindGrok, []string{"mcpServers"}, newJSONObject(
						newJSONMember("type", newJSONString("stdio")),
						newJSONMember("command", newJSONString(options.ExecutablePath)),
						newJSONMember("args", newJSONStringArray(mcpServerArguments(agentKindGrok)...)),
					)),
				}
			},
			installNotes: []string{
				"Grok Build keeps its settings in ~/.cursor. If Cursor itself is installed too, it reads the same files, so its sessions are recorded as Grok Build's.",
				"Grok Build has no global instruction file, so none is changed; the briefing and the MCP server tell the agent about pgengram.",
				"Restart Grok Build so it loads the hooks and the MCP server.",
			},
		},
	}
}

// --- Antigravity hooks.json -------------------------------------------------
//
//	{"<entry name>": {"SessionStart": [ <handler>, ... ],
//	                  "PostToolUse":  [ {"matcher": "...", "hooks": [ <handler>, ... ]} ]}}
//
// Tool events take matcher groups; every other event takes a flat handler list.

// antigravityHooksEntryNode builds the named entry pgengram owns.
func antigravityHooksEntryNode(wantedEvents []hookEvent) *jsonNode {
	entryNode := newJSONObject()
	for _, wantedEvent := range wantedEvents {
		handlersArray := newJSONArray()
		for _, handler := range wantedEvent.handlers {
			handlersArray.elements = append(handlersArray.elements, handler.handlerNode())
		}
		eventNode := handlersArray
		if wantedEvent.eventName == "PreToolUse" || wantedEvent.eventName == "PostToolUse" {
			matcher := ".*"
			if wantedEvent.handlers[0].matcher != "" {
				matcher = wantedEvent.handlers[0].matcher
			}
			eventNode = newJSONArray(newJSONObject(
				newJSONMember("matcher", newJSONString(matcher)),
				newJSONMember("hooks", handlersArray),
			))
		}
		entryNode.members = append(entryNode.members, newJSONMember(wantedEvent.eventName, eventNode))
	}
	return entryNode
}

// antigravityHooksFile returns the managed Antigravity hooks file, in which
// pgengram owns the whole named entry "pgengram".
func antigravityHooksFile(path string, wantedEvents []hookEvent) managedFile {
	return jsonManagedFile(jsonManagedFileSpecification{
		path:    path,
		purpose: PurposeHooks,
		installInto: func(root *jsonNode) (string, []string, error) {
			description := "add the hook entry \"pgengram\" that runs pgengram record on session start, with each prompt, after each tool call and at each stop, brief at session start, and notice with each prompt and before each edit"
			return description, nil, setMemberAtPath(root, nil, antigravityHooksEntryName, antigravityHooksEntryNode(wantedEvents))
		},
		uninstallFrom: func(root *jsonNode) string {
			root.removeMember(antigravityHooksEntryName)
			return "remove the hook entry \"pgengram\""
		},
		inspect: func(root *jsonNode) partStatus {
			return inspectHookCommands(wantedEvents, managedCommandsByEventName(root.member(antigravityHooksEntryName)), agentKindAntigravity)
		},
	})
}

// --- OpenCode opencode.json -------------------------------------------------

// openCodeConfigurationFilePath returns opencode.json, or opencode.jsonc when
// that is the only one of the two that exists.
func openCodeConfigurationFilePath(configurationDirectory string) string {
	jsonPath := filepath.Join(configurationDirectory, "opencode.json")
	jsoncPath := filepath.Join(configurationDirectory, "opencode.jsonc")
	if _, err := os.Stat(jsonPath); err == nil {
		return jsonPath
	}
	if _, err := os.Stat(jsoncPath); err == nil {
		return jsoncPath
	}
	return jsonPath
}

// openCodeUsesLegacyMCPLayout reports whether the configuration lists servers
// directly under "mcp" (the layout before "mcp.servers"): there is an "mcp"
// object without "servers" that already holds a server definition.
func openCodeUsesLegacyMCPLayout(root *jsonNode) bool {
	mcpObject := root.member("mcp")
	if !mcpObject.isObject() || mcpObject.member("servers") != nil {
		return false
	}
	for _, member := range mcpObject.members {
		if member.name != mcpServerName && member.value.member("type") != nil {
			return true
		}
	}
	return false
}

// openCodeMCPServerFile returns the managed OpenCode configuration file. The
// server is registered under "mcp.servers" as the current documentation says
// (https://opencode.ai/docs/mcp-servers/), or directly under "mcp" when the
// file already uses that older layout.
func openCodeMCPServerFile(path, executablePath string) managedFile {
	serverNode := newJSONObject(
		newJSONMember("type", newJSONString("local")),
		newJSONMember("command", newJSONStringArray(append([]string{executablePath}, mcpServerArguments(agentKindOpenCode)...)...)),
	)
	currentLayoutPath, legacyLayoutPath := []string{"mcp", "servers"}, []string{"mcp"}
	return jsonManagedFile(jsonManagedFileSpecification{
		path:    path,
		purpose: PurposeMCPServer,
		// https://opencode.ai/docs/config/#format
		allowsComments: true,
		installInto: func(root *jsonNode) (string, []string, error) {
			description := "register the pgengram MCP server (local stdio)"
			if openCodeUsesLegacyMCPLayout(root) {
				notes := []string{path + " lists MCP servers directly under \"mcp\", so pgengram is added the same way. If you move your servers under \"mcp.servers\" for a newer OpenCode, run the install again."}
				return description, notes, setMemberAtPath(root, legacyLayoutPath, mcpServerName, serverNode)
			}
			if legacyServer := root.member("mcp").member(mcpServerName); legacyServer != nil && legacyServer.member("type") != nil {
				removeMemberAtPath(root, legacyLayoutPath, mcpServerName)
			}
			return description, nil, setMemberAtPath(root, currentLayoutPath, mcpServerName, serverNode)
		},
		uninstallFrom: func(root *jsonNode) string {
			removeMemberAtPath(root, currentLayoutPath, mcpServerName)
			if legacyServer := root.member("mcp").member(mcpServerName); legacyServer != nil && legacyServer.member("type") != nil {
				removeMemberAtPath(root, legacyLayoutPath, mcpServerName)
			}
			return "remove the pgengram MCP server registration"
		},
		inspect: func(root *jsonNode) partStatus {
			foundServerNode := memberAtPath(root, []string{"mcp", "servers", mcpServerName})
			if foundServerNode == nil && openCodeUsesLegacyMCPLayout(root) {
				foundServerNode = memberAtPath(root, []string{"mcp", mcpServerName})
			}
			return inspectMCPServerNode(foundServerNode, serverNode, agentKindOpenCode)
		},
	})
}
