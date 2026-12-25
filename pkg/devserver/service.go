package devserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/cli"
	chdriver "github.com/inngest/inngest/pkg/clickhouse/driver"
	"github.com/inngest/inngest/pkg/connect/auth"
	v0 "github.com/inngest/inngest/pkg/connect/rest/v0"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/deploy"
	"github.com/inngest/inngest/pkg/devserver/discovery"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/cron"
	"github.com/inngest/inngest/pkg/execution/history"
	"github.com/inngest/inngest/pkg/execution/runner"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/inngest"
	inngestversion "github.com/inngest/inngest/pkg/inngest/version"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/pubsub"
	"github.com/inngest/inngest/pkg/sdk"
	itrace "github.com/inngest/inngest/pkg/telemetry/trace"
	"github.com/inngest/inngest/pkg/update"
	"github.com/inngest/inngest/pkg/util"
	"github.com/mattn/go-isatty"
	"github.com/redis/rueidis"
	"go.opentelemetry.io/otel/propagation"
	"go.uber.org/fx"
)

type devserverParams struct {
	fx.In

	Opts       StartOpts
	Log        logger.Logger
	Runner     runner.Runner
	CQRS       cqrs.Manager
	Publisher  pubsub.Publisher
	Limits     *limitOverrides
	Clients    *redisClients
	History    history.Driver
	DualWrite  *dualWrite
	State      state.Manager
	Executor   execution.Executor
	Semaphores constraintapi.SemaphoreManager
	Croner     cron.CronManager
}

// newDevserver creates the service that syncs apps and handles events.  the
// API task serves its HTTP routes.
func newDevserver(p devserverParams) *devserver {
	opts := p.Opts
	// If the polling interval is 0, reset it to a sensible value to avoid
	// hammering the SDKs and burning CPU.
	if opts.PollInterval == 0 {
		opts.PollInterval = DefaultPollInterval
	}

	return &devserver{
		Opts:                    opts,
		Data:                    p.CQRS,
		DuckDB:                  p.DualWrite.readDB,
		ClickHouse:              p.DualWrite.clickHouse,
		stepLimitOverrides:      p.Limits.steps,
		stateSizeLimitOverrides: p.Limits.stateSize,
		Runner:                  p.Runner,
		State:                   p.State,
		Executor:                p.Executor,
		SemaphoreManager:        p.Semaphores,
		publisher:               p.Publisher,
		CronSyncer:              p.Croner,
		redisClient:             p.Clients.unsharded,
		historyWriter:           p.History,
		handlerLock:             &sync.Mutex{},
		log:                     p.Log,
	}
}

// devserver is an individual service which operates development-specific APIs.
//
// Usually, you would have the event API hosted separately to any other APIs.
// In the dev server, we only want one port open:  all APIs are hosted together
// in a single router on a single port.  This simplifies the CLI args (--port) and
// SDKs, as they can test and use a single URL.
type devserver struct {
	Opts StartOpts

	Data cqrs.Manager

	// DuckDB is the dual-write DuckDB connection (see setupDualWrite in
	// devserver.go) -- nil unless --duckdb dual-write started
	// successfully. Used by devapi.Info to report the "duckdb-insights"
	// feature flag.
	DuckDB *sql.DB

	// ClickHouse is the dual-write ClickHouse driver handle (see
	// setupClickHouseDualWrite in clickhouse.go) -- nil unless --clickhouse
	// dual-write started successfully.
	ClickHouse *chdriver.Handle

	stepLimitOverrides      map[string]int
	stateSizeLimitOverrides map[string]int

	// Runner stores the Runner
	Runner           runner.Runner
	State            state.Manager
	Executor         execution.Executor
	SemaphoreManager constraintapi.SemaphoreManager
	publisher        pubsub.Publisher
	CronSyncer       cron.CronSyncer
	redisClient      rueidis.Client

	historyWriter history.Driver

	// handlers are updated by the API (d.apiservice) when registering functions.
	handlers    []SDKHandler
	handlerLock *sync.Mutex

	// These options are used to configure the server's behaviour as a
	// single-node service instead of a dev environment.
	singleNodeServiceOpts *SingleNodeServiceOpts

	log logger.Logger
}

