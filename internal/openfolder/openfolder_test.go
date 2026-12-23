package openfolder

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/philmcc/pgengram/internal/agentstore"
)

func TestAFolderIsOpenOnlyForTheAgentSeenThereAndOnlyForAWhile(t *testing.T) {
	store, err := agentstore.Open(filepath.Join(t.TempDir(), "pgengram"))
	if err != nil {
		t.Fatal(err)
	}
	seenAt := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	Note(store, "grok", "/work/app", seenAt)
	for name, testCase := range map[string]struct {
		agentKind, folder string
		after             time.Duration
		wanted            bool
	}{
		"the same agent and folder": {"grok", "/work/app", 59 * time.Minute, true},
		"too long ago":              {"grok", "/work/app", 61 * time.Minute, false},
		"another agent":             {"antigravity", "/work/app", 0, false},
		"another folder":            {"grok", "/work/other", 0, false},
	} {
		if got := IsOpen(store, testCase.agentKind, testCase.folder, seenAt.Add(testCase.after)); got != testCase.wanted {
			t.Errorf("%s: %v", name, got)
		}
	}
	Note(store, "grok", "/work/app", seenAt.Add(50*time.Minute))
	if !IsOpen(store, "grok", "/work/app", seenAt.Add(100*time.Minute)) {
		t.Error("a later step did not renew it")
	}
}
