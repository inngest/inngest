package authcmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	cliauth "github.com/inngest/inngest/cmd/internal/auth"
	"github.com/urfave/cli/v3"
	"golang.org/x/oauth2"
)

func LoginCommand() *cli.Command {
	return &cli.Command{
		Name:  "login",
		Usage: "Log in to Inngest Cloud",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:  "no-browser",
				Usage: "Do not open the verification page",
			},
			&cli.BoolFlag{
				Name:  "force",
				Usage: "Start a new login when already logged in",
			},
			&cli.BoolFlag{
				Name:  "insecure-storage",
				Usage: "Store credentials in a user-only file when no OS credential store is available",
			},
		},
		Action: jsonAction(login),
	}
}

func LogoutCommand() *cli.Command {
	return &cli.Command{
		Name:   "logout",
		Usage:  "Log out of Inngest Cloud",
		Action: jsonAction(logout),
	}
}

func AuthCommand() *cli.Command {
	return &cli.Command{
		Name:  "auth",
		Usage: "Inspect CLI authentication",
		Commands: []*cli.Command{
			{
				Name:   "status",
				Usage:  "Show the current login",
				Action: jsonAction(status),
			},
		},
	}
}

func login(ctx context.Context, cmd *cli.Command) error {
	manager, err := cliauth.NewManager()
	if err != nil {
		return err
	}
	issuer, err := cliauth.Issuer()
	if err != nil {
		return err
	}
	resource := cliauth.Resource(issuer)
	if !cmd.Bool("force") {
		_, loadErr := manager.Store().Metadata()
		if loadErr != nil && !errors.Is(loadErr, cliauth.ErrNotLoggedIn) {
			return loadErr
		}
		if loadErr == nil {
			accessToken, metadata, tokenErr := manager.AccessToken(ctx, resource)
			if tokenErr == nil && manager.Validate(ctx, metadata, accessToken) == nil {
				return writeStatus(cmd, metadata, true, "already_authenticated")
			}
		}
	}

	metadata, err := deviceLogin(ctx, manager, issuer, loginOptions{
		out:             writer(cmd),
		json:            cmd.Bool("json"),
		noBrowser:       cmd.Bool("no-browser"),
		insecureStorage: cmd.Bool("insecure-storage"),
	})
	if err != nil {
		return err
	}
	return writeStatus(cmd, metadata, true, "authenticated")
}

type loginOptions struct {
	out             io.Writer
	json            bool
	noBrowser       bool
	insecureStorage bool
	// intent tells the approval page what the login is for, such as
	// "compute".  it only picks what the page shows first; the user still
	// chooses what to grant.
	intent string
}

// ComputeLogin logs in for `inngest deploy`.  the approval page shows the
// Inngest Compute card instead of the full permissions form.
func ComputeLogin(ctx context.Context, out io.Writer) error {
	manager, err := cliauth.NewManager()
	if err != nil {
		return err
	}
	issuer, err := cliauth.Issuer()
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, "Log in to deploy to Inngest Compute.")
	metadata, err := deviceLogin(ctx, manager, issuer, loginOptions{out: out, intent: "compute"})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s\n\n", statusText(metadata))
	return err
}

// openBrowser is replaced in tests
var openBrowser = cliauth.OpenBrowser

// storageError says how to log in when the OS credential store is unavailable.
func storageError(err error, opts loginOptions) error {
	switch {
	case opts.insecureStorage:
		return err
	case opts.intent == "compute":
		// `inngest deploy` has no --insecure-storage flag
		return fmt.Errorf("%w; on a trusted machine, run `inngest login --insecure-storage`, then deploy again", err)
	default:
		return fmt.Errorf("%w; retry with --insecure-storage only on a trusted machine", err)
	}
}

