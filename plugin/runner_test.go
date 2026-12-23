package main

import (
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
)

func TestPluginRunnerStartAndCleanStop(t *testing.T) {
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