type SingleNodeServiceOpts struct {
	// PersistenceInterval is the interval at which the dev server will
	// snapshot the Redis queue to disk if it is using an in-memory Redis
	// instance.
	PersistenceInterval *time.Duration

	// Used to lock the snapshotting process.
	snapshotLock *sync.Mutex
}

func (d *devserver) Name() string {
	if d.IsSingleNodeService() {
		return "persistence"
	}

	if d.Opts.Config.ServerKind == "cloud" {
		return "inngest"
	}

	return "devserver"
}

func (d *devserver) PrettyName() string {
	// Single node service should return empty string
	if d.IsSingleNodeService() {
		return ""
	}

	if d.Opts.Config.ServerKind == "cloud" {
		return "Server"
	}

	return "Dev Server"
}

func (d *devserver) IsSingleNodeService() bool {
	return d.singleNodeServiceOpts != nil
}

func (d *devserver) HasSigningKey() bool {
	return d.Opts.SigningKey != nil && *d.Opts.SigningKey != ""
}

func (d *devserver) HasEventKeys() bool {
	return len(d.Opts.EventKeys) > 0
}

// Run syncs apps, and prints the server URLs to a terminal, until ctx is
// done.
func (d *devserver) Run(ctx context.Context) error {
	// Import Redis if we can and have persistence enabled
	if d.HasRedisSnapshotsEnabled() {
		_, _ = d.importRedisSnapshot(ctx)
	}

	// Autodiscover the URLs that are hosting Inngest SDKs on the local machine.
	if d.Opts.Autodiscover {
		go d.runDiscovery(ctx)
	}

	// Start persisting Redis data if we have an interval present.
	go d.startPersistenceRoutine(ctx)

	// Start polling the SDKs as the APIs are going live.
	go d.pollSDKs(ctx)

	// Add a nice output to the terminal.
	if isatty.IsTerminal(os.Stdout.Fd()) {
		go func() {
			<-time.After(25 * time.Millisecond)
			addr := fmt.Sprintf("%s:%d", d.Opts.Config.EventAPI.Addr, d.Opts.Config.EventAPI.Port)
			prettyName := d.PrettyName()
			if prettyName != "" {
				prettyName = " " + prettyName
			}

			fmt.Println("")
			fmt.Println("")
			fmt.Print(cli.BoldStyle.Render(fmt.Sprintf("\tInngest%s online ", prettyName)))
			if d.Opts.NoUI {
				fmt.Printf("%s\n\n", cli.TextStyle.Render(fmt.Sprintf("at %s, web UI and GraphQL API endpoint disabled:", addr)))
			} else {
				fmt.Printf("%s\n\n", cli.TextStyle.Render(fmt.Sprintf("at %s, visible at the following URLs:", addr)))
			}
			for n, ip := range localIPs() {
				style := cli.BoldStyle
				if n > 0 {
					style = cli.TextStyle
				}
				fmt.Print(style.Render(fmt.Sprintf("\t - http://%s:%d", ip.IP.String(), d.Opts.Config.EventAPI.Port)))
				if ip.IP.IsLoopback() {
					fmt.Print(cli.TextStyle.Render(fmt.Sprintf(" (http://localhost:%d)", d.Opts.Config.EventAPI.Port)))
				}
				fmt.Println("")
			}
			fmt.Println("")
			if d.Opts.Autodiscover {
				fmt.Printf("\tScanning for available serve handlers.\n")
				fmt.Printf("\tTo disable scanning run `inngest dev` with flags: --no-discovery -u <your-serve-url>")
				fmt.Println("")
			}
			fmt.Println("")

			if d.Opts.RequireKeys {
				if !d.HasSigningKey() {
					fmt.Println(cli.WarningStyle.Render("\tWARNING: No signing key provided. Syncs and runs will not function.\n\t\t Add a signing key with a flag, environment variable, or config file.\n"))
				}
				if !d.HasEventKeys() {
					fmt.Println(cli.WarningStyle.Render("\tWARNING: No event keys provided. Events will not be accepted.\n\t\t Add event keys with a flag, environment variable, or config file.\n"))
				}
			}

			update.Notify(os.Stderr, inngestversion.Version)
		}()
	}

	<-ctx.Done()

	return nil
}

