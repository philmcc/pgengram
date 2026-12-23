package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/philmcc/pgengram/internal/agentruntime"
	"github.com/philmcc/pgengram/internal/agentstore"
	"github.com/philmcc/pgengram/internal/capture/adapter"
	"github.com/philmcc/pgengram/internal/capture/projectkey"
	"github.com/philmcc/pgengram/internal/capture/recorder"
	"github.com/philmcc/pgengram/internal/coordinate"
)

const (
	// activityRefreshBudget bounds the wait for the database with a prompt.
	activityRefreshBudget = time.Second
	// activityFreshFor is how old the saved activity may be without asking.
	activityFreshFor = time.Minute
	// noticeBudget bounds the local work of one notice.
	noticeBudget = 2 * time.Second
)

// runNotice is the hook that tells an agent about the others. With a prompt
// it prints who else is working in the project; before an edit it stops the
// edit once if another session has just edited the same file. It never fails
// the agent: any problem means it says nothing.
func (c *invocation) runNotice(arguments []string) error {
	flags := c.flagSet("notice")
	agentKind := flags.String("agent", "", "agent kind")
	_ = flags.String("managed-by", "", "marker used by `pgengram install`")
	if err := parse(flags, arguments); err != nil || *agentKind == "" {
		return nil
	}
	reply := hookDenyEditReply(*agentKind, "")
	defer func() { fmt.Fprint(c.Stdout, reply) }()
	store, err := c.openAgentStore()
	if err != nil {
		return nil
	}
	profile, err := store.LoadProfile(*agentKind)
	if err != nil {
		return nil
	}
	payload, err := io.ReadAll(io.LimitReader(c.Stdin, maximumHookPayloadBytes+1))
	if err != nil || len(payload) > maximumHookPayloadBytes {
		return nil
	}
	if *agentKind == adapter.KindClaudeCode && adapter.IsSentByGrok(payload, os.Getenv) {
		return nil
	}
	call, err := adapter.ParseNotice(payload)
	if err != nil || call.SessionID == "" || !filepath.IsAbs(call.WorkingDirectory) {
		return nil
	}
	if off, _ := captureIsOff(store, call.WorkingDirectory); off {
		return nil
	}
	ctx, cancel := context.WithTimeout(c.ctx, noticeBudget)
	defer cancel()
	directory := call.WorkingDirectory
	if canonical, err := filepath.EvalSymlinks(directory); err == nil {
		directory = canonical
	}
	resolved, err := projectkey.OpenCache(store.ProjectKeyCachePath()).Resolve(ctx, directory, profile.DeviceID)
	if err != nil || resolved.Ignored {
		return nil
	}
	if settings, err := store.LoadSettings(); err != nil || settings.IsPathExcluded(resolved.RepositoryRoot) || settings.IsRepositoryExcluded(resolved.RepositoryRoot) {
		return nil
	}
	board := coordinate.Open(store, resolved.ExternalKey)
	self := coordinate.Self{AgentKind: *agentKind, SessionID: call.SessionID, Branch: resolved.SourceBranch, DeviceAlias: profile.DeviceAlias,
		RepositoryRoot: resolved.RepositoryRoot}

	switch call.HookEventName {
	case "UserPromptSubmit":
		if board.ShouldRefresh(activityFreshFor) {
			refreshContext, cancelRefresh := context.WithTimeout(ctx, activityRefreshBudget)
			defer cancelRefresh()
			refreshed := make(chan struct{})
			go func() {
				defer close(refreshed)
				refreshActivity(refreshContext, store, *agentKind, directory, board)
			}()
			select {
			case <-refreshed:
			case <-refreshContext.Done():
			}
		}
		reply = hookContextReply(*agentKind, board.Note(self))
	case "PreToolUse":
		paths := make([]string, 0, len(call.EditedPaths))
		shortener := recorder.New(store)
		for _, path := range call.EditedPaths {
			paths = append(paths, shortener.StoredPath(path, call.WorkingDirectory, resolved.RepositoryRoot))
		}
		reply = hookDenyEditReply(*agentKind, board.WarnBeforeEdit(self, paths))
	}
	return nil
}

// refreshActivity asks the database who is working in the project.
func refreshActivity(ctx context.Context, store *agentstore.Store, agentKind, directory string, board *coordinate.Board) {
	connection, err := agentruntime.Open(ctx, store, agentKind)
	if err != nil {
		return
	}
	defer connection.Close()
	project, err := connection.EnrolWorkingDirectory(ctx, store, directory)
	if err != nil {
		return
	}
	if activity, err := project.Client.ListActivity(ctx); err == nil {
		_ = board.SaveSnapshot(activity)
	}
}
