// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package codex

import (
	"context"
	"errors"
	"fmt"
	"op-ai-gateway-connect/internal/cliversion"
	"op-ai-gateway-connect/internal/targetutil"
	"os"
)

// msgCLIHint follows a failure an outdated Codex CLI produces. No minimum
// version is named: none is documented, and the catalog fields Codex
// requires change between releases.
const msgCLIHint = "Gefundene Codex-CLI: %s (Version %s). Ältere Versionen lehnen den Gateway-Katalog ab; " +
	"die aktuelle Codex-App installieren oder mit --codex eine neuere CLI angeben."

// cliRejection marks a failure of the Codex CLI itself — catalog validation,
// `debug models`, or a config/batchWrite that errors (not one Codex answers
// with a non-ok status) — which is how an outdated CLI fails.
type cliRejection struct{ err error }

func (e *cliRejection) Error() string { return e.err.Error() }

func (e *cliRejection) Unwrap() error { return e.err }

// rejected marks err (nil stays nil) as a CLI rejection.
func rejected(err error) error {
	if err == nil {
		return nil
	}
	return &cliRejection{err}
}

// withCLIHint appends the found CLI and its version to a CLI rejection; the
// version is only read then, so a successful run starts no extra process.
//
// A timeout or cancellation gets no hint (it says nothing about the CLI's
// age), and neither does any error once ctx is spent: --version would not
// run, and "Version unbekannt" would only mislead.
func withCLIHint(ctx context.Context, err error, binary string) error {
	var rej *cliRejection
	if !errors.As(err, &rej) || ctx.Err() != nil || timedOut(err) {
		return err
	}
	version := "unbekannt"
	if v, ok := readVersion(ctx, binary); ok {
		version = v.String()
	}
	return &targetutil.WrappedError{Msg: err.Error() + " " + fmt.Sprintf(msgCLIHint, binary, version), Err: err}
}

// readVersion reads `codex --version` in a private, empty CODEX_HOME that
// is removed afterwards: even --version makes Codex create
// CODEX_HOME/tmp/arg0…, and the tool lets Codex write only into staging homes.
func readVersion(ctx context.Context, binary string) (cliversion.Version, bool) {
	dir, err := os.MkdirTemp("", "codex-version-")
	if err != nil {
		return cliversion.Version{}, false
	}
	defer func() { _ = os.RemoveAll(dir) }()
	env := codexEnv(dir)
	return cliversion.Read(ctx, binary, env, workDir(env))
}

// timedOut reports a timeout or cancellation anywhere in err's chain.
func timedOut(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, errTimeout)
}

// versionDetail is the Status detail for the CLI's version ("" when unknown).
func versionDetail(ctx context.Context, binary string) string {
	if v, ok := readVersion(ctx, binary); ok {
		return "Codex-CLI " + v.String()
	}
	return ""
}