// Stop exports a Redis snapshot when snapshots are enabled.  call it after
// Run returns.
func (d *devserver) Stop(ctx context.Context) error {
	if d.HasRedisSnapshotsEnabled() {
		return d.exportRedisSnapshot(ctx)
	}

	return nil
}

// HasRedisSnapshotsEnabled returns true if Redis is persisted via snapshots to the database.
// External redis-servers do not require snapshots.
func (d *devserver) HasRedisSnapshotsEnabled() bool {
	return d.singleNodeServiceOpts != nil && d.singleNodeServiceOpts.PersistenceInterval != nil
}

func (d *devserver) startPersistenceRoutine(ctx context.Context) {
	if !d.HasRedisSnapshotsEnabled() {
		return
	}

	ticker := time.NewTicker(*d.singleNodeServiceOpts.PersistenceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := d.exportRedisSnapshot(ctx); err != nil {
				d.log.Error("error exporting Redis snapshot", "error", err)
			}
		case <-ctx.Done():
			return
		}
	}
}

// runDiscovery attempts to run autodiscovery while the dev server is running.
//
// This lets the dev server start and wait for the SDK server to come up at
// any point.
func (d *devserver) runDiscovery(ctx context.Context) {
	d.log.Info("autodiscovering locally hosted SDKs")
	pollInterval := time.Duration(d.Opts.PollInterval) * time.Second
	for d.Opts.Autodiscover {
		if ctx.Err() != nil {
			return
		}
		// If we have found any app, disable auto-discovery
		apps, err := d.Data.GetApps(ctx, consts.DevServerEnvID, nil)
		if err == nil && len(apps) > 0 {
			d.log.Info("apps synced, disabling auto-discovery")
			d.Opts.Autodiscover = false
		} else {
			_ = discovery.Autodiscover(ctx)
		}

		<-time.After(pollInterval)
	}
}

// pollSDKs hits each SDK's register endpoint, asking them to communicate with
// the dev server to re-register their functions.
func (d *devserver) pollSDKs(ctx context.Context) {
	pollInterval := time.Duration(d.Opts.PollInterval) * time.Second

	sk := ""
	if d.Opts.SigningKey != nil {
		sk = *d.Opts.SigningKey
	}

	// -u URLs must be pinged once even when --no-poll and the saved app has
	// no error. The startup upsert used to force that ping by writing
	// error=unreachable; a named row now keeps its stored error, so the
	// first ping is tracked here instead of on the row.
	pendingFirstSync := map[string]struct{}{}

	// Initially, add every app started with the `-u` flag
	for _, url := range d.Opts.URLs {
		// URLs must contain a protocol. If not, add http since very few apps
		// use https during development
		if !strings.Contains(url, "://") {
			url = "http://" + url
		}

		// Normalize the URL so that default ports (e.g. :80, :443) are
		// stripped and localhost variants are unified before deriving the
		// placeholder app ID.
		url = util.NormalizeAppURL(url, false)
		pendingFirstSync[url] = struct{}{}

		// Create a new app which holds the error message.
		params := cqrs.UpsertAppParams{
			ID:  inngest.DeterministicAppUUID(url),
			Url: url,
			Error: sql.NullString{
				Valid:  true,
				String: deploy.DeployErrUnreachable.Error(),
			},
		}
		if _, err := d.Data.UpsertApp(ctx, params); err != nil {
			d.log.Error("error inserting app from scan", "error", err)
		}
	}

	// Then poll for every added app (including apps added via the `-u` flag and via the
	// UI), plus run autodiscovery.
	for {
		if ctx.Err() != nil {
			return
		}

		urls := map[string]struct{}{}
		if apps, err := d.Data.GetApps(ctx, consts.DevServerEnvID, nil); err == nil {
			for _, app := range apps {
				if app.Method == enums.AppMethodConnect.String() || app.Method == enums.AppMethodAPI.String() || app.Method == enums.AppMethodInngestServe.String() {
					continue
				}

				// We've seen this URL.
				urls[app.Url] = struct{}{}

				_, firstSync := pendingFirstSync[app.Url]
				if firstSync {
					delete(pendingFirstSync, app.Url)
				}
				if !shouldPollSDK(d.Opts.Poll, app.Error.String, firstSync) {
					continue
				}

				// Make a new PUT request to each app, indicating that the
				// SDK should push functions to the dev server.
				res := deploy.Ping(ctx, app.Url, d.Opts.Config.ServerKind, sk, d.Opts.RequireKeys)
				if res.Err != nil {
					_, _ = d.Data.UpdateAppError(ctx, cqrs.UpdateAppErrorParams{
						ID: app.ID,
						Error: sql.NullString{
							String: res.Err.Error(),
							Valid:  true,
						},
					})
				}
			}
		}

		// Attempt to add new apps for each discovered URL that's _not_ already
		// an app.
		if d.Opts.Autodiscover {
			for u := range discovery.URLs() {
				if _, ok := urls[u]; ok {
					continue
				}

				res := deploy.Ping(ctx, u, d.Opts.Config.ServerKind, sk, d.Opts.RequireKeys)

				// If there was an SDK error then we should still ensure the app
				// exists. Otherwise, users will have a harder time figuring out
				// why the Dev Server can't find their app.
				if res.Err != nil && res.IsSDK {
					upsertErroredApp(ctx, d.Data, u, res.Err)
				}
			}
		}
		<-time.After(pollInterval)
	}
}

