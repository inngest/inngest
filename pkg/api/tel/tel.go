package tel

import (
	"context"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/inngest/clistate"
	"github.com/inngest/inngest/pkg/inngest/version"
	"github.com/inngest/inngestgo"
	"github.com/urfave/cli/v3"
)

const (
	CommandExecutedEventName   = "cli/command.executed"
	CICommandExecutedEventName = "cli/ci.command.executed"
)

var (
	key = "5_Jx-3FAkDMeddntV-KlZy1sbjY8UU1cqn2viGMPlv9Gq-0tWYaukPkUVbD04Zo-1SO2AF2dwnMv7rcHyhJzVQ"
)

var (
	client inngestgo.Client
	wg     *sync.WaitGroup
)

func init() {
	wg = &sync.WaitGroup{}

	var err error
	client, err = inngestgo.NewClient(inngestgo.ClientOpts{
		AppID:    "tel",
		EventKey: &key,
		// without this, INNGEST_DEV in the user's shell sends our telemetry to
		// their local dev server.
		Dev: new(false),
	})
	if err != nil {
		panic(err)
	}
}

// Metadata holds telemetry context.
type Metadata struct {
	AccountID  string         `json:"account_id"`
	DeviceID   string         `json:"device_id"`
	CLIVersion string         `json:"cli_version"`
	Cmd        string         `json:"cmd"`
	OS         string         `json:"os"` // the OS of the system
	Context    map[string]any `json:"context"`
}

func NewMetadata(ctx context.Context) *Metadata {
	var accountID string
	var deviceID string
	// Set account ID if not empty
	if clistate.AccountID(ctx) != nil {
		accountID = clistate.AccountID(ctx).String()
	}
	if clistate.ClientID(ctx) != nil {
		deviceID = clistate.ClientID(ctx).String()
	}
	return &Metadata{
		CLIVersion: version.Print(),
		OS:         runtime.GOOS,
		AccountID:  accountID,
		DeviceID:   deviceID,
		Context:    map[string]any{},
	}
}

func FormatCommand(cmd *cli.Command) string {
	// Build command path similar to cobra's CommandPath()
	cmdPath := "inngest"
	if cmd != nil && cmd.Args().Len() > 0 {
		cmdPath += " " + cmd.Args().Get(0)
	}
	return cmdPath
}

func (m *Metadata) Event(name string) inngestgo.Event {
	return inngestgo.Event{
		Name: name,
		Data: map[string]any{
			"account_id":  m.AccountID,
			"device_id":   m.DeviceID,
			"cli_version": m.CLIVersion,
			"cmd":         m.Cmd,
			"os":          m.OS,
			"context":     m.Context,
		},
		Timestamp: time.Now().UnixMilli(),
		Version:   "2022-12-16",
	}
}

func SendEvent(ctx context.Context, name string, m *Metadata) {
	if !Enabled() {
		return
	}
	evt := m.Event(name)
	Send(ctx, evt)
}

func SendCmdExecutedEvent(ctx context.Context, cmd *cli.Command) {
	SendCommandExecutedEvent(ctx, FormatCommand(cmd), nil)
}

func SendCommandExecutedEvent(ctx context.Context, command string, eventContext map[string]any) {
	m := NewMetadata(ctx)
	m.Cmd = command
	if eventContext != nil {
		m.Context = eventContext
	}
	name := CommandExecutedEventName
	if isCI() {
		name = CICommandExecutedEventName
	}
	Send(ctx, m.Event(name))
}

func Send(ctx context.Context, e inngestgo.Event) {
	if Disabled() {
		return
	}

	wg.Add(1)
	go func() {
		_, _ = client.Send(ctx, e)
		defer wg.Done()
	}()
}

// SendAndWait sends an event and returns when the send ends or ctx is done.
// Wait does not wait for this send, so an offline machine cannot block the exit
// of the process for longer than ctx allows.
func SendAndWait(ctx context.Context, e inngestgo.Event) {
	if !Enabled() {
		return
	}

	// client.Send ignores ctx and retries, so it runs in its own goroutine.
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = client.Send(ctx, e)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// Enabled returns whether SendEvent and SendAndWait send events.  telemetry
// can be disabled, and only command events are sent from CI.
func Enabled() bool {
	return !Disabled() && !isCI()
}

func Wait() {
	wg.Wait()
}

func isCI() bool {
	return os.Getenv("CI") == "true"
}

// Disabled returns whether telemetry is disabled.
func Disabled() bool {
	if version.Version == "dev" && version.Hash == "" {
		return true
	}
	return os.Getenv("DO_NOT_TRACK") != ""
}
