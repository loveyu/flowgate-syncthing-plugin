package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/thejerf/suture/v4"

	"github.com/syncthing/syncthing/internal/slogutil"
	"github.com/syncthing/syncthing/lib/build"
	"github.com/syncthing/syncthing/lib/config"
	"github.com/syncthing/syncthing/lib/events"
	"github.com/syncthing/syncthing/lib/locations"
	"github.com/syncthing/syncthing/lib/protocol"
	"github.com/syncthing/syncthing/lib/svcutil"
	"github.com/syncthing/syncthing/lib/syncthing"
)

const (
	defaultDBMaintenanceInterval     = 8 * time.Hour
	defaultDBDeleteRetentionInterval = 10920 * time.Hour
	maxLogFileBytes                  = 2 * 1024 * 1024
	keepLogTailBytes                 = 1 * 1024 * 1024
	defaultGoGCPercent               = 50
	defaultGoMemLimitBytes           = int64(48 * 1024 * 1024)
)

// StartConfig 定义 Android 侧传入的启动参数（JSON 反序列化）。
type StartConfig struct {
	HomeDir            string            `json:"homeDir"`
	UserHomeDir        string            `json:"userHomeDir"`
	GUIAddress         string            `json:"guiAddress"`
	APIKey             string            `json:"apiKey"`
	LogFile            string            `json:"logFile"`
	ForceLocalHTTP     bool              `json:"forceLocalHttp"`
	ClearGUICredential bool              `json:"clearGuiCredential"`
	EnforceAndroidOpts bool              `json:"enforceAndroidOpts"`
	Env                map[string]string `json:"env"`
}

type pluginRunner struct {
	mu               sync.Mutex
	starting         bool
	running          bool
	stopping         bool
	app              *syncthing.App
	earlyCancel      context.CancelFunc
	lockFile         *flock.Flock
	doneCh           chan struct{}
	logStopCh        chan struct{}
	logDoneCh        chan struct{}
	deviceID         string
	lastError        string
	activeConfig     StartConfig
	appliedEnvKeys   map[string]struct{}
	appliedTracePkgs map[string]struct{}
}

var globalRunner = &pluginRunner{}

func pluginVersionString() string {
	if build.Version != "" && build.Version != "v0.0.0-unknown" {
		return build.Version
	}
	return "v2.2.0-flowgate"
}

func (r *pluginRunner) GetDeviceID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deviceID
}

func (r *pluginRunner) GetLastError() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastError
}

func (r *pluginRunner) IsRunning() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}

func (r *pluginRunner) setLastError(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		r.lastError = ""
	} else {
		r.lastError = err.Error()
	}
}

func (r *pluginRunner) StartFromJSON(rawJSON string) error {
	var cfg StartConfig
	if err := json.Unmarshal([]byte(rawJSON), &cfg); err != nil {
		err = fmt.Errorf("invalid start config json: %w", err)
		r.setLastError(err)
		return err
	}
	return r.Start(cfg)
}

func (r *pluginRunner) Start(cfg StartConfig) error {
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return nil
	}
	if r.starting {
		r.mu.Unlock()
		return errors.New("syncthing start already in progress")
	}
	r.starting = true
	r.stopping = false
	r.lastError = ""
	r.mu.Unlock()

	clearStarting := true
	defer func() {
		if clearStarting {
			r.mu.Lock()
			r.starting = false
			r.mu.Unlock()
		}
	}()

	if strings.TrimSpace(cfg.HomeDir) == "" {
		err := errors.New("homeDir is required")
		r.setLastError(err)
		return err
	}

	r.applyEnv(cfg)
	if err := configureLocations(cfg); err != nil {
		r.setLastError(err)
		return err
	}

	var logStopCh, logDoneCh chan struct{}
	if strings.TrimSpace(cfg.LogFile) != "" {
		logStopCh = make(chan struct{})
		logDoneCh = make(chan struct{})
		go pumpLogsToFile(cfg.LogFile, logStopCh, logDoneCh)
	}

	app, earlyCancel, lf, devID, err := r.startInstance(cfg)
	if err != nil {
		if logStopCh != nil {
			close(logStopCh)
			<-logDoneCh
		}
		r.setLastError(err)
		return err
	}

	doneCh := make(chan struct{})
	r.mu.Lock()
	r.starting = false
	r.running = true
	clearStarting = false
	r.app = app
	r.earlyCancel = earlyCancel
	r.lockFile = lf
	r.deviceID = devID
	r.activeConfig = cfg
	r.doneCh = doneCh
	r.logStopCh = logStopCh
	r.logDoneCh = logDoneCh
	r.mu.Unlock()

	go r.superviseLoop(app, earlyCancel, lf, cfg, doneCh)
	return nil
}