// shouldPollSDK reports whether this iteration should ask the SDK to sync.
// firstSync is the one startup ping for an explicit -u URL. After that,
// --no-poll skips apps whose saved error is empty.
func shouldPollSDK(poll bool, appError string, firstSync bool) bool {
	if firstSync {
		return true
	}
	return poll || len(appError) > 0
}

func (d *devserver) HandleEvent(ctx context.Context, e *event.Event, seed *event.SeededID) (string, error) {
	// ctx is the request context, so we need to re-add
	// the caller here.
	l := d.log.With("caller", d.Name())
	ctx = logger.WithStdlib(ctx, l)

	l.Debug("handling event", "event", e.Name)

	trackedEvent := event.NewBaseTrackedEvent(*e, seed)

	byt, err := json.Marshal(trackedEvent)
	if err != nil {
		l.Error("error unmarshalling event as JSON", "error", err)
		return "", err
	}

	l.Info("publishing event",
		"event_name", trackedEvent.GetEvent().Name,
		"internal_id", trackedEvent.GetInternalID().String(),
		"external_id", trackedEvent.GetEvent().ID,
		"event", trackedEvent.GetEvent(),
	)

	if d.Data != nil {
		evt := cqrs.ConvertFromEvent(trackedEvent.GetInternalID(), trackedEvent.GetEvent())
		evt.Pending = true
		if err := d.Data.InsertEvent(ctx, evt); err != nil {
			l.Error("error persisting event", "error", err, "internal_id", trackedEvent.GetInternalID().String())
			return "", err
		}
	}

	carrier := itrace.NewTraceCarrier()
	itrace.UserTracer().Propagator().Inject(ctx, propagation.MapCarrier(carrier.Context))

	err = d.publisher.Publish(
		ctx,
		d.Opts.Config.EventStream.Service.TopicName(),
		pubsub.Message{
			Name:      event.EventReceivedName,
			Data:      string(byt),
			Timestamp: time.Now(),
			Metadata: map[string]any{
				consts.OtelPropagationKey: carrier,
				consts.EventPendingKey:    d.Data != nil,
			},
		},
	)
	if err != nil && d.Data != nil {
		// The sender gets an error and may retry, so don't run this one too.
		if err := d.Data.FinishPendingEvent(ctx, trackedEvent.GetInternalID()); err != nil {
			l.Error("error finishing pending event", "error", err, "internal_id", trackedEvent.GetInternalID().String())
		}
	}

	return trackedEvent.GetInternalID().String(), err
}

