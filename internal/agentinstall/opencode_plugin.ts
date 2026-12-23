// pgengram:managed OpenCode plugin. Installed by `pgengram install opencode`; remove it with `pgengram uninstall opencode`. Edits to this file are overwritten.
//
// What it does: for every session start, prompt, finished tool call, ended turn,
// compaction and session deletion it runs
//     pgengram record --agent opencode --managed-by pgengram
// and writes ONE JSON object to that process's standard input. The object is
// defined in pgengram's internal/capture/adapter/opencode.go:
//     { event, session_id, directory, timestamp, prompt, tool, input, status, result, error,
//       last_assistant_message }
// With the first prompt of a session it also runs `pgengram brief --agent opencode`
// and stores the output as an instruction entry of that session (OpenCode 2 only).
//
// Safety: a pgengram process is never awaited for more than 2 seconds, recording
// happens in the background, and no error is ever thrown into OpenCode.
//
// It has no imports besides Node built-ins, and supports both OpenCode plugin
// APIs: `setup(ctx)` (OpenCode 2) and `server(input)` returning hooks (OpenCode 1).

import { spawn } from "node:child_process"

const PGENGRAM_EXECUTABLE_PATH: string = "__PGENGRAM_EXECUTABLE_PATH__"
const PGENGRAM_AGENT_KIND = "opencode"
const PGENGRAM_PROCESS_DEADLINE_MILLISECONDS = 2000
const PGENGRAM_MAXIMUM_BRIEFING_CHARACTERS = 100000
const PGENGRAM_BRIEFING_INSTRUCTION_KEY = "pgengram-briefing"

type RecordedEventName =
  | "session.created"
  | "prompt"
  | "tool.execute.after"
  | "session.idle"
  | "session.deleted"
  | "session.compaction"
  | "subagent.ended"

type RecordedEventPayload = {
  event: RecordedEventName
  session_id: string
  directory?: string
  timestamp?: string
  prompt?: string
  tool?: string
  input?: unknown
  status?: "completed" | "error"
  result?: unknown
  error?: string
  last_assistant_message?: string
}

/**
 * Runs `pgengram <subcommand> --agent opencode --managed-by pgengram`, writes
 * standardInputText to it, and resolves with its standard output. Resolves
 * with "" on any failure, and after 2 seconds at the latest (the process is
 * then killed). Never rejects.
 */
function runPgengram(subcommand: "record" | "brief", standardInputText: string): Promise<string> {
  return new Promise<string>((resolve) => {
    let isSettled = false
    let standardOutputText = ""
    let childProcess: any = null
    const settle = (value: string) => {
      if (isSettled) return
      isSettled = true
      clearTimeout(deadlineTimer)
      resolve(value)
    }
    const deadlineTimer: any = setTimeout(() => {
      try {
        childProcess?.kill()
      } catch {
        // nothing to do: the process is already gone
      }
      settle("")
    }, PGENGRAM_PROCESS_DEADLINE_MILLISECONDS)
    try {
      deadlineTimer?.unref?.()
      childProcess = spawn(
        PGENGRAM_EXECUTABLE_PATH,
        [subcommand, "--agent", PGENGRAM_AGENT_KIND, "--managed-by", "pgengram"],
        { stdio: ["pipe", "pipe", "ignore"], windowsHide: true },
      )
      childProcess.on("error", () => settle(""))
      childProcess.on("close", (exitCode: number | null) => settle(exitCode === 0 ? standardOutputText : ""))
      childProcess.stdout?.on("data", (chunk: unknown) => {
        if (standardOutputText.length < PGENGRAM_MAXIMUM_BRIEFING_CHARACTERS) standardOutputText += String(chunk)
      })
      childProcess.stdin?.on("error", () => {})
      childProcess.stdin?.end(standardInputText)
    } catch {
      settle("")
    }
  })
}

/** Returns the first argument that is a non-empty string, else "". */
function firstNonEmptyText(...candidates: unknown[]): string {
  for (const candidate of candidates) {
    if (typeof candidate === "string" && candidate !== "") return candidate
  }
  return ""
}

/** Finds the OpenCode session id in a hook input or a bus event, whichever shape it has. */
function sessionIdentifierFrom(source: any): string {
  return firstNonEmptyText(
    source?.sessionID,
    source?.sessionId,
    source?.session_id,
    source?.session?.id,
    source?.properties?.sessionID,
    source?.properties?.info?.id,
    source?.properties?.id,
    source?.data?.sessionID,
    source?.data?.info?.id,
    source?.data?.id,
    source?.info?.id,
  )
}

