package computecmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/inngest/inngest/cmd/compute/internal/docker"
	cliauth "github.com/inngest/inngest/cmd/internal/auth"
	apiv2 "github.com/inngest/inngest/proto/gen/api/v2"
	"github.com/urfave/cli/v3"
)

const (
	pollInterval = 2 * time.Second

	buildReady  = "ready"
	buildFailed = "failed"
)

func pushCommand() *cli.Command {
	return &cli.Command{
		Name:      "push",
		Usage:     "Upload a local linux/amd64 image to Inngest",
		UsageText: "inngest image push name[:tag]",
		Description: `name is 1 to 63 characters matching ^[a-z0-9][a-z0-9._-]{0,62}$, with no
registry or '/', and not "default".  tag defaults to latest and is up to
128 characters matching ^[a-z0-9][a-z0-9._-]{0,127}$.

Launch the image by name (name:latest), name:tag,
name@sha256:<artifact digest>, or a bare sha256:<artifact digest>.`,
		Action: push,
	}
}

func push(ctx context.Context, cmd *cli.Command) error {
	if cmd.NArg() != 1 {
		return errors.New("expected one image reference; usage: inngest image push name[:tag]")
	}
	name, imageTag, err := parseRef(cmd.Args().First())
	if err != nil {
		return err
	}

	stdin, stdout, stderr := stdio(cmd)
	dc, err := docker.New(stdin, stdout, stderr)
	if err != nil {
		return err
	}

	api, err := newClient(ctx, nil)
	if err != nil {
		return err
	}

	return pushImage(ctx, stdout, dc, api, name, imageTag)
}

// pushImage uploads the local image name:imageTag and waits until Inngest
// has converted it.
func pushImage(ctx context.Context, stdout io.Writer, dc *docker.Client, api *client, name, imageTag string) error {
	ref := name + ":" + imageTag
	image, err := dc.Inspect(ctx, ref)
	if err != nil {
		return fmt.Errorf("%w; build it with `inngest image build -t %s <context>`", err, ref)
	}
	if image.Platform() != platform {
		return fmt.Errorf("%s is a %s image; images must be %s", ref, image.Platform(), platform)
	}

	fmt.Fprintf(stdout, "Exporting image %s...\n\n", ref)
	archive, err := os.CreateTemp("", "inngest-build-*.tar")
	if err != nil {
		return fmt.Errorf("create image archive: %w", err)
	}
	_ = archive.Close()
	defer os.Remove(archive.Name())

	if err := dc.Save(ctx, ref, archive.Name()); err != nil {
		return err
	}

	size, digest, err := fileDigest(archive.Name())
	if err != nil {
		return fmt.Errorf("hash image archive: %w", err)
	}

	created, err := api.createBuild(ctx, &apiv2.CreateBuildRequest{
		Name:            name,
		Tag:             imageTag,
		Architecture:    "amd64",
		UploadSizeBytes: size,
		UploadSha256:    digest,
	})
	if err != nil {
		return fmt.Errorf("create build: %w", err)
	}
	buildID := created.GetData().GetId()

	fmt.Fprintf(stdout, "Uploading image %s (%d bytes)...\n\n", ref, size)
	if err := uploadArchive(ctx, created.GetUploadUrl(), created.GetUploadHeaders(), archive.Name()); err != nil {
		return fmt.Errorf("upload image: %w", err)
	}

	b, err := api.commitBuild(ctx, name, buildID)
	if err != nil {
		return fmt.Errorf("commit build %s: %w", buildID, err)
	}

	fmt.Fprintf(stdout, "Converting image in build %s...\n\n", buildID)
	b, err = waitForBuild(ctx, api, b)
	if err != nil {
		return err
	}

	fmt.Fprintf(stdout, "Image %s is ready.  Artifact digest %s\n", ref, b.GetArtifactDigest())
	return nil
}

// waitForBuild polls the build until it is ready or failed.  stopping the
// CLI does not stop the build.  `inngest api get-build` shows its status.
func waitForBuild(ctx context.Context, api *client, b *apiv2.Build) (*apiv2.Build, error) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		switch b.GetStatus() {
		case buildReady:
			return b, nil
		case buildFailed:
			return nil, fmt.Errorf("build %s failed: %s", b.GetId(), b.GetError())
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
		next, err := api.getBuild(ctx, b.GetId())
		if err != nil {
			return nil, fmt.Errorf("get build %s: %w", b.GetId(), err)
		}
		b = next
	}
}

var errAuthRequired = errors.New("authentication required; log in with `inngest login`")

// newClient returns an API client that uses the stored login.  it checks the
// login once, and deploy calls it before docker runs, so no image is built
// that cannot be uploaded.  when there is no login and login is not nil, it
// calls login and checks again.
func newClient(ctx context.Context, login func(context.Context) error) (*client, error) {
	manager, err := cliauth.NewManager()
	if err != nil {
		return nil, err
	}
	issuer, err := cliauth.Issuer()
	if err != nil {
		return nil, err
	}
	resource := cliauth.Resource(issuer)
	// the session that authorized this deploy; a later login in another
	// terminal must not move the upload to a different account
	var sessionID string
	token := func(ctx context.Context) (string, error) {
		token, metadata, err := manager.AccessToken(ctx, resource)
		if errors.Is(err, cliauth.ErrNotLoggedIn) {
			return "", errAuthRequired
		}
		if err != nil {
			return "", err
		}
		if sessionID == "" {
			sessionID = metadata.SessionID
		} else if metadata.SessionID != sessionID {
			return "", errors.New("the Inngest login changed while deploying; run the command again to deploy with the new login")
		}
		return token, nil
	}
	_, err = token(ctx)
	if errors.Is(err, errAuthRequired) && login != nil {
		if loginErr := login(ctx); loginErr != nil {
			// keep the line people search for, after the reason
			return nil, errors.Join(loginErr, errAuthRequired)
		}
		_, err = token(ctx)
	}
	if err != nil {
		return nil, err
	}
	return &client{
		baseURL: resource,
		token:   token,
		env:     os.Getenv("INNGEST_ENV"),
		http:    &http.Client{},
	}, nil
}
