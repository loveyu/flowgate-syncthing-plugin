package main

import (
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/syncthing/syncthing/lib/dialer"
	"golang.org/x/net/proxy"
)

func TestPluginRunnerStartAndCleanStop(t *testing.T) {
	t.Setenv("TMPDIR", os.Getenv("TMPDIR"))
	t.Setenv("SQLITE_TMPDIR", os.Getenv("SQLITE_TMPDIR"))
	tmpDir := t.TempDir()
	homeDir := filepath.Join(tmpDir, "home")
	userHome := filepath.Join(tmpDir, "sdcard")
	sqliteTmp := filepath.Join(tmpDir, "sqlite_tmp")
	logFile := filepath.Join(tmpDir, "syncthing.log")
	if err := os.MkdirAll(userHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sqliteTmp, 0o755); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	guiAddr := ln.Addr().String()
	_ = ln.Close()

	apiKey := "test-flowgate-api-key-123456"
	runner := &pluginRunner{}
	cfg := StartConfig{
		HomeDir:            homeDir,
		UserHomeDir:        userHome,
		GUIAddress:         guiAddr,
		APIKey:             apiKey,
		LogFile:            logFile,
		ForceLocalHTTP:     true,
		ClearGUICredential: true,
		EnforceAndroidOpts: true,
		Env: map[string]string{
			"SQLITE_TMPDIR": sqliteTmp,
		},
	}

	if err := runner.Start(cfg); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer runner.Stop()

	if !runner.IsRunning() {
		t.Fatalf("expected runner to be running")
	}
	if devID := runner.GetDeviceID(); len(devID) < 50 {
		t.Fatalf("unexpected deviceID: %q", devID)
	}

	client := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://%s/rest/system/ping", guiAddr), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-Key", apiKey)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("ping failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "pong") {
		t.Fatalf("unexpected ping response: status=%d body=%s", resp.StatusCode, string(body))
	}

	runner.Stop()
	if runner.IsRunning() {
		t.Fatalf("expected runner to stop cleanly")
	}

	// 验证日志文件生成且非空
	logBytes, err := os.ReadFile(logFile)
	if err != nil || len(logBytes) == 0 {
		t.Fatalf("expected non-empty log file, err=%v", err)
	}
	// 验证 config.xml 和证书已落盘
	for _, name := range []string{"config.xml", "cert.pem", "key.pem"} {
		if !fileExists(filepath.Join(homeDir, name)) {
			t.Fatalf("expected %s in homeDir", name)
		}
	}
}