/** Serialises the payload; drops the tool result when it cannot be serialised. */
function serialisePayload(payload: RecordedEventPayload): string {
  try {
    return JSON.stringify(payload)
  } catch {
    try {
      return JSON.stringify({ ...payload, input: undefined, result: undefined })
    } catch {
      return ""
    }
  }
}

/** Sends one event to `pgengram record`. Returns at once; never throws. */
function recordEvent(directory: string, payload: RecordedEventPayload): void {
  try {
    if (!payload.session_id) return
    const serialisedPayload = serialisePayload({
      ...payload,
      directory: payload.directory || directory,
      timestamp: new Date().toISOString(),
    })
    if (serialisedPayload !== "") void runPgengram("record", serialisedPayload)
  } catch {
    // pgengram must never break OpenCode
  }
}

/** Maps an OpenCode 1 bus event type to the event name pgengram records, or null. */
function recordedEventNameForBusEventType(busEventType: unknown): RecordedEventName | null {
  switch (busEventType) {
    case "session.created":
      return "session.created"
    case "session.idle":
      return "session.idle"
    case "session.deleted":
      return "session.deleted"
    case "session.compacted":
      return "session.compaction"
    default:
      return null
  }
}

/** Runs body and swallows anything it throws or rejects with. */
async function safely(body: () => unknown): Promise<void> {
  try {
    await body()
  } catch {
    // pgengram must never break OpenCode
  }
}

/** What the plugin remembers of a session it has seen a prompt or a tool call of. */
type SeenSession = {
  /** The session the user started; a subagent runs in a child session of it. */
  rootSessionIdentifier: string
  lastAssistantMessage: string
}

const PGENGRAM_MAXIMUM_SEEN_SESSIONS = 1000
const PGENGRAM_MAXIMUM_SESSION_DEPTH = 10

