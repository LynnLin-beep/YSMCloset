# 解析 worker 协议 v1（冻结）

服务进程与 `ysmcloset-worker` 之间使用版本化 stdin/stdout 单行 JSON 控制消息；日志只走 stderr。
worker 不监听网络、不访问数据库、不接收任意目标路径（设计稿 §7.1）。

## 进程模型

- 主进程按任务启动一个 worker 子进程，通过 `snapshotHandle` 指向只读输入快照。
- 二进制资产写在每任务专用暂存目录，清单只含逻辑 ID、相对路径、类型、长度、摘要。
- 主进程重新核对路径、长度与校验和后接管，**不信任** worker 的任何声明。
- stdout 有长度上限（默认 8 MiB）；超时结束整棵进程树。
- 默认限制：单 worker 512 MiB / 30 秒；同时最多 2 个 worker。

## 请求

```json
{
  "protocolVersion": 1,
  "requestId": "req_01H...",
  "operation": "probe" | "decode",
  "snapshotHandle": { "path": "/run/ysmcloset/snap/s-01H...", "kind": "dir" | "zip" | "ysm" },
  "limits": {
    "maxDepth": 16,
    "maxZipEntries": 10000,
    "maxArchiveBytes": 536870912,
    "maxExtractBytes": 1073741824,
    "maxEntryBytes": 134217728,
    "maxTextureEdge": 4096,
    "maxTexturePixels": 67108864,
    "maxBones": 1024,
    "maxOutputBytes": 8388608
  },
  "outputDir": "/run/ysmcloset/stage/t-01H..."
}
```

`snapshotHandle.path` 由主进程构造并受信；worker 不得读取该目录以外的任何路径。

## 响应（单行 JSON，stdout）

成功：

```json
{
  "protocolVersion": 1,
  "requestId": "req_01H...",
  "status": "ok",
  "format": {
    "family": "plain_dir" | "plain_zip" | "ysm",
    "version": "1" | "2" | "3" | null,
    "versionBucket": "<4" | "4-15" | "16-25" | "26-31" | ">=32" | "version_unknown" | null,
    "confidence": 0.0,
    "evidence": [{ "code": "manifest_model", "detail": "geometry.usagi.1.12.0" }]
  },
  "capabilities": { "indexed": "ok", "static": "ok" | "partial" | "unavailable", "wheel": "ok" | "partial" | "unavailable" },
  "manifest": {
    "resources": [
      { "id": "tex_body", "kind": "texture", "mediaType": "image/png", "relPath": "res/tex_body.png", "sizeBytes": 12345, "sha256": "…" }
    ]
  },
  "diagnostics": [{ "code": "BROKEN_ANIMATION", "scopeId": "clip:idle", "message": "…" }]
}
```

失败：

```json
{
  "protocolVersion": 1,
  "requestId": "req_01H...",
  "status": "error",
  "error": {
    "class": "unsupported" | "corrupt" | "quota" | "transient" | "denied",
    "code": "ZIP_ENTRY_LIMIT",
    "message": "archive has 20481 entries (limit 10000)"
  }
}
```

## 不变量

1. `protocolVersion` 不符 → 主进程拒绝该响应并记录 `WORKER_PROTOCOL_MISMATCH`。
2. worker 输出的每个 `relPath` 必须是 `outputDir` 内的相对路径：拒绝 `..`、绝对路径、
   Windows 盘符/UNC、符号链接与规范化冲突（含大小写）。越界即整体失败。
3. worker 不得声明与清单不符的文件；主进程按实际字节复核长度与 sha256。
4. 未登记进 `preview_artifacts` 的文件不可被 HTTP 获取。
5. 沙箱不可用时（无 rlimit / 无独立身份 / 无网络隔离能力），服务必须以 `YSMCLOSET_UNTRUSTED_DECODE=off`
   的默认口径运行：只做 probe 与索引，不启动 decode（设计稿 §5.3、§9 M0 验收）。

## 版本演进

- 新增字段必须向后兼容；未知字段由接收方忽略。
- 破坏性变更提升 `protocolVersion`，并同时提升 `ir_version` 与 adapter 版本，使缓存键失效。