// deviceLogin runs the device flow and saves the new login.
func deviceLogin(ctx context.Context, manager *cliauth.Manager, issuer string, opts loginOptions) (*cliauth.Metadata, error) {
	if !opts.insecureStorage {
		if err := manager.Store().CheckKeyring(); err != nil {
			return nil, storageError(err, opts)
		}
	}
	resource := cliauth.Resource(issuer)
	oauthConfig := cliauth.OAuthConfig(issuer)
	ctx = manager.Context(ctx)
	device, err := oauthConfig.DeviceAuth(ctx, oauth2.SetAuthURLParam("resource", resource))
	if err != nil {
		return nil, fmt.Errorf("start device login: %w", err)
	}
	if err := writeVerification(opts, device); err != nil {
		return nil, err
	}
	if !opts.noBrowser {
		verificationURL := device.VerificationURIComplete
		if verificationURL == "" {
			verificationURL = device.VerificationURI
		}
		_ = openBrowser(withIntent(verificationURL, opts.intent))
	}
	token, err := oauthConfig.DeviceAccessToken(ctx, device, oauth2.SetAuthURLParam("resource", resource))
	if err != nil {
		var retrieve *oauth2.RetrieveError
		isRetrieve := errors.As(err, &retrieve)
		switch {
		case isRetrieve && retrieve.ErrorCode == "access_denied":
			return nil, errors.New("login was cancelled in the browser")
		// an HTTP timeout is also DeadlineExceeded, so check the code's own expiry
		case isRetrieve && retrieve.ErrorCode == "expired_token",
			errors.Is(err, context.DeadlineExceeded) && !device.Expiry.IsZero() && !time.Now().Before(device.Expiry):
			return nil, errors.New("login code expired before it was approved in the browser")
		}
		return nil, fmt.Errorf("complete device login: %w", err)
	}
	metadata, credential, err := cliauth.MetadataFromToken(issuer, resource, token)
	if err != nil {
		return nil, err
	}
	if opts.insecureStorage && !opts.json {
		_, _ = fmt.Fprintln(opts.out, "Warning: storing credentials in a plaintext user-only file. Use this only on a trusted machine or ephemeral environment.")
	}
	unlock, err := manager.Store().Lock(ctx)
	if err != nil {
		_ = manager.Revoke(ctx, metadata, credential)
		return nil, err
	}
	defer unlock()
	// the stored login may have changed while the browser was open
	previousMetadata, previousCredential, loadErr := manager.Store().Load()
	// save the new login before revoking the old one
	if err := manager.Store().Save(*metadata, *credential, opts.insecureStorage); err != nil {
		// do not leave an unusable server session behind
		_ = manager.Revoke(ctx, metadata, credential)
		return nil, storageError(err, opts)
	}
	if loadErr == nil && previousMetadata.SessionID != metadata.SessionID {
		if err := manager.Revoke(ctx, previousMetadata, previousCredential); err != nil {
			if opts.json {
				if writeErr := json.NewEncoder(opts.out).Encode(map[string]any{
					"type":    "warning",
					"message": "The previous session could not be revoked.",
				}); writeErr != nil {
					return nil, writeErr
				}
			} else {
				_, _ = fmt.Fprintln(opts.out, "Warning: the previous session could not be revoked and may remain active until it expires.")
			}
		}
	}
	return metadata, nil
}