func TestPluginRunnerRejectsConcurrentStarting(t *testing.T) {
	r := &pluginRunner{starting: true}
	err := r.Start(StartConfig{HomeDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "already in progress") {
		t.Fatalf("expected already in progress error, got %v", err)
	}
}

func TestApplyGoRuntimeTuning(t *testing.T) {
	origGC := debug.SetGCPercent(100)
	origMem := debug.SetMemoryLimit(-1)
	defer func() {
		debug.SetGCPercent(origGC)
		debug.SetMemoryLimit(origMem)
	}()

	// 缺省与非法值回落到 50 / 48MiB
	gc, mem := applyGoRuntimeTuning(map[string]string{
		"GOGC":       "invalid",
		"GOMEMLIMIT": "-10MiB",
	})
	if gc != defaultGoGCPercent || mem != defaultGoMemLimitBytes {
		t.Fatalf("expected defaults (%d, %d), got (%d, %d)", defaultGoGCPercent, defaultGoMemLimitBytes, gc, mem)
	}
	if curMem := debug.SetMemoryLimit(-1); curMem != defaultGoMemLimitBytes {
		t.Fatalf("expected runtime mem limit %d, got %d", defaultGoMemLimitBytes, curMem)
	}
	if curGC := debug.SetGCPercent(100); curGC != defaultGoGCPercent {
		t.Fatalf("expected runtime GOGC %d, got %d", defaultGoGCPercent, curGC)
	}

	// 显式参数与 off 支持
	gc, mem = applyGoRuntimeTuning(map[string]string{
		"GOGC":       "off",
		"GOMEMLIMIT": "64MiB",
	})
	if gc != -1 || mem != 64<<20 {
		t.Fatalf("expected (-1, %d), got (%d, %d)", int64(64<<20), gc, mem)
	}
	if curMem := debug.SetMemoryLimit(-1); curMem != 64<<20 {
		t.Fatalf("expected runtime mem limit 64MiB, got %d", curMem)
	}
	if curGC := debug.SetGCPercent(100); curGC != -1 {
		t.Fatalf("expected runtime GOGC -1, got %d", curGC)
	}

	// GOMEMLIMIT=off
	_, mem = applyGoRuntimeTuning(map[string]string{
		"GOMEMLIMIT": "off",
	})
	if mem != math.MaxInt64 {
		t.Fatalf("expected MaxInt64 for GOMEMLIMIT=off, got %d", mem)
	}
}

func TestRefreshProxyFromEnvAfterInitCache(t *testing.T) {
	// 模拟 dlopen 时环境变量为空并已被 proxy.FromEnvironment() 缓存的场景
	for _, k := range []string{"all_proxy", "ALL_PROXY", "no_proxy", "NO_PROXY", "ALL_PROXY_NO_FALLBACK"} {
		_ = os.Unsetenv(k)
	}
	defer func() {
		for _, k := range []string{"all_proxy", "ALL_PROXY", "no_proxy", "NO_PROXY", "ALL_PROXY_NO_FALLBACK"} {
			_ = os.Unsetenv(k)
		}
		refreshProxyFromEnv()
	}()
	if usingProxy, _ := refreshProxyFromEnv(); usingProxy {
		t.Fatalf("expected no proxy initially")
	}
	if proxy.FromEnvironment() != proxy.Direct {
		t.Fatalf("expected Direct dialer when env is empty")
	}

	// 启动本地模拟 SOCKS5 监听，验证 dialer.DialContext 确实走代理而非直连
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	socksHit := make(chan []byte, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 3)
		n, _ := io.ReadFull(conn, buf)
		socksHit <- buf[:n]
	}()

	r := &pluginRunner{}
	r.applyEnv(StartConfig{
		HomeDir: t.TempDir(),
		Env: map[string]string{
			"all_proxy":             "socks5://" + ln.Addr().String(),
			"ALL_PROXY":             "",
			"NO_PROXY":              "127.0.0.1,localhost",
			"ALL_PROXY_NO_FALLBACK": "1",
		},
	})

	if proxy.FromEnvironment() == proxy.Direct {
		t.Fatalf("expected proxy dialer after applyEnv, still got Direct")
	}
	if !syncthingDialerNoFallback {
		t.Fatalf("expected dialer.noFallback=true after applyEnv")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = dialer.DialContext(ctx, "tcp", "10.11.11.8:22000")

	select {
	case greeting := <-socksHit:
		if len(greeting) < 2 || greeting[0] != 0x05 {
			t.Fatalf("expected SOCKS5 greeting (0x05 ...), got %x", greeting)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("dialer.DialContext did not connect to SOCKS5 proxy %s", ln.Addr().String())
	}

	// 同进程移除旧 key 后，不仅代理恢复直连，已删除的自定义键与 ALL_PROXY_NO_FALLBACK 也必须清除
	r.applyEnv(StartConfig{
		HomeDir: t.TempDir(),
		Env:     map[string]string{},
	})
	if proxy.FromEnvironment() != proxy.Direct {
		t.Fatalf("expected Direct dialer after clearing proxy env")
	}
	if syncthingDialerNoFallback {
		t.Fatalf("expected dialer.noFallback=false after removing ALL_PROXY_NO_FALLBACK")
	}
	if _, exists := os.LookupEnv("ALL_PROXY_NO_FALLBACK"); exists {
		t.Fatalf("expected removed env key ALL_PROXY_NO_FALLBACK to be unset")
	}
}

func TestApplyEnvProtectsHostManagedKeysAndTmpDir(t *testing.T) {
	t.Setenv("TMPDIR", os.Getenv("TMPDIR"))
	t.Setenv("SQLITE_TMPDIR", os.Getenv("SQLITE_TMPDIR"))
	home := t.TempDir()
	sqliteTmp := filepath.Join(home, "sqlite_tmp")
	r := &pluginRunner{}
	defer func() {
		r.applyEnv(StartConfig{HomeDir: home, Env: map[string]string{}})
	}()

	r.applyEnv(StartConfig{
		HomeDir: home,
		Env: map[string]string{
			"SQLITE_TMPDIR": sqliteTmp,
			"STHOMEDIR":     "/evil/home",
			"STGUIADDRESS":  "0.0.0.0:8384",
			"STGUIAPIKEY":   "evil-key",
			"STGUIAUTH":     "user:pass",
		},
	})

	if got := os.Getenv("STHOMEDIR"); got != home {
		t.Fatalf("expected STHOMEDIR=%q, got %q", home, got)
	}
	for _, forbidden := range []string{"STGUIADDRESS", "STGUIAPIKEY", "STGUIAUTH"} {
		if v, ok := os.LookupEnv(forbidden); ok {
			t.Fatalf("expected %s to be unset, got %q", forbidden, v)
		}
	}
	if got := os.Getenv("TMPDIR"); got != sqliteTmp {
		t.Fatalf("expected TMPDIR=%q, got %q", sqliteTmp, got)
	}
}
