# flowgate-syncthing-plugin

将上游 [Syncthing](https://github.com/syncthing/syncthing) 编译为 Android `c-shared` 动态库（`libsyncthing_plugin.so`），供 FlowGate 在独立进程（`:syncthing`）中通过 `System.load()` 加载运行。

## 特性

- 零修改跟踪上游 `upstream/syncthing`（当前 `v2.2.0`）
- 导出极薄 JNI 生命周期接口（`nativeGetVersion` / `nativeStart` / `nativeStop` / `nativeIsRunning` / `nativeGetDeviceId` / `nativeGetLastError`）
- 优雅停机：通过 `syncthing.App.Stop()` 等待 SQLite 索引库关闭与文件锁释放，不调用 `os.Exit`
- 支持 16KB 页对齐与 Go `-checklinkname=0`（Android 11+ `anet` 兼容）

## 本地构建

```bash
git submodule update --init --depth 1
chmod +x build.sh
./build.sh --test
```

默认构建 `arm64-v8a`，输出位于 `dist/arm64-v8a/libsyncthing_plugin.so` 与 `.so.gz`。多 ABI 可通过环境变量指定：

```bash
SYNCTHING_PLUGIN_ABIS="arm64-v8a x86_64" ./build.sh
```
