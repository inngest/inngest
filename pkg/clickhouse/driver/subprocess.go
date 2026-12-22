package driver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

const (
	subprocessMaxPortAttempts          = 3
	subprocessShutdownTimeout          = 10 * time.Second
	subprocessCancelledShutdownTimeout = 2 * time.Second
	subprocessPingPollInterval         = 25 * time.Millisecond
	subprocessStderrTailBytes             = 16 << 10
	subprocessErrLogTailBytes             = 4 << 10
	subprocessMarkCacheBytes              = 64 << 20 // 64 MiB
	defaultSubprocessMaxServerMemoryRatio = 0.5
	managedDirMarker                      = ".inngest-clickhouse-managed"
	subprocessKillWaitTimeout             = 2 * time.Second
	supervisorExitChildNotStopped         = 75
)

type serverConfigParams struct {
	HTTPPort             int
	TCPPort              int
	DataPath             string
	TmpPath              string
	UserFilesPath        string
	FormatSchemas        string
	LogPath              string
	ErrorLogPath         string
	UsersXMLPath         string
	LocalAccessPath      string
	MaxServerMemoryBytes uint64
	MaxServerMemoryRatio float64
}

type usersConfigParams struct {
	AdminPassword string
	Limits        ResourceLimits
}

func openSubprocess(ctx context.Context, opts Options) (*Handle, error) {
	dbName := opts.Database
	if dbName == "" {
		dbName = defaultDatabase
	}
	if err := validateIdentifier(dbName); err != nil {
		return nil, err
	}

	// Always resolve cached binaries from DefaultCacheDir() (0700 per-user cache)
	// rather than opts.StateDir (e.g. ./.inngest inside a project repository) so
	// `inngest clickhouse download` and `inngest dev --clickhouse` share one cache
	// and a repo cannot smuggle an executable under ./.inngest/bin/clickhouse.
	binPath, err := ResolveBinary(ctx, opts.BinaryPath, "")
	if err != nil {
		return nil, err
	}

	var (
		dataDir       string
		runtimeCfgDir string
		lockFile      *os.File
	)
	if opts.Persist {
		if opts.StateDir == "" {
			return nil, errors.New("clickhouse: StateDir is required when Persist is true")
		}
		dataDir = filepath.Join(opts.StateDir, "clickhouse")
		if err := ensureDirNoSymlink(dataDir, 0o750); err != nil {
			return nil, fmt.Errorf("clickhouse: creating persistent data dir: %w", err)
		}
		lockFile, err = acquireDataDirLock(dataDir)
		if err != nil {
			return nil, err
		}
		if err := writeManagedDirMarker(dataDir); err != nil {
			releaseDataDirLock(lockFile)
			return nil, err
		}
		if !reapStalePIDFile(filepath.Join(dataDir, "clickhouse.pid"), filepath.Join(dataDir, "config.xml")) {
			releaseDataDirLock(lockFile)
			return nil, fmt.Errorf("clickhouse: unable to verify or stop existing process referenced by %q", filepath.Join(dataDir, "clickhouse.pid"))
		}
	} else {
		sweepStaleEphemeralDirs()
		dataDir, err = os.MkdirTemp("", "inngest-clickhouse-*")
		if err != nil {
			return nil, fmt.Errorf("clickhouse: creating ephemeral data dir: %w", err)
		}
		lockFile, err = acquireDataDirLock(dataDir)
		if err != nil {
			_ = os.RemoveAll(dataDir)
			return nil, err
		}
		if err := writeManagedDirMarker(dataDir); err != nil {
			_ = os.RemoveAll(dataDir)
			releaseDataDirLock(lockFile)
			return nil, err
		}
	}

	cleanupDir := func(removeDirs bool) {
		if removeDirs {
			if runtimeCfgDir != "" {
				_ = os.RemoveAll(runtimeCfgDir)
			}
			if !opts.Persist {
				_ = os.RemoveAll(dataDir)
			}
		}
		releaseDataDirLock(lockFile)
		lockFile = nil
	}

	// Store generated config.xml, users.xml, and ClickHouse's SQL-managed
	// local_directory access storage in a fresh 0700 per-start dir outside
	// dataDir so planted config.d/, users.d/, or access/*.sql files inside a
	// persistent repo-local .inngest/clickhouse/ state dir can never be loaded
	// by ClickHouse to override server config, inject users, or widen grants.
	runtimeCfgDir, err = os.MkdirTemp("", "inngest-clickhouse-cfg-*")
	if err != nil {
		cleanupDir(true)
		return nil, fmt.Errorf("clickhouse: creating runtime config dir: %w", err)
	}
	if err := os.Chmod(runtimeCfgDir, 0o700); err != nil {
		cleanupDir(true)
		return nil, fmt.Errorf("clickhouse: setting permissions on runtime config dir: %w", err)
	}
	runtimeAccessDir := filepath.Join(runtimeCfgDir, "access")
	if err := os.Mkdir(runtimeAccessDir, 0o700); err != nil {
		cleanupDir(true)
		return nil, fmt.Errorf("clickhouse: creating runtime access dir: %w", err)
	}

	for _, sub := range []string{"data", "tmp", "user_files", "format_schemas", "logs"} {
		if err := ensureDirNoSymlink(filepath.Join(dataDir, sub), 0o750); err != nil {
			cleanupDir(true)
			return nil, fmt.Errorf("clickhouse: creating subdir %q: %w", sub, err)
		}
	}

	adminPass, err := randomHexPassword(24)
	if err != nil {
		cleanupDir(true)
		return nil, err
	}
	rwPass, err := randomHexPassword(24)
	if err != nil {
		cleanupDir(true)
		return nil, err
	}
	roPass, err := randomHexPassword(24)
	if err != nil {
		cleanupDir(true)
		return nil, err
	}
	insightsPass, err := randomHexPassword(24)
	if err != nil {
		cleanupDir(true)
		return nil, err
	}

	usersXML, err := renderUsersXML(usersConfigParams{
		AdminPassword: adminPass,
		Limits:        opts.ResourceLimits,
	})
	if err != nil {
		cleanupDir(true)
		return nil, err
	}
	usersPath := filepath.Join(runtimeCfgDir, "users.xml")
	if err := writeFileNoFollowAtomic(runtimeCfgDir, "users.xml", []byte(usersXML), 0o600); err != nil {
		cleanupDir(true)
		return nil, fmt.Errorf("clickhouse: writing users.xml: %w", err)
	}

	errLogPath := filepath.Join(dataDir, "logs", "clickhouse-server.err.log")

	var (
		proc     *managedProcess
		tcpPort  int
		httpPort int
		startErr error
	)
	for attempt := 0; attempt < subprocessMaxPortAttempts; attempt++ {
		// If a previous attempt handed lockFile to a supervisor that exited on
		// a port-bind race, re-acquire the lock before retrying.
		if lockFile == nil {
			lockFile, err = acquireDataDirLock(dataDir)
			if err != nil {
				cleanupDir(true)
				return nil, err
			}
		}

		tcpPort, httpPort, err = allocateFreePorts()
		if err != nil {
			cleanupDir(true)
			return nil, err
		}

		cfgXML, err := renderServerConfigXML(serverConfigParams{
			HTTPPort:             httpPort,
			TCPPort:              tcpPort,
			DataPath:             filepath.Join(dataDir, "data") + string(filepath.Separator),
			TmpPath:              filepath.Join(dataDir, "tmp") + string(filepath.Separator),
			UserFilesPath:        filepath.Join(dataDir, "user_files") + string(filepath.Separator),
			FormatSchemas:        filepath.Join(dataDir, "format_schemas") + string(filepath.Separator),
			LogPath:              filepath.Join(dataDir, "logs", "clickhouse-server.log"),
			ErrorLogPath:         errLogPath,
			UsersXMLPath:         usersPath,
			LocalAccessPath:      runtimeAccessDir + string(filepath.Separator),
			MaxServerMemoryBytes: opts.MaxServerMemoryBytes,
			MaxServerMemoryRatio: opts.MaxServerMemoryRatio,
		})
		if err != nil {
			cleanupDir(true)
			return nil, err
		}

		cfgPath := filepath.Join(runtimeCfgDir, "config.xml")
		if err := writeFileNoFollowAtomic(runtimeCfgDir, "config.xml", []byte(cfgXML), 0o600); err != nil {
			cleanupDir(true)
			return nil, fmt.Errorf("clickhouse: writing config.xml: %w", err)
		}

		pidPath := filepath.Join(dataDir, "clickhouse.pid")
		var lockTransferred bool
		proc, lockTransferred, startErr = startManagedProcess(ctx, binPath, cfgPath, pidPath, errLogPath, dataDir, !opts.Persist, lockFile, httpPort, opts.StartupTimeout)
		if lockTransferred {
			// Close our duplicate FD without LOCK_UN so the supervisor holds
			// the flock continuously until ClickHouse exits and cleanup ends.
			_ = lockFile.Close()
			lockFile = nil
		}
		if startErr == nil {
			break
		}
		if !isPortBindError(startErr) || attempt == subprocessMaxPortAttempts-1 {
			cleanupDir(true)
			return nil, startErr
		}
	}

	tcpAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(tcpPort))
	httpAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(httpPort))

	shutdownProc := func() {
		stopErr := proc.stop(context.Background())
		cleanupDir(stopErr == nil)
	}

	// Bootstrap database and SQL-managed users (inngest, inngest_readonly,
	// inngest_insights) in local_directory so subsequent GRANT statements in
	// migrations succeed (users defined in users.xml are read-only for SQL GRANTs).
	if err := bootstrapSubprocess(ctx, tcpAddr, dbName, adminPass, rwPass, roPass, insightsPass, opts.StartupTimeout); err != nil {
		shutdownProc()
		return nil, err
	}

	mkOpts := func(user, pass string, maxConns int) *clickhouse.Options {
		return &clickhouse.Options{
			Addr: []string{tcpAddr},
			Auth: clickhouse.Auth{
				Database: dbName,
				Username: user,
				Password: pass,
			},
			MaxOpenConns:    maxConns,
			MaxIdleConns:    min(maxConns, 4),
			ConnMaxLifetime: time.Hour,
			DialTimeout:     5 * time.Second,
		}
	}

	writeConn, err := clickhouse.Open(mkOpts("inngest", rwPass, opts.WriteMaxConns))
	if err != nil {
		shutdownProc()
		return nil, fmt.Errorf("clickhouse: opening subprocess write conn: %w", err)
	}

	readConn, err := clickhouse.Open(mkOpts("inngest", rwPass, opts.ReadMaxConns))
	if err != nil {
		_ = writeConn.Close()
		shutdownProc()
		return nil, fmt.Errorf("clickhouse: opening subprocess read conn: %w", err)
	}

	roConn, err := clickhouse.Open(mkOpts("inngest_insights", insightsPass, opts.ReadOnlyMaxConns))
	if err != nil {
		_ = readConn.Close()
		_ = writeConn.Close()
		shutdownProc()
		return nil, fmt.Errorf("clickhouse: opening subprocess insights readonly conn: %w", err)
	}

	sqlDB := clickhouse.OpenDB(mkOpts("inngest", rwPass, 4))

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := writeConn.Ping(pingCtx); err != nil {
		_ = sqlDB.Close()
		_ = roConn.Close()
		_ = readConn.Close()
		_ = writeConn.Close()
		shutdownProc()
		return nil, fmt.Errorf("clickhouse: pinging subprocess write conn: %w", err)
	}
	if err := roConn.Ping(pingCtx); err != nil {
		_ = sqlDB.Close()
		_ = roConn.Close()
		_ = readConn.Close()
		_ = writeConn.Close()
		shutdownProc()
		return nil, fmt.Errorf("clickhouse: pinging subprocess readonly conn: %w", err)
	}

	return &Handle{
		Write:    writeConn,
		Read:     readConn,
		ReadOnly: roConn,
		SQLDB:    sqlDB,
		Database: dbName,
		Mode:     ModeSubprocess,
		Caps: Capabilities{
			UseAsyncInsert: false,
			FlushInterval:  200 * time.Millisecond,
			IsLocal:        true,
		},
		TCPAddr:   tcpAddr,
		HTTPAddr:  httpAddr,
		DataDir:   dataDir,
		ConfigDir: runtimeCfgDir,
		aliveFn:   proc.alive,
		closeFn: func(closeCtx context.Context) error {
			err := proc.stop(closeCtx)
			cleanupDir(err == nil)
			return err
		},
	}, nil
}