func (d *devserver) exportRedisSnapshot(ctx context.Context) (err error) {
	d.singleNodeServiceOpts.snapshotLock.Lock()
	defer d.singleNodeServiceOpts.snapshotLock.Unlock()

	var (
		snapshotID cqrs.SnapshotID
		snapshot   = make(map[string]cqrs.SnapshotValue)
		l          = d.log.With("caller", d.Name())
	)

	d.log.Info("exporting Redis snapshot")
	defer func() {
		if err != nil {
			l.Error("error exporting Redis snapshot", "error", err)
		}

		jsonData, _ := json.Marshal(snapshot)
		humanSize := fmt.Sprintf("%.2fKB", float64(len(jsonData))/1024)
		d.log.Info("exported Redis snapshot", "size", humanSize, "snapshot_id", snapshotID.String())
	}()

	// Get a dedicated client for this operation, which should block all other
	// operations if we only have a pool size of 1.
	rc, _ := d.redisClient.Dedicate()
	defer func() {
		// We'd usually call `done()` to release the client to the pool, but
		// let's just close the entire connection here to ensure nothing else
		// can write.
		rc.Close()
	}()

	// Give an arbitrary amount of time to allow for any writes to finish
	<-time.After(150 * time.Millisecond)

	cmd := rc.B().Keys().Pattern("*").Build()
	keys, err := rc.Do(ctx, cmd).AsStrSlice()
	if err != nil {
		err = fmt.Errorf("error getting keys: %w", err)
		return err
	}

	for _, key := range keys {
		typeCmd := rc.B().Type().Key(key).Build()
		var typ string
		typ, err = rc.Do(ctx, typeCmd).ToString()
		if err != nil {
			err = fmt.Errorf("error getting type for key %s: %w", key, err)
			return err
		}

		switch typ {
		case "string":
			getCmd := rc.B().Get().Key(key).Build()
			var val string
			val, err = rc.Do(ctx, getCmd).ToString()
			if err != nil {
				err = fmt.Errorf("error getting value for string key %s: %w", key, err)
				return err
			}
			snapshot[key] = cqrs.SnapshotValue{
				Type:  typ,
				Value: val,
			}
		case "list":
			lrangeCmd := rc.B().Lrange().Key(key).Start(0).Stop(-1).Build()
			var vals []string
			vals, err = rc.Do(ctx, lrangeCmd).AsStrSlice()
			if err != nil {
				err = fmt.Errorf("error getting values for list key %s: %w", key, err)
				return err
			}
			snapshot[key] = cqrs.SnapshotValue{
				Type:  typ,
				Value: vals,
			}
		case "set":
			smembersCmd := rc.B().Smembers().Key(key).Build()
			var vals []string
			vals, err = rc.Do(ctx, smembersCmd).AsStrSlice()
			if err != nil {
				err = fmt.Errorf("error getting values for set key %s: %w", key, err)
				return err
			}
			snapshot[key] = cqrs.SnapshotValue{
				Type:  typ,
				Value: vals,
			}
		case "zset":
			zrangeCmd := rc.B().Zrange().Key(key).Min("-inf").Max("+inf").Byscore().Withscores().Build()
			var vals []string
			vals, err = rc.Do(ctx, zrangeCmd).AsStrSlice()
			if err != nil {
				err = fmt.Errorf("error getting values for zset key %s: %w", key, err)
				return err
			}
			snapshot[key] = cqrs.SnapshotValue{
				Type:  typ,
				Value: vals,
			}
		case "hash":
			hgetallCmd := rc.B().Hgetall().Key(key).Build()
			var rawVals map[string]rueidis.RedisMessage
			rawVals, err = rc.Do(ctx, hgetallCmd).AsMap()
			if err != nil {
				err = fmt.Errorf("error getting values for hash key %s: %w", key, err)
				return err
			}
			vals := make(map[string]string, len(rawVals))
			for k, v := range rawVals {
				strVal, _ := v.ToString()
				vals[k] = strVal
			}
			snapshot[key] = cqrs.SnapshotValue{
				Type:  typ,
				Value: vals,
			}
		case "none":
			// the key was deleted between fetching keys and fetching its
			// type. For now we continue and ignore it; we should make sure
			// the client is read-only before we try to dump.
		default:
			err = fmt.Errorf("unsupported type: %s", typ)
			return err
		}
	}

	snapshotID, err = d.Data.InsertQueueSnapshot(ctx, cqrs.InsertQueueSnapshotParams{
		Snapshot: snapshot,
	})
	if err != nil {
		err = fmt.Errorf("error inserting queue snapshot: %w", err)
		return err
	}

	return err
}

