# 上传与删除指南

单文件上传、文件/目录删除（回收站）的完整用法：CLI、MCP、行为边界与脚本示例。
协议细节放在最后，便于维护。

---

## 1. 上传

```bash
goquark upload <本地文件> [远程目录|远程路径] [--overwrite] [--concurrency N] [--config PATH] [--json]
```

别名：`up`、`put`。

| 参数 | 说明 |
|------|------|
| `本地文件` | 必填。必须是**单个文件**；目录请自行遍历（见脚本示例） |
| `远程目录\|远程路径` | 省略时为云盘根目录 `/` |
| `--overwrite` / `-f` | 目标已存在同名文件时仍然上传（云盘会另存为 `name(1)`，不覆盖原文件） |
| `--concurrency N` / `-c N` | 分片并发数 1..16；默认用服务端返回的线程数（上限 8） |
| `--json` | 机器可读输出（stdout 只有 JSON，进度不出现） |

### 目标路径语义

和 `cp` 一致：**以 `/` 结尾、或指向已存在的目录 → 保留本地文件名；否则按完整路径处理**。

```bash
goquark upload ./local.mkv                       # → /local.mkv
goquark upload ./local.mkv /影视/                 # → /影视/local.mkv
goquark upload ./local.mkv /影视/other.mkv        # → /影视/other.mkv（父目录自动创建）
goquark upload ./local.mkv /影视                   # 目录存在 → /影视/local.mkv
goquark upload ./local.mkv /a/b/c/renamed.mkv     # → /a/b/c/renamed.mkv，缺失的 a/b/c 自动建
```

父目录是文件时会明确报错，不会静默改名。

### 行为要点

- **秒传**：文件内容在云盘已有的，服务端直接返回 `finish:true`，输出里 `rapid:true`，不浪费流量。
- **分片**：默认 4 MiB 一片，分片数上限 10000；超过时自动放大分片（所以大文件也能传，分片数不会爆）。
- **并发**：默认并发取自 `upload/pre` 返回的线程数（最多 8），`-c` 可覆盖。
- **重试**：单个分片失败最多重试 3 次（指数退避）；429 / 5xx 视为可重试。
- **同名**：默认**拒绝**，避免误伤已有文件；加 `--overwrite` 才继续，但云盘会把重名存成 `name(1).ext`，最终名字以服务端返回为准（工具上传完会回查一次目录，输出真实 `file_name` / `size`）。
- **空文件**：直接拒绝——OSS 分片上传无法表示 0 字节对象。
- **进度**：人读模式下在 stderr 画进度条（百分比 / 速率 / 剩余时间）；输出被管道接管时自动降频为每秒一次；`--json` 时完全不输出进度。
- **中断**：`Ctrl+C` 会取消进行中的分片请求并退出（退出码 130），不会留下半成品文件条目。
- **失败清理**：分片上传失败会中止该次上传并报错，重跑即重新上传整个文件（无断点续传）。

### 输出

人读：

```
上传 big.mkv (512.0 MiB) → /影视/
  72.3%  11.42 MiB/s  370.2 MiB / 512.0 MiB  ETA 13s
上传完成: /影视/big.mkv  512.0 MiB  fid=3e0f8b6a36d24879b4db7e719362cf77
```

秒传时进度条一闪而过，结尾是 `上传完成（秒传）: …`。

`--json`：

```json
{
  "fid": "3e0f8b6a36d24879b4db7e719362cf77",
  "file_name": "big.mkv",
  "path": "/影视/big.mkv",
  "size": 536870912,
  "rapid": false
}
```

### 脚本示例

```bash
# 逐个上传当前目录所有 .log，失败的记下来继续
for f in *.log; do
  goquark upload "$f" /日志/ --json >/dev/null || echo "FAIL: $f"
done

# 只上传新文件（云盘里已有同名就跳过）
goquark ls /备份 --json | python3 -c 'import json,sys;print("\n".join(e["file_name"] for e in json.load(sys.stdin)["list"]))' > /tmp/remote.txt
for f in *.tar.gz; do
  grep -qxF "$f" /tmp/remote.txt || goquark upload "$f" /备份/
done
```

---

## 2. 删除

```bash
goquark delete <远程路径|fid>... [--yes] [--config PATH] [--json]
```

别名：`del`、`rm`。可以一次给多个目标，也可以直接给 fid。

### 安全语义

- **只进回收站**，不做不可逆删除 —— 文件可在夸克客户端「回收站」里恢复。
- **交互确认**：终端里会先列出待删项（类型 / 大小 / 路径），确认 `y` 才执行。
- **非交互强制确认**：管道、Agent、`</dev/null` 之类没有真终端的情况，不带 `--yes` 会直接拒绝并退出（不会被脚本误触发）。
- **根目录保护**：`/` 和 fid `0` 一律拒绝。
- **不自动建/猜路径**：路径不存在就是不存在，报错而不是模糊匹配。

### 用法

```bash
goquark delete /影视/old.mkv                 # 交互确认
goquark delete /影视/old.mkv --yes           # 跳过确认
goquark delete /影视/old.mkv /影视/old2.mkv --yes
goquark delete 3e0f8b6a36d24879b4db7e719362cf77 --yes   # 裸 fid
goquark rm /临时目录 --yes                    # 目录递归删除（进回收站）
goquark delete /影视/old.mkv --json           # 机器可读
```

`--yes` 的别名：`-y`、`-f`、`--force`。

### 批量与部分失败

多个目标会先全部解析，再一次性提交删除请求；**单个目标解析失败不影响其它目标**，失败项单独报告。