// Stop 请求优雅停机并同步等待数据库关闭、文件锁释放与后台协程完全结束。
func (r *pluginRunner) Stop() {
	r.mu.Lock()
	if !r.running && r.doneCh == nil {
		r.mu.Unlock()
		return
	}
	r.stopping = true
	app := r.app
	doneCh := r.doneCh
	r.mu.Unlock()

	if app != nil {
		app.Stop(svcutil.ExitSuccess)
	}
	if doneCh != nil {
		<-doneCh
	}
}

func (r *pluginRunner) superviseLoop(
	app *syncthing.App,
	earlyCancel context.CancelFunc,
	lf *flock.Flock,
	cfg StartConfig,
	doneCh chan struct{},
) {
	defer func() {
		r.mu.Lock()
		logStop := r.logStopCh
		logDone := r.logDoneCh
		r.app = nil
		r.earlyCancel = nil
		r.lockFile = nil
		r.running = false
		r.doneCh = nil
		r.logStopCh = nil
		r.logDoneCh = nil
		r.mu.Unlock()

		if logStop != nil {
			close(logStop)
			<-logDone
		}
		close(doneCh)
	}()

	curApp := app
	curEarlyCancel := earlyCancel
	curLock := lf

	for {
		status := curApp.Wait()
		appErr := curApp.Error()
		if curEarlyCancel != nil {
			curEarlyCancel()
		}
		if curLock != nil {
			_ = curLock.Unlock()
		}

		r.mu.Lock()
		isStopping := r.stopping
		r.mu.Unlock()

		if isStopping || status == svcutil.ExitSuccess {
			slog.Info("Syncthing plugin stopped cleanly")
			return
		}

		if status == svcutil.ExitRestart {
			slog.Info("Syncthing requested restart, restarting in-process...")
			nextApp, nextEarlyCancel, nextLock, nextDevID, err := r.startInstance(cfg)
			if err != nil {
				slog.Error("Syncthing restart failed", slogutil.Error(err))
				r.setLastError(err)
				return
			}
			r.mu.Lock()
			r.app = nextApp
			r.earlyCancel = nextEarlyCancel
			r.lockFile = nextLock
			r.deviceID = nextDevID
			r.mu.Unlock()

			curApp = nextApp
			curEarlyCancel = nextEarlyCancel
			curLock = nextLock
			continue
		}

		if appErr != nil {
			r.setLastError(appErr)
		} else {
			r.setLastError(fmt.Errorf("syncthing exited with status %d", status.AsInt()))
		}
		return
	}
}