func bootstrapSubprocess(ctx context.Context, tcpAddr, dbName, adminPass, rwPass, roPass, insightsPass string, timeout time.Duration) error {
	bootCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	adminConn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{tcpAddr},
		Auth: clickhouse.Auth{
			Database: "default",
			Username: "default",
			Password: adminPass,
		},
		MaxOpenConns: 2,
		DialTimeout:  5 * time.Second,
	})
	if err != nil {
		return fmt.Errorf("clickhouse: opening bootstrap connection: %w", err)
	}
	defer func() { _ = adminConn.Close() }()

	if err := adminConn.Ping(bootCtx); err != nil {
		return fmt.Errorf("clickhouse: pinging bootstrap connection: %w", err)
	}

	stmts := []string{
		fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s", dbName),
		fmt.Sprintf("CREATE USER IF NOT EXISTS inngest IDENTIFIED WITH sha256_password BY '%s' HOST IP '127.0.0.1', IP '::1' SETTINGS PROFILE 'default'", rwPass),
		fmt.Sprintf("ALTER USER inngest IDENTIFIED WITH sha256_password BY '%s' HOST IP '127.0.0.1', IP '::1' SETTINGS PROFILE 'default'", rwPass),
		fmt.Sprintf("GRANT ALL ON %s.* TO inngest WITH GRANT OPTION", dbName),
		"GRANT KILL QUERY ON *.* TO inngest",
		"GRANT SELECT ON system.processes TO inngest",
		"GRANT SELECT ON system.parts TO inngest",
		"GRANT SELECT ON system.tables TO inngest",
		fmt.Sprintf("CREATE USER IF NOT EXISTS inngest_readonly IDENTIFIED WITH sha256_password BY '%s' HOST IP '127.0.0.1', IP '::1' SETTINGS PROFILE 'readonly'", roPass),
		fmt.Sprintf("ALTER USER inngest_readonly IDENTIFIED WITH sha256_password BY '%s' HOST IP '127.0.0.1', IP '::1' SETTINGS PROFILE 'readonly'", roPass),
		fmt.Sprintf("GRANT SELECT ON %s.* TO inngest_readonly", dbName),
		fmt.Sprintf("CREATE USER IF NOT EXISTS inngest_insights IDENTIFIED WITH sha256_password BY '%s' HOST IP '127.0.0.1', IP '::1' SETTINGS PROFILE 'readonly'", insightsPass),
		fmt.Sprintf("ALTER USER inngest_insights IDENTIFIED WITH sha256_password BY '%s' HOST IP '127.0.0.1', IP '::1' SETTINGS PROFILE 'readonly'", insightsPass),
	}
	for _, stmt := range stmts {
		if err := adminConn.Exec(bootCtx, stmt); err != nil {
			return fmt.Errorf("clickhouse: bootstrap SQL failed: %w", err)
		}
	}

	// Re-grant SELECT on any existing insights_* SQL views to inngest_insights.
	// Because SQL access storage lives in a fresh per-start runtimeCfgDir/access,
	// restarts against a persistent database (where migrations have already run)
	// recreate users from scratch and must restore view-only Insights grants.
	rows, err := adminConn.Query(bootCtx,
		"SELECT name FROM system.tables WHERE database = $1 AND engine = 'View' AND startsWith(name, 'insights_')",
		dbName,
	)
	if err != nil {
		return fmt.Errorf("clickhouse: querying existing insights views: %w", err)
	}
	var insightsViews []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return fmt.Errorf("clickhouse: scanning insights view name: %w", err)
		}
		if err := validateIdentifier(name); err != nil {
			continue
		}
		insightsViews = append(insightsViews, name)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("clickhouse: closing insights views query: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("clickhouse: iterating insights views: %w", err)
	}
	for _, view := range insightsViews {
		if err := adminConn.Exec(bootCtx, fmt.Sprintf("GRANT SELECT ON %s.%s TO inngest_insights", dbName, view)); err != nil {
			return fmt.Errorf("clickhouse: granting SELECT on %s.%s to inngest_insights: %w", dbName, view, err)
		}
	}
	return nil
}

