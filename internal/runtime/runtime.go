// Package runtime opens a memory session for one binding. The order is
// fixed: validate the actual checkout, only then read the credential, then
// connect with the strict policy and perform the identity handshake. Any
// mismatch stops before a memory call. There is no fallback to another
// profile, an ambient connection string or a local cache.
package runtime

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/philmcc/pgengram"
	"github.com/philmcc/pgengram/internal/binding"
	"github.com/philmcc/pgengram/internal/credstore"
	"github.com/philmcc/pgengram/internal/gitcheck"
	"github.com/philmcc/pgengram/internal/pgconnect"
)

// Session is an open, validated connection for one bound checkout.
type Session struct {
	Store            *binding.Store
	Binding          *binding.Binding
	Pool             *pgxpool.Pool
	Client           *pgengram.Client
	Identity         *pgengram.Identity
	Checkout         gitcheck.Checkout
	WorkingDirectory string
	Target           pgconnect.Target
}

// ErrCredentialUnusable reports a credential that may not be used for the
// stored target.
var ErrCredentialUnusable = errors.New("credential cannot be used")

// Open validates the checkout against the binding and opens the session.
func Open(ctx context.Context, configDirectory, bindingID, workingDirectory string) (*Session, error) {
	pgconnect.ScrubAmbientEnvironment()
	store, err := binding.OpenStore(ctx, configDirectory)
	if err != nil {
		return nil, err
	}
	bound, err := store.LoadBinding(bindingID)
	if err != nil {
		return nil, err
	}
	// The checkout is validated before any credential is read.
	if err := bound.ValidateCheckout(ctx, workingDirectory); err != nil {
		return nil, err
	}
	credentials, err := credstore.Open(bound.CredentialProvider)
	if err != nil {
		return nil, err
	}
	connectionURL, err := credentials.Get(bound.CredentialHandle)
	if err != nil {
		return nil, err
	}
	target, err := pgconnect.Inspect(connectionURL, pgconnect.Options{AllowLoopbackWithoutTLS: bound.LocalOnly})
	if err != nil {
		return nil, err
	}
	if credentials.LocalOnly() && target.HostClass != "loopback" {
		return nil, fmt.Errorf("%w: a file-stored credential is local-only and may not reach a remote database", ErrCredentialUnusable)
	}
	pool, _, err := pgconnect.OpenRuntimePool(ctx, connectionURL, pgconnect.Options{AllowLoopbackWithoutTLS: bound.LocalOnly})
	if err != nil {
		return nil, err
	}
	client, err := pgengram.New(pool, pgengram.Binding{DeploymentID: bound.DeploymentID, ProjectID: bound.ProjectID})
	if err != nil {
		pool.Close()
		return nil, err
	}
	identity, err := client.WhoAmI(ctx)
	if err != nil {
		pool.Close()
		return nil, err
	}
	if identity.WorkspaceID != bound.WorkspaceID || identity.ProjectID != bound.ProjectID || identity.DeploymentID != bound.DeploymentID {
		pool.Close()
		return nil, pgengram.ErrScopeMismatch
	}
	return &Session{Store: store, Binding: bound, Pool: pool, Client: client, Identity: identity,
		Checkout: gitcheck.Checkout{Directory: bound.CanonicalPath}, WorkingDirectory: workingDirectory, Target: target}, nil
}

// Revalidate re-reads the binding and re-checks the checkout. It runs before
// every tool call so that a removed binding, a retargeted symlink or a
// changed remote stops the session.
func (s *Session) Revalidate(ctx context.Context) error {
	current, err := s.Store.LoadBinding(s.Binding.BindingID)
	if err != nil {
		return fmt.Errorf("%w: the binding was removed or replaced", binding.ErrCheckoutMismatch)
	}
	if *current != *s.Binding {
		return fmt.Errorf("%w: the binding changed since this session started", binding.ErrCheckoutMismatch)
	}
	return s.Binding.ValidateCheckout(ctx, s.WorkingDirectory)
}

// Close releases the pool.
func (s *Session) Close() {
	if s.Pool != nil {
		s.Pool.Close()
	}
}
