package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/agentruntime"
	"github.com/philmcc/pgengram/internal/agentstore"
	"github.com/philmcc/pgengram/internal/capture/sender"
	"github.com/philmcc/pgengram/internal/dashboard"
	"github.com/philmcc/pgengram/internal/localweb"
)

// runDashboard serves the local dashboard until interrupted. It uses the
// installed agents' own logins and never the administrative one.
func (c *invocation) runDashboard(arguments []string) error {
	flags := c.flagSet("dashboard")
	lifetime := flags.Duration("for", 8*time.Hour, "stop serving after this long")
	openBrowser := flags.Bool("open", false, "open the page in the default browser")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	if *lifetime <= 0 || *lifetime > 24*time.Hour {
		return usagef("dashboard: --for must be between 1s and 24h")
	}
	store, err := c.openAgentStore()
	if err != nil {
		return err
	}
	connections, err := c.openInstalledAgents(store)
	if err != nil {
		return err
	}
	defer func() {
		for _, connection := range connections {
			connection.Close()
		}
	}()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	sessionToken, err := localweb.NewSessionToken()
	if err != nil {
		return err
	}
	handler, err := dashboard.NewHandler(dashboard.Options{
		Sources: func() ([]dashboard.Source, error) {
			return recordedProjects(sender.LoadState(store).Projects, connections)
		},
		Workspace: func(ctx context.Context) (*pgengram.ProjectList, error) {
			return workspaceProjects(ctx, sender.LoadState(store).Projects, connections)
		},
		Status:       func() (dashboard.CaptureStatus, error) { return captureStatus(store) },
		Health:       func(ctx context.Context) (dashboard.Health, error) { return c.dashboardHealth(ctx, store) },
		SessionToken: sessionToken, ListenerAddress: listener.Addr().String(), Logger: c.Logger})
	if err != nil {
		return err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 40 * time.Second}
	serveContext, cancel := context.WithTimeout(c.ctx, *lifetime)
	defer cancel()
	shutdownFinished := make(chan struct{})
	go func() {
		defer close(shutdownFinished)
		<-serveContext.Done()
		shutdownContext, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer shutdownCancel()
		_ = server.Shutdown(shutdownContext)
	}()
	address := "http://" + listener.Addr().String() + "/s/" + sessionToken + "/"
	c.Logger.Info("dashboard_started", "agents_connected", len(connections))
	if err := c.emit(map[string]any{"url": address, "stops_after": lifetime.String(),
		"note": "Open this address in a browser on this computer. Anyone who has it can read everything recorded here until the dashboard stops; press Ctrl-C to stop it."}); err != nil {
		return err
	}
	if *openBrowser {
		opener := "xdg-open"
		if runtime.GOOS == "darwin" {
			opener = "open"
		}
		if err := exec.CommandContext(serveContext, opener, address).Start(); err != nil {
			c.Logger.Warn("dashboard_browser_not_opened", "fix_suggestion", "Open the printed address yourself.")
		}
	}
	err = server.Serve(listener)
	// Let pages in flight finish before the database connections close.
	cancel()
	<-shutdownFinished
	c.Logger.Info("dashboard_stopped")
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// openInstalledAgents connects as every installed agent, by agent kind. One
// that cannot connect is reported and left out; it is an error only when
// none can.
func (c *invocation) openInstalledAgents(store *agentstore.Store) (map[string]*agentruntime.Connection, error) {
	profiles, err := store.ListProfiles()
	if err != nil {
		return nil, err
	}
	if len(profiles) == 0 {
		return nil, fmt.Errorf("%w: run `pgengram setup` first", agentstore.ErrNotInstalled)
	}
	connections := map[string]*agentruntime.Connection{}
	var firstError error
	for _, profile := range profiles {
		connection, err := agentruntime.Open(c.ctx, store, profile.AgentKind)
		if err != nil {
			code, _, fixSuggestion := describe(err)
			c.Logger.Warn("dashboard_agent_unavailable", "agent_kind", profile.AgentKind, "error_code", code, "fix_suggestion", fixSuggestion)
			if firstError == nil {
				firstError = err
			}
			continue
		}
		connections[profile.AgentKind] = connection
	}
	if len(connections) == 0 {
		return nil, firstError
	}
	return connections, nil
}

// recordedProjects turns the sender's record of enrolled projects, keyed
// "<agent kind>|<project key>", into one source per project. A project that
// several agents worked in appears once: any of their logins can read it.
func recordedProjects(enrolled map[string]string, connections map[string]*agentruntime.Connection) ([]dashboard.Source, error) {
	keys := make([]string, 0, len(enrolled))
	for key := range enrolled {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	sources, seen := []dashboard.Source{}, map[string]bool{}
	for _, key := range keys {
		agentKind, _, _ := strings.Cut(key, "|")
		connection, isConnected := connections[agentKind]
		projectID := enrolled[key]
		if !isConnected || seen[projectID] {
			continue
		}
		client, err := connection.Agent.ForProject(projectID)
		if err != nil {
			return nil, err
		}
		seen[projectID] = true
		sources = append(sources, dashboard.Source{ProjectID: projectID, Client: client})
	}
	return sources, nil
}

// workspaceProjects lists the projects of the whole workspace. The database
// answers a login that names a project it holds, so each recorded project is
// tried until one serves; the owner's permission decides the rest.
func workspaceProjects(ctx context.Context, enrolled map[string]string, connections map[string]*agentruntime.Connection) (*pgengram.ProjectList, error) {
	sources, err := recordedProjects(enrolled, connections)
	if err != nil {
		return nil, err
	}
	err = pgengram.ErrUnavailable
	for _, source := range sources[:min(len(sources), 3)] {
		reader, isReader := source.Client.(interface {
			ListProjects(ctx context.Context, input pgengram.ListProjectsInput) (*pgengram.ProjectList, error)
		})
		if !isReader {
			continue
		}
		var list *pgengram.ProjectList
		if list, err = reader.ListProjects(ctx, pgengram.ListProjectsInput{Limit: 30}); err == nil || errors.Is(err, pgengram.ErrForbidden) {
			return list, err
		}
	}
	return nil, err
}

func captureStatus(store *agentstore.Store) (dashboard.CaptureStatus, error) {
	settings, err := store.LoadSettings()
	if err != nil {
		return dashboard.CaptureStatus{}, err
	}
	stats, err := sender.QueueStats(store)
	if err != nil {
		return dashboard.CaptureStatus{}, err
	}
	state := sender.LoadState(store)
	status := dashboard.CaptureStatus{Paused: settings.Paused, EventsWaiting: stats.PendingEvents, EventsDropped: stats.DroppedEvents,
		EventsDelivered: state.EventsDelivered, EventsRejected: state.EventsRejected, ConsecutiveFailures: state.ConsecutiveFailures,
		LastErrorCode: state.LastErrorCode, LastSentAt: state.LastSuccessAt}
	if !stats.LastAppendAt.IsZero() {
		status.LastRecordedAt = &stats.LastAppendAt
	}
	return status, nil
}

func (c *invocation) dashboardHealth(ctx context.Context, store *agentstore.Store) (dashboard.Health, error) {
	settings, err := store.LoadSettings()
	if err != nil {
		return dashboard.Health{}, err
	}
	options, err := c.installOptions()
	if err != nil {
		return dashboard.Health{}, err
	}
	profiles, err := store.ListProfiles()
	if err != nil {
		return dashboard.Health{}, err
	}
	health := dashboard.Health{ExcludedPaths: settings.ExcludedPathPrefixes, ExcludedHosts: settings.ExcludedRemoteHosts,
		CaptureLog: filepath.Join(store.Directory(), "capture", "capture.log")}
	for _, profile := range profiles {
		report := checkAgent(ctx, profile, options, settings.Paused)
		agent := dashboard.AgentHealth{AgentKind: report.AgentKind, Healthy: report.Healthy}
		for _, check := range report.Checks {
			agent.Checks = append(agent.Checks, dashboard.Check(check))
		}
		health.Agents = append(health.Agents, agent)
	}
	return health, nil
}