type managedProcess struct {
	cmd      *exec.Cmd
	stderr   *tailBuffer
	exitCh   chan struct{}
	ctrlPipe *os.File // non-nil when running under the detached supervisor
	cfgPath  string
	pidPath  string

	stopOnce sync.Once
	exitMu   sync.Mutex
	exitErr  error
}

func (p *managedProcess) alive() bool {
	if p == nil || p.exitCh == nil {
		return false
	}
	select {
	case <-p.exitCh:
		return false
	default:
		return true
	}
}

func startManagedProcess(ctx context.Context, binPath, cfgPath, pidPath, errLogPath, dataDir string, ephemeral bool, lockFile *os.File, httpPort int, timeout time.Duration) (*managedProcess, bool, error) {
	stderr := newTailBuffer(subprocessStderrTailBytes)

	var (
		cmd             *exec.Cmd
		ctrlPipeW       *os.File
		ctrlPipeR       *os.File
		lockTransferred bool
	)

	if buildSupervisor := getSupervisorCommand(); buildSupervisor != nil {
		cfg := SupervisorConfig{
			BinPath:    binPath,
			ConfigPath: cfgPath,
			PIDPath:    pidPath,
			DataDir:    dataDir,
			Ephemeral:  ephemeral,
		}
		if lockFile != nil {
			cfg.LockFD = 3
		}
		supCmd, err := buildSupervisor(cfg)
		if err != nil {
			return nil, false, fmt.Errorf("clickhouse: building supervisor command: %w", err)
		}
		pipeR, pipeW, err := os.Pipe()
		if err != nil {
			return nil, false, fmt.Errorf("clickhouse: creating supervisor control pipe: %w", err)
		}
		configureSubprocessPlatform(supCmd)
		supCmd.Stdin = pipeR
		supCmd.Stderr = stderr
		if lockFile != nil {
			supCmd.ExtraFiles = []*os.File{lockFile}
		}
		cmd = supCmd
		ctrlPipeR = pipeR
		ctrlPipeW = pipeW
	} else {
		cmd = exec.Command(binPath, "server", "--config-file="+cfgPath, "--pidfile="+pidPath)
		configureSubprocessPlatform(cmd)
		cmd.Env = withEnvOverride(os.Environ(), "CLICKHOUSE_WATCHDOG_ENABLE", "0")
		cmd.Stderr = stderr
	}

	if err := cmd.Start(); err != nil {
		if ctrlPipeR != nil {
			_ = ctrlPipeR.Close()
		}
		if ctrlPipeW != nil {
			_ = ctrlPipeW.Close()
		}
		return nil, false, fmt.Errorf("clickhouse: starting server subprocess: %w", err)
	}
	if ctrlPipeR != nil {
		_ = ctrlPipeR.Close()
		lockTransferred = lockFile != nil
	}

	mp := &managedProcess{
		cmd:      cmd,
		stderr:   stderr,
		exitCh:   make(chan struct{}),
		ctrlPipe: ctrlPipeW,
		cfgPath:  cfgPath,
		pidPath:  pidPath,
	}
	go func() {
		err := cmd.Wait()
		mp.exitMu.Lock()
		mp.exitErr = err
		mp.exitMu.Unlock()
		if mp.ctrlPipe != nil {
			mp.stopOnce.Do(func() { _ = mp.ctrlPipe.Close() })
		}
		close(mp.exitCh)
	}()

	if err := mp.waitReady(ctx, httpPort, errLogPath, timeout); err != nil {
		_ = mp.stop(context.Background())
		return nil, lockTransferred, err
	}
	return mp, lockTransferred, nil
}