```bash
$ goquark delete /影视/a.mkv /影视/不存在.mkv --yes
跳过 /影视/不存在.mkv: path not found: /影视/不存在.mkv (missing 不存在.mkv)
已删除 1 项（task 20250101xxxx，回收站可恢复）
```

### 服务端确认

删除是异步任务。工具提交后会轮询 `/1/clouddrive/task`（最多 15 秒）：

- 成功 → 输出 `task_id`，JSON 里 `state:"done"`、`confirmed:true`
- 15 秒内没结束 → 退出码仍是 0，但提示「服务端尚未确认」，可用 `goquark ls` 复查

### 输出

人读：

```
将删除 1 项（移入回收站，可在夸克客户端恢复）:
  文件  12.4 MiB   /影视/old.mkv
确认？[y/N] y
已删除 1 项（task 20250101xxxx，回收站可恢复）
```

`--json`：

```json
{
  "success": true,
  "task_id": "20250101xxxx",
  "state": "done",
  "confirmed": true,
  "recycle": true,
  "count": 2,
  "deleted": [
    {"fid": "3e0f…", "path": "/影视/a.mkv", "name": "a.mkv", "dir": false, "size": 13002342},
    {"fid": "b7c1…", "path": "/临时目录", "name": "临时目录", "dir": true, "size": 0}
  ],
  "failed": []
}
```

### 脚本示例

```bash
# 按通配符批量删（路径由 ls 解析，避免手写目录）
goquark ls /影视 --json \
  | python3 -c 'import json,sys;print("\n".join(e["fid"] for e in json.load(sys.stdin)["list"] if e["file_name"].endswith(".tmp")))' \
  | xargs -r goquark delete --yes

# 删除 30 天前的日志（先自己筛，再一次性删）
goquark ls /日志 --json \
  | python3 -c 'import json,sys,time;print("\n".join(e["fid"] for e in json.load(sys.stdin)["list"] if e["updated_at"]<time.time()-30*86400))' \
  | xargs -r goquark delete --yes
```

> 裸 fid 在确认列表里显示的是 fid 本身（云盘没有「按 fid 取名字」的接口），路径方式显示路径。

---

## 3. MCP 工具

Agent 通过 MCP 使用时，对应两个工具：

### `goquark_upload`

| 参数 | 类型 | 说明 |
|------|------|------|
| `local` | string（必填） | 本地文件路径 |
| `remote` | string | 远程目录或完整路径，默认 `/` |
| `overwrite` | bool | 同名时是否继续（云盘另存为 `name(1)`） |

返回 `{fid, file_name, path, size, rapid}`。

### `goquark_delete`

| 参数 | 类型 | 说明 |
|------|------|------|
| `paths` | string[]（必填） | 远程路径或 fid 列表 |
| `confirm` | bool | 必须显式传 `true`，否则调用被拒绝 |

工具标注为 destructive。返回 `{ok, task_id, state, confirmed, count, deleted, failed, recycle}`。
Agent 侧想「先看清楚再删」，用 `goquark_ls` / `goquark_stat` 拿到 fid 与大小，再调 `goquark_delete`。

---

## 4. 常见错误

| 现象 | 原因 / 处理 |
|------|-------------|
| `auth expired (31001) … run goquark login` | 会话过期，重新扫码登录 |
| `path not found: /a/b (missing b)` | 删除/下载不会自动建目录；上传会自动建父目录 |
| `<name> already exists (pass --overwrite to upload anyway)` | 上传同名被拒；确认要共存再加 `--overwrite`（会变成 `name(1)`） |
| `<path> is a directory; only single files can be uploaded` | 上传只接受单文件，目录请自行遍历 |
| `… is empty; Quark's multipart upload cannot store 0-byte files` | 空文件无法上传 |
| `refusing to delete the drive root` | 不允许删根目录 / fid `0` |
| `refusing to delete without confirmation in a non-interactive session; pass --yes` | 无真终端时必须带 `--yes` |
| `上传已取消` | Ctrl+C 中断 |
| `task … still status=1 after 15s` | 服务端任务没在 15 秒内结束；文件可能已进回收站，`goquark ls` 复查即可 |

---

## 5. 实现要点（维护用）

上传流水线：

1. `POST /1/clouddrive/file/upload/pre` — 拿 `bucket` / `obj_key` / `upload_id` / `auth_info` / 分片大小
2. OSS 分片 `PUT ?partNumber=N&uploadId=…` — 每个分片的签名走 `POST /1/clouddrive/file/upload/auth` 现取 `auth_key`；第 2 片起附带 `X-Oss-Hash-Ctx`（前面所有字节的 SHA-1 中间状态，base64 JSON）
3. `POST /1/clouddrive/file/update/hash` — 提交整文件 md5 + sha1；返回 `finish:true` 即秒传完成
4. OSS `POST ?uploadId=…`（`CompleteMultipartUpload` + `x-oss-callback`）
5. `POST /1/clouddrive/file/upload/finish`
6. 用返回的 fid 回查一次目录，拿到云盘真实文件名/大小

删除：

1. `POST /1/clouddrive/file/delete` — `{"action_type":1,"filelist":[fid…],"exclude_fids":[]}`（`action_type:1` = 移入回收站）
2. `GET /1/clouddrive/task?task_id=…&retry_index=0` — `data.status`：2 成功，3/4 失败，其它视为进行中

约束：单文件、非空、整文件一次性上传；无断点续传；TUI 目前没有上传/删除入口（只有 CLI 与 MCP）。