// withIntent adds the login intent to a verification URL.
func withIntent(raw, intent string) string {
	if intent == "" {
		return raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	query := parsed.Query()
	query.Set("intent", intent)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func logout(ctx context.Context, cmd *cli.Command) error {
	manager, err := cliauth.NewManager()
	if err != nil {
		return err
	}
	unlock, err := manager.Store().Lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	metadata, err := manager.Store().Metadata()
	if errors.Is(err, cliauth.ErrNotLoggedIn) {
		if cmd.Bool("json") {
			return writeJSONLine(cmd, map[string]any{"type": "logout", "revoked": false})
		}
		_, err = fmt.Fprintln(writer(cmd), "Not logged in.")
		return err
	}
	if err != nil {
		return err
	}
	_, credential, revokeErr := manager.Store().Load()
	if revokeErr != nil && !errors.Is(revokeErr, cliauth.ErrNotLoggedIn) {
		return revokeErr
	}
	if revokeErr == nil {
		revokeErr = manager.Revoke(ctx, metadata, credential)
	}
	// local logout must work when the server is unavailable
	if err := manager.Store().Delete(metadata); err != nil {
		return errors.Join(revokeErr, err)
	}
	if cmd.Bool("json") {
		return writeJSONLine(cmd, map[string]any{
			"type":                      "logout",
			"revoked":                   revokeErr == nil,
			"local_credentials_removed": true,
		})
	}
	if revokeErr != nil {
		_, err = fmt.Fprintln(writer(cmd), "Logged out locally. The remote session could not be revoked and may remain active until it expires.")
		return err
	}
	_, err = fmt.Fprintln(writer(cmd), "Logged out.")
	return err
}

func status(ctx context.Context, cmd *cli.Command) error {
	manager, err := cliauth.NewManager()
	if err != nil {
		return err
	}
	metadata, err := manager.Store().Metadata()
	var accessToken string
	if err == nil {
		accessToken, metadata, err = manager.AccessToken(ctx, metadata.Resource)
	}
	if errors.Is(err, cliauth.ErrNotLoggedIn) {
		if cmd.Bool("json") {
			if err := writeJSONLine(cmd, map[string]any{"type": "auth_status", "authenticated": false}); err != nil {
				return err
			}
			return &ReportedError{}
		}
		return cliauth.ErrNotLoggedIn
	}
	if err != nil {
		return err
	}
	if err := manager.Validate(ctx, metadata, accessToken); err != nil {
		return err
	}
	return writeStatus(cmd, metadata, true, "auth_status")
}

func writeVerification(opts loginOptions, device *oauth2.DeviceAuthResponse) error {
	if opts.json {
		return json.NewEncoder(opts.out).Encode(map[string]any{
			"type":                      "verification",
			"user_code":                 device.UserCode,
			"verification_uri":          device.VerificationURI,
			"verification_uri_complete": device.VerificationURIComplete,
			"expires_at":                device.Expiry.Format(time.RFC3339),
			"interval_seconds":          device.Interval,
		})
	}
	_, err := fmt.Fprintf(
		opts.out,
		"Authorize at %s with code %s.\n",
		withIntent(device.VerificationURI, opts.intent),
		device.UserCode,
	)
	return err
}

func writeStatus(cmd *cli.Command, metadata *cliauth.Metadata, authenticated bool, eventType string) error {
	if cmd.Bool("json") {
		return writeJSONLine(cmd, map[string]any{
			"type":                   eventType,
			"authenticated":          authenticated,
			"account_id":             metadata.AccountID,
			"account_name":           metadata.AccountName,
			"resource":               metadata.Resource,
			"resource_boundary_mode": metadata.ResourceBoundaryMode,
			"workspace_id":           metadata.WorkspaceID,
			"workspace_name":         metadata.WorkspaceName,
			"session_expires_at":     metadata.SessionExpiresAt.Format(time.RFC3339),
		})
	}
	_, err := fmt.Fprintln(writer(cmd), statusText(metadata))
	return err
}

func statusText(metadata *cliauth.Metadata) string {
	boundary := "all environments"
	if metadata.ResourceBoundaryMode == "single_env" {
		boundary = metadata.WorkspaceName
		if strings.TrimSpace(boundary) == "" && metadata.WorkspaceID != nil {
			boundary = *metadata.WorkspaceID
		}
	}
	account := strings.TrimSpace(metadata.AccountName)
	if account == "" {
		account = metadata.AccountID
	}
	return fmt.Sprintf(
		"Logged in to %s with access to %s. Session expires %s.",
		account,
		boundary,
		metadata.SessionExpiresAt.Local().Format(time.RFC1123),
	)
}

func writeJSONLine(cmd *cli.Command, value any) error {
	return json.NewEncoder(writer(cmd)).Encode(value)
}

func writer(cmd *cli.Command) io.Writer {
	if cmd.Root().Writer != nil {
		return cmd.Root().Writer
	}
	return os.Stdout
}

// stops the cli from printing an error twice
type ReportedError struct{}

func (*ReportedError) Error() string {
	return ""
}

func jsonAction(action cli.ActionFunc) cli.ActionFunc {
	return func(ctx context.Context, cmd *cli.Command) error {
		err := action(ctx, cmd)
		if err == nil || !cmd.Bool("json") {
			return err
		}
		var reported *ReportedError
		if errors.As(err, &reported) {
			return err
		}
		if writeErr := writeJSONLine(cmd, map[string]any{"type": "error", "message": err.Error()}); writeErr != nil {
			return writeErr
		}
		return &ReportedError{}
	}
}
