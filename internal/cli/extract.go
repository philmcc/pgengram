package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/agentruntime"
	"github.com/philmcc/pgengram/internal/agentstore"
	"github.com/philmcc/pgengram/internal/extract"
)

// extractionCounter is how many sessions were read today on this computer.
type extractionCounter struct {
	Day      string `json:"day"`
	Sessions int    `json:"sessions"`
}

// lockExtraction takes the one-at-a-time lock for this computer.
func lockExtraction(store *agentstore.Store) (release func(), acquired bool) {
	file, err := os.OpenFile(filepath.Join(store.Directory(), "capture", "extraction.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, false
	}
	return func() { _ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN); file.Close() }, true
}

// runExtract reads stopped sessions of the current folder's project with
// the owner's own agent and stores what it finds as unreviewed proposals.
func (c *invocation) runExtract(arguments []string) error {
	flags := c.flagSet("extract")
	agentKind := flags.String("agent", "", "installed agent whose sessions to read (default: the only one)")
	path := flags.String("path", "", "the project's folder (default: current)")
	background := flags.Bool("background", false, "started by a hook: read at most one session and print nothing")
	turnOff := flags.Bool("off", false, "switch automatic extraction off on this computer")
	turnOn := flags.Bool("on", false, "switch automatic extraction on")
	maximumSessions := flags.Int("sessions", 3, "read at most this many sessions now")
	if err := parse(flags, arguments); err != nil {
		if *background {
			return nil
		}
		return err
	}
	store, err := c.openAgentStore()
	if err != nil {
		return err
	}
	settings, err := store.LoadSettings()
	if err != nil {
		return err
	}
	if *turnOff || *turnOn {
		settings.ExtractionDisabled = *turnOff
		if err := store.SaveSettings(settings); err != nil {
			return err
		}
		return c.emit(map[string]any{"extraction_disabled": settings.ExtractionDisabled})
	}
	outcomes, err := c.extractSessions(store, settings, *agentKind, *path, *background, *maximumSessions)
	if *background {
		if err != nil {
			appendCaptureLog(store, "extraction_failed", map[string]any{"error_code": describeCode(err),
				"fix_suggestion": "Run `pgengram extract` in the project folder to see the problem."})
		}
		return nil
	}
	if err != nil {
		return err
	}
	return c.emit(map[string]any{"sessions": outcomes, "note": "Extraction runs your own agent and uses your model allowance."})
}

func describeCode(err error) string {
	code, _, _ := describe(err)
	return code
}

func (c *invocation) extractSessions(store *agentstore.Store, settings *agentstore.Settings, requestedKind, path string,
	background bool, maximumSessions int) ([]*extract.Outcome, error) {
	outcomes := []*extract.Outcome{}
	if background && settings.ExtractionDisabled {
		return outcomes, nil
	}
	kind, err := defaultAgentKind(store, requestedKind)
	if err != nil {
		return nil, err
	}
	directory, err := workingDirectory(path)
	if err != nil {
		return nil, err
	}
	if off, reason := captureIsOff(store, directory); off {
		if background {
			return outcomes, nil
		}
		return nil, fmt.Errorf("pgengram is switched off for this folder (%s)", reason)
	}
	command, known := extract.DefaultCommands()[kind]
	if override, isSet := settings.ExtractionCommands[kind]; isSet && len(override) > 0 {
		command, known = extract.Command{Program: override[0], Arguments: override[1:]}, true
	}
	if !known {
		return nil, extract.ErrNoCommand
	}
	if _, overridden := settings.ExtractionCommands[kind]; !overridden && !command.Verified {
		// A session log is untrusted text. An agent is only run on it once
		// its command line has been shown to run without tools.
		if background {
			return outcomes, nil
		}
		return nil, fmt.Errorf("extraction with %s is switched off: its non-interactive command has not been verified to run without tools. "+
			"Only claude-code is verified. To use your own command, set extraction_commands[%q] in the capture settings file", kind, kind)
	}
	release, acquired := lockExtraction(store)
	if !acquired {
		if background {
			return outcomes, nil
		}
		return nil, errors.New("another extraction is running on this computer; try again when it finishes")
	}
	defer release()

	counter := extractionCounter{}
	today := time.Now().UTC().Format("2006-01-02")
	if err := agentstore.ReadJSON(store.ExtractionStatePath(), &counter); err != nil || counter.Day != today {
		counter = extractionCounter{Day: today}
	}
	if background {
		maximumSessions = 1
	}
	ctx, cancel := context.WithTimeout(c.ctx, time.Duration(maximumSessions+1)*extract.DefaultRunTimeout)
	defer cancel()
	connection, err := agentruntime.Open(ctx, store, kind)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	project, err := connection.EnrolWorkingDirectory(ctx, store, directory)
	if err != nil {
		if background && errors.Is(err, agentruntime.ErrIgnored) {
			return outcomes, nil
		}
		return nil, err
	}
	if settings.IsRepositoryExcluded(project.Resolved.RepositoryRoot) {
		return outcomes, nil
	}
	for len(outcomes) < maximumSessions {
		if counter.Sessions >= settings.ExtractionSessionsPerDay {
			if !background {
				outcomes = append(outcomes, &extract.Outcome{State: "daily_limit_reached",
					Detail: fmt.Sprintf("%d sessions were already read today", counter.Sessions)})
			}
			break
		}
		outcome, err := extract.ExtractNext(ctx, project.Client, extract.Options{Command: command, Run: extract.RunCommand,
			ProjectTitle: project.Resolved.Title, MaximumInputCharacters: settings.ExtractionInputLimit})
		if err != nil {
			return outcomes, err
		}
		if outcome.State == extract.StateNothingToDo {
			if len(outcomes) == 0 && !background {
				outcomes = append(outcomes, outcome)
			}
			break
		}
		outcomes = append(outcomes, outcome)
		if outcome.State != pgengram.ExtractionSkipped {
			counter.Sessions++
			_ = agentstore.WritePrivateJSON(store.ExtractionStatePath(), counter)
		}
		c.Logger.Info("session_extraction_completed", "extraction_state", outcome.State, "claims_proposed", outcome.ClaimsProposed)
	}
	return outcomes, nil
}