func (r *pluginRunner) startInstance(cfg StartConfig) (*syncthing.App, context.CancelFunc, *flock.Flock, string, error) {
	for _, loc := range []locations.BaseDirEnum{locations.ConfigBaseDir, locations.DataBaseDir} {
		if err := syncthing.EnsureDir(locations.GetBaseDir(loc), 0o700); err != nil {
			return nil, nil, nil, "", fmt.Errorf("ensure dir %s: %w", loc, err)
		}
	}

	lf := flock.New(locations.Get(locations.LockFile))
	locked, err := lf.TryLock()
	if err != nil {
		return nil, nil, nil, "", fmt.Errorf("acquire lock: %w", err)
	}
	if !locked {
		return nil, nil, nil, "", errors.New("another syncthing instance is already holding lock")
	}

	cleanupLock := true
	defer func() {
		if cleanupLock {
			_ = lf.Unlock()
		}
	}()

	slog.Info(build.LongVersion)

	cert, err := syncthing.LoadOrGenerateCertificate(
		locations.Get(locations.CertFile),
		locations.Get(locations.KeyFile),
	)
	if err != nil {
		return nil, nil, nil, "", fmt.Errorf("load/generate cert: %w", err)
	}
	myID := protocol.NewDeviceID(cert.Certificate[0]).String()

	earlyCtx, earlyCancel := context.WithCancel(context.Background())
	cleanupEarly := true
	defer func() {
		if cleanupEarly {
			earlyCancel()
		}
	}()

	earlyService := suture.New("early", svcutil.SpecWithDebugLogger())
	earlyService.ServeBackground(earlyCtx)

	evLogger := events.NewLogger()
	earlyService.Add(evLogger)

	cfgPath := locations.Get(locations.ConfigFile)
	cfgExisted := fileExists(cfgPath)

	cfgWrapper, err := syncthing.LoadConfigAtStartup(cfgPath, cert, evLogger, false, true)
	if err != nil {
		return nil, nil, nil, "", fmt.Errorf("load config: %w", err)
	}
	earlyService.Add(cfgWrapper)

	if err := patchConfigForPlugin(cfgWrapper, cfg, !cfgExisted); err != nil {
		return nil, nil, nil, "", fmt.Errorf("patch config: %w", err)
	}

	if err := syncthing.TryMigrateDatabase(earlyCtx, defaultDBDeleteRetentionInterval); err != nil {
		return nil, nil, nil, "", fmt.Errorf("migrate database: %w", err)
	}

	sdb, err := syncthing.OpenDatabase(locations.Get(locations.Database), defaultDBDeleteRetentionInterval)
	if err != nil {
		return nil, nil, nil, "", fmt.Errorf("open database: %w", err)
	}

	appOpts := syncthing.Options{
		NoUpgrade:             true,
		DBMaintenanceInterval: defaultDBMaintenanceInterval,
	}

	app, err := syncthing.New(cfgWrapper, sdb, evLogger, cert, appOpts)
	if err != nil {
		_ = sdb.Close()
		return nil, nil, nil, "", fmt.Errorf("create syncthing app: %w", err)
	}

	if err := app.Start(); err != nil {
		_ = app.Wait()
		return nil, nil, nil, "", fmt.Errorf("start syncthing app: %w", err)
	}

	cleanupLock = false
	cleanupEarly = false
	return app, earlyCancel, lf, myID, nil
}

func patchConfigForPlugin(cfgWrapper config.Wrapper, startCfg StartConfig, isFirstInit bool) error {
	changed := false
	waiter, err := cfgWrapper.Modify(func(c *config.Configuration) {
		if !c.GUI.Enabled {
			c.GUI.Enabled = true
			changed = true
		}
		if addr := strings.TrimSpace(startCfg.GUIAddress); addr != "" && c.GUI.RawAddress != addr {
			c.GUI.RawAddress = addr
			changed = true
		}
		if startCfg.ForceLocalHTTP && c.GUI.RawUseTLS {
			c.GUI.RawUseTLS = false
			changed = true
		}
		if apiKey := strings.TrimSpace(startCfg.APIKey); apiKey != "" && c.GUI.APIKey != apiKey {
			c.GUI.APIKey = apiKey
			changed = true
		}
		if startCfg.ClearGUICredential {
			if c.GUI.User != "" || c.GUI.Password != "" {
				c.GUI.User = ""
				c.GUI.Password = ""
				changed = true
			}
		}
		if c.Options.StartBrowser {
			c.Options.StartBrowser = false
			changed = true
		}
		if c.Options.AutoUpgradeIntervalH != 0 {
			c.Options.AutoUpgradeIntervalH = 0
			changed = true
		}

		if startCfg.EnforceAndroidOpts {
			if !c.Defaults.Folder.IgnorePerms {
				c.Defaults.Folder.IgnorePerms = true
				changed = true
			}
			if c.Defaults.Folder.Hashers != 1 {
				c.Defaults.Folder.Hashers = 1
				changed = true
			}
			for i := range c.Folders {
				if !c.Folders[i].IgnorePerms {
					c.Folders[i].IgnorePerms = true
					changed = true
				}
				if c.Folders[i].Hashers == 0 || c.Folders[i].Hashers > 1 {
					c.Folders[i].Hashers = 1
					changed = true
				}
			}
			if isFirstInit {
				// 首次初始化不创建不可用的默认 ~/Sync 目录（交给用户在 Web GUI 按需添加）
				if len(c.Folders) == 1 && c.Folders[0].ID == "default" {
					c.Folders = nil
					changed = true
				}
			}
		}
	})
	if err != nil {
		return err
	}
	waiter.Wait()
	if changed {
		return cfgWrapper.Save()
	}
	return nil
}