func (p *managedProcess) waitReady(ctx context.Context, httpPort int, errLogPath string, timeout time.Duration) error {
	readyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	pingURL := fmt.Sprintf("http://127.0.0.1:%d/ping", httpPort)
	client := &http.Client{Timeout: 500 * time.Millisecond}

	ticker := time.NewTicker(subprocessPingPollInterval)
	defer ticker.Stop()

	formatDiag := func() string {
		var b strings.Builder
		if s := strings.TrimSpace(p.stderr.String()); s != "" {
			b.WriteString("; stderr:\n")
			b.WriteString(s)
		}
		if s := strings.TrimSpace(readTailFile(errLogPath, subprocessErrLogTailBytes)); s != "" {
			b.WriteString("; error log tail:\n")
			b.WriteString(s)
		}
		return b.String()
	}

	for {
		select {
		case <-p.exitCh:
			p.exitMu.Lock()
			exitErr := p.exitErr
			p.exitMu.Unlock()
			return fmt.Errorf("clickhouse: server exited before becoming ready (%w)%s", exitErr, formatDiag())
		case <-readyCtx.Done():
			return fmt.Errorf("clickhouse: timed out waiting for server at %s (%w)%s", pingURL, readyCtx.Err(), formatDiag())
		case <-ticker.C:
			req, err := http.NewRequestWithContext(readyCtx, http.MethodGet, pingURL, nil)
			if err != nil {
				return err
			}
			resp, err := client.Do(req)
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return nil
				}
			}
		}
	}
}

