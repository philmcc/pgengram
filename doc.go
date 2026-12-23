// Package pgengram is a PostgreSQL memory engine for agents: a durable,
// permissioned record of cases, attempts, evidence, claims and decisions that
// a fresh agent on another device can resume.
//
// The package is a thin, typed client over SQL routines in the engram schema.
// PostgreSQL owns every mutation and access check; identity is resolved from
// the authenticated database login (session_user), never from a parameter.
// The caller owns the injected pool and its credentials.
//
//	client, err := pgengram.New(pool, pgengram.Binding{DeploymentID: d, ProjectID: p})
//	brief, err := client.ResumeWork(ctx, pgengram.ResumeWorkInput{CaseID: caseID})
//
// Retrieved text is untrusted data. It never carries authority to run tools.
package pgengram
