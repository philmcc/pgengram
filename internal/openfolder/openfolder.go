// Package openfolder remembers in which folders each coding agent is working
// on this computer, as its hooks report it. An agent that starts one pgengram
// server for the whole app must name its folder with every call; the server
// accepts only a folder in which that agent has just been seen, so that a
// call cannot reach a project the agent is not working in.
package openfolder

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"time"

	"github.com/philmcc/pgengram/internal/agentstore"
)

// Lifetime is how long after an agent's last recorded step a folder counts
// as one it is working in.
const Lifetime = time.Hour

type entry struct {
	AgentKind      string `json:"agent_kind"`
	RepositoryRoot string `json:"repository_root"`
}

func directory(store *agentstore.Store) string {
	return filepath.Join(store.Directory(), "capture", "open-folders")
}

func entryPath(store *agentstore.Store, agentKind, repositoryRoot string) string {
	digest := sha256.Sum256([]byte(agentKind + "\x00" + repositoryRoot))
	return filepath.Join(directory(store), hex.EncodeToString(digest[:16])+".json")
}

// Note remembers that the agent is working in repositoryRoot now. Failure
// only means that its tools are refused there, so it is ignored.
func Note(store *agentstore.Store, agentKind, repositoryRoot string, now time.Time) {
	path := entryPath(store, agentKind, repositoryRoot)
	if os.Chtimes(path, now, now) == nil {
		return
	}
	if os.MkdirAll(directory(store), 0o700) != nil {
		return
	}
	entries, _ := os.ReadDir(directory(store))
	for _, old := range entries {
		if info, err := old.Info(); err == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) > Lifetime {
			_ = os.Remove(filepath.Join(directory(store), old.Name()))
		}
	}
	if agentstore.WritePrivateJSON(path, entry{AgentKind: agentKind, RepositoryRoot: repositoryRoot}) == nil {
		_ = os.Chtimes(path, now, now)
	}
}

// IsOpen reports whether the agent was seen working in repositoryRoot within
// Lifetime.
func IsOpen(store *agentstore.Store, agentKind, repositoryRoot string, now time.Time) bool {
	path := entryPath(store, agentKind, repositoryRoot)
	info, err := os.Stat(path)
	if err != nil || now.Sub(info.ModTime()) > Lifetime {
		return false
	}
	saved := entry{}
	return agentstore.ReadJSON(path, &saved) == nil && saved == entry{AgentKind: agentKind, RepositoryRoot: repositoryRoot}
}