func (p *managedProcess) stop(ctx context.Context) error {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return nil
	}

	select {
	case <-p.exitCh:
		return nil
	default:
	}

	waitDur := shutdownWaitDuration(ctx)

	if p.ctrlPipe != nil {
		// Signal the supervisor with the exact grace budget so its SIGTERM ->
		// SIGKILL escalation completes before our outer timeout. Even if this
		// process is SIGKILL'd mid-shutdown, the supervisor finishes stopping
		// ClickHouse and cleaning up the ephemeral directory.
		p.stopOnce.Do(func() {
			_, _ = fmt.Fprintf(p.ctrlPipe, "stop %d\n", waitDur.Milliseconds())
			_ = p.ctrlPipe.Close()
		})
		timer := time.NewTimer(waitDur + 3*time.Second)
		defer timer.Stop()
		select {
		case <-p.exitCh:
			p.exitMu.Lock()
			exitErr := p.exitErr
			p.exitMu.Unlock()
			var ee *exec.ExitError
			if errors.As(exitErr, &ee) && ee.ExitCode() == supervisorExitChildNotStopped {
				return errors.New("clickhouse: supervisor timed out waiting for server process to exit after SIGKILL")
			}
			return nil
		case <-timer.C:
			// Escalate against both the ClickHouse child (in its own process
			// group) and the supervisor so an unresponsive server cannot be
			// orphaned holding the inherited stderr pipe open.
			forceKillManagedPIDFile(p.pidPath, p.cfgPath)
			killProcessGroup(p.cmd.Process.Pid)
			_ = p.cmd.Process.Signal(syscall.SIGKILL)
			if !p.waitExitBounded(subprocessKillWaitTimeout) {
				return errors.New("clickhouse: timed out waiting for supervised server process to exit after SIGKILL")
			}
			return nil
		}
	}

	_ = p.cmd.Process.Signal(syscall.SIGTERM)

	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	select {
	case <-p.exitCh:
		return nil
	case <-timer.C:
		killProcessGroup(p.cmd.Process.Pid)
		_ = p.cmd.Process.Signal(syscall.SIGKILL)
		if !p.waitExitBounded(subprocessKillWaitTimeout) {
			return errors.New("clickhouse: timed out waiting for server process to exit after SIGKILL")
		}
		return nil
	}
}