func (r *pluginRunner) applyEnv(cfg StartConfig) {
	// 同进程重启时先清理上次写入但本次已移除的自定义环境变量，避免旧配置残留。
	nextKeys := make(map[string]struct{}, len(cfg.Env))
	for rawKey := range cfg.Env {
		if k := strings.TrimSpace(rawKey); k != "" {
			nextKeys[k] = struct{}{}
		}
	}
	for oldKey := range r.appliedEnvKeys {
		if _, ok := nextKeys[oldKey]; !ok {
			_ = os.Unsetenv(oldKey)
		}
	}

	for rawKey, v := range cfg.Env {
		k := strings.TrimSpace(rawKey)
		if k == "" {
			continue
		}
		if v == "" {
			_ = os.Unsetenv(k)
		} else {
			_ = os.Setenv(k, v)
		}
	}
	r.appliedEnvKeys = nextKeys

	// 强制锁定宿主托管的关键环境变量，防止自定义 env 劫持监听地址、鉴权或主目录。
	_ = os.Setenv("STHOMEDIR", cfg.HomeDir)
	_ = os.Setenv("STNOUPGRADE", "1")
	_ = os.Setenv("STMONITORED", "1")
	_ = os.Unsetenv("STGUIADDRESS")
	_ = os.Unsetenv("STGUIAPIKEY")
	_ = os.Unsetenv("STGUIAUTH")
	if strings.TrimSpace(cfg.UserHomeDir) != "" {
		_ = os.Setenv("HOME", cfg.UserHomeDir)
	}
	if strings.TrimSpace(os.Getenv("TMPDIR")) == "" {
		if sqliteTmp := strings.TrimSpace(os.Getenv("SQLITE_TMPDIR")); sqliteTmp != "" {
			_ = os.Setenv("TMPDIR", sqliteTmp)
		}
	}

	slogutil.SetLineFormat(slogutil.DefaultLineFormat)
	slogutil.SetDefaultLevel(slog.LevelInfo)
	// 重置上次 STTRACE 启用但本次已移除的包日志级别，避免同进程重启残留 DEBUG 输出。
	nextTracePkgs := parseTracePackages(os.Getenv("STTRACE"))
	for oldPkg := range r.appliedTracePkgs {
		if _, ok := nextTracePkgs[oldPkg]; !ok {
			slogutil.SetPackageLevel(oldPkg, slog.LevelInfo)
		}
	}
	slogutil.SetLevelOverrides(os.Getenv("STTRACE"))
	r.appliedTracePkgs = nextTracePkgs

	// GOOS=android c-shared 启动入口固定传空 envv，不会读取进程 environ 中的 GOGC/GOMEMLIMIT，
	// 且 dlopen 阶段 dialer.init() 已将 x/net/proxy 的 allProxyEnv 缓存为空，必须在此显式刷新。
	refreshProxyFromEnv()
	gcPercent, memLimit := applyGoRuntimeTuning(cfg.Env)
	slog.Info("Go runtime GC tuning applied", "gogc", gcPercent, "gomemlimitBytes", memLimit)
}

