package cli

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/philmcc/pgengram/internal/explore"
)

// runExplore serves the read-only viewer for one binding on a random
// loopback port until interrupted. The address carries a random session
// token and is printed once; it is never opened or sent anywhere.
func (c *invocation) runExplore(arguments []string) error {
	flags := c.flagSet("explore")
	bindingID := flags.String("binding", "", "binding id")
	lifetime := flags.Duration("for", 30*time.Minute, "stop serving after this long")
	if err := parse(flags, arguments); err != nil {
		return err
	}
	if *lifetime <= 0 || *lifetime > 12*time.Hour {
		return usagef("explore: --for must be between 1s and 12h")
	}
	session, err := c.openSession(*bindingID)
	if err != nil {
		return err
	}
	defer session.Close()
	// Loopback only, on a port the system picks.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	sessionToken, err := explore.NewSessionToken()
	if err != nil {
		listener.Close()
		return err
	}
	handler, err := explore.NewHandler(explore.Options{Reader: session.Client, Identity: *session.Identity, SessionToken: sessionToken,
		ListenerAddress: listener.Addr().String(), Guard: session.Revalidate, Logger: c.Logger})
	if err != nil {
		listener.Close()
		return err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second}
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
	c.Logger.Info("explore_started", "binding_id", session.Binding.BindingID, "project_id", session.Identity.ProjectID)
	if err := c.emit(map[string]any{"url": "http://" + listener.Addr().String() + "/s/" + sessionToken + "/",
		"project_title": session.Identity.ProjectTitle, "read_only": true, "stops_after": lifetime.String(),
		"note": "Open this address in a browser on this computer. Anyone who has the address can read this project until the viewer stops; press Ctrl-C to stop it."}); err != nil {
		return err
	}
	err = server.Serve(listener)
	// Let pages in flight finish before the database session closes.
	cancel()
	<-shutdownFinished
	c.Logger.Info("explore_stopped")
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