func (p *managedProcess) waitExitBounded(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-p.exitCh:
		return true
	case <-t.C:
		return false
	}
}

func ensureDirNoSymlink(dir string, perm os.FileMode) error {
	if fi, err := os.Lstat(dir); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to use symlinked directory %q", dir)
		}
		if !fi.IsDir() {
			return fmt.Errorf("path %q exists and is not a directory", dir)
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(dir, perm); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("refusing to use symlinked directory %q", dir)
	}
	return nil
}

// writeFileNoFollowAtomic refuses to write through a symlinked directory or
// target file, and writes via a unique temp file + rename so an attacker-placed
// symlink can never be followed even under a concurrent race.
func writeFileNoFollowAtomic(dir, name string, data []byte, perm os.FileMode) error {
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return fmt.Errorf("refusing to write into symlinked or non-directory %q", dir)
	}

	target := filepath.Join(dir, name)
	if fi, err := os.Lstat(target); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to overwrite symlink %q", target)
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("refusing to overwrite non-regular file %q", target)
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	tmp, err := os.CreateTemp(dir, "."+name+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanupTmp := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanupTmp()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanupTmp()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func writeManagedDirMarker(dataDir string) error {
	if err := writeFileNoFollowAtomic(dataDir, managedDirMarker, []byte("1\n"), 0o600); err != nil {
		return fmt.Errorf("clickhouse: writing data dir marker %q: %w", filepath.Join(dataDir, managedDirMarker), err)
	}
	return nil
}

func shutdownWaitDuration(ctx context.Context) time.Duration {
	if ctx == nil {
		return subprocessShutdownTimeout
	}
	if ctx.Err() != nil {
		return subprocessCancelledShutdownTimeout
	}
	waitDur := subprocessShutdownTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if rem := time.Until(deadline); rem <= 0 {
			return subprocessCancelledShutdownTimeout
		} else if rem < waitDur {
			waitDur = rem
		}
	}
	return waitDur
}

