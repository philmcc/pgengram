package recorder

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"time"

	"github.com/philmcc/pgengram/internal/agentstore"
	"github.com/philmcc/pgengram/internal/capture"
)

// turnMemoryLifetime is how long the memory of an unfinished turn is kept.
const turnMemoryLifetime = 7 * 24 * time.Hour

// turnMemory is what is remembered of a session between two hooks of one
// turn, for agents that say in several events what others say in one.
type turnMemory struct {
	// PromptFingerprint identifies the last recorded prompt, for an agent that
	// repeats the prompt with every model call.
	PromptFingerprint string `json:"prompt_fingerprint,omitempty"`
	// ClosingMessage is the agent's latest reply, already filtered for secrets.
	ClosingMessage string `json:"closing_message,omitempty"`
}

func (r *Recorder) turnMemoryPath(raw *capture.RawEvent) string {
	digest := sha256.Sum256([]byte(raw.AgentKind + "\x00" + raw.AgentSessionID))
	return filepath.Join(r.Store.Directory(), "capture", "turns", hex.EncodeToString(digest[:16])+".json")
}

// applyTurnMemory completes raw from what earlier hooks of the same turn left,
// and returns a skip reason when raw is not an event of its own. Losing the
// memory costs a closing message or repeats a prompt, so problems with the
// file are ignored.
func (r *Recorder) applyTurnMemory(raw *capture.RawEvent) (skipReason string) {
	isTurnEnd := raw.EventKind == capture.KindTurnEnded
	if !raw.IsClosingMessageDraft && !raw.PromptMayBeRepeated && !raw.RemembersPrompt && !isTurnEnd {
		return ""
	}
	path := r.turnMemoryPath(raw)
	memory := turnMemory{}
	if agentstore.ReadJSON(path, &memory) != nil {
		memory = turnMemory{}
	}
	switch {
	case isTurnEnd:
		if raw.LastAssistantMessage == "" {
			raw.LastAssistantMessage = memory.ClosingMessage
		}
		_ = os.Remove(path)
		return ""
	case raw.IsClosingMessageDraft:
		memory.ClosingMessage = truncateMiddle(filteredWindow(raw.LastAssistantMessage), capture.MaximumLastMessageCharacters)
		skipReason = SkipKeptForTurnEnd
	default:
		digest := sha256.Sum256([]byte(raw.PromptText))
		promptFingerprint := hex.EncodeToString(digest[:])
		if raw.PromptMayBeRepeated && promptFingerprint == memory.PromptFingerprint {
			return SkipRepeatedPrompt
		}
		memory = turnMemory{PromptFingerprint: promptFingerprint}
	}
	r.saveTurnMemory(path, &memory)
	return skipReason
}

func (r *Recorder) saveTurnMemory(path string, memory *turnMemory) {
	directory := filepath.Dir(path)
	if os.MkdirAll(directory, 0o700) != nil {
		return
	}
	if _, err := os.Stat(path); err != nil {
		// A new session is the moment to forget turns that never ended.
		entries, _ := os.ReadDir(directory)
		for _, entry := range entries {
			if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && r.Now().Sub(info.ModTime()) > turnMemoryLifetime {
				_ = os.Remove(filepath.Join(directory, entry.Name()))
			}
		}
	}
	_ = agentstore.WritePrivateJSON(path, memory)
}