func (d *devserver) importRedisSnapshot(ctx context.Context) (imported bool, err error) {
	d.singleNodeServiceOpts.snapshotLock.Lock()
	defer d.singleNodeServiceOpts.snapshotLock.Unlock()

	l := d.log.With("caller", d.Name())
	l.Info("importing Redis snapshot")

	snapshot, err := d.Data.GetLatestQueueSnapshot(ctx)
	defer func() {
		if err != nil {
			l.Error("error importing Redis snapshot", "error", err)
		} else if imported {
			jsonData, _ := json.Marshal(snapshot)
			humanSize := fmt.Sprintf("%.2fKB", float64(len(jsonData))/1024)
			l.Info("imported Redis snapshot", "size", humanSize)
		} else {
			l.Info("no snapshot to import")
		}
	}()
	if err != nil {
		err = fmt.Errorf("error getting latest queue snapshot: %w", err)
		return imported, err
	}
	if snapshot == nil {
		return imported, err
	}

	rc, done := d.redisClient.Dedicate()
	defer done()

	for key, data := range *snapshot {
		switch data.Type {
		case "string":
			strVal := data.Value.(string)
			setCmd := rc.B().Set().Key(key).Value(strVal).Build()
			err = rc.Do(ctx, setCmd).Error()
			if err != nil {
				err = fmt.Errorf("error setting string key %s: %w", key, err)
				return imported, err
			}

		case "list":
			vals := data.Value.([]interface{})
			strValues := make([]string, len(vals))
			for i, v := range vals {
				strVal, _ := v.(string)
				strValues[i] = strVal
			}
			rpushCmd := rc.B().Rpush().Key(key).Element(strValues...).Build()
			err = rc.Do(ctx, rpushCmd).Error()
			if err != nil {
				err = fmt.Errorf("error pushing to list key %s: %w", key, err)
				return imported, err
			}

		case "set":
			vals := data.Value.([]interface{})
			strValues := []string{}
			for _, v := range vals {
				if strVal, ok := v.(string); ok {
					strValues = append(strValues, strVal)
				} else {
					l.Warn("skipping non-string value in set for key", "key", key, "value", v)
				}
			}
			saddCmd := rc.B().Sadd().Key(key).Member(strValues...).Build()
			err = rc.Do(ctx, saddCmd).Error()
			if err != nil {
				err = fmt.Errorf("error adding to set key %s: %w", key, err)
				return imported, err
			}

		case "zset":
			vals := data.Value.([]interface{})
			zaddCmd := rc.B().Zadd().Key(key).ScoreMember()
			for i := 0; i < len(vals); i += 2 {
				member := vals[i].(string)
				score, _ := strconv.ParseFloat(vals[i+1].(string), 64)
				zaddCmd = zaddCmd.ScoreMember(score, member)
			}
			err = rc.Do(ctx, zaddCmd.Build()).Error()
			if err != nil {
				err = fmt.Errorf("error adding to zset key %s: %w", key, err)
				return imported, err
			}

		case "hash":
			values := data.Value.(map[string]interface{})
			hmsetCmd := rc.B().Hmset().Key(key).FieldValue()
			for k, v := range values {
				strVal, _ := v.(string)
				hmsetCmd = hmsetCmd.FieldValue(k, strVal)
			}
			err = rc.Do(ctx, hmsetCmd.Build()).Error()
			if err != nil {
				err = fmt.Errorf("error setting hash key %s: %w", key, err)
				return imported, err
			}

		default:
			err = fmt.Errorf("unsupported key type: %s", data.Type)
			return imported, err
		}
	}

	imported = true

	return imported, err
}