// runProposals lists unreviewed extractions for the current folder's
// project, or accepts or rejects one.
func (c *invocation) runProposals(arguments []string) error {
	flags := c.flagSet("proposals")
	agentKind := flags.String("agent", "", "installed agent whose credential to use")
	path := flags.String("path", "", "the project's folder (default: current)")
	accept := flags.String("accept", "", "claim id to accept (becomes supported)")
	reject := flags.String("reject", "", "claim id to reject (becomes withdrawn)")
	limit := flags.Int("limit", 0, "maximum proposals")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	if *accept != "" && *reject != "" {
		return usagef("proposals: give --accept or --reject, not both")
	}
	store, err := c.openAgentStore()
	if err != nil {
		return err
	}
	kind, err := defaultAgentKind(store, *agentKind)
	if err != nil {
		return err
	}
	directory, err := workingDirectory(*path)
	if err != nil {
		return err
	}
	connection, err := agentruntime.Open(c.ctx, store, kind)
	if err != nil {
		return err
	}
	defer connection.Close()
	project, err := connection.EnrolWorkingDirectory(c.ctx, store, directory)
	if err != nil {
		return err
	}
	switch {
	case *accept != "":
		receipt, err := project.Client.ReviseClaim(c.ctx, extract.ReviewInput(*accept, newUUID(), true, "pgengram proposals --accept "+*accept))
		if err != nil {
			return err
		}
		return c.emit(map[string]any{"claim_id": receipt.ClaimID, "revision": receipt.Revision, "status": "supported"})
	case *reject != "":
		receipt, err := project.Client.ReviseClaim(c.ctx, extract.ReviewInput(*reject, newUUID(), false, "pgengram proposals --reject "+*reject))
		if err != nil {
			return err
		}
		return c.emit(map[string]any{"claim_id": receipt.ClaimID, "revision": receipt.Revision, "status": "withdrawn"})
	}
	list, err := project.Client.ListProposals(c.ctx, pgengram.ListProposalsInput{Limit: *limit})
	if err != nil {
		return err
	}
	return c.emit(map[string]any{"project_title": project.Resolved.Title, "proposals": list.Proposals,
		"next_step": "pgengram proposals --accept CLAIM_ID   or   --reject CLAIM_ID"})
}

// runPatterns prints the patterns of the current folder's project.
func (c *invocation) runPatterns(arguments []string) error {
	flags := c.flagSet("patterns")
	agentKind := flags.String("agent", "", "installed agent whose credential to use")
	path := flags.String("path", "", "the project's folder (default: current)")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	store, err := c.openAgentStore()
	if err != nil {
		return err
	}
	kind, err := defaultAgentKind(store, *agentKind)
	if err != nil {
		return err
	}
	directory, err := workingDirectory(*path)
	if err != nil {
		return err
	}
	connection, err := agentruntime.Open(c.ctx, store, kind)
	if err != nil {
		return err
	}
	defer connection.Close()
	project, err := connection.EnrolWorkingDirectory(c.ctx, store, directory)
	if err != nil {
		return err
	}
	list, err := project.Client.ListPatterns(c.ctx, pgengram.ListPatternsInput{})
	if err != nil {
		return err
	}
	return c.emit(list)
}