func parseTracePackages(sttrace string) map[string]struct{} {
	pkgs := make(map[string]struct{})
	for _, raw := range strings.Split(sttrace, ",") {
		pkg := strings.TrimSpace(raw)
		if pkg == "" {
			continue
		}
		if cutPkg, _, ok := strings.Cut(pkg, ":"); ok {
			pkg = strings.TrimSpace(cutPkg)
		}
		if pkg != "" {
			pkgs[pkg] = struct{}{}
		}
	}
	return pkgs
}

func applyGoRuntimeTuning(env map[string]string) (int, int64) {
	gcPercent := parseGoGCPercent(env["GOGC"])
	memLimit := parseGoMemoryLimit(env["GOMEMLIMIT"])
	debug.SetGCPercent(gcPercent)
	debug.SetMemoryLimit(memLimit)
	return gcPercent, memLimit
}

func parseGoGCPercent(raw string) int {
	s := strings.TrimSpace(raw)
	if s == "" {
		return defaultGoGCPercent
	}
	if strings.EqualFold(s, "off") {
		return -1
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 {
		return defaultGoGCPercent
	}
	return v
}

func parseGoMemoryLimit(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return defaultGoMemLimitBytes
	}
	if strings.EqualFold(s, "off") {
		return math.MaxInt64
	}
	suffixes := []struct {
		suffix string
		unit   int64
	}{
		{"GiB", 1 << 30},
		{"MiB", 1 << 20},
		{"KiB", 1 << 10},
		{"GB", 1_000_000_000},
		{"MB", 1_000_000},
		{"KB", 1_000},
		{"B", 1},
	}
	unit := int64(1)
	numPart := s
	for _, item := range suffixes {
		if strings.HasSuffix(s, item.suffix) {
			unit = item.unit
			numPart = strings.TrimSpace(strings.TrimSuffix(s, item.suffix))
			break
		}
	}
	n, err := strconv.ParseInt(numPart, 10, 64)
	if err != nil || n <= 0 || n > math.MaxInt64/unit {
		return defaultGoMemLimitBytes
	}
	return n * unit
}

func configureLocations(cfg StartConfig) error {
	if err := locations.SetBaseDir(locations.ConfigBaseDir, cfg.HomeDir); err != nil {
		return fmt.Errorf("set config base dir: %w", err)
	}
	if err := locations.SetBaseDir(locations.DataBaseDir, cfg.HomeDir); err != nil {
		return fmt.Errorf("set data base dir: %w", err)
	}
	if strings.TrimSpace(cfg.UserHomeDir) != "" {
		if err := locations.SetBaseDir(locations.UserHomeBaseDir, cfg.UserHomeDir); err != nil {
			return fmt.Errorf("set user home base dir: %w", err)
		}
	}
	return nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func pumpLogsToFile(logFile string, stopCh <-chan struct{}, doneCh chan<- struct{}) {
	defer close(doneCh)

	if err := os.MkdirAll(filepath.Dir(logFile), 0o755); err != nil {
		return
	}

	var lastTime time.Time
	flush := func() {
		lines := slogutil.GlobalRecorder.Since(lastTime)
		if len(lines) == 0 {
			return
		}
		trimLogIfNeeded(logFile)
		f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		for i := range lines {
			_, _ = lines[i].WriteTo(f, slogutil.DefaultLineFormat)
			if lines[i].When.After(lastTime) {
				lastTime = lines[i].When
			}
		}
	}

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	flush()
	for {
		select {
		case <-ticker.C:
			flush()
		case <-stopCh:
			flush()
			return
		}
	}
}

func trimLogIfNeeded(logFile string) {
	info, err := os.Stat(logFile)
	if err != nil || info.Size() <= maxLogFileBytes {
		return
	}
	data, err := os.ReadFile(logFile)
	if err != nil || len(data) <= keepLogTailBytes {
		return
	}
	start := len(data) - keepLogTailBytes
	for start < len(data) && data[start] != '\n' {
		start++
	}
	if start < len(data) {
		start++
	}
	tmp := logFile + ".tmp"
	if err := os.WriteFile(tmp, data[start:], 0o644); err == nil {
		_ = os.Rename(tmp, logFile)
	}
}