func (d *devserver) AuthenticateRequest(_ context.Context, _, _ string) (*auth.Response, error) {
	return &auth.Response{
		AccountID: consts.DevServerAccountID,
		EnvID:     consts.DevServerEnvID,
	}, nil
}

func (d *devserver) RetrieveConnectEntitlements(_ context.Context, _ *auth.Response) (auth.Entitlements, error) {
	return auth.Entitlements{
		ConnectionAllowed: true,
	}, nil
}

func (d *devserver) RetrieveGateway(_ context.Context, opts v0.RetrieveGatewayOpts) (string, *url.URL, error) {
	parsed, err := url.Parse(fmt.Sprintf("ws://%s:%d/v0/connect", d.Opts.ConnectGatewayHost, d.Opts.ConnectGatewayPort))
	if err != nil {
		return "", nil, err
	}

	// Devserver-specific convenience implementation: If request host was included in the Start request,
	// use this instead of the default loopback address. This is important for scenarios where the devserver
	// needs to be accessed from within a Docker container.
	if opts.RequestHost != "" {
		parts := strings.Split(opts.RequestHost, ":")
		if len(parts) > 0 {
			parsed.Host = fmt.Sprintf("%s:%d", parts[0], d.Opts.ConnectGatewayPort)
		}
	}

	return "gw-dev", parsed, nil
}

// SDKHandler represents a handler that has registered with the dev server.
type SDKHandler struct {
	Functions []string            `json:"functionIDs"`
	SDK       sdk.RegisterRequest `json:"sdk"`
	CreatedAt time.Time           `json:"createdAt"`
	UpdatedAt time.Time           `json:"updatedAt"`
}

func localIPs() []*net.IPNet {
	ips := []*net.IPNet{}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ips
	}
	for _, address := range addrs {
		// check the address type and if it is not a loopback the display it
		if ipnet, ok := address.(*net.IPNet); ok {
			if ipnet.IP.To4() != nil {
				ips = append(ips, ipnet)
			}
		}
	}

	return ips
}

func upsertErroredApp(
	ctx context.Context,
	mgr cqrs.Manager,
	appURL string,
	pingError error,
) {
	l := logger.StdlibLogger(ctx)
	tx, err := mgr.WithTx(ctx)
	if err != nil {
		l.Error("error creating transaction", "error", err)
		return
	}

	rollback := func(ctx context.Context) {
		if err := tx.Rollback(ctx); err != nil {
			l.Error("error rolling back transaction", "error", err)
		}
	}

	app, err := tx.GetAppByURL(ctx, consts.DevServerEnvID, appURL)
	if err == sql.ErrNoRows {
		// App doesn't exist so create it.
		_, err = tx.UpsertApp(ctx, cqrs.UpsertAppParams{
			Error: sql.NullString{
				String: pingError.Error(),
				Valid:  true,
			},
			ID:  inngest.DeterministicAppUUID(util.NormalizeAppURL(appURL, false)),
			Url: appURL,
		})
		if err != nil {
			l.Error("error inserting app", "error", err)
			rollback(ctx)
			return
		}

		if err = tx.Commit(ctx); err != nil {
			l.Error("error inserting app", "error", err)
			rollback(ctx)
			return
		}

		return
	}

	if err != nil {
		l.Error("error getting app", "error", err)
		rollback(ctx)
		return
	}
	_, err = tx.UpdateAppError(ctx, cqrs.UpdateAppErrorParams{
		ID: app.ID,
		Error: sql.NullString{
			String: pingError.Error(),
			Valid:  true,
		},
	})
	if err != nil {
		l.Error("error updating app", "error", err)
		rollback(ctx)
		return
	}

	if err = tx.Commit(ctx); err != nil {
		l.Error("error updating app", "error", err)
		rollback(ctx)
		return
	}
}