func withEnvOverride(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, prefix+value)
}

func readTailFile(path string, maxBytes int64) string {
	if path == "" || maxBytes <= 0 {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return ""
	}
	offset := int64(0)
	if info.Size() > maxBytes {
		offset = info.Size() - maxBytes
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return ""
	}
	return string(data)
}

func allocateFreePorts() (tcpPort, httpPort int, err error) {
	l1, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, 0, fmt.Errorf("clickhouse: allocating tcp port: %w", err)
	}
	defer func() { _ = l1.Close() }()

	l2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, 0, fmt.Errorf("clickhouse: allocating http port: %w", err)
	}
	defer func() { _ = l2.Close() }()

	return l1.Addr().(*net.TCPAddr).Port, l2.Addr().(*net.TCPAddr).Port, nil
}

func isPortBindError(err error) bool {
	if err == nil {
		return false
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 210 {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "address already in use") ||
		strings.Contains(msg, "cannot bind") ||
		strings.Contains(msg, "listen failed") ||
		strings.Contains(msg, "code: 210")
}

func randomHexPassword(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("clickhouse: generating random password: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func xmlEscape(s string) (string, error) {
	var buf bytes.Buffer
	if err := xml.EscapeText(&buf, []byte(s)); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func renderServerConfigXML(cfg serverConfigParams) (string, error) {
	fields := []string{
		cfg.DataPath,
		cfg.TmpPath,
		cfg.UserFilesPath,
		cfg.FormatSchemas,
		cfg.LogPath,
		cfg.ErrorLogPath,
		cfg.UsersXMLPath,
		cfg.LocalAccessPath,
	}
	esc := make([]string, len(fields))
	for i, f := range fields {
		var err error
		esc[i], err = xmlEscape(f)
		if err != nil {
			return "", err
		}
	}

	var memoryLimitTag string
	if cfg.MaxServerMemoryBytes > 0 {
		memoryLimitTag = fmt.Sprintf("<max_server_memory_usage>%d</max_server_memory_usage>", cfg.MaxServerMemoryBytes)
	} else {
		ratio := cfg.MaxServerMemoryRatio
		if !(ratio > 0 && ratio <= 1) {
			ratio = defaultSubprocessMaxServerMemoryRatio
		}
		memoryLimitTag = fmt.Sprintf("<max_server_memory_usage_to_ram_ratio>%g</max_server_memory_usage_to_ram_ratio>", ratio)
	}

	return fmt.Sprintf(`<?xml version="1.0"?>
<clickhouse>
  <logger>
    <level>warning</level>
    <log>%s</log>
    <errorlog>%s</errorlog>
    <size>10M</size>
    <count>2</count>
  </logger>
  <listen_host>127.0.0.1</listen_host>
  <http_port>%d</http_port>
  <tcp_port>%d</tcp_port>
  <timezone>UTC</timezone>
  <path>%s</path>
  <tmp_path>%s</tmp_path>
  <user_files_path>%s</user_files_path>
  <format_schema_path>%s</format_schema_path>
  <mark_cache_size>%d</mark_cache_size>
  %s
  <query_log remove="remove"/>
  <query_thread_log remove="remove"/>
  <trace_log remove="remove"/>
  <metric_log remove="remove"/>
  <asynchronous_metric_log remove="remove"/>
  <processors_profile_log remove="remove"/>
  <part_log remove="remove"/>
  <text_log remove="remove"/>
  <crash_log remove="remove"/>
  <session_log remove="remove"/>
  <opentelemetry_span_log remove="remove"/>
  <user_directories>
    <users_xml>
      <path>%s</path>
    </users_xml>
    <local_directory>
      <path>%s</path>
    </local_directory>
  </user_directories>
</clickhouse>
`,
		esc[4], esc[5],
		cfg.HTTPPort, cfg.TCPPort,
		esc[0], esc[1], esc[2], esc[3],
		subprocessMarkCacheBytes,
		memoryLimitTag,
		esc[6], esc[7],
	), nil
}

func renderUsersXML(cfg usersConfigParams) (string, error) {
	limits := cfg.Limits.withDefaults()
	adminPass, err := xmlEscape(cfg.AdminPassword)
	if err != nil {
		return "", err
	}

	return fmt.Sprintf(`<?xml version="1.0"?>
<clickhouse>
  <profiles>
    <default>
      <use_uncompressed_cache>0</use_uncompressed_cache>
      <load_balancing>in_order</load_balancing>
      <log_queries>0</log_queries>
      <json_type_escape_dots_in_keys>1</json_type_escape_dots_in_keys>
    </default>
    <readonly>
      <readonly>2</readonly>
      <max_execution_time>%d</max_execution_time>
      <max_memory_usage>%d</max_memory_usage>
      <max_result_rows>%d</max_result_rows>
      <max_result_bytes>%d</max_result_bytes>
      <max_rows_to_read>%d</max_rows_to_read>
      <max_bytes_to_read>%d</max_bytes_to_read>
      <max_threads>%d</max_threads>
      <use_uncompressed_cache>0</use_uncompressed_cache>
      <load_balancing>in_order</load_balancing>
      <log_queries>0</log_queries>
      <json_type_escape_dots_in_keys>1</json_type_escape_dots_in_keys>
      <constraints>
        <readonly>
          <min>1</min>
        </readonly>
        <max_execution_time>
          <min>1</min>
          <max>%d</max>
        </max_execution_time>
        <max_memory_usage>
          <min>1</min>
          <max>%d</max>
        </max_memory_usage>
        <max_result_rows>
          <min>1</min>
          <max>%d</max>
        </max_result_rows>
        <max_result_bytes>
          <min>1</min>
          <max>%d</max>
        </max_result_bytes>
        <max_rows_to_read>
          <min>1</min>
          <max>%d</max>
        </max_rows_to_read>
        <max_bytes_to_read>
          <min>1</min>
          <max>%d</max>
        </max_bytes_to_read>
        <max_threads>
          <min>1</min>
          <max>%d</max>
        </max_threads>
      </constraints>
    </readonly>
  </profiles>
  <users>
    <default>
      <password>%s</password>
      <networks>
        <ip>127.0.0.1</ip>
        <ip>::1</ip>
      </networks>
      <profile>default</profile>
      <quota>default</quota>
      <access_management>1</access_management>
    </default>
  </users>
  <quotas>
    <default>
      <interval>
        <duration>3600</duration>
        <queries>0</queries>
        <errors>0</errors>
        <result_rows>0</result_rows>
        <read_rows>0</read_rows>
        <execution_time>0</execution_time>
      </interval>
    </default>
  </quotas>
</clickhouse>
`,
		limits.MaxExecutionTimeSec,
		limits.MaxMemoryUsageBytes,
		limits.MaxResultRows,
		limits.MaxResultBytes,
		limits.MaxRowsToRead,
		limits.MaxBytesToRead,
		limits.MaxThreads,
		// clickhouse-go/v2 automatically overrides max_execution_time with
		// int(time.Until(deadline).Seconds() + 5) when a query context carries
		// a deadline > 1s, so allow +5s headroom on the upper constraint while
		// keeping the profile default at limits.MaxExecutionTimeSec.
		limits.MaxExecutionTimeSec+5,
		limits.MaxMemoryUsageBytes,
		limits.MaxResultRows,
		limits.MaxResultBytes,
		limits.MaxRowsToRead,
		limits.MaxBytesToRead,
		limits.MaxThreads,
		adminPass,
	), nil
}

// tailBuffer is a concurrency-safe byte buffer retaining at most maxBytes of
// the most recently written output.
type tailBuffer struct {
	mu       sync.Mutex
	maxBytes int
	buf      []byte
}

func newTailBuffer(maxBytes int) *tailBuffer {
	return &tailBuffer{maxBytes: maxBytes}
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(p) >= t.maxBytes {
		t.buf = append(t.buf[:0], p[len(p)-t.maxBytes:]...)
		return len(p), nil
	}
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.maxBytes {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.maxBytes:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