export default {
  id: "pgengram",

  // OpenCode 2: hooks and subscriptions are registered on the context. One
  // server can host several projects: setup runs once for each, and every
  // instance sees the events of all of them. An event that names no folder is
  // therefore only used for a session this instance has seen a hook of.
  async setup(ctx: any) {
    const directory: string = firstNonEmptyText(ctx?.location?.directory, process.cwd())
    const seenSessions = new Map<string, Promise<SeenSession>>()
    // One pgengram at a time, so that events are queued in the order they happened.
    let recordingQueue: Promise<unknown> = Promise.resolve()
    const record = (payload: RecordedEventPayload): void => {
      if (!payload.session_id) return
      const serialisedPayload = serialisePayload({ ...payload, directory, timestamp: new Date().toISOString() })
      if (serialisedPayload === "") return
      recordingQueue = recordingQueue.then(() => runPgengram("record", serialisedPayload))
    }

    const findRootSessionIdentifier = async (sessionIdentifier: string): Promise<string> => {
      let currentIdentifier = sessionIdentifier
      try {
        for (let depth = 0; depth < PGENGRAM_MAXIMUM_SESSION_DEPTH; depth++) {
          const session: any = await ctx.session.get({ sessionID: currentIdentifier })
          const parentIdentifier = firstNonEmptyText(session?.parentID, session?.data?.parentID)
          if (parentIdentifier === "") break
          currentIdentifier = parentIdentifier
        }
      } catch {
        // unknown parent: record it as a session of its own
      }
      return currentIdentifier
    }

    /** Starts recording a session: its start event and its briefing. */
    const startSession = async (sessionIdentifier: string): Promise<void> => {
      const payload: RecordedEventPayload = { event: "session.created", session_id: sessionIdentifier, directory }
      record(payload)
      const briefingText = (await runPgengram("brief", serialisePayload(payload))).trim()
      if (briefingText === "") return
      await ctx.session.instructions.entry.put({
        sessionID: sessionIdentifier,
        key: PGENGRAM_BRIEFING_INSTRUCTION_KEY,
        value: briefingText,
      })
    }

    const see = (sessionIdentifier: string): Promise<SeenSession> => {
      const alreadySeen = seenSessions.get(sessionIdentifier)
      if (alreadySeen) return alreadySeen
      if (seenSessions.size >= PGENGRAM_MAXIMUM_SEEN_SESSIONS) seenSessions.delete(seenSessions.keys().next().value as string)
      const seen = (async () => {
        const rootSessionIdentifier = await findRootSessionIdentifier(sessionIdentifier)
        if (rootSessionIdentifier === sessionIdentifier) await safely(() => startSession(sessionIdentifier))
        return { rootSessionIdentifier, lastAssistantMessage: "" }
      })()
      seenSessions.set(sessionIdentifier, seen)
      return seen
    }

    await safely(() =>
      ctx.session.hook("prompt", (event: any) =>
        safely(async () => {
          const sessionIdentifier = sessionIdentifierFrom(event)
          if (sessionIdentifier === "") return
          const { rootSessionIdentifier } = await see(sessionIdentifier)
          // The prompt of a subagent was written by the agent, not by a person.
          if (rootSessionIdentifier !== sessionIdentifier) return
          record({ event: "prompt", session_id: sessionIdentifier, prompt: firstNonEmptyText(event?.prompt?.text, event?.text) })
        }),
      ),
    )

    await safely(() =>
      ctx.tool.hook("execute.after", (event: any) =>
        safely(async () => {
          const sessionIdentifier = sessionIdentifierFrom(event)
          if (sessionIdentifier === "") return
          const { rootSessionIdentifier } = await see(sessionIdentifier)
          const hasFailed = event?.status === "error"
          record({
            event: "tool.execute.after",
            session_id: rootSessionIdentifier,
            tool: firstNonEmptyText(event?.tool, event?.tool?.name, event?.name),
            input: event?.input,
            status: hasFailed ? "error" : "completed",
            result: hasFailed ? undefined : (event?.result?.output ?? event?.result),
            error: hasFailed ? firstNonEmptyText(event?.error?.message, event?.error, "tool failed") : undefined,
          })
        }),
      ),
    )

    const handleBusEvent = async (busEvent: any): Promise<void> => {
      const sessionIdentifier = firstNonEmptyText(busEvent?.data?.sessionID)
      const seenSession = seenSessions.get(sessionIdentifier)
      if (!seenSession) return
      const session = await seenSession
      const isRootSession = session.rootSessionIdentifier === sessionIdentifier
      switch (busEvent?.type) {
        case "session.text.ended":
          session.lastAssistantMessage = firstNonEmptyText(busEvent?.data?.text, session.lastAssistantMessage)
          return
        case "session.execution.succeeded":
        case "session.execution.failed":
        case "session.execution.interrupted":
          if (isRootSession) {
            record({ event: "session.idle", session_id: sessionIdentifier, last_assistant_message: session.lastAssistantMessage })
          } else {
            record({ event: "subagent.ended", session_id: session.rootSessionIdentifier })
          }
          session.lastAssistantMessage = ""
          return
        case "session.compaction.ended":
          if (isRootSession) record({ event: "session.compaction", session_id: sessionIdentifier })
          return
        case "session.deleted":
          if (isRootSession) record({ event: "session.deleted", session_id: sessionIdentifier })
          seenSessions.delete(sessionIdentifier)
      }
    }

    const subscriptionController = new AbortController()
    void safely(async () => {
      for await (const busEvent of ctx.event.subscribe({ signal: subscriptionController.signal })) {
        await safely(() => handleBusEvent(busEvent))
      }
    })
    return async () => {
      subscriptionController.abort()
      await recordingQueue
    }
  },

  // OpenCode 1: it calls server() and uses the hooks it returns.
  // The briefing is not injected here: that API has no documented way to add
  // context to a session.
  async server(input: any) {
    const directory: string = firstNonEmptyText(input?.directory, input?.worktree, process.cwd())
    return {
      event: async (eventInput: any) => {
        await safely(() => {
          const busEvent = eventInput?.event
          const recordedEventName = recordedEventNameForBusEventType(busEvent?.type)
          if (recordedEventName === null) return
          recordEvent(directory, { event: recordedEventName, session_id: sessionIdentifierFrom(busEvent) })
        })
      },
      "chat.message": async (messageInput: any, messageOutput: any) => {
        await safely(() => {
          const promptText = (Array.isArray(messageOutput?.parts) ? messageOutput.parts : [])
            .filter((part: any) => part?.type === "text" && typeof part?.text === "string" && !part?.synthetic)
            .map((part: any) => part.text)
            .join("\n")
          recordEvent(directory, {
            event: "prompt",
            session_id: firstNonEmptyText(sessionIdentifierFrom(messageInput), messageOutput?.message?.sessionID),
            prompt: promptText,
          })
        })
      },
      "tool.execute.after": async (toolInput: any, toolOutput: any) => {
        await safely(() => {
          recordEvent(directory, {
            event: "tool.execute.after",
            session_id: sessionIdentifierFrom(toolInput),
            tool: firstNonEmptyText(toolInput?.tool),
            input: toolInput?.args ?? toolOutput?.args,
            status: "completed",
            result: { output: toolOutput?.output, metadata: toolOutput?.metadata },
          })
        })
      },
    }
  },
}